// Package lmstudio asks an LM Studio server about its models and speed.
package lmstudio

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Speed is how quickly a model gets ready to reply.
type Speed struct {
	TokensPerSecond float64       // prompt reading speed
	LoadTime        time.Duration // 0 if the model was already loaded, so this is unknown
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

	// loadSlot holds a value while Orca loads a model, or checks whether it has to,
	// so that simultaneous callers don't each load a copy. There is one for all
	// models, because LM Studio's list doesn't say which copies are still loading.
	// It is a channel because waiting for a lock can't be cancelled.
	loadSlot chan struct{}

	mu          sync.Mutex        // guards the fields below
	loading     *load             // Orca's current load, or nil
	loadChanges int               // how often loading was set
	ownCopies   map[string]string // the ID of the copy that Orca last loaded, by the name it asked for
}

// load is a model being loaded by Orca. LM Studio lists the new copy from the
// start, but with a context length that isn't its own.
type load struct {
	ready map[string]bool // IDs of the copies that were loaded before
}

// New returns a client for the LM Studio server at baseURL. It refuses redirects,
// so that requests go only to that server.
func New(baseURL *url.URL) *Client {
	// There is no timeout here because loading a large model can take minutes.
	// Each kind of call has its own limit instead.
	return &Client{
		baseURL:   baseURL,
		loadSlot:  make(chan struct{}, 1),
		ownCopies: make(map[string]string),
		http: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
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
	LoadConfig      instanceConfig `json:"load_config"`
}

// The limits keep a call that LM Studio never answers from blocking later ones.
const (
	maxListTime    = 10 * time.Second
	maxLoadTime    = 10 * time.Minute
	maxCleanupTime = 2 * time.Second // for removing the copy of a failed load
	maxMeasureTime = 2 * time.Minute // for reading the prompt, not for loading
)

// EnsureLoaded returns a loaded copy of model, loading one with LM Studio's
// current settings if there is none. Simultaneous callers share one load. When ctx
// ends, the caller stops waiting, but a load that has started goes on. Loads happen
// one at a time, so a caller may also have to wait for another model.
func (c *Client) EnsureLoaded(ctx context.Context, model string) (Instance, error) {
	inst, _, err := c.ensureLoaded(ctx, model)
	return inst, err
}

// ensureLoaded is like EnsureLoaded, and also returns how long loading took. That
// is 0 if a copy was already loaded.
func (c *Client) ensureLoaded(ctx context.Context, model string) (inst Instance, loadTime time.Duration, err error) {
	inst, loaded, err := c.LoadedInstance(ctx, model)
	if err != nil || loaded {
		return inst, 0, err
	}
	select {
	case c.loadSlot <- struct{}{}:
	case <-ctx.Done():
		return Instance{}, 0, fmt.Errorf("wait for LM Studio to load a model: %w", ctx.Err())
	}
	// Another caller may have loaded it in the meantime.
	models, err := c.list(ctx)
	if err == nil {
		inst, loaded, err = c.largestCopy(models, model, nil)
	}
	if err != nil || loaded {
		<-c.loadSlot
		return inst, 0, err
	}

	// If the load were cancelled together with ctx, LM Studio would go on listing
	// the unfinished copy for a moment, and the next caller would try to use it.
	type result struct {
		inst     Instance
		loadTime time.Duration
		err      error
	}
	done := make(chan result, 1) // buffered, because the caller may have gone
	go func() {
		defer func() { <-c.loadSlot }()
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxLoadTime)
		defer cancel()
		var r result
		r.inst, r.loadTime, r.err = c.load(loadCtx, model, models)
		done <- r
	}()
	select {
	case r := <-done:
		return r.inst, r.loadTime, r.err
	case <-ctx.Done():
		return Instance{}, 0, fmt.Errorf("wait for LM Studio to load %q: %w", model, ctx.Err())
	}
}

// load loads a new copy of model, and returns it and how long that took. The
// caller must hold loadSlot, and pass the models as they are listed now.
func (c *Client) load(ctx context.Context, model string, models []modelInfo) (inst Instance, loadTime time.Duration, err error) {
	ready := make(map[string]bool)
	for _, m := range models {
		for _, copied := range m.LoadedInstances {
			ready[copied.ID] = true
		}
	}
	c.setLoading(&load{ready: ready})
	resp, err := c.requestLoad(ctx, model)
	if err != nil {
		c.waitForCleanup(ctx, ready)
	}
	c.setLoading(nil)
	if err != nil {
		return Instance{}, 0, err
	}

	loadTime = time.Duration(resp.LoadTimeSeconds * float64(time.Second))
	if resp.InstanceID != "" {
		c.mu.Lock()
		c.ownCopies[model] = resp.InstanceID
		c.mu.Unlock()
	}
	if resp.InstanceID != "" && resp.LoadConfig.ContextLength > 0 {
		return Instance{ID: resp.InstanceID, ContextLength: resp.LoadConfig.ContextLength}, loadTime, nil
	}
	models, err = c.list(ctx)
	if err != nil {
		return Instance{}, 0, err
	}
	inst, loaded, err := c.largestCopy(models, model, nil)
	if err != nil {
		return Instance{}, 0, err
	}
	if !loaded {
		return Instance{}, 0, fmt.Errorf("model %q did not stay loaded", model)
	}
	return inst, loadTime, nil
}

