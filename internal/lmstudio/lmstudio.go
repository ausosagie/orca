// Package lmstudio asks an LM Studio server about its models and speed.
package lmstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Speed is how quickly a model gets ready to reply.
type Speed struct {
	TokensPerSecond float64 // prompt reading speed
	LoadTime        time.Duration
}

// Instance is a loaded copy of a model in LM Studio.
type Instance struct {
	ID            string
	ContextLength int
}

// Client talks to one LM Studio server through its native v1 REST API. It is
// safe for concurrent use.
type Client struct {
	baseURL *url.URL
	http    *http.Client

	mu     sync.Mutex
	models map[string]*sync.Mutex // one load at a time per model name (lowercased)
}

// New returns a client for the LM Studio server at baseURL. Redirects are
// refused so local requests never leave this device.
func New(baseURL *url.URL) *Client {
	// There is no timeout here because loading a large model can take minutes.
	// Callers set limits through the context instead.
	return &Client{
		baseURL: baseURL,
		http: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type modelsResponse struct {
	Models []modelInfo `json:"models"`
}

type modelInfo struct {
	Key             string           `json:"key"`
	SelectedVariant string           `json:"selected_variant"`
	LoadedInstances []loadedInstance `json:"loaded_instances"`
}

type loadedInstance struct {
	ID     string         `json:"id"`
	Config instanceConfig `json:"config"`
}

type instanceConfig struct {
	ContextLength int `json:"context_length"`
}

type loadResponse struct {
	InstanceID      string         `json:"instance_id"`
	LoadTimeSeconds float64        `json:"load_time_seconds"`
	Status          string         `json:"status"`
	LoadConfig      instanceConfig `json:"load_config"`
}

func (c *Client) modelLock(model string) *sync.Mutex {
	key := strings.ToLower(model)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models == nil {
		c.models = make(map[string]*sync.Mutex)
	}
	lock := c.models[key]
	if lock == nil {
		lock = &sync.Mutex{}
		c.models[key] = lock
	}
	return lock
}

// EnsureLoaded returns a loaded copy of model with LM Studio's current load
// settings, loading the model first if it isn't already loaded. Concurrent
// callers for the same model share one load.
func (c *Client) EnsureLoaded(ctx context.Context, model string) (Instance, error) {
	inst, loaded, err := c.LoadedInstance(ctx, model)
	if err != nil {
		return Instance{}, err
	}
	if loaded {
		return inst, nil
	}
	lock := c.modelLock(model)
	lock.Lock()
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return Instance{}, err
	}
	// Check again in case another caller loaded it while we waited.
	inst, loaded, err = c.LoadedInstance(ctx, model)
	if err != nil {
		return Instance{}, err
	}
	if loaded {
		return inst, nil
	}
	resp, err := c.loadModel(ctx, model)
	if err != nil {
		return Instance{}, err
	}
	if resp.InstanceID != "" && resp.LoadConfig.ContextLength > 0 {
		return Instance{ID: resp.InstanceID, ContextLength: resp.LoadConfig.ContextLength}, nil
	}
	inst, loaded, err = c.LoadedInstance(ctx, model)
	if err != nil {
		return Instance{}, err
	}
	if !loaded {
		return Instance{}, fmt.Errorf("model %q did not stay loaded", model)
	}
	return inst, nil
}

// LoadedInstance returns the first loaded copy of model and how many tokens it
// can hold. It reports false if model isn't loaded.
func (c *Client) LoadedInstance(ctx context.Context, model string) (Instance, bool, error) {
	instances, err := c.loadedInstances(ctx, model)
	if err != nil {
		return Instance{}, false, err
	}
	if len(instances) == 0 {
		return Instance{}, false, nil
	}
	inst := instances[0]
	if inst.Config.ContextLength <= 0 {
		return Instance{}, false, fmt.Errorf("no context length reported for %q", model)
	}
	return Instance{ID: inst.ID, ContextLength: inst.Config.ContextLength}, true, nil
}

// MeasureSpeed times how long model takes to read a short prompt, and to load
// if it isn't already loaded. Existing copies are left alone so Orca doesn't
// replace a copy the user loaded with different settings. Models read long
// prompts more slowly, so TokensPerSecond is optimistic for those.
func (c *Client) MeasureSpeed(ctx context.Context, model string) (Speed, error) {
	lock := c.modelLock(model)
	lock.Lock()
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return Speed{}, err
	}

	instances, err := c.loadedInstances(ctx, model)
	if err != nil {
		return Speed{}, err
	}
	var target string
	var loadTime time.Duration
	if len(instances) > 0 {
		target = instances[0].ID
	} else {
		loaded, err := c.loadModel(ctx, model)
		if err != nil {
			return Speed{}, err
		}
		target = loaded.InstanceID
		loadTime = time.Duration(loaded.LoadTimeSeconds * float64(time.Second))
	}
	if target == "" {
		target = model
	}

	req := map[string]any{
		"model":             target,
		"input":             randomPrompt(500),
		"max_output_tokens": 1,
		"store":             false,
	}
	var resp struct {
		Stats struct {
			InputTokens             int     `json:"input_tokens"`
			TimeToFirstTokenSeconds float64 `json:"time_to_first_token_seconds"`
		} `json:"stats"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/v1/chat", req, &resp); err != nil {
		return Speed{}, fmt.Errorf("time a prompt on %q: %w", model, err)
	}
	if resp.Stats.InputTokens <= 0 || resp.Stats.TimeToFirstTokenSeconds <= 0 {
		return Speed{}, errors.New("no prompt timing in LM Studio's reply")
	}
	return Speed{
		TokensPerSecond: float64(resp.Stats.InputTokens) / resp.Stats.TimeToFirstTokenSeconds,
		LoadTime:        loadTime,
	}, nil
}

func (c *Client) loadModel(ctx context.Context, model string) (loadResponse, error) {
	var resp loadResponse
	body := map[string]any{
		"model":            model,
		"echo_load_config": true,
	}
	if err := c.call(ctx, http.MethodPost, "/api/v1/models/load", body, &resp); err != nil {
		return loadResponse{}, fmt.Errorf("load %q: %w", model, err)
	}
	return resp, nil
}

func (c *Client) loadedInstances(ctx context.Context, model string) ([]loadedInstance, error) {
	var resp modelsResponse
	if err := c.call(ctx, http.MethodGet, "/api/v1/models", nil, &resp); err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	for _, m := range resp.Models {
		if matchesModel(m, model) {
			return m.LoadedInstances, nil
		}
		for _, inst := range m.LoadedInstances {
			if strings.EqualFold(inst.ID, model) {
				return []loadedInstance{inst}, nil
			}
		}
	}
	return nil, nil
}

func matchesModel(m modelInfo, model string) bool {
	return strings.EqualFold(m.Key, model) || (m.SelectedVariant != "" && strings.EqualFold(m.SelectedVariant, model))
}

// randomPrompt returns a prompt of roughly the given number of words. Random
// words stop LM Studio from reusing work cached for an earlier prompt.
func randomPrompt(words int) string {
	vocabulary := strings.Fields("func return error context server node model request stream token cache route budget value string buffer")
	var b strings.Builder
	for range words {
		b.WriteString(vocabulary[rand.IntN(len(vocabulary))])
		b.WriteByte(' ')
	}
	return b.String()
}

// call sends in as JSON and decodes the JSON reply into out. Either may be nil,
// meaning no request body or an ignored reply.
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL.JoinPath(path).String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read reply from %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s: %s", path, resp.Status, bytes.TrimSpace(reply))
	}
	// LM Studio answers some unknown paths (such as /v1/api/v1/models) with 200
	// and an error field.
	var apiErr struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(reply, &apiErr); err == nil {
		if trimmed := bytes.TrimSpace(apiErr.Error); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("%s returned error: %s", path, trimmed)
		}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(reply, out); err != nil {
		return fmt.Errorf("decode reply from %s: %w", path, err)
	}
	return nil
}
