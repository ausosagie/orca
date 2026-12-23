// Package e2e tests the real orca program from the outside.
//
// By default every provider is fake, so the tests are quick and work anywhere.
// With -apps, they also run the real Claude Code, OpenClaw and Ollama found on
// this device. Cloud providers are always fake, so no test costs money or sends
// prompts off the device.
package e2e

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	realApps   = flag.Bool("apps", false, "also test with the real Claude Code, OpenClaw and Ollama")
	localModel = flag.String("local_model", "llama3.1:latest", "Ollama model to use with -apps")
)

// orcaPath is the program under test, built by TestMain.
var orcaPath string

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(run(m))
}

// run builds orca and runs the tests. It is separate from TestMain because
// os.Exit would skip the deferred cleanup.
func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "orca-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Creating a directory for the build:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	orcaPath = filepath.Join(dir, "orca")
	if runtime.GOOS == "windows" {
		orcaPath += ".exe" // or Windows won't run it
	}
	if out, err := exec.Command("go", "build", "-race", "-o", orcaPath, "../cmd/orca").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "Building orca: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// orcaServer is a running orca program with its own settings directory.
type orcaServer struct {
	address   string
	configDir string
	log       *lockedBuffer
	interrupt func() error // asks orca to stop, once
}

// startOrca runs "orca serve" until the test ends, then checks that it stops
// cleanly. Its environment has nothing in it except env.
func startOrca(t *testing.T, env []string, flags ...string) *orcaServer {
	t.Helper()
	return startOrcaWithSettings(t, "", env, flags...)
}

