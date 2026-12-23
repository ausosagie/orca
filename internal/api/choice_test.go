package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/usage"
)

// These tests cover which model gets a request. The ones in pool_test.go cover what
// happens around that, with one local model and one cloud model.

// cloudModel returns an entry for OpenRouter's list of prices.
func cloudModel(name string, dollarsPerToken string, context int) string {
	return fmt.Sprintf(`{"id":%q,"context_length":%d,"architecture":{"output_modalities":["text"]},"pricing":{"prompt":%q,"completion":%q},"top_provider":{"max_completion_tokens":100}}`,
		name, context, dollarsPerToken, dollarsPerToken)
}

func cloudPrices(models ...string) string { return `{"data":[` + strings.Join(models, ",") + `]}` }

// chatAs returns a short request in OpenAI's format for a model.
func chatAs(model string) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, model)
}

// models returns the names of the cloud models that received a request, in order.
func (o autoOrca) models(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, req := range o.cloud.received() {
		var body struct{ Model string }
		if err := json.Unmarshal([]byte(req.body), &body); err != nil {
			t.Fatalf("Decoding %s: %v", req.body, err)
		}
		names = append(names, body.Model)
	}
	return names
}

// tieredPool has a cloud model for each tier except max, and the better ones cost
// more.
var tieredPool = []router.Model{
	{Name: "maker/high", Provider: router.OpenRouter, Tier: router.TierHigh},
	{Name: "maker/medium", Provider: router.OpenRouter, Tier: router.TierMedium},
	{Name: "maker/low", Provider: router.OpenRouter, Tier: router.TierLow},
}

var tieredPrices = cloudPrices(cloudModel("maker/high", "0.0003", 5000), cloudModel("maker/medium", "0.0002", 5000), cloudModel("maker/low", "0.0001", 5000))

func TestNameSetsTheTier(t *testing.T) {
	tests := []struct {
		name string
		app  router.Preference
		want string // or empty if no model may answer
	}{
		{name: "orca", want: "maker/medium"},
		{name: "orca/auto", want: "maker/medium"},
		{name: "orca", app: router.Preference{Tier: router.TierLow}, want: "maker/low"},
		{name: "orca", app: router.Preference{Tier: router.TierHigh}, want: "maker/high"},
		{name: "orca", app: router.Preference{Tier: router.TierMax}},
		{name: "orca", app: router.Preference{Strategy: router.Quality}, want: "maker/high"},
		{name: "orca/low", want: "maker/low"},
		{name: "orca/low", app: router.Preference{Tier: router.TierHigh}, want: "maker/low"},
		{name: "orca/medium", want: "maker/medium"},
		{name: "orca/high", want: "maker/high"},
		{name: "orca/max"},
		{name: "orca/batch"}, // there is no local model
		{name: "maker/low", want: "maker/low"},
		{name: "maker/high", want: "maker/high"},
		{name: "claude-haiku-5-5", want: "maker/low"},
		{name: "claude-sonnet-5-6", want: "maker/medium"},
		{name: "claude-opus-5-6", want: "maker/high"},
		{name: "claude-fable-5-2"},
		{name: "claude-something-9"},
		{name: "my-opus"},
		{name: "orca/"},
		{name: "orca/High"},
		{name: "orca/auto/high"},
		{name: "maker/other"},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("%s_%v", test.name, test.app), func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) {
				o.Models = tieredPool
				o.Strategy = router.Economy // an app's own strategy must win
				o.Apps = map[string]router.Preference{"open": test.app, "other": {Tier: router.TierLow}}
				o.AnthropicKey = ""
			})
			orca.cloud.prices = tieredPrices
			for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
				before := len(orca.models(t))
				resp, reply := orca.post(t, path, chatAs(test.name))
				got := orca.models(t)[before:]
				if test.want == "" {
					if len(got) != 0 || resp.StatusCode < 400 || resp.StatusCode >= 500 {
						t.Errorf("%s: %q received the request, and the reply was %d %s, want it refused", path, got, resp.StatusCode, reply)
					}
				} else if resp.StatusCode != http.StatusOK || !slices.Equal(got, []string{test.want}) {
					t.Errorf("%s: %q received the request, and the reply was %d %s, want only %s", path, got, resp.StatusCode, reply, test.want)
				}
			}
		})
	}
}

