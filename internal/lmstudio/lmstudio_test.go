package lmstudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	noModelsLoaded = `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[],"max_context_length":131072}]}`
	modelLoaded    = `{"models":[{"key":"other/model","loaded_instances":[{"id":"other-1","config":{"context_length":1}}]},{"key":"meta/muse-glimmer-1.5","selected_variant":"meta/muse-glimmer-1.5@q4_k_m","loaded_instances":[{"id":"muse-inst-1","config":{"context_length":8192}}]}]}`
)

type fakeLMStudio struct {
	client     *Client
	loads      atomic.Int32
	unloads    atomic.Int32
	chats      atomic.Int32
	loadDelay  time.Duration
	lastTarget atomic.Value // string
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
		if fake.loadDelay > 0 {
			time.Sleep(fake.loadDelay)
		}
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
		if model, ok := req["model"].(string); ok {
			fake.lastTarget.Store(model)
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

func TestEnsureLoaded(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		before    string
		after     string
		loadReply string
		wantID    string
		wantLoads int32
	}{
		{
			name:      "already_loaded",
			model:     "meta/muse-glimmer-1.5",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantID:    "muse-inst-1",
			wantLoads: 0,
		},
		{
			name:      "matched_by_variant",
			model:     "META/MUSE-GLIMMER-1.5@Q4_K_M",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantID:    "muse-inst-1",
			wantLoads: 0,
		},
		{
			name:      "matched_by_instance_id",
			model:     "muse-inst-1",
			before:    modelLoaded,
			after:     modelLoaded,
			loadReply: `{}`,
			wantID:    "muse-inst-1",
			wantLoads: 0,
		},
		{
			name:      "loaded_from_load_config",
			model:     "meta/muse-glimmer-1.5",
			before:    noModelsLoaded,
			after:     noModelsLoaded,
			loadReply: `{"instance_id":"muse-inst-2","load_time_seconds":1.5,"status":"loaded","load_config":{"context_length":8192}}`,
			wantID:    "muse-inst-2",
			wantLoads: 1,
		},
		{
			name:      "loaded_fallback_to_list",
			model:     "meta/muse-glimmer-1.5",
			before:    noModelsLoaded,
			after:     modelLoaded,
			loadReply: `{"instance_id":"muse-inst-1","status":"loaded"}`,
			wantID:    "muse-inst-1",
			wantLoads: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := startLMStudio(t, test.before, test.after, http.StatusOK, test.loadReply)
			got, err := fake.client.EnsureLoaded(t.Context(), test.model)
			if err != nil {
				t.Fatalf("EnsureLoaded(%q) returned error: %v", test.model, err)
			}
			if want := (Instance{ID: test.wantID, ContextLength: 8192}); got != want {
				t.Errorf("EnsureLoaded(%q) = %+v, want %+v", test.model, got, want)
			}
			if n := fake.loads.Load(); n != test.wantLoads {
				t.Errorf("EnsureLoaded(%q) sent %d load requests, want %d", test.model, n, test.wantLoads)
			}
		})
	}
}

func TestEnsureLoaded_ConcurrentSharesOneLoad(t *testing.T) {
	fake := startLMStudio(
		t,
		noModelsLoaded,
		modelLoaded,
		http.StatusOK,
		`{"instance_id":"muse-inst-1","load_time_seconds":0.1,"status":"loaded","load_config":{"context_length":8192}}`,
	)
	fake.loadDelay = 50 * time.Millisecond

	const callers = 4
	results := make([]Instance, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 1 { // measuring at the same time must not load another copy
				_, errs[i] = fake.client.MeasureSpeed(t.Context(), "META/muse-glimmer-1.5")
				return
			}
			results[i], errs[i] = fake.client.EnsureLoaded(t.Context(), "meta/muse-glimmer-1.5")
		}()
	}
	close(start)
	wg.Wait()

	for i := range callers {
		if errs[i] != nil {
			t.Errorf("caller %d error = %v, want nil", i, errs[i])
		}
		if want := (Instance{ID: "muse-inst-1", ContextLength: 8192}); i%2 == 0 && results[i] != want {
			t.Errorf("caller %d instance = %+v, want %+v", i, results[i], want)
		}
	}
	if n := fake.loads.Load(); n != 1 {
		t.Errorf("%d concurrent callers sent %d load requests, want 1", callers, n)
	}
}

