// Command proxy is a Phase 0 experiment. It sits between Claude Code and
// Anthropic, forwards everything unchanged, and logs which routing signals
// each request carries.
//
// It never logs prompts, responses or credentials, and it only accepts
// connections from this machine.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	port     = flag.String("port", "4141", "local port to listen on")
	upstream = flag.String("upstream", "https://api.anthropic.com", "where to forward requests")
	logPath  = flag.String("log_path", "spike/logs/requests.jsonl", "file to append request details to")
)

func main() {
	flag.Parse()
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run holds the program's work so that deferred cleanup happens before main
// exits, which log.Fatal would otherwise skip.
func run() error {
	target, err := url.Parse(*upstream)
	if err != nil {
		return fmt.Errorf("invalid -upstream: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(*logPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	addr := "127.0.0.1:" + *port
	log.Printf("Forwarding http://%s to %s, logging to %s", addr, target, *logPath)
	return http.ListenAndServe(addr, newHandler(target, f))
}

// entry is one line in the log file.
type entry struct {
	Time        time.Time         `json:"time"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Model       string            `json:"model,omitempty"`
	Stream      bool              `json:"stream,omitempty"`
	Messages    int               `json:"messages,omitempty"`
	Tools       int               `json:"tools,omitempty"`
	ServerTools []string          `json:"server_tools,omitempty"` // tools that Anthropic runs, such as web search
	Thinking    string            `json:"thinking,omitempty"`
	Effort      string            `json:"effort,omitempty"`
	BodyBytes   int               `json:"body_bytes"`
	Auth        string            `json:"auth"`
	Hints       map[string]string `json:"hints,omitempty"` // x-claude-code-* headers
	Status      int               `json:"status"`
	HeadersMS   int64             `json:"headers_ms"` // time until the response headers arrived
	Error       string            `json:"error,omitempty"`
}

// newEntry describes a request without keeping any conversation text.
func newEntry(r *http.Request, body []byte) *entry {
	e := &entry{
		Time:      time.Now(),
		Method:    r.Method,
		Path:      r.URL.Path,
		BodyBytes: len(body),
		Auth:      authKind(r.Header),
		Hints:     make(map[string]string),
	}
	for name, values := range r.Header {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-claude-code-") {
			e.Hints[name] = strings.Join(values, ",")
		}
	}

	var req struct {
		Model    string            `json:"model"`
		Stream   bool              `json:"stream"`
		Messages []json.RawMessage `json:"messages"`
		Tools    []struct {
			Type string `json:"type"`
		} `json:"tools"`
		Thinking struct {
			Type string `json:"type"`
		} `json:"thinking"`
		OutputConfig struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		// Some requests, such as connection checks, have no JSON body. They are
		// still worth logging with the details above.
		return e
	}
	e.Model = req.Model
	e.Stream = req.Stream
	e.Messages = len(req.Messages)
	e.Tools = len(req.Tools)
	e.Thinking = req.Thinking.Type
	e.Effort = req.OutputConfig.Effort
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != "custom" {
			e.ServerTools = append(e.ServerTools, t.Type)
		}
	}
	return e
}

// authKind returns which type of credential was sent, never its value.
func authKind(h http.Header) string {
	switch {
	case h.Get("Authorization") != "" && strings.Contains(h.Get("anthropic-beta"), "oauth"):
		return "claude-login"
	case h.Get("Authorization") != "":
		return "bearer"
	case h.Get("x-api-key") != "":
		return "api-key"
	default:
		return "none"
	}
}

// entryKey is the context key for a request's *entry. A private type can't
// clash with keys set by other packages.
type entryKey struct{}

// newHandler returns a handler that forwards requests to target and writes one
// JSON line per request to logFile.
func newHandler(target *url.URL, logFile io.Writer) http.Handler {
	// A log.Logger is safe for concurrent use, so lines never interleave.
	lines := log.New(logFile, "", 0)
	record := func(ctx context.Context, status int, proxyErr error) {
		e := ctx.Value(entryKey{}).(*entry)
		e.Status = status
		e.HeadersMS = time.Since(e.Time).Milliseconds()
		if proxyErr != nil {
			e.Error = proxyErr.Error()
		}
		line, err := json.Marshal(e)
		if err != nil {
			log.Printf("Encoding log entry: %v", err)
			return
		}
		lines.Print(string(line))
	}

	proxy := &httputil.ReverseProxy{
		FlushInterval: -1, // pass streamed data on immediately
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
		},
		ModifyResponse: func(resp *http.Response) error {
			record(resp.Request.Context(), resp.StatusCode, nil)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			record(r.Context(), http.StatusBadGateway, err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Could not read the request body", http.StatusBadRequest)
			return
		}
		// Reading consumed the body, so give the proxy the same bytes again.
		r.Body = io.NopCloser(bytes.NewReader(body))

		ctx := context.WithValue(r.Context(), entryKey{}, newEntry(r, body))
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})
}
