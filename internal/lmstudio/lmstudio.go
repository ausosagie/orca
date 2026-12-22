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
	"time"
)

// Speed is how quickly a model gets ready to reply.
type Speed struct {
	TokensPerSecond float64 // prompt reading speed
	LoadTime        time.Duration
}

// Client talks to one LM Studio server through its native v1 REST API. It is
// safe for concurrent use.
type Client struct {
	baseURL *url.URL
	http    *http.Client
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

// ContextLength returns how many tokens model can hold with LM Studio's current
// load settings, loading the model first if it isn't already loaded.
func (c *Client) ContextLength(ctx context.Context, model string) (int, error) {
	length, loaded, err := c.LoadedContextLength(ctx, model)
	if err != nil {
		return 0, err
	}
	if loaded {
		return length, nil
	}
	resp, err := c.loadModel(ctx, model)
	if err != nil {
		return 0, err
	}
	if resp.LoadConfig.ContextLength > 0 {
		return resp.LoadConfig.ContextLength, nil
	}
	length, loaded, err = c.LoadedContextLength(ctx, model)
	if err != nil {
		return 0, err
	}
	if !loaded {
		return 0, fmt.Errorf("model %q did not stay loaded", model)
	}
	return length, nil
}

// LoadedContextLength returns how many tokens model can hold as it is loaded
// now. It reports false if model isn't loaded.
func (c *Client) LoadedContextLength(ctx context.Context, model string) (length int, ok bool, err error) {
	instances, err := c.loadedInstances(ctx, model)
	if err != nil {
		return 0, false, err
	}
	if len(instances) == 0 {
		return 0, false, nil
	}
	length = instances[0].Config.ContextLength
	if length <= 0 {
		return 0, false, fmt.Errorf("no context length reported for %q", model)
	}
	return length, true, nil
}

// MeasureSpeed times how long model takes to load and to read a short prompt.
// Models read long prompts more slowly, so TokensPerSecond is optimistic for
// those.
func (c *Client) MeasureSpeed(ctx context.Context, model string) (Speed, error) {
	instances, err := c.loadedInstances(ctx, model)
	if err != nil {
		return Speed{}, err
	}
	for _, inst := range instances {
		unload := map[string]any{"instance_id": inst.ID}
		if err := c.call(ctx, http.MethodPost, "/api/v1/models/unload", unload, nil); err != nil {
			return Speed{}, fmt.Errorf("unload %q: %w", model, err)
		}
	}

	loaded, err := c.loadModel(ctx, model)
	if err != nil {
		return Speed{}, err
	}
	target := loaded.InstanceID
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
		LoadTime:        time.Duration(loaded.LoadTimeSeconds * float64(time.Second)),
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
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(reply, out); err != nil {
		return fmt.Errorf("decode reply from %s: %w", path, err)
	}
	return nil
}