func TestEnsureLoaded_Errors(t *testing.T) {
	tests := []struct {
		name       string
		before     string
		after      string
		loadStatus int
		loadReply  string
		wantErr    string
		wantLoads  int32
	}{
		{name: "load_failed", before: noModelsLoaded, after: noModelsLoaded, loadStatus: http.StatusNotFound, loadReply: `{"error":"not found"}`, wantErr: "404", wantLoads: 1},
		{name: "did_not_stay_loaded", before: noModelsLoaded, after: noModelsLoaded, loadStatus: http.StatusOK, loadReply: `{}`, wantErr: "did not stay loaded", wantLoads: 1},
		{name: "no_context_length", before: `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-inst-1","config":{}}]}]}`, after: noModelsLoaded, loadStatus: http.StatusOK, loadReply: `{}`, wantErr: "no context length"},
		{name: "status_ok_with_error_field", before: `{"error":"Unexpected endpoint or method. (GET /v1/api/v1/models)"}`, after: noModelsLoaded, loadStatus: http.StatusOK, loadReply: `{}`, wantErr: "Unexpected endpoint"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := startLMStudio(t, test.before, test.after, test.loadStatus, test.loadReply)
			got, err := fake.client.EnsureLoaded(t.Context(), "meta/muse-glimmer-1.5")
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("EnsureLoaded(%q) = %+v, %v, want an error containing %q", "meta/muse-glimmer-1.5", got, err, test.wantErr)
			}
			if n := fake.loads.Load(); n != test.wantLoads {
				t.Errorf("EnsureLoaded(%q) sent %d load requests, want %d", "meta/muse-glimmer-1.5", n, test.wantLoads)
			}
		})
	}
}

func TestMeasureSpeed_LeavesLoadedCopyAlone(t *testing.T) {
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
	if got.LoadTime != 0 {
		t.Errorf("MeasureSpeed().LoadTime = %v, want 0 when already loaded", got.LoadTime)
	}
	if fake.unloads.Load() != 0 {
		t.Errorf("MeasureSpeed unloads = %d, want 0", fake.unloads.Load())
	}
	if fake.loads.Load() != 0 {
		t.Errorf("MeasureSpeed loads = %d, want 0", fake.loads.Load())
	}
	if fake.chats.Load() != 1 {
		t.Errorf("MeasureSpeed chats = %d, want 1", fake.chats.Load())
	}
	if target, _ := fake.lastTarget.Load().(string); target != "muse-inst-1" {
		t.Errorf("MeasureSpeed timed model %q, want %q", target, "muse-inst-1")
	}
}

func TestMeasureSpeed_LoadsWhenUnloaded(t *testing.T) {
	fake := startLMStudio(
		t,
		noModelsLoaded,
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
	if fake.unloads.Load() != 0 {
		t.Errorf("MeasureSpeed unloads = %d, want 0", fake.unloads.Load())
	}
	if fake.loads.Load() != 1 {
		t.Errorf("MeasureSpeed loads = %d, want 1", fake.loads.Load())
	}
	if target, _ := fake.lastTarget.Load().(string); target != "muse-inst-2" {
		t.Errorf("MeasureSpeed timed model %q, want %q", target, "muse-inst-2")
	}
}

func TestRefusesRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if _, err := io.WriteString(w, modelLoaded); err != nil {
			t.Errorf("redirect target could not reply: %v", err)
		}
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/models", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	u, err := url.Parse(redirect.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	client := New(u)
	if _, _, err := client.LoadedInstance(t.Context(), "meta/muse-glimmer-1.5"); err == nil || !strings.Contains(err.Error(), "302") {
		t.Errorf("LoadedInstance error = %v, want redirect status 302", err)
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Errorf("redirect target received %d requests, want 0", hits)
	}
}

// slowLMStudio lists models like the real one while it loads one: the copy is
// there from the start, with a context length that isn't its own.
type slowLMStudio struct {
	client  *Client
	started chan struct{} // gets a value when a load starts
	finish  chan struct{} // each value ends a load

	mu       sync.Mutex
	loads    int
	contexts []int  // of the listed copies
	other    int    // context of a copy of another model, or 0 if there is none
	failures int    // how many times the list still fails
	onList   func() // called before each list, if set
}

const (
	loadingContext = 16384
	loadedContext  = 128000
)