// waitForCleanup waits until LM Studio lists only the copies in ready, for at most
// maxCleanupTime. After a load that was cancelled, it goes on listing the
// unfinished copy for a moment, and the next caller would try to use that.
func (c *Client) waitForCleanup(ctx context.Context, ready map[string]bool) {
	const delay = 50 * time.Millisecond
	// ctx may have ended, which is one way for a load to fail.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxCleanupTime)
	defer cancel()
	for {
		models, err := c.list(ctx)
		if err != nil {
			return // the next caller lists the models again, and gets the error
		}
		unfinished := slices.ContainsFunc(models, func(m modelInfo) bool {
			return slices.ContainsFunc(m.LoadedInstances, func(l loadedInstance) bool { return !ready[l.ID] })
		})
		if !unfinished {
			return
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
}

// currentLoad returns Orca's current load, or nil, and a number that is different
// after each time that a load begins or ends.
func (c *Client) currentLoad() (l *load, changes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loading, c.loadChanges
}

func (c *Client) setLoading(l *load) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = l
	c.loadChanges++
}

// LoadedInstance returns the loaded copy of model that can hold the most tokens.
// It reports false if there is none, not counting one that this Client is still
// loading. It never waits for a load.
func (c *Client) LoadedInstance(ctx context.Context, model string) (inst Instance, ok bool, err error) {
	for {
		loading, before := c.currentLoad()
		models, err := c.list(ctx)
		// A load that began or ended in the meantime makes the list unclear.
		if _, after := c.currentLoad(); after != before && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return Instance{}, false, err
		}
		return c.largestCopy(models, model, loading)
	}
}

// largestCopy returns the copy of model that can hold the most tokens. If Orca was
// loading a model when models was listed, it leaves out copies that weren't ready.
func (c *Client) largestCopy(models []modelInfo, model string, loading *load) (inst Instance, ok bool, err error) {
	c.mu.Lock()
	ownCopy := c.ownCopies[model]
	c.mu.Unlock()
	copies := copiesOf(models, model, ownCopy)
	if loading != nil {
		copies = slices.DeleteFunc(slices.Clone(copies), func(l loadedInstance) bool { return !loading.ready[l.ID] })
	}
	if len(copies) == 0 {
		return Instance{}, false, nil
	}
	largest := slices.MaxFunc(copies, func(x, y loadedInstance) int {
		return cmp.Compare(x.Config.ContextLength, y.Config.ContextLength)
	})
	if largest.ID == "" || largest.Config.ContextLength <= 0 {
		return Instance{}, false, fmt.Errorf("no ID or no context length reported for %q", model)
	}
	return Instance{ID: largest.ID, ContextLength: largest.Config.ContextLength}, true, nil
}

// copiesOf returns the loaded copies of model, which can be the name of a model, of
// its selected variant, or of one copy. LM Studio may list a copy that Orca loaded
// under another name, so ownCopy is its ID, or "" if there is none.
func copiesOf(models []modelInfo, model, ownCopy string) []loadedInstance {
	for _, m := range models {
		if matchesModel(m, model) {
			return m.LoadedInstances
		}
	}
	for _, m := range models {
		for _, inst := range m.LoadedInstances {
			if strings.EqualFold(inst.ID, model) || (ownCopy != "" && inst.ID == ownCopy) {
				return []loadedInstance{inst}
			}
		}
	}
	return nil
}

// MeasureSpeed times how long model takes to read a short prompt, and to load if
// it isn't loaded yet. It doesn't unload copies to time that, because the user may
// have loaded them with other settings. Models read long prompts more slowly, so
// TokensPerSecond is optimistic for those.
func (c *Client) MeasureSpeed(ctx context.Context, model string) (Speed, error) {
	inst, loadTime, err := c.ensureLoaded(ctx, model)
	if err != nil {
		return Speed{}, err
	}
	req := map[string]any{
		"model":             inst.ID,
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
	ctx, cancel := context.WithTimeout(ctx, maxMeasureTime)
	defer cancel()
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

func (c *Client) requestLoad(ctx context.Context, model string) (loadResponse, error) {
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

// list returns the models that LM Studio knows. LM Studio can't list any for a
// moment after a load starts, which may be the user's or another app's, so list
// tries a few times.
func (c *Client) list(ctx context.Context) ([]modelInfo, error) {
	const (
		tries = 5
		delay = 50 * time.Millisecond
	)
	ctx, cancel := context.WithTimeout(ctx, maxListTime)
	defer cancel()
	for try := 1; ; try++ {
		var resp struct {
			Models []modelInfo `json:"models"`
		}
		err := c.call(ctx, http.MethodGet, "/api/v1/models", nil, &resp)
		if err == nil {
			return resp.Models, nil
		}
		if !errors.Is(err, errInternal) || try == tries {
			return nil, fmt.Errorf("list models: %w", err)
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, fmt.Errorf("list models: %w", ctx.Err())
		}
	}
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

// errInternal means that LM Studio replied with status 500.
var errInternal = errors.New("LM Studio had an internal error")

// call sends in as JSON, unless it is nil, and decodes the JSON reply into out.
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
	if resp.StatusCode == http.StatusInternalServerError {
		return fmt.Errorf("%w: %s: %s", errInternal, path, bytes.TrimSpace(reply))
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
	if err := json.Unmarshal(reply, out); err != nil {
		return fmt.Errorf("decode reply from %s: %w", path, err)
	}
	return nil
}
