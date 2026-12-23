package prices

import (
	"context"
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
	"time"
)

// isClose reports whether two prices differ only by rounding.
func isClose(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*max(math.Abs(a), math.Abs(b))
}

func TestClaudeModel(t *testing.T) {
	for name, want := range map[string]bool{
		"claude-opus-5-5":           true,
		"claude-haiku-4-5-20251001": true,
		"claude-opus-9":             false,
		"claude-opus-5-5-fast":      false,
	} {
		if _, got := ClaudeModel(name); got != want {
			t.Errorf("ClaudeModel(%q) is known: %t, want %t", name, got, want)
		}
	}
}

func TestClaudeCost(t *testing.T) {
	const million = 1_000_000
	withOneHour := ClaudeUsage{CacheWrite: 3 * million}
	withOneHour.CacheCreation.OneHour = million
	tests := []struct {
		name  string
		model string
		usage ClaudeUsage
		want  float64
	}{
		{name: "input", model: "claude-opus-5-5", usage: ClaudeUsage{InputTokens: million}, want: 4},
		{name: "output", model: "claude-opus-5-5", usage: ClaudeUsage{OutputTokens: million}, want: 20},
		{name: "cache_read", model: "claude-opus-5-5", usage: ClaudeUsage{CacheRead: million}, want: 0.20},
		{name: "cache_write_for_both_times", model: "claude-opus-5-5", usage: withOneHour, want: 2*5 + 8},
		{name: "in_the_us", model: "claude-opus-5-5", usage: ClaudeUsage{InputTokens: million, Geography: "us"}, want: 4.4},
		{name: "haiku_at_threshold", model: "claude-haiku-5-5", usage: ClaudeUsage{InputTokens: 50_000, CacheRead: 50_000, OutputTokens: million}, want: 0.005 + 0.0005 + 0.50},
		{name: "haiku_over_threshold", model: "claude-haiku-5-5", usage: ClaudeUsage{InputTokens: 100_001, OutputTokens: million}, want: 0.0500005 + 2.50},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model, ok := ClaudeModel(test.model)
			if !ok {
				t.Fatalf("ClaudeModel(%q) is not known", test.model)
			}
			if got := model.Cost(test.usage); !isClose(got, test.want) {
				t.Errorf("Cost(%+v) = %v, want %v", test.usage, got, test.want)
			}
		})
	}
}

// The highest cost must hold for every way of charging for the same tokens.
func TestClaudeRatesCoverEveryCost(t *testing.T) {
	const input, output = 200_000, 1000
	oneHour := ClaudeUsage{CacheWrite: input, OutputTokens: output, Geography: "us"}
	oneHour.CacheCreation.OneHour = input
	usages := []ClaudeUsage{
		{InputTokens: input, OutputTokens: output},
		{CacheRead: input, OutputTokens: output},
		{CacheWrite: input, OutputTokens: output, Geography: "us"},
		oneHour,
	}
	for name, model := range claudeModels {
		highest := model.Rates().Highest(input, output)
		for _, usage := range usages {
			if got := model.Cost(usage); got > highest && !isClose(got, highest) {
				t.Errorf("%s: Cost(%+v) = %v, want at most %v", name, usage, got, highest)
			}
		}
	}
}

func TestGeminiCost(t *testing.T) {
	const million = 1_000_000
	tests := []struct {
		name  string
		model string
		usage GeminiUsage
		want  float64
	}{
		{name: "input_that_may_be_stored", model: "gemini-4-neon", usage: GeminiUsage{Prompt: million}, want: 3.75},
		{name: "input", model: "gemini-3.8-flash", usage: GeminiUsage{Prompt: million}, want: 1.50},
		{name: "partly_cached", model: "gemini-3.8-flash", usage: GeminiUsage{Prompt: 3 * million, Cached: 2 * million}, want: 1.50 + 0.30},
		{name: "input_from_tools", model: "gemini-3.8-flash", usage: GeminiUsage{ToolPrompt: million}, want: 1.50},
		{name: "output", model: "gemini-4-neon", usage: GeminiUsage{Reply: million, Thoughts: 2 * million}, want: 45},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model, ok := GeminiModel(test.model)
			if !ok {
				t.Fatalf("GeminiModel(%q) is not known", test.model)
			}
			if got := model.Cost(test.usage); !isClose(got, test.want) {
				t.Errorf("Cost(%+v) = %v, want %v", test.usage, got, test.want)
			}
		})
	}
	for name, model := range geminiModels {
		if want := strings.HasPrefix(name, "gemini-4-") || name == "gemini-helium"; model.cacheWrites != want {
			t.Errorf("%s: cacheWrites = %t, want %t", name, model.cacheWrites, want)
		}
	}
	if _, ok := GeminiModel("gemini-9"); ok {
		t.Error("GeminiModel(\"gemini-9\") is known, want it unknown")
	}
}