func startSlowLMStudio(t *testing.T) *slowLMStudio {
	t.Helper()
	s := &slowLMStudio{started: make(chan struct{}, 1), finish: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		onList := s.onList
		s.onList = nil
		s.mu.Unlock()
		if onList != nil {
			onList()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.failures > 0 {
			s.failures--
			http.Error(w, `{"error":{"message":"Model does not exist."}}`, http.StatusInternalServerError)
			return
		}
		var copies []string
		for i, length := range s.contexts {
			copies = append(copies, fmt.Sprintf(`{"id":"m:%d","config":{"context_length":%d}}`, i+1, length))
		}
		var other string
		if s.other > 0 {
			other = fmt.Sprintf(`{"id":"other:1","config":{"context_length":%d}}`, s.other)
		}
		if _, err := fmt.Fprintf(w, `{"models":[{"key":"m","loaded_instances":[%s]},{"key":"other","loaded_instances":[%s]}]}`, strings.Join(copies, ","), other); err != nil {
			t.Errorf("fake LM Studio could not reply: %v", err)
		}
	})
	mux.HandleFunc("POST /api/v1/models/load", func(w http.ResponseWriter, r *http.Request) {
		s.setContexts(loadingContext)
		s.mu.Lock()
		s.loads++
		s.mu.Unlock()
		select {
		case s.started <- struct{}{}:
		default: // nobody waits for it
		}
		select {
		case <-s.finish:
		case <-r.Context().Done():
			return // the copy stays listed for a moment
		}
		s.setContexts(loadedContext)
		if _, err := fmt.Fprintf(w, `{"instance_id":"m:1","load_time_seconds":2,"load_config":{"context_length":%d}}`, loadedContext); err != nil {
			t.Errorf("fake LM Studio could not reply: %v", err)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	s.client = New(u)
	return s
}

func (s *slowLMStudio) setContexts(lengths ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contexts = lengths
}

func (s *slowLMStudio) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

func TestLoadingCopyIsNotUsed(t *testing.T) {
	fake := startSlowLMStudio(t)
	var wg sync.WaitGroup
	defer wg.Wait()
	want := Instance{ID: "m:1", ContextLength: loadedContext}
	ensure := func() {
		if got, err := fake.client.EnsureLoaded(t.Context(), "m"); err != nil || got != want {
			t.Errorf("EnsureLoaded = %+v, %v, want %+v", got, err, want)
		}
	}
	wg.Go(ensure)
	<-fake.started

	if got, ok, err := fake.client.LoadedInstance(t.Context(), "m"); ok || err != nil {
		t.Errorf("LoadedInstance during a load = %+v, %t, %v, want false and no error", got, ok, err)
	}
	wg.Go(ensure) // must wait for the load
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got, err := fake.client.EnsureLoaded(short, "m"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("EnsureLoaded with a time limit during a load = %+v, %v, want %v", got, err, context.DeadlineExceeded)
	}
	fake.finish <- struct{}{}
	wg.Wait()

	if got, ok, err := fake.client.LoadedInstance(t.Context(), "m"); !ok || err != nil || got != want {
		t.Errorf("LoadedInstance after the load = %+v, %t, %v, want %+v", got, ok, err, want)
	}
	if n := fake.loadCount(); n != 1 {
		t.Errorf("LM Studio loaded %d copies, want 1", n)
	}
}

// stuckTransport is an LM Studio that lists no models and never finishes a load.
type stuckTransport struct {
	loads chan context.Context // the context of each load
}

func (s stuckTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/load") {
		s.loads <- r.Context()
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return jsonReply(http.StatusOK, `{"models":[]}`), nil
}

func TestLoadOutlivesItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
		transport := stuckTransport{loads: make(chan context.Context, 1)}
		client.http.Transport = transport
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := client.EnsureLoaded(ctx, "m"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("EnsureLoaded = %v, want %v", err, context.DeadlineExceeded)
		}
		synctest.Wait()
		load := <-transport.loads
		if err := load.Err(); err != nil {
			t.Errorf("load ended with its caller: %v, want it to go on", err)
		}

		// Another model has to wait, because only one load is tracked at a time.
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := client.EnsureLoaded(ctx, "other"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("EnsureLoaded of another model during a load = %v, want %v", err, context.DeadlineExceeded)
		}
		synctest.Wait()
		if len(transport.loads) != 0 {
			t.Error("another model started to load at the same time, want one load at a time")
		}

		time.Sleep(maxLoadTime)
		synctest.Wait()
		if load.Err() == nil {
			t.Errorf("load still goes on after %s, want it to have ended", maxLoadTime)
		}
		if len(client.loadSlot) != 0 {
			t.Error("no other model can be loaded after a failed load, want it to be possible")
		}
	})
}

func TestStuckListDoesNotBlockOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
		var lists atomic.Int32
		client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if lists.Add(1) == 2 { // the first caller's second check, when it may start loading
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			body := `{"models":[]}`
			if strings.HasSuffix(r.URL.Path, "/load") {
				body = `{"instance_id":"m","load_config":{"context_length":10}}`
			}
			return jsonReply(http.StatusOK, body), nil
		})
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := client.EnsureLoaded(t.Context(), "m"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("EnsureLoaded without an answer = %v, want %v", err, context.DeadlineExceeded)
			}
		})
		synctest.Wait()
		start := time.Now()
		if _, err := client.EnsureLoaded(t.Context(), "m"); err != nil {
			t.Errorf("EnsureLoaded for the next caller = %v, want no error", err)
		}
		if waited := time.Since(start); waited > maxListTime {
			t.Errorf("EnsureLoaded for the next caller took %s, want at most %s", waited, maxListTime)
		}
		wg.Wait()
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

// copyOfM returns a list with one copy of the model "m".
func copyOfM(id string, contextLength int) string {
	return fmt.Sprintf(`{"models":[{"key":"m","loaded_instances":[{"id":%q,"config":{"context_length":%d}}]}]}`, id, contextLength)
}

func TestLoadThatStartsAndEndsWhileListing(t *testing.T) {
	client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
	lists := 0
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		lists++
		if lists > 1 {
			return jsonReply(http.StatusOK, copyOfM("m:1", loadedContext)), nil
		}
		client.setLoading(&load{})
		reply := jsonReply(http.StatusOK, copyOfM("m:1", 16384)) // not its real context length yet
		client.setLoading(nil)
		return reply, nil
	})
	want := Instance{ID: "m:1", ContextLength: loadedContext}
	if got, ok, err := client.LoadedInstance(t.Context(), "m"); !ok || err != nil || got != want {
		t.Errorf("LoadedInstance = %+v, %t, %v, want %+v", got, ok, err, want)
	}
}

func TestCopyOfFailedLoadIsNotUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
		var loads atomic.Int32
		var cancelled atomic.Pointer[time.Time] // when the first load ended
		client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/load") {
				if loads.Add(1) > 1 {
					return jsonReply(http.StatusOK, `{"instance_id":"m:2","load_config":{"context_length":10}}`), nil
				}
				<-r.Context().Done()
				now := time.Now()
				cancelled.Store(&now)
				return nil, r.Context().Err()
			}
			if end := cancelled.Load(); end != nil && time.Since(*end) < 40*time.Millisecond {
				return jsonReply(http.StatusOK, copyOfM("m:1", 16384)), nil
			}
			return jsonReply(http.StatusOK, `{"models":[]}`), nil
		})
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := client.EnsureLoaded(t.Context(), "m"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("EnsureLoaded with a load that never ends = %v, want %v", err, context.DeadlineExceeded)
			}
		})
		synctest.Wait()
		want := Instance{ID: "m:2", ContextLength: 10}
		if got, err := client.EnsureLoaded(t.Context(), "m"); err != nil || got != want {
			t.Errorf("EnsureLoaded for the next caller = %+v, %v, want %+v", got, err, want)
		}
		wg.Wait()
	})
}

func TestCleanupIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
		client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jsonReply(http.StatusOK, copyOfM("m:1", 16384)), nil // the user may have loaded this one
		})
		start := time.Now()
		client.waitForCleanup(t.Context(), nil)
		if took := time.Since(start); took != maxCleanupTime {
			t.Errorf("waitForCleanup took %s with a copy that stays, want %s", took, maxCleanupTime)
		}
	})
}

func TestMeasuringIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&url.URL{Scheme: "http", Host: "lmstudio.test"})
		client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/chat") {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return jsonReply(http.StatusOK, copyOfM("m:1", loadedContext)), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		start := time.Now()
		if _, err := client.MeasureSpeed(ctx, "m"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("MeasureSpeed without an answer = %v, want %v", err, context.DeadlineExceeded)
		}
		if took := time.Since(start); took != maxMeasureTime {
			t.Errorf("MeasureSpeed without an answer took %s, want %s", took, maxMeasureTime)
		}
	})
}

