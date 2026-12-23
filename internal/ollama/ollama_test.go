package ollama

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

const (
	noModels    = `{"models":[]}`
	modelLoaded = `{"models":[{"name":"other:latest","context_length":1},{"name":"small:latest","context_length":4096}]}`
)

// startOllama runs a fake Ollama server. Its list of loaded models is before
// until something loads a model, and after from then on. The returned counter
// is the number of load requests.
func startOllama(t *testing.T, before, after string, loadStatus int) (*Client, *atomic.Int32) {
	t.Helper()
	var loads atomic.Int32
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, body string) {
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("Fake Ollama could not reply: %v", err)
		}
	}
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, r *http.Request) {
		if loads.Load() == 0 {
			reply(w, before)
			return
		}
		reply(w, after)
	})
	mux.HandleFunc("POST /api/generate", func(w http.ResponseWriter, r *http.Request) {
		loads.Add(1)
		w.WriteHeader(loadStatus)
		reply(w, `{}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("Parsing test server URL: %v", err)
	}
	return New(u), &loads
}

func TestContextLength(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		before, after string // loaded models before and after a load request
	}{
		{name: "not_loaded", model: "small:latest", before: noModels, after: modelLoaded},
		{name: "name_without_tag", model: "small", before: noModels, after: modelLoaded},
		{name: "name_in_capitals", model: "Small", before: noModels, after: modelLoaded},
		{
			name:   "loaded_by_another_app",
			model:  "small:latest",
			before: `{"models":[{"name":"small:latest","context_length":131072}]}`,
			after:  modelLoaded,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, loads := startOllama(t, test.before, test.after, http.StatusOK)
			got, err := client.ContextLength(t.Context(), test.model)
			if err != nil {
				t.Fatalf("ContextLength(%q) returned error: %v", test.model, err)
			}
			if want := 4096; got != want {
				t.Errorf("ContextLength(%q) = %d, want %d", test.model, got, want)
			}
			if n := loads.Load(); n != 1 {
				t.Errorf("ContextLength(%q) sent %d load requests, want 1", test.model, n)
			}
		})
	}
}

func TestContextLength_Errors(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		loadStatus    int
	}{
		{name: "model_not_installed", before: noModels, after: noModels, loadStatus: http.StatusNotFound},
		{name: "model_does_not_stay_loaded", before: noModels, after: noModels, loadStatus: http.StatusOK},
		{name: "no_context_length", after: `{"models":[{"name":"small:latest"}]}`, loadStatus: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := startOllama(t, test.before, test.after, test.loadStatus)
			if got, err := client.ContextLength(t.Context(), "small"); err == nil {
				t.Errorf("ContextLength(%q) = %d, want an error", "small", got)
			}
		})
	}
}

func TestMeasureSpeed(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		want    Speed
		wantErr bool
	}{
		{
			name:  "timed",
			reply: `{"prompt_eval_count":400,"prompt_eval_duration":2000000000,"load_duration":1000000000}`,
			want:  Speed{TokensPerSecond: 200, LoadTime: time.Second},
		},
		{name: "no_timing", reply: `{}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.WriteString(w, test.reply); err != nil {
					t.Errorf("Fake Ollama could not reply: %v", err)
				}
			}))
			t.Cleanup(server.Close)
			u, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("Parsing test server URL: %v", err)
			}
			got, err := New(u).MeasureSpeed(t.Context(), "small")
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("MeasureSpeed(%q) error = %v, want error: %t", "small", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("MeasureSpeed(%q) = %+v, want %+v", "small", got, test.want)
			}
		})
	}
}

func TestListedName(t *testing.T) {
	for model, want := range map[string]string{
		"small":                               "small:latest",
		"small:8b":                            "small:8b",
		"library/small":                       "small:latest",
		"registry.ollama.ai/library/small:8b": "small:8b",
		"me/small":                            "me/small:latest",
		"localhost:5000/me/small":             "localhost:5000/me/small:latest",
	} {
		if got := listedName(model); got != want {
			t.Errorf("listedName(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestIsCloudModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gemma4:cloud", want: true},
		{model: "gpt-oss:120b-cloud", want: true},
		{model: "gemma4:Cloud", want: true},
		{model: "example.com:5000/gemma4:cloud", want: true},
		{model: "cloud"},
		{model: "llama3.1:latest"},
		{model: "gemma4:cloud ", want: true},
		{model: "llama3.1"},
		{model: "cloud:latest"},
	}
	for _, test := range tests {
		if got := IsCloudModel(test.model); got != test.want {
			t.Errorf("IsCloudModel(%q) = %t, want %t", test.model, got, test.want)
		}
	}
}

func TestFullName(t *testing.T) {
	for name, want := range map[string]string{
		"llama3.1":                             "llama3.1:latest",
		" Llama3.1:Latest":                     "llama3.1:latest",
		"gemma4:26b":                           "gemma4:26b",
		"registry.ollama.ai/library/gemma4:1b": "gemma4:1b",
		"localhost:5000/maker/model":           "localhost:5000/maker/model:latest",
	} {
		if got := FullName(name); got != want {
			t.Errorf("FullName(%q) = %q, want %q", name, got, want)
		}
	}
}