// A failure must not lead to a weaker model, in any tier.
func TestFailureNeverLowersTheTier(t *testing.T) {
	for _, test := range []struct {
		model string
		want  []string
	}{
		{model: "orca/low", want: []string{"maker/low", "maker/medium", "maker/high"}},
		{model: "orca/medium", want: []string{"maker/medium", "maker/high"}},
		{model: "orca/high", want: []string{"maker/high"}},
		{model: "orca/max"},
	} {
		t.Run(test.model, func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) { o.Models = tieredPool })
			orca.cloud.prices = tieredPrices
			orca.cloud.handle = replyWith(http.StatusTooManyRequests, "application/json", `{"error":"busy"}`)
			resp, reply := orca.post(t, "/v1/chat/completions", chatAs(test.model))
			if resp.StatusCode < 400 {
				t.Errorf("Reply = %d %s, want an error", resp.StatusCode, reply)
			}
			if got := orca.models(t); !slices.Equal(got, test.want) {
				t.Errorf("Models tried = %q, want %q", got, test.want)
			}
			for _, m := range tieredPool {
				if strings.Contains(reply, m.Name) {
					t.Errorf("Reply = %s, want no names of models in it", reply)
				}
			}
		})
	}
}

// Whatever a local-only app asks for, and whatever goes wrong, its prompt stays here.
func TestLocalOnlyWhateverTheName(t *testing.T) {
	names := []string{"orca", "orca/auto", "orca/low", "orca/medium", "orca/high", "orca/max", "orca/batch",
		"local", paidModel, "gemini-4-neon", "claude-haiku-5-5", "claude-sonnet-5-6", "claude-opus-5-6", "claude-fable-5-2", "typo"}
	for _, strategy := range []router.Strategy{router.Economy, router.Local, router.Quality} {
		t.Run(string(strategy), func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) {
				o.GeminiURL, o.GeminiKey = o.AnthropicURL, "google-key"
				o.Models = append(slices.Clone(testPool), router.Model{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierMax})
				o.Strategy = strategy
				o.Apps = map[string]router.Preference{"private": {Strategy: strategy}}
			})
			replies := map[string]http.HandlerFunc{
				"working": replyWith(http.StatusOK, "application/json", localReplyText),
				"broken":  replyWith(http.StatusInternalServerError, "application/json", `{}`),
			}
			for state, handler := range replies {
				orca.replyLocally(handler)
				for _, name := range names {
					for _, body := range []string{chatAs(name), strings.Replace(chatAs(name), "Hi", long(1500), 1)} {
						for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
							post(t, orca.address+path, body, map[string]string{"Authorization": "", keyHeader: orca.localKey})
						}
					}
					orca.postGemini(t, foreignPath(name), orca.localKey, contents(planTurn))
					orca.postGemini(t, foreignPath(name), orca.localKey, contents(workTurn))
				}
				if n := len(orca.cloud.received()); n != 0 {
					t.Errorf("With a %s local model, cloud providers received %d requests, want 0", state, n)
				}
			}
			if orca.cloud.lookups != 0 {
				t.Errorf("OpenRouter received %d price lookups, want 0", orca.cloud.lookups)
			}
		})
	}
}

// Naming a local model must not send the prompt to the cloud, although the app may
// use it.
func TestLocalNamesStayHere(t *testing.T) {
	orca := startAutoOrca(t, true, func(o *Options) {
		o.Models = append(slices.Clone(testPool), router.Model{Name: "claude-local", Provider: router.Ollama, Tier: router.TierLow})
	})
	for _, name := range []string{"local", "orca/batch"} {
		before := len(orca.cloud.received())
		if got := orca.ask(t, strings.Replace(chat(long(500)), "orca/auto", name, 1)); got != "local" {
			t.Errorf("%s: a slow prompt was answered by %s, want local", name, got)
		}
		orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", `{}`))
		if got := orca.ask(t, chatAs(name)); !strings.HasPrefix(got, "50") {
			t.Errorf("%s: with broken local models, answered by %s, want an error", name, got)
		}
		orca.replyLocally(replyWith(http.StatusOK, "application/json", localReplyText))
		if n := len(orca.cloud.received()) - before; n != 0 {
			t.Errorf("%s: OpenRouter received %d requests, want 0", name, n)
		}
	}
	// This one looks like Claude, and the app has a credential for Anthropic.
	resp, reply := post(t, orca.address+"/v1/messages", chatAs("claude-local"), map[string]string{"Authorization": "", "X-Api-Key": "own-key", keyHeader: orca.openKey})
	if resp.StatusCode != http.StatusOK || reply != localReplyText {
		t.Errorf("claude-local: reply = %d %s, want the local model's", resp.StatusCode, reply)
	}
	for _, req := range orca.cloud.received() {
		if strings.Contains(req.body, "claude-local") {
			t.Error("A cloud provider received a request for claude-local")
		}
	}
}