// The highest cost must hold however the same tokens are used.
func TestGeminiRatesCoverEveryCost(t *testing.T) {
	const input, output = 200_000, 1000
	for name, model := range geminiModels {
		highest := model.Rates().Highest(input, output)
		for _, usage := range []GeminiUsage{
			{Prompt: input, Reply: output},
			{Prompt: input, Cached: input, Thoughts: output},
			{Prompt: input / 2, ToolPrompt: input / 2, Reply: output},
		} {
			if got := model.Cost(usage); got > highest && !isClose(got, highest) {
				t.Errorf("%s: Cost(%+v) = %v, want at most %v", name, usage, got, highest)
			}
		}
	}
}

// fakeModel returns a model as OpenRouter lists it.
func fakeModel(id, output, pricing string, maxOutput int) string {
	return fmt.Sprintf(`{"id":%q,"context_length":5000,"architecture":{"output_modalities":[%s]},"pricing":%s,"top_provider":{"max_completion_tokens":%d}}`, id, output, pricing, maxOutput)
}

// startFakeOpenRouter serves a list of models, until it is told to fail. It
// returns a counter of the requests it has received.
func startFakeOpenRouter(t *testing.T, fail *bool, models ...string) (address *url.URL, requests *int) {
	t.Helper()
	requests = new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		if *fail || r.URL.Path != "/v1/models" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"data":[`+strings.Join(models, ",")+`]}`) // the client notices if this fails
	}))
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("Parsing test server URL: %v", err)
	}
	return address, requests
}

func TestOpenRouterRates(t *testing.T) {
	address, _ := startFakeOpenRouter(t, new(bool),
		fakeModel("a/plain", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 100),
		fakeModel("a/free", `"text"`, `{"prompt":"0","completion":"0"}`, 100),
		fakeModel("a/no-output-limit", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 0),
		`{"id":"a/small-provider","context_length":5000,"architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0.1","completion":"0.2"},"top_provider":{"context_length":3000,"max_completion_tokens":100}}`,
		fakeModel("a/extras", `"text"`, `{"prompt":"0.1","completion":"0.2","request":"3","input_cache_write":"0.15","internal_reasoning":"0.4"}`, 100),
		fakeModel("a/overrides", `"text"`, `{"prompt":"0.1","completion":"0.2","overrides":[{"prompt":"0.3","completion":"0.5","input_cache_write_1h":"0.6"},{"prompt":"0.2"}]}`, 100),
		fakeModel("a/listed-cache-prices", `"text"`, `{"prompt":"0.1","completion":"0.2","input_cache_write":"0.12","input_cache_write_1h":"0.15"}`, 100),
		fakeModel("a/image-price", `"text"`, `{"prompt":"0.1","completion":"0.2","image":"0.7"}`, 100),
		fakeModel("a/image-token-price", `"text"`, `{"prompt":"0.1","completion":"0.2","image_token":"0.8"}`, 100),
		fakeModel("a/router", `"text"`, `{"prompt":"-1","completion":"-1"}`, 100),
		fakeModel("a/odd-override", `"text"`, `{"prompt":"0.1","completion":"0.2","overrides":[{"prompt":"?"}]}`, 100),
		fakeModel("a/not-a-number", `"text"`, `{"prompt":"NaN","completion":"0.2"}`, 100),
		fakeModel("a/no-price", `"text"`, `{"prompt":"0.1"}`, 100),
		fakeModel("a/images", `"text","image"`, `{"prompt":"0.1","completion":"0.2"}`, 100),
	)
	tests := []struct {
		model   string
		want    Rates
		wantErr bool
	}{
		{model: "a/plain", want: Rates{Prompt: 0.1, Input: 0.1, Output: 0.2, MaxOutput: 100, Context: 5000}},
		{model: "a/free", want: Rates{MaxOutput: 100, Context: 5000}},
		{model: "a/no-output-limit", want: Rates{Prompt: 0.1, Input: 0.1, Output: 0.2, MaxOutput: 5000, Context: 5000}},
		{model: "a/small-provider", want: Rates{Prompt: 0.1, Input: 0.1, Output: 0.2, MaxOutput: 100, Context: 3000}},
		{model: "a/extras", want: Rates{Prompt: 0.1, Input: 0.2, Output: 0.4, Request: 3, MaxOutput: 100, Context: 5000}},
		{model: "a/overrides", want: Rates{Prompt: 0.3, Input: 0.6, Output: 0.5, MaxOutput: 100, Context: 5000}},
		{model: "a/listed-cache-prices", want: Rates{Prompt: 0.1, Input: 0.15, Output: 0.2, MaxOutput: 100, Context: 5000}},
		{model: "a/image-price", want: Rates{Prompt: 0.1, Input: 0.7, Output: 0.2, MaxOutput: 100, Context: 5000}},
		{model: "a/image-token-price", want: Rates{Prompt: 0.1, Input: 0.8, Output: 0.2, MaxOutput: 100, Context: 5000}},
		{model: "a/router", wantErr: true},
		{model: "a/odd-override", wantErr: true},
		{model: "a/not-a-number", wantErr: true},
		{model: "a/no-price", wantErr: true},
		{model: "a/images", wantErr: true},
		{model: "a/unknown", wantErr: true},
	}
	o := NewOpenRouter(address)
	for _, test := range tests {
		got, err := o.Rates(t.Context(), test.model)
		if gotErr := err != nil; gotErr != test.wantErr {
			t.Errorf("Rates(%q) error = %v, want error: %t", test.model, err, test.wantErr)
			continue
		}
		if got != test.want {
			t.Errorf("Rates(%q) = %+v, want %+v", test.model, got, test.want)
		}
	}
}

func TestOpenRouterPricesExpire(t *testing.T) {
	fail := false
	address, requests := startFakeOpenRouter(t, &fail, fakeModel("a/plain", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 100))
	o := NewOpenRouter(address)
	now := time.Now()
	o.now = func() time.Time { return now }

	for range 2 {
		if _, err := o.Rates(t.Context(), "a/plain"); err != nil {
			t.Fatalf("Rates: %v", err)
		}
	}
	if *requests != 1 {
		t.Errorf("OpenRouter received %d requests for prices, want 1", *requests)
	}

	fail = true
	now = now.Add(maxAge + time.Second)
	if _, err := o.Rates(t.Context(), "a/plain"); err == nil {
		t.Error("Rates with old prices succeeded while OpenRouter is down, want an error")
	}
	fail = false
	if _, err := o.Rates(t.Context(), "a/plain"); err != nil {
		t.Errorf("Rates after OpenRouter recovered: %v", err)
	}
}

func TestBadPriceListIsNotKept(t *testing.T) {
	good := `{"data":[` + fakeModel("a/plain", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 100) + `]}`
	tests := []struct {
		name   string
		status int
		reply  string
	}{
		{name: "error_with_ok_status", status: http.StatusOK, reply: `{"error":"busy"}`},
		{name: "error_status_with_list", status: http.StatusBadGateway, reply: good},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, reply := test.status, test.reply
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				io.WriteString(w, reply) // the client notices if this fails
			}))
			t.Cleanup(server.Close)
			address, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("Parsing test server URL: %v", err)
			}
			o := NewOpenRouter(address)
			if _, err := o.Rates(t.Context(), "a/plain"); err == nil {
				t.Errorf("Rates after a reply of %d %s succeeded, want an error", status, reply)
			}
			status, reply = http.StatusOK, good
			if _, err := o.Rates(t.Context(), "a/plain"); err != nil {
				t.Errorf("Rates after a good reply: %v", err)
			}
		})
	}
}

// With a slow OpenRouter, requests must not wait for one lookup each.
func TestPriceLookupIsShared(t *testing.T) {
	release := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		<-release
		io.WriteString(w, `{"data":[`+fakeModel("a/plain", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 100)+`]}`)
	}))
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("Parsing test server URL: %v", err)
	}
	o := NewOpenRouter(address)

	// The first one starts the lookup and gives up, which must not affect others.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := o.Rates(ctx, "a/plain"); !errors.Is(err, context.Canceled) {
		t.Errorf("Rates with a cancelled context = %v, want %v", err, context.Canceled)
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := o.Rates(t.Context(), "a/plain"); err != nil {
				t.Errorf("Rates: %v", err)
			}
		})
	}
	close(release)
	wg.Wait()
	if got := requests.Load(); got != 1 {
		t.Errorf("OpenRouter received %d requests for prices, want 1", got)
	}
}

func TestHighest(t *testing.T) {
	if got, want := (Rates{Request: 3, Input: 1, Output: 2}).Highest(10, 100), 213.0; got != want {
		t.Errorf("Highest(10, 100) = %v, want %v", got, want)
	}
}

func TestPerMillion(t *testing.T) {
	for price, want := range map[float64]float64{0.000000025: 0.025, 0.00000007: 0.07, 0: 0} {
		if got := PerMillion(price); got != want {
			t.Errorf("PerMillion(%v) = %v, want %v", price, got, want)
		}
	}
}

func TestContextSizes(t *testing.T) {
	for name, want := range map[string]int{"claude-opus-5-6": 1_000_000, "claude-haiku-4-5-20251001": 200_000, "claude-opus-4-5": 200_000} {
		model, ok := ClaudeModel(name)
		if got := model.Rates().Context; !ok || got != want {
			t.Errorf("Context of %s = %d, found %t, want %d", name, got, ok, want)
		}
	}
	for name, model := range geminiModels {
		if got := model.Rates().Context; got != 1_048_576 {
			t.Errorf("Context of %s = %d, want 1048576", name, got)
		}
	}
}

func TestLikely(t *testing.T) {
	rates := Rates{Prompt: 2, Input: 50, Output: 3, Request: 7}
	if got, want := rates.Likely(10), 7+10*2+1000*3.0; !isClose(got, want) {
		t.Errorf("%+v.Likely(10) = %v, want %v", rates, got, want)
	}
}

func TestFailedLookupIsNotAnUnknownPrice(t *testing.T) {
	address, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewOpenRouter(address).Rates(t.Context(), "maker/model"); !errors.Is(err, ErrLookup) {
		t.Errorf("Rates without a connection = %v, want ErrLookup", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":[{"id":"maker/other"}]}`) // a failure shows up as ErrLookup
	}))
	defer server.Close()
	if address, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := NewOpenRouter(address).Rates(t.Context(), "maker/model"); err == nil || errors.Is(err, ErrLookup) {
		t.Errorf("Rates of a model that isn't listed = %v, want another error than ErrLookup", err)
	}
}

// A request can try several models, and must not wait for the same failure each time.
func TestSlowFailureIsNotRepeated(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			time.Sleep(slowLookup)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"data":[`+fakeModel("a/plain", `"text"`, `{"prompt":"0.1","completion":"0.2"}`, 100)+`]}`) // the client notices if this fails
	}))
	defer server.Close()
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	o := NewOpenRouter(address)
	now := time.Now()
	o.now = func() time.Time { return now }
	for range 3 {
		if _, err := o.Rates(t.Context(), "a/plain"); !errors.Is(err, ErrLookup) {
			t.Errorf("Rates = %v, want ErrLookup", err)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("OpenRouter received %d requests, want 1", n)
	}
	now = now.Add(retryDelay + time.Second)
	if _, err := o.Rates(t.Context(), "a/plain"); err != nil {
		t.Errorf("Rates after a pause: %v", err)
	}
}
