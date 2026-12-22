package lmstudio

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

const (
	noModelsLoaded = `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[],"max_context_length":131072}]}`
	modelLoaded    = `{"models":[{"key":"other/model","loaded_instances":[{"id":"other-1","config":{"context_length":1}}]},{"key":"meta/muse-glimmer-1.5","selected_variant":"meta/muse-glimmer-1.5@q4_k_m","loaded_instances":[{"id":"muse-inst-1","config":{"context_length":8192}}]}]}`
)

type fakeLMStudio struct {
	client  *Client
	loads   atomic.Int32
	unloads atomic.Int32
	chats   atomic.Int32
}

func startLMStudio(t *testing.T, before, after string, loadStatus int, loadReply string) *fakeLMStudio {
	t.Helper()
	fake := &fakeLMStudio{}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, body string) {
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("fake LM Studio could not reply: %v", err)
		}
	}
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if fake.loads.Load() == 0 {
			reply(w, before)
			return
		}
		reply(w, after)
	})
	mux.HandleFunc("POST /api/v1/models/load", func(w http.ResponseWriter, r *http.Request) {
		fake.loads.Add(1)
		w.WriteHeader(loadStatus)
		reply(w, loadReply)
	})
	mux.HandleFunc("POST /api/v1/models/unload", func(w http.ResponseWriter, r *http.Request) {
		fake.unloads.Add(1)
		reply(w, `{}`)
	})
	mux.HandleFunc("POST /api/v1/chat", func(w http.ResponseWriter, r *http.Request) {
		fake.chats.Add(1)
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode chat request: %v", err)
		}
		if req["store"] != false {
			t.Errorf("chat store = %v, want false", req["store"])
		}
		reply(w, `{"stats":{"input_tokens":500,"time_to_first_token_seconds":2.0}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	fake.client = New(u)
	return fake
}

func TestContextLength(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		before    string
		after     string
		loadReply string
		wantLoads int32
	}{
		{
			name:      "already_loaded",
			model:     "meta/muse-glimmer-1.5",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantLoads: 0,
		},
		{
			name:      "matched_by_variant",
			model:     "META/MUSE-GLIMMER-1.5@Q4_K_M",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantLoads: 0,
		},
		{
			name:      "matched_by_instance_id",
			model:     "muse-inst-1",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantLoads: 0,
		},
		{
			name:      "loaded_from_load_config",
			model:     "meta/muse-glimmer-1.5",
			before:    noModelsLoaded,
			after:     noModelsLoaded,
			loadReply: `{"instance_id":"muse-inst-1","load_time_seconds":1.5,"status":"loaded","load_config":{"context_length":8192}}`,
			wantLoads: 1,
		},
		{
			name:      "loaded_fallback_to_list",
			model:     "meta/muse-glimmer-1.5",
			before:    noModelsLoaded,
			after:     modelLoaded,
			loadReply: `{"instance_id":"muse-inst-1","status":"loaded"}`,
			wantLoads: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := startLMStudio(t, test.before, test.after, http.StatusOK, test.loadReply)
			got, err := fake.client.ContextLength(t.Context(), test.model)
			if err != nil {
				t.Fatalf("ContextLength(%q) returned error: %v", test.model, err)
			}
			if want := 8192; got != want {
				t.Errorf("ContextLength(%q) = %d, want %d", test.model, got, want)
			}
			if n := fake.loads.Load(); n != test.wantLoads {
				t.Errorf("ContextLength(%q) sent %d load requests, want %d", test.model, n, test.wantLoads)
			}
		})
	}
}

func TestContextLength_Errors(t *testing.T) {
	tests := []struct {
		name       string
		before     string
		after      string
		loadStatus int
		loadReply  string
	}{
		{name: "load_failed", before: noModelsLoaded, after: noModelsLoaded, loadStatus: http.StatusNotFound, loadReply: `{"error":"not found"}`},
		{name: "did_not_stay_loaded", before: noModelsLoaded, after: noModelsLoaded, loadStatus: http.StatusOK, loadReply: `{}`},
		{name: "no_context_length", before: `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-inst-1","config":{}}]}]}`, after: noModelsLoaded, loadStatus: http.StatusOK, loadReply: `{}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := startLMStudio(t, test.before, test.after, test.loadStatus, test.loadReply)
			if got, err := fake.client.ContextLength(t.Context(), "meta/muse-glimmer-1.5"); err == nil {
				t.Errorf("ContextLength(%q) = %d, want an error", "meta/muse-glimmer-1.5", got)
			}
		})
	}
}

func TestMeasureSpeed(t *testing.T) {
	fake := startLMStudio(
		t,
		modelLoaded,
		modelLoaded,
		http.StatusOK,
		`{"instance_id":"muse-inst-2","load_time_seconds":1.5,"status":"loaded","load_config":{"context_length":8192}}`,
	)
	got, err := fake.client.MeasureSpeed(t.Context(), "meta/muse-glimmer-1.5")
	if err != nil {
		t.Fatalf("MeasureSpeed returned error: %v", err)
	}
	if want := 250.0; math.Abs(got.TokensPerSecond-want) > 0.001 {
		t.Errorf("MeasureSpeed().TokensPerSecond = %v, want %v", got.TokensPerSecond, want)
	}
	if want := 1500 * time.Millisecond; got.LoadTime != want {
		t.Errorf("MeasureSpeed().LoadTime = %v, want %v", got.LoadTime, want)
	}
	if fake.unloads.Load() != 1 {
		t.Errorf("MeasureSpeed unloads = %d, want 1", fake.unloads.Load())
	}
	if fake.loads.Load() != 1 {
		t.Errorf("MeasureSpeed loads = %d, want 1", fake.loads.Load())
	}
	if fake.chats.Load() != 1 {
		t.Errorf("MeasureSpeed chats = %d, want 1", fake.chats.Load())
	}
}

func TestRefusesRedirect(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/api/v1/models", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)
	u, err := url.Parse(redirect.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	client := New(u)
	if _, _, err := client.LoadedContextLength(t.Context(), "meta/muse-glimmer-1.5"); err == nil {
		t.Fatal("LoadedContextLength followed redirect, want an error")
	}
}