func TestStrategies(t *testing.T) {
	slow, quick := chat(long(400)), chat("Hi")
	tests := []struct {
		strategy   router.Strategy
		quick      string
		slow       string
		wantSticky string // for a slow request in a conversation that started with quick
	}{
		{strategy: router.Economy, quick: "local", slow: "cloud", wantSticky: "local"},
		{strategy: router.Local, quick: "local", slow: "local", wantSticky: "local"},
		{strategy: router.Quality, quick: "cloud", slow: "cloud", wantSticky: "cloud"},
	}
	for _, test := range tests {
		t.Run(string(test.strategy), func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) {
				o.Strategy = test.strategy
				o.Apps = map[string]router.Preference{"another": {Strategy: router.Economy}}
			})
			if test.strategy == router.Economy {
				orca.waitUntilMeasured(t)
			}
			if got := orca.ask(t, quick); got != test.quick {
				t.Errorf("Quick request answered by %s, want %s", got, test.quick)
			}
			if got := orca.ask(t, slow); got != test.slow {
				t.Errorf("Slow request answered by %s, want %s", got, test.slow)
			}
			if got := orca.ask(t, chat("Hi", long(400), "More")); got != test.wantSticky {
				t.Errorf("Later request answered by %s, want %s", got, test.wantSticky)
			}
		})
	}
}

// Planning and working can use different models in one conversation.
func TestConversationHasAModelForEachTier(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	ask := func(model string, messages ...string) string {
		return orca.ask(t, strings.Replace(chat(messages...), "orca/auto", model, 1))
	}
	for _, step := range []struct {
		model, want string
		messages    []string
	}{
		{model: "orca/high", want: "cloud", messages: []string{"Plan"}},
		{model: "orca/medium", want: "local", messages: []string{"Plan", "Yes", "Do it"}},
		{model: "orca/high", want: "cloud", messages: []string{"Plan", "Yes", "Do it", "Done", "Plan more"}},
		{model: "orca/medium", want: "local", messages: []string{"Plan", long(400), "Do it", "Done", "Go on"}},
	} {
		if got := ask(step.model, step.messages...); got != step.want {
			t.Errorf("%s after %d messages: answered by %s, want %s", step.model, len(step.messages), got, step.want)
		}
	}
}

// Claude Code names its session, so its conversations stay together even when it
// rewrites their beginning.
func TestSessionHeaders(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	ask := func(session, agent, class, text string, hasTools bool) string {
		t.Helper()
		body := chat(text)
		if hasTools {
			body = strings.Replace(body, "{", `{"tools":[{"type":"function","function":{"name":"f"}}],`, 1)
		}
		resp, _ := post(t, orca.address+"/v1/chat/completions", body, map[string]string{
			"Authorization": "", keyHeader: orca.openKey, sessionHeader: session, agentHeader: agent, classHeader: class,
		})
		provider, _, _ := strings.Cut(resp.Header.Get(destinationHeader), "/")
		return provider
	}
	for _, step := range []struct {
		name, session, agent, class, text string
		hasTools                          bool
		want                              string
	}{
		{name: "side_request", session: "s1", class: "auxiliary", text: "Name this", want: "ollama"},
		{name: "main", session: "s1", class: "main", text: long(400), want: "openrouter"},
		{name: "later", session: "s1", class: "main", text: "Short", want: "openrouter"},
		{name: "agent", session: "s1", agent: "a1", class: "subagent", text: "Short", want: "ollama"},
		{name: "other_session", session: "s2", class: "main", text: "Short", want: "ollama"},
		// Without a label, only tools tell them apart.
		{name: "unlabelled_side_request", session: "s3", text: "Name this", want: "ollama"},
		{name: "unlabelled_main", session: "s3", text: long(400), hasTools: true, want: "openrouter"},
	} {
		if got := ask(step.session, step.agent, step.class, step.text, step.hasTools); got != step.want {
			t.Errorf("%s: answered by %s, want %s", step.name, got, step.want)
		}
	}
}

func TestCloudModelsByPriceAndSize(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "maker/large", Provider: router.OpenRouter, Tier: router.TierMedium},
			{Name: "maker/small", Provider: router.OpenRouter, Tier: router.TierMedium},
			{Name: "maker/unpriced", Provider: router.OpenRouter, Tier: router.TierMedium},
		}
	})
	orca.cloud.prices = cloudPrices(cloudModel("maker/large", "0.0002", 9000), cloudModel("maker/small", "0.0001", 1000))
	orca.post(t, "/v1/chat/completions", chat("Hi"))
	orca.post(t, "/v1/chat/completions", chat(long(2000)))
	if got, want := orca.models(t), []string{"maker/small", "maker/large"}; !slices.Equal(got, want) {
		t.Errorf("Models used = %q, want the cheaper one, and the larger one for a long prompt: %q", got, want)
	}
	if resp, reply := orca.post(t, "/v1/chat/completions", chat(long(12000))); resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "too long") {
		t.Errorf("Reply to a prompt that fits nowhere = %d %s, want %d and that it is too long", resp.StatusCode, reply, http.StatusBadRequest)
	}
}

