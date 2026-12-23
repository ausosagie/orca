// Package ollama asks an Ollama server about its models.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Client talks to one Ollama server. It is safe for concurrent use.
type Client struct {
	baseURL *url.URL
	http    *http.Client
}

// New returns a client for the Ollama server at baseURL.
func New(baseURL *url.URL) *Client {
	// There is no timeout here because loading a large model can take minutes.
	// Callers set limits through the context instead.
	return &Client{baseURL: baseURL, http: &http.Client{}}
}

// FullName returns a model's name in the form in which two names of the same model are
// equal. Ollama ignores case, and reads a name without a tag as ":latest".
func FullName(model string) string {
	return listedName(strings.ToLower(strings.TrimSpace(model)))
}

// IsCloudModel reports whether a model's name says that Ollama runs it on its own
// cloud service, as in "gemma4:cloud" or "gpt-oss:120b-cloud".
func IsCloudModel(model string) bool {
	// Like Ollama, this ignores case and uses the text after the last colon.
	model = strings.TrimSpace(model)
	i := strings.LastIndex(model, ":")
	if i < 0 {
		return false // there is no tag
	}
	tag := strings.ToLower(model[i+1:])
	return tag == "cloud" || strings.HasSuffix(tag, "-cloud")
}

// ContextLength returns how many tokens the model can hold with Ollama's default
// settings, which can be far fewer than the model supports. It loads the model
// that way if needed, so the call may be slow.
func (c *Client) ContextLength(ctx context.Context, model string) (int, error) {
	// A generate request without a prompt only loads the model. It is sent even
	// if the model is already loaded, because another app may have loaded it with
	// a different context, and Ollama would reload it for Orca's next request.
	if err := c.call(ctx, http.MethodPost, "/api/generate", map[string]any{"model": model}, nil); err != nil {
		return 0, fmt.Errorf("load %q: %w", model, err)
	}
	length, ok, err := c.LoadedContextLength(ctx, model)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("model %q did not stay loaded", model)
	}
	return length, nil
}

// LoadedContextLength returns how many tokens the model can hold as it is loaded
// now. It reports false if the model isn't loaded.
func (c *Client) LoadedContextLength(ctx context.Context, model string) (length int, ok bool, err error) {
	model = listedName(model)
	var resp struct {
		Models []struct {
			Name          string `json:"name"`
			ContextLength int    `json:"context_length"`
		} `json:"models"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/ps", nil, &resp); err != nil {
		return 0, false, fmt.Errorf("list loaded models: %w", err)
	}
	for _, m := range resp.Models {
		if !strings.EqualFold(m.Name, model) { // Ollama ignores case in names
			continue
		}
		if m.ContextLength <= 0 {
			return 0, false, fmt.Errorf("no context length reported for %q", model)
		}
		return m.ContextLength, true, nil
	}
	return 0, false, nil
}

// listedName returns the name that Ollama lists a model under. It leaves out the
// default registry and library, and always has a tag.
func listedName(model string) string {
	model = strings.TrimPrefix(model, "registry.ollama.ai/")
	model = strings.TrimPrefix(model, "library/")
	// A colon before the last slash belongs to a registry's port.
	if !strings.Contains(model[strings.LastIndex(model, "/")+1:], ":") {
		model += ":latest"
	}
	return model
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
	reply, err := io.ReadAll(resp.Body)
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