func TestOtherModelsWorkDuringLoad(t *testing.T) {
	fake := startSlowLMStudio(t)
	fake.mu.Lock()
	fake.other = 4096
	fake.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := fake.client.EnsureLoaded(t.Context(), "m"); err != nil {
			t.Errorf("EnsureLoaded(%q) = %v, want no error", "m", err)
		}
	})
	<-fake.started

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	want := Instance{ID: "other:1", ContextLength: 4096}
	if got, ok, err := fake.client.LoadedInstance(ctx, "other"); !ok || err != nil || got != want {
		t.Errorf("LoadedInstance(%q) while another model loads = %+v, %t, %v, want %+v", "other", got, ok, err, want)
	}
	if got, err := fake.client.EnsureLoaded(ctx, "other"); err != nil || got != want {
		t.Errorf("EnsureLoaded(%q) while another model loads = %+v, %v, want %+v", "other", got, err, want)
	}
	fake.finish <- struct{}{}
	wg.Wait()
}

func TestCopyListedUnderAnotherName(t *testing.T) {
	// The fake calls the model "m", whatever name it was loaded by.
	fake := startSlowLMStudio(t)
	want := Instance{ID: "m:1", ContextLength: loadedContext}
	for range 3 {
		select {
		case fake.finish <- struct{}{}:
		default: // the last one wasn't needed
		}
		if got, err := fake.client.EnsureLoaded(t.Context(), "m@8bit"); err != nil || got != want {
			t.Errorf("EnsureLoaded = %+v, %v, want %+v", got, err, want)
		}
	}
	if n := fake.loadCount(); n != 1 {
		t.Errorf("LM Studio loaded %d copies, want 1", n)
	}
}

func TestLoadThatStartsWhileListing(t *testing.T) {
	fake := startSlowLMStudio(t)
	var wg sync.WaitGroup
	fake.mu.Lock()
	fake.onList = func() {
		wg.Go(func() {
			if _, err := fake.client.EnsureLoaded(t.Context(), "m"); err != nil {
				t.Errorf("EnsureLoaded = %v, want no error", err)
			}
		})
		<-fake.started
	}
	fake.mu.Unlock()

	if got, ok, err := fake.client.LoadedInstance(t.Context(), "m"); ok || err != nil {
		t.Errorf("LoadedInstance = %+v, %t, %v, want false and no error, because the copy is still loading", got, ok, err)
	}
	fake.finish <- struct{}{}
	wg.Wait()
}

func TestListIsTriedAgain(t *testing.T) {
	fake := startSlowLMStudio(t)
	fake.setContexts(4096)
	for _, test := range []struct {
		failures int
		wantErr  bool
	}{
		{failures: 2},
		{failures: 1000, wantErr: true},
	} {
		fake.mu.Lock()
		fake.failures = test.failures
		fake.mu.Unlock()
		if _, ok, err := fake.client.LoadedInstance(t.Context(), "m"); ok == test.wantErr || (err != nil) != test.wantErr {
			t.Errorf("LoadedInstance after %d failed lists = %t, %v, want error: %t", test.failures, ok, err, test.wantErr)
		}
	}
}

func TestLargestCopyIsUsed(t *testing.T) {
	fake := startSlowLMStudio(t)
	fake.setContexts(1000, 32000, 4000)
	// The slot for loading must be free again after a list that failed.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	fake.mu.Lock()
	fake.failures = 10 // two calls that try 5 times
	fake.mu.Unlock()
	for range 2 {
		if got, err := fake.client.EnsureLoaded(ctx, "m"); err == nil {
			t.Errorf("EnsureLoaded without a list = %+v, want an error", got)
		}
	}
	want := Instance{ID: "m:2", ContextLength: 32000}
	if got, _, err := fake.client.LoadedInstance(t.Context(), "m"); err != nil || got != want {
		t.Errorf("LoadedInstance = %+v, %v, want %+v", got, err, want)
	}
	if got, err := fake.client.EnsureLoaded(t.Context(), "m"); err != nil || got != want {
		t.Errorf("EnsureLoaded = %+v, %v, want %+v", got, err, want)
	}
}