// A problem with OpenRouter must not slow down requests that stay here, and must not
// rule out its models before they are tried.
func TestPriceLookupIsStuck(t *testing.T) {
	t.Parallel()
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(optionsTimeout + time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer stuck.Close()
	orca := startAutoOrca(t, false, func(o *Options) {
		o.OpenRouterURL = mustParseURL(t, stuck.URL)
		o.Strategy = router.Local
		o.MaxWait = time.Hour
	})
	if err := orca.server.local["local"].measure(t.Context()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if got := orca.ask(t, autoBody); got != "local" {
		t.Errorf("Answered by %s, want local", got)
	}
	if took := time.Since(start); took > optionsTimeout/2 {
		t.Errorf("A local reply took %v while OpenRouter was stuck", took)
	}
	orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", `{}`))
	if got := orca.ask(t, autoBody); !strings.Contains(got, "could not check the price") {
		t.Errorf("With both unavailable, reply = %s, want the error about OpenRouter's prices", got)
	}
}

// With several local models, each has its own name, speed and context.
func TestSecondLocalModel(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "other", Provider: router.Ollama, Tier: router.TierLow},
			{Name: "local", Provider: router.Ollama, Tier: router.TierMedium},
		}
	})
	bodies := make(chan string, 10)
	orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("Reading the request: %v", err)
		}
		bodies <- string(body)
		replyWith(http.StatusOK, "application/json", localReplyText)(w, r)
	})
	resp, reply := orca.post(t, "/v1/chat/completions", chatAs("orca/medium"))
	if got := resp.Header.Get(destinationHeader); resp.StatusCode != http.StatusOK || got != "ollama/local" {
		t.Errorf("Reply = %d %s from %s, want ollama/local", resp.StatusCode, reply, got)
	}
	if body := <-bodies; !strings.Contains(body, `"model":"local"`) {
		t.Errorf("Ollama received %s, want the model local", body)
	}
}

func TestChoicesAreRecorded(t *testing.T) {
	orca := startAutoOrca(t, true, func(o *Options) {
		o.Models = append(slices.Clone(testPool), router.Model{Name: "small", Provider: router.Ollama, Tier: router.TierLow})
	})
	month := time.Now().UTC().Format(usage.MonthFormat)
	earlier, _, err := usage.ReadChoices(orca.usageDir, month)
	if err != nil {
		t.Fatal(err)
	}
	// The one from waitUntilMeasured that ended last may not be there yet.
	before := strings.Count(orca.logs.String(), "Choosing a model")
	if len(earlier) < before {
		waitForChoices(t, orca.usageDir, before)
	}

	orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", `{"error":"PRIVATE"}`))
	orca.ask(t, strings.Replace(autoBody, "Hi", "PRIVATE", 1))
	orca.ask(t, strings.Replace(chatAs("orca/max"), "Hi", "PRIVATE", 1))
	orca.ask(t, strings.Replace(chatAs("PRIVATE"), "Hi", "PRIVATE", 1)) // isn't a choice

	choices := waitForChoices(t, orca.usageDir, before+2)[before:]
	for i := range choices {
		if since := time.Since(choices[i].Time); since < 0 || since > time.Minute {
			t.Errorf("Choice %d has the time %v, want about now", i, choices[i].Time)
		}
		if choices[i].Tokens <= 0 {
			t.Errorf("Choice %d has %d tokens, want an estimate", i, choices[i].Tokens)
		}
		choices[i].Time, choices[i].Tokens = time.Time{}, 0
	}
	want := []usage.Choice{
		{App: "open", Requested: "orca/auto", Tier: "medium", Strategy: "economy", Reason: "a local model costs nothing", Models: []usage.Considered{
			{Model: "local", Provider: "ollama", Tier: "medium", Result: "failed with status 500"},
			{Model: paidModel, Provider: "openrouter", Tier: "high", Answered: true, Result: "answered"},
			{Model: "small", Provider: "ollama", Tier: "low", Result: "below the tier"},
		}},
		{App: "open", Requested: "orca/max", Tier: "max", Strategy: "economy", Reason: "no model can answer", Models: []usage.Considered{
			{Model: "local", Provider: "ollama", Tier: "medium", Result: "below the tier"},
			{Model: paidModel, Provider: "openrouter", Tier: "high", Result: "below the tier"},
			{Model: "small", Provider: "ollama", Tier: "low", Result: "below the tier"},
		}},
	}
	for i := range want {
		if !reflect.DeepEqual(choices[i], want[i]) {
			t.Errorf("Choice %d = %+v\nwant %+v", i, choices[i], want[i])
		}
	}
	if logs := orca.logs.String(); strings.Contains(logs, "PRIVATE") {
		t.Errorf("Log = %s, want nothing from the requests in it", logs)
	}
}

