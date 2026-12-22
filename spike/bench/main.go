// Command bench is a Phase 0 experiment. For each local Ollama model it checks:
//
//   - the context size Ollama really uses by default
//   - whether tool calls come back in a valid form
//   - how fast the model reads prompts of different sizes
//
// Models run one at a time, because they share the GPU and would distort each
// other's timings.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	ollamaURL    = flag.String("ollama_url", "http://localhost:11434", "Ollama address")
	modelNames   = flag.String("models", "llama3.1:latest,mistral-nemo:latest,gemma3:latest", "comma-separated models to test")
	promptSizes  = flag.String("prompt_sizes", "1000,4000", "comma-separated prompt sizes, in approximate tokens")
	toolAttempts = flag.Int("tool_attempts", 5, "tool calls to try per model")
)

func main() {
	flag.Parse()
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	var sizes []int
	for _, s := range strings.Split(*promptSizes, ",") {
		size, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("invalid -prompt_sizes: %w", err)
		}
		sizes = append(sizes, size)
	}

	o := &ollama{
		baseURL: *ollamaURL,
		client:  &http.Client{Timeout: 5 * time.Minute},
	}
	for _, model := range strings.Split(*modelNames, ",") {
		fmt.Printf("\n%s\n", model)
		if err := testModel(ctx, o, model, sizes); err != nil {
			// One broken model shouldn't stop the others from being tested.
			fmt.Printf("  stopped early: %v\n", err)
		}
	}
	return nil
}

// testModel runs every check on one model and prints the results.
func testModel(ctx context.Context, o *ollama, model string, sizes []int) error {
	if err := o.load(ctx, model); err != nil {
		return fmt.Errorf("load model: %w", err)
	}
	// Free the memory before the next model loads.
	defer func() {
		if err := o.unload(ctx, model); err != nil {
			log.Printf("Unloading %s: %v", model, err)
		}
	}()

	contextTokens, err := o.contextLength(ctx, model)
	if err != nil {
		return fmt.Errorf("read context length: %w", err)
	}
	fmt.Printf("  default context: %d tokens\n", contextTokens)

	// Some models don't support tools, so report the error and carry on.
	if check, err := o.checkTools(ctx, model, *toolAttempts); err != nil {
		fmt.Printf("  tool calls: %v\n", err)
	} else {
		fmt.Printf("  tool calls: %d of %d correct, example ID %q\n", check.correct, *toolAttempts, check.exampleID)
	}

	for _, size := range sizes {
		t, err := o.timePrompt(ctx, model, size)
		if err != nil {
			return fmt.Errorf("time %d token prompt: %w", size, err)
		}
		fmt.Printf("  %d tokens: read in %.1fs (%.0f tokens/s), load %.1fs\n",
			t.tokens, t.read.Seconds(), float64(t.tokens)/t.read.Seconds(), t.load.Seconds())
	}
	return nil
}

// ollama is a minimal client for a local Ollama server.
type ollama struct {
	baseURL string
	client  *http.Client
}

// load loads a model with Ollama's default settings.
func (o *ollama) load(ctx context.Context, model string) error {
	return o.call(ctx, http.MethodPost, "/api/generate", map[string]any{"model": model}, nil)
}

// unload removes a model from memory.
func (o *ollama) unload(ctx context.Context, model string) error {
	return o.call(ctx, http.MethodPost, "/api/generate", map[string]any{"model": model, "keep_alive": 0}, nil)
}

// contextLength returns the context size, in tokens, of a loaded model.
func (o *ollama) contextLength(ctx context.Context, model string) (int, error) {
	var resp struct {
		Models []struct {
			Name          string `json:"name"`
			ContextLength int    `json:"context_length"`
		} `json:"models"`
	}
	if err := o.call(ctx, http.MethodGet, "/api/ps", nil, &resp); err != nil {
		return 0, err
	}
	for _, m := range resp.Models {
		if m.Name == model {
			return m.ContextLength, nil
		}
	}
	return 0, fmt.Errorf("model %q is not loaded", model)
}

// toolCheck is the result of asking a model to call a tool several times.
type toolCheck struct {
	correct   int
	exampleID string // ID of the first correct call
}

// checkTools asks a model for something that needs a tool. It uses the
// Anthropic-format endpoint, because Orca will too.
func (o *ollama) checkTools(ctx context.Context, model string, attempts int) (toolCheck, error) {
	tool := map[string]any{
		"name":        "read_file",
		"description": "Read a file from the project",
		"input_schema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	}

	var check toolCheck
	for i := range attempts {
		path := fmt.Sprintf("src/file%d.go", i)
		req := map[string]any{
			"model":      model,
			"max_tokens": 200,
			"tools":      []any{tool},
			"messages": []any{
				map[string]any{"role": "user", "content": "Read the file " + path + " and tell me what it does."},
			},
		}
		var resp struct {
			Content []struct {
				Type  string         `json:"type"`
				ID    string         `json:"id"`
				Name  string         `json:"name"`
				Input map[string]any `json:"input"`
			} `json:"content"`
		}
		if err := o.call(ctx, http.MethodPost, "/v1/messages", req, &resp); err != nil {
			return toolCheck{}, err
		}
		for _, block := range resp.Content {
			if block.Type != "tool_use" || block.Name != "read_file" || block.Input["path"] != path {
				continue
			}
			if check.correct == 0 {
				check.exampleID = block.ID
			}
			check.correct++
			break // count at most one correct call per attempt
		}
	}
	return check, nil
}

// promptTiming is how long a model took to read one prompt.
type promptTiming struct {
	tokens int
	read   time.Duration
	load   time.Duration
}

// timePrompt measures how long a model takes to read a prompt of roughly the
// given number of tokens.
func (o *ollama) timePrompt(ctx context.Context, model string, tokens int) (promptTiming, error) {
	req := map[string]any{
		"model":  model,
		"prompt": randomPrompt(tokens),
		"stream": false,
		"options": map[string]any{
			"num_ctx":     tokens + 1024, // leave room for the chat template and reply
			"num_predict": 5,
		},
	}
	// Ollama reports durations in nanoseconds, the unit of time.Duration.
	var resp struct {
		Tokens int           `json:"prompt_eval_count"`
		Read   time.Duration `json:"prompt_eval_duration"`
		Load   time.Duration `json:"load_duration"`
	}
	if err := o.call(ctx, http.MethodPost, "/api/generate", req, &resp); err != nil {
		return promptTiming{}, err
	}
	if resp.Read == 0 {
		return promptTiming{}, fmt.Errorf("no prompt timing in Ollama's reply")
	}
	return promptTiming{tokens: resp.Tokens, read: resp.Read, load: resp.Load}, nil
}

// randomPrompt returns a prompt of about the given number of tokens. Random
// words stop Ollama from reusing work cached for an earlier prompt.
func randomPrompt(tokens int) string {
	words := strings.Fields("func return error context server node model request stream token cache route budget value string buffer handler client")
	var b strings.Builder
	for range tokens {
		b.WriteString(words[rand.IntN(len(words))])
		b.WriteByte(' ')
	}
	b.WriteString("\nReply with OK.")
	return b.String()
}

// call sends in as JSON and decodes the JSON reply into out. Either may be nil,
// meaning no request body or an ignored reply.
func (o *ollama) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.client.Do(req)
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