// startOrcaWithSettings is like startOrca, and also gives orca an orca.yaml.
func startOrcaWithSettings(t *testing.T, settings string, env []string, flags ...string) *orcaServer {
	t.Helper()
	s := &orcaServer{configDir: t.TempDir(), log: new(lockedBuffer)}
	if err := os.WriteFile(filepath.Join(s.configDir, "orca.yaml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	// A test that forgets -anthropic_url must not reach the real Anthropic.
	args := append([]string{"serve", "-port=0", "-config_dir=" + s.configDir, "-anthropic_url=http://127.0.0.1:1"}, flags...)
	cmd := exec.Command(orcaPath, args...)
	cmd.Env = append([]string{"HOME=" + t.TempDir()}, env...)
	allowInterrupt(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("Connecting to orca's log: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Starting orca: %v", err)
	}
	s.interrupt = sync.OnceValue(func() error { return interrupt(cmd.Process) })

	// Reading ends when orca exits and closes its log.
	addresses := make(chan string, 1)
	readDone := make(chan struct{})
	var readErr error // may be read once readDone is closed
	go func() {
		defer close(readDone)
		lines := bufio.NewReader(stderr)
		sent := false
		for {
			line, err := lines.ReadString('\n')
			io.WriteString(s.log, line) // a lockedBuffer never returns an error
			if _, rest, ok := strings.Cut(line, " address="); ok && !sent {
				address, _, _ := strings.Cut(rest, " ")
				addresses <- address // never blocks: it is buffered, and sent once
				sent = true
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = err
				}
				return
			}
		}
	}()
	t.Cleanup(func() {
		if err := s.interrupt(); err != nil {
			t.Errorf("Stopping orca: %v", err)
		}
		timer := time.AfterFunc(10*time.Second, func() {
			cmd.Process.Kill() // Wait then reports that orca was killed
		})
		defer timer.Stop()
		<-readDone // Wait closes the pipe, so the log must be read first
		if readErr != nil {
			t.Errorf("Reading orca's log: %v", readErr)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("orca did not stop cleanly: %v", err)
		}
		if t.Failed() {
			t.Logf("orca's log:\n%s", s.log)
		}
	})

	select {
	case s.address = <-addresses:
	case <-readDone:
		t.Fatalf("orca stopped before it was ready:\n%s", s.log)
	case <-time.After(10 * time.Second):
		t.Fatal("orca was not ready after 10s")
	}
	return s
}

// createKey makes an app key with "orca keys create", as a user would.
func (s *orcaServer) createKey(t *testing.T, args ...string) string {
	t.Helper()
	out := s.manageKeys(t, "create", args...)
	for word := range strings.FieldsSeq(out) {
		if strings.HasPrefix(word, "orca_") {
			return word
		}
	}
	t.Fatalf("orca keys create %q printed no key:\n%s", args, out)
	return ""
}

// manageKeys runs an "orca keys" command on the server's settings directory, and
// returns what it prints.
func (s *orcaServer) manageKeys(t *testing.T, command string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args = append([]string{"keys", command, "-config_dir=" + s.configDir}, args...)
	cmd := exec.CommandContext(ctx, orcaPath, args...)
	cmd.Env = []string{"HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("orca %q: %v\n%s", args, err, out)
	}
	return string(out)
}

// lockedBuffer is a buffer that is safe for concurrent use.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// received is a request that reached a fake provider.
type received struct {
	path   string
	header http.Header
	body   string
}

// fakeProvider stands in for Anthropic, OpenRouter, Google, Ollama and LM Studio. It answers "OK" in the format
// of the endpoint it is called on, and records each request. It ignores failed
// writes, because they mean that Orca has gone, which the test notices by itself.
type fakeProvider struct {
	url  string
	hold chan struct{} // if set, replies wait until it is closed
	// reply chooses the reply to a request, if it is set.
	reply func(body string) string

	mu       sync.Mutex
	requests []received
}

func startFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	p := new(fakeProvider)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"models":[{"name":"fake:latest","context_length":32768}]}`)
	})
	mux.HandleFunc("POST /api/generate", func(w http.ResponseWriter, _ *http.Request) { // a speed test
		io.WriteString(w, `{"prompt_eval_count":500,"prompt_eval_duration":1000000}`)
	})
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, _ *http.Request) { // LM Studio's list
		io.WriteString(w, `{"models":[{"key":"fake/local","loaded_instances":[{"id":"fake-copy","config":{"context_length":32768}}]}]}`)
	})
	mux.HandleFunc("POST /api/v1/chat", func(w http.ResponseWriter, _ *http.Request) { // LM Studio's speed test
		io.WriteString(w, `{"stats":{"input_tokens":500,"time_to_first_token_seconds":0.001}}`)
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) { // OpenRouter's prices
		io.WriteString(w, `{"data":[{"id":"fake/model","context_length":100000,"architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0.000001","completion":"0.000001"}}]}`)
	})
	mux.HandleFunc("POST /v1/messages", p.answer(anthropicStream))
	mux.HandleFunc("POST /v1/chat/completions", p.answer(openAIStream))
	mux.HandleFunc("POST /v1beta/models/{call}", p.answer(geminiStream))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

// answer returns a handler that records a request and replies with a stream.
func (p *fakeProvider) answer(stream string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		p.requests = append(p.requests, received{path: r.URL.Path, header: r.Header, body: string(body)})
		p.mu.Unlock()
		if p.hold != nil {
			<-p.hold
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if p.reply != nil {
			io.WriteString(w, p.reply(string(body)))
			return
		}
		io.WriteString(w, stream)
	}
}

func (p *fakeProvider) received() []received {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]received(nil), p.requests...)
}

// orcaKeyHeaders returns the names of request headers that had an Orca key in
// them.
func (p *fakeProvider) orcaKeyHeaders() []string {
	var names []string
	for _, req := range p.received() {
		for name, values := range req.header {
			if strings.Contains(strings.Join(values, " "), "orca_") {
				names = append(names, name)
			}
		}
	}
	return names
}

// bearer returns the header that carries an app key. An empty key gives none.
func bearer(key string) map[string]string {
	if key == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + key}
}

// post sends a request and returns the reply.
func post(t *testing.T, address string, header map[string]string, body string) (status int, reply string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(body))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Reading reply: %v", err)
	}
	return resp.StatusCode, string(data)
}

const (
	anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"fake","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1,"cost":0.01}}

event: message_stop
data: {"type":"message_stop"}

`
	openAIStream = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"fake","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"fake","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,"cost":0.01}}

data: [DONE]

`
	geminiStream = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"fake","responseId":"r1"}

`
)