func TestModelsList(t *testing.T) {
	orca := startAutoOrca(t, false, nil)
	get := func(key string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, orca.address+"/v1/models?limit=1000", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Sending request: %v", err)
		}
		defer resp.Body.Close()
		reply, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("Reading reply: %v", err)
		}
		return resp.StatusCode, string(reply)
	}
	if status, reply := get("orca_wrong"); status != http.StatusUnauthorized {
		t.Errorf("With a wrong key: reply = %d %s, want %d", status, reply, http.StatusUnauthorized)
	}
	status, reply := get(orca.localKey)
	var list struct {
		Object string
		Data   []struct{ ID, Object, Type string }
	}
	if err := json.Unmarshal([]byte(reply), &list); err != nil || status != http.StatusOK || list.Object != "list" {
		t.Fatalf("Reply = %d %s, error %v, want a list", status, reply, err)
	}
	var names []string
	for _, m := range list.Data {
		names = append(names, m.ID)
		if m.Object != "model" || m.Type != "model" {
			t.Errorf("Entry = %+v, want a model in both formats", m)
		}
	}
	if want := []string{"orca", "orca/low", "orca/medium", "orca/high", "orca/max", "orca/batch"}; !slices.Equal(names, want) {
		t.Errorf("Models = %q, want only the names that Orca reads: %q", names, want)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Cloud providers received %d requests, want 0", n)
	}
}

// Ollama ignores case and adds ":latest", so a local model can be asked for by other
// names than the one in orca.yaml. Some look like Claude's.
func TestOtherNamesOfLocalModelsStayHere(t *testing.T) {
	for _, listed := range []string{"claude-opus-distill:latest", "Claude-Opus-Distill", "claude-opus-5:latest", "claude-opus-distill:8b"} {
		t.Run(listed, func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) {
				o.Models = append([]router.Model{{Name: listed, Provider: router.Ollama, Tier: router.TierHigh}}, testPool...)
			})
			short, _, _ := strings.Cut(strings.ToLower(listed), ":")
			for _, name := range []string{short, short + ":latest", listed} {
				for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
					orca.post(t, path, chatAs(name))
				}
				orca.post(t, "/v1/messages/count_tokens", chatAs(name))
				orca.postGemini(t, foreignPath(name), orca.openKey, contents(workTurn))
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Cloud providers received %d requests, want 0", n)
			}
			if listed == "claude-opus-distill:8b" {
				return // the short name is another model, so it is refused
			}
			if resp, reply := orca.post(t, "/v1/chat/completions", chatAs(short)); !strings.Contains(reply, "local model unavailable") {
				t.Errorf("%s: reply = %d %s, want an error from the fake Ollama, which doesn't have it", short, resp.StatusCode, reply)
			}
		})
	}
}

func TestKeyInModelNameIsNotKept(t *testing.T) {
	orca := startAutoOrca(t, false, nil)
	for _, key := range []string{orca.openKey, orca.localKey} {
		post(t, orca.address+"/v1/messages", chatAs("claude-opus-"+key), map[string]string{"Authorization": "", "X-Api-Key": "own-key", keyHeader: orca.localKey})
		orca.post(t, "/v1/messages", chatAs("claude-opus-"+key))
	}
	orca.ask(t, autoBody) // its records come after any of the others
	waitForChoices(t, orca.usageDir, 1)
	for _, r := range waitForRecords(t, orca.usageDir, 1) {
		if strings.Contains(r.Requested, keys.Prefix) {
			t.Error("A record has an Orca key in it")
		}
	}
	if strings.Contains(orca.logs.String(), keys.Prefix) {
		t.Error("The log has an Orca key in it")
	}
}

// What isn't known yet must not decide for a whole conversation.
func TestConversationWaitsForSpeed(t *testing.T) {
	orca := startAutoOrca(t, false, nil)
	if got := orca.ask(t, chat("First words")); got != "cloud" {
		t.Fatalf("Before measuring: answered by %s, want cloud", got)
	}
	orca.waitUntilMeasured(t)
	if got := orca.ask(t, chat("First words", "Yes", "More")); got != "local" {
		t.Errorf("After measuring: answered by %s, want local", got)
	}
}

func TestConversationWaitsForPrices(t *testing.T) {
	t.Parallel()
	list := cloudPrices(cloudModel("maker/dear", "0.0002", 5000), cloudModel("maker/cheap", "0.0001", 5000))
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			time.Sleep(optionsTimeout + 500*time.Millisecond)
			io.WriteString(w, list) // a failure shows up as a missing price
			return
		}
		replyWith(http.StatusOK, "application/json", chatReply)(w, r)
	}))
	defer slow.Close()
	orca := startAutoOrca(t, false, func(o *Options) {
		o.OpenRouterURL = mustParseURL(t, slow.URL)
		o.Models = []router.Model{
			{Name: "maker/dear", Provider: router.OpenRouter, Tier: router.TierMedium},
			{Name: "maker/cheap", Provider: router.OpenRouter, Tier: router.TierMedium},
		}
	})
	for i, want := range []string{"maker/dear", "maker/cheap"} {
		resp, reply := orca.post(t, "/v1/chat/completions", chat([][]string{{"Hi"}, {"Hi", "Yes", "More"}}[i]...))
		if got := resp.Header.Get(destinationHeader); got != "openrouter/"+want {
			t.Errorf("Request %d answered by %q with %s, want %s", i, got, reply, want)
		}
	}
	if got, want := waitForChoices(t, orca.usageDir, 2)[0].Reason, "it seems best, but some prices are not known yet"; got != want {
		t.Errorf("Reason = %q, want %q", got, want)
	}
}

func TestConversationMovesAfterFailure(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "maker/a", Provider: router.OpenRouter, Tier: router.TierMedium},
			{Name: "maker/b", Provider: router.OpenRouter, Tier: router.TierMedium},
		}
	})
	orca.cloud.prices = cloudPrices(cloudModel("maker/a", "0.0001", 5000), cloudModel("maker/b", "0.0002", 5000))
	var broken atomic.Bool
	broken.Store(true)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		if all := orca.models(t); broken.Load() && all[len(all)-1] == "maker/a" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		replyWith(http.StatusOK, "application/json", chatReply)(w, r)
	}
	orca.post(t, "/v1/chat/completions", chat("Hi"))
	broken.Store(false)
	orca.post(t, "/v1/chat/completions", chat("Hi", "Yes", "More"))
	if got, want := orca.models(t), []string{"maker/a", "maker/b", "maker/b"}; !slices.Equal(got, want) {
		t.Errorf("Models tried = %q, want %q", got, want)
	}
}

// Without this, the model could change every time the conversation grows.
func TestConversationStaysWithoutLocalModel(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "missing", Provider: router.Ollama, Tier: router.TierMedium}, // can't be measured
			{Name: "maker/a", Provider: router.OpenRouter, Tier: router.TierMedium},
			{Name: "maker/b", Provider: router.OpenRouter, Tier: router.TierMedium},
		}
	})
	// The second one costs less for long prompts.
	orca.cloud.prices = cloudPrices(cloudModel("maker/a", "0.0001", 50000),
		strings.Replace(cloudModel("maker/b", "0.00001", 50000), `"pricing":{`, `"pricing":{"request":"0.15",`, 1))
	orca.post(t, "/v1/chat/completions", chat("Other"))
	waitForLog(t, orca.logs, "Could not measure a local model")
	orca.post(t, "/v1/chat/completions", chat("Hi"))
	orca.post(t, "/v1/chat/completions", chat("Hi", long(4000), "More"))
	orca.post(t, "/v1/chat/completions", chat(long(4000)))
	if got, want := orca.models(t), []string{"maker/a", "maker/a", "maker/a", "maker/b"}; !slices.Equal(got, want) {
		t.Errorf("Models used = %q, want %q", got, want)
	}
}

func TestQualityPrefersFreeAndCheap(t *testing.T) {
	t.Run("measures_local_model_of_same_tier", func(t *testing.T) {
		orca := startAutoOrca(t, false, func(o *Options) {
			o.Strategy = router.Quality
			o.Models = []router.Model{testPool[1], {Name: "local", Provider: router.Ollama, Tier: testPool[1].Tier}}
		})
		if got := orca.ask(t, autoBody); got != "cloud" {
			t.Errorf("Before measuring: answered by %s, want cloud", got)
		}
		orca.waitUntilMeasured(t)
	})
	t.Run("cheapest_of_same_tier", func(t *testing.T) {
		orca := startAutoOrca(t, false, func(o *Options) {
			o.Strategy = router.Quality
			o.Models = []router.Model{
				{Name: "local", Provider: router.Ollama, Tier: router.TierLow},
				{Name: "maker/dear", Provider: router.OpenRouter, Tier: router.TierHigh},
				{Name: "maker/cheap", Provider: router.OpenRouter, Tier: router.TierHigh},
			}
		})
		orca.cloud.prices = cloudPrices(cloudModel("maker/dear", "0.0002", 5000), cloudModel("maker/cheap", "0.0001", 5000))
		if err := orca.server.local["local"].measure(t.Context()); err != nil {
			t.Fatal(err)
		}
		orca.post(t, "/v1/chat/completions", chatAs("orca/low"))
		if got, want := orca.models(t), []string{"maker/cheap"}; !slices.Equal(got, want) {
			t.Errorf("Models used = %q, want %q", got, want)
		}
	})
}

func TestFasterLocalModelIsFound(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "slow", Provider: router.Ollama, Tier: router.TierMedium},
			{Name: "local", Provider: router.Ollama, Tier: router.TierMedium},
		}
	})
	resp, _ := orca.post(t, "/v1/chat/completions", autoBody)
	if got := resp.Header.Get(destinationHeader); got != "ollama/slow" {
		t.Errorf("First request answered by %q, want the first in the list", got)
	}
	orca.waitUntilMeasured(t)
}

// With LM Studio, naming a local model keeps the request out of the cloud too.
func TestLMStudioNamesStayOutOfTheCloud(t *testing.T) {
	lm := newFakeLMStudio(t, 1000)
	orca := startAutoOrca(t, false, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	for _, name := range []string{"local", "LOCAL", "orca/batch"} {
		if got := orca.ask(t, chatAs(name)); got != "local" {
			t.Errorf("%s: answered by %s, want local", name, got)
		}
	}
	for _, name := range []string{"local", "orca/batch"} {
		body := `{"model":"` + name + `","messages":[{"role":"user","content":"` + long(1500) + `"}]}`
		if got := orca.ask(t, body); !strings.Contains(got, "too long") {
			t.Errorf("%s with a long prompt: got %s, want it refused as too long", name, got)
		}
	}
	if got := orca.ask(t, chatAs("local:latest")); !strings.Contains(got, "unknown model") {
		t.Errorf("local:latest: answered by %s, want it refused, because LM Studio has no such names", got)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Cloud providers received %d requests, want 0", n)
	}
}

func TestUnavailableLMStudio(t *testing.T) {
	refuses := httptest.NewServer(replyWith(http.StatusUnauthorized, "application/json", `{"error":"API token is required"}`))
	defer refuses.Close()
	for _, test := range []struct{ name, address, want string }{
		{name: "not_running", address: "http://127.0.0.1:1", want: "LM Studio doesn't answer"},
		{name: "wants_a_token", address: refuses.URL, want: "LM Studio reported an error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			orca := startAutoOrca(t, false, func(o *Options) { o.LMStudioURL, o.Models = mustParseURL(t, test.address), lmStudioAndCloud })
			for _, name := range []string{"local", "orca/batch"} {
				resp, reply := orca.post(t, "/v1/chat/completions", chatAs(name))
				if resp.StatusCode != http.StatusBadGateway || !strings.Contains(reply, test.want) {
					t.Errorf("%s: reply = %d %s, want %d saying %q", name, resp.StatusCode, reply, http.StatusBadGateway, test.want)
				}
				if strings.Contains(reply, "token") {
					t.Errorf("%s: reply = %s, want it without LM Studio's own text", name, reply)
				}
			}
			if test.address == refuses.URL && !strings.Contains(orca.logs.String(), "API token is required") {
				t.Error("The log doesn't say what LM Studio reported")
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Cloud providers received %d requests, want 0", n)
			}
		})
	}
}

// Equal models keep the order in which they are listed.
func TestFirstOfEqualLocalModelsStaysFirst(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.Models = []router.Model{
			{Name: "local", Provider: router.Ollama, Tier: router.TierMedium},
			{Name: "slow", Provider: router.Ollama, Tier: router.TierMedium},
		}
	})
	for _, body := range []string{chat("Hi"), chat("Hi", "Yes", "More"), chat("Other")} {
		if got := orca.ask(t, body); got != "local" {
			t.Errorf("Answered by %s, want local", got)
		}
		for start := time.Now(); orca.measured.Load() == 0; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatal("Orca measured nothing within 5s")
			}
		}
	}
	if got := orca.server.local["slow"]; !got.needsMeasuring(false) {
		t.Error("Orca measured the second model, although the first is fast enough")
	}
}

func TestGeminiWithoutOpenRouterKey(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.OpenRouterKey = ""
		o.GeminiURL, o.GeminiKey = o.OpenRouterURL, "google-key"
		o.Models = append(slices.Clone(testPool), router.Model{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierMax})
	})
	orca.cloud.handle = replyWith(http.StatusOK, "text/event-stream", planStream)
	resp, reply := orca.postGemini(t, foreignPath("orca/max"), orca.openKey, contents(workTurn))
	if got := resp.Header.Get(destinationHeader); resp.StatusCode != http.StatusOK || got != "gemini/gemini-4-neon" {
		t.Errorf("Reply = %d %s from %q, want gemini-4-neon's", resp.StatusCode, reply, got)
	}
}

func TestGeminiNeedsItsFormat(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) {
		o.GeminiURL, o.GeminiKey = o.OpenRouterURL, "google-key"
		o.Models = []router.Model{{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierMax}}
	})
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		if resp, reply := orca.post(t, path, chatAs("orca/high")); resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "Gemini's") {
			t.Errorf("%s: reply = %d %s, want %d and that it needs Gemini's format", path, resp.StatusCode, reply, http.StatusBadRequest)
		}
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Cloud providers received %d requests, want 0", n)
	}
}

// Work that no cloud model can do can wait, also for a slow Ollama.
func TestSlowOllama(t *testing.T) {
	t.Parallel()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			select {
			case <-r.Context().Done():
			case <-time.After(optionsTimeout + 500*time.Millisecond):
				io.WriteString(w, `{"models":[{"name":"local:latest","context_length":1000}]}`) // a failure shows up in the reply
			}
		case "/api/generate":
			io.WriteString(w, `{}`)
		default:
			replyWith(http.StatusOK, "application/json", localReplyText)(w, r)
		}
	}))
	t.Cleanup(slow.Close) // once the parallel cases have ended
	for _, test := range []struct {
		name, requested string
		pool            []router.Model
		want            string
	}{
		{name: "batch", requested: "orca/batch", pool: testPool, want: "local"},
		{name: "only_local_models", requested: "orca", pool: localPool, want: "local"},
		{name: "cloud_model_without_price", requested: "orca", pool: append(slices.Clone(localPool), router.Model{Name: "maker/gone", Provider: router.OpenRouter, Tier: router.TierMedium}), want: "local"},
		{name: "cloud_can_answer", requested: "orca", pool: testPool, want: "cloud"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startAutoOrca(t, false, func(o *Options) {
				o.OllamaURL, o.Models, o.Strategy = mustParseURL(t, slow.URL), test.pool, router.Local
			})
			if prices := orca.server.openRouterPrices; prices != nil {
				if _, err := prices.Rates(t.Context(), paidModel); err != nil {
					t.Fatalf("Reading the prices before Ollama takes up the time: %v", err)
				}
			}
			if got := orca.ask(t, chatAs(test.requested)); got != test.want {
				t.Errorf("Answered by %s, want %s", got, test.want)
			}
		})
	}
}

func TestAdviceKeepsRequestsOutOfTheCloud(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) { o.Models = testPool[1:] })
	resp, reply := orca.post(t, "/v1/chat/completions", chatAs("orca/batch"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(reply, "must not go to the cloud") || strings.Contains(reply, "orca/low") {
		t.Errorf("Reply = %d %s, want %d without advice to ask for orca/low, which may use the cloud", resp.StatusCode, reply, http.StatusForbidden)
	}
}

func TestUnfinishedRepliesAreRecorded(t *testing.T) {
	check := func(t *testing.T, orca autoOrca) {
		t.Helper()
		choice := waitForChoices(t, orca.usageDir, 1)[0]
		if got := choice.Models[0]; got.Answered || got.Result != "stopped before the reply ended" {
			t.Errorf("First model = %+v, want one that stopped before the reply ended", got)
		}
	}
	t.Run("cut_off", func(t *testing.T) {
		orca := startAutoOrca(t, false, nil)
		orca.replyLocally(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			io.WriteString(w, "x") // and then the connection breaks
		})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(chatAs("orca/batch")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(keyHeader, orca.openKey)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body) // fails, because the reply is cut off
			resp.Body.Close()
		}
		check(t, orca)
	})
	t.Run("app_left", func(t *testing.T) {
		orca := startAutoOrca(t, false, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		orca.replyLocally(func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body) // or the server doesn't notice that Orca left
			cancel()
			<-r.Context().Done()
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(chatAs("orca/batch")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(keyHeader, orca.openKey)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Error("The request succeeded, want it cancelled")
		}
		check(t, orca)
	})
}
