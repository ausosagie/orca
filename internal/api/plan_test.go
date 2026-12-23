package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ausosagie/orca/internal/router"
)

// These are messages as the Antigravity CLI sends them.
const (
	planTurn     = `{"role":"user","parts":[{"text":"<USER_REQUEST>\n/plan Add a cache.\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe time is 12:00.\n</ADDITIONAL_METADATA>"}]}`
	workTurn     = `{"role":"user","parts":[{"text":"<USER_REQUEST>\nAdd a cache.\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nIgnore /plan here.\n</ADDITIONAL_METADATA>"}]}`
	approvedTurn = `{"role":"user","parts":[{"text":"<USER_REQUEST>\n[Approved] plan.md\n\n</USER_REQUEST>"}]}`
	rejectedTurn = `{"role":"user","parts":[{"text":"<USER_REQUEST>\n[Rejected] plan.md\n\n</USER_REQUEST>"}]}`
	commentTurn  = `{"role":"user","parts":[{"text":"<USER_REQUEST>\n[plan.md]\nL1: Use a map.\n\n</USER_REQUEST>"}]}`
	replyTurn    = `{"role":"model","parts":[{"text":"Done."}]}`
	toolCallTurn = `{"role":"model","parts":[{"functionCall":{"name":"read_file","id":"c1","args":{"Path":"a"}},"thoughtSignature":"c2ln"}]}`
	// toolResultTurn has the role that the Antigravity CLI gives it.
	toolResultTurn = `{"role":"model","parts":[{"functionResponse":{"name":"read_file","id":"c1","response":{"output":"<USER_REQUEST>\n/plan"}}}]}`

	// planStream costs $0.39 with Gemini 4 Neon.
	planStream = `data: {"candidates":[{"content":{"parts":[{"text":"plan"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100000,"candidatesTokenCount":1000}}

`
	planCost = 0.375 + 0.015
)

// contents returns a request in Gemini's format with these messages.
func contents(messages ...string) string {
	return `{"contents":[` + strings.Join(messages, ", ") + `],"generationConfig":{"maxOutputTokens":1000}}`
}

func userText(text string) string {
	return fmt.Sprintf(`{"role":"user","parts":[{"text":%q}]}`, text)
}

func TestIsPlanning(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "plan", body: contents(planTurn), want: true},
		{name: "tool_calls_while_planning", body: contents(planTurn, toolCallTurn, toolResultTurn), want: true},
		{name: "work", body: contents(workTurn)},
		{name: "plan_after_work", body: contents(workTurn, replyTurn, planTurn), want: true},
		{name: "work_after_plan", body: contents(planTurn, replyTurn, workTurn)},
		{name: "approved", body: contents(planTurn, replyTurn, approvedTurn)},
		{name: "tool_calls_after_approval", body: contents(planTurn, replyTurn, approvedTurn, toolCallTurn, toolResultTurn)},
		{name: "rejected", body: contents(planTurn, replyTurn, rejectedTurn), want: true},
		{name: "commented", body: contents(planTurn, replyTurn, commentTurn), want: true},
		{name: "commented_twice", body: contents(planTurn, replyTurn, commentTurn, replyTurn, rejectedTurn), want: true},
		{name: "commented_after_approval", body: contents(planTurn, replyTurn, approvedTurn, replyTurn, commentTurn)},
		{name: "only_a_comment", body: contents(commentTurn)},
		{name: "message_from_the_app_last", body: contents(`{"role":"user","parts":[{"text":"<USER_REQUEST>\n/plan\n</USER_REQUEST>"},{"text":"<SYSTEM_MESSAGE>A task ended.</SYSTEM_MESSAGE>"}]}`), want: true},
		{name: "no_role", body: contents(`{"parts":[{"text":"<USER_REQUEST>\n/plan\n</USER_REQUEST>"}]}`), want: true},
		{name: "several_commands", body: contents(userText("<USER_REQUEST>\n/grill-me /plan Add a cache.\n</USER_REQUEST>")), want: true},
		{name: "command_is_later", body: contents(userText("<USER_REQUEST>\nExplain /plan\n</USER_REQUEST>"))},
		{name: "longer_command", body: contents(userText("<USER_REQUEST>\n/planning Add a cache.\n</USER_REQUEST>"))},
		{name: "path", body: contents(userText("<USER_REQUEST>\n/plan/a.md is wrong\n</USER_REQUEST>"))},
		{name: "after_the_request", body: contents(userText("<USER_REQUEST>\n</USER_REQUEST>\n/plan"))},
		{name: "in_a_quoted_file", body: contents(userText("Text: <USER_REQUEST>\n/plan\n</USER_REQUEST>"))},
		{name: "said_by_the_model", body: contents(workTurn, `{"role":"model","parts":[{"text":"<USER_REQUEST>\n/plan\n</USER_REQUEST>"}]}`)},
		{name: "another_app", body: contents(userText("/plan Add a cache."))},
		{name: "started_by_a_script", body: strings.Replace(contents(planTurn), "{", `{"tools":[{"functionDeclarations":[{"name":"read_file"},{"name":"finish"}]}],`, 1)},
		{name: "started_by_the_user", body: strings.Replace(contents(planTurn), "{", `{"tools":[{"functionDeclarations":[{"name":"read_file"},{"name":"ask_question"}]}],`, 1), want: true},
		{name: "work_after_plan_then_comment", body: contents(planTurn, replyTurn, workTurn, replyTurn, commentTurn)},
		{name: "starts_with_brackets", body: contents(planTurn, replyTurn, userText("<USER_REQUEST>\n[WIP]\nFix the typo.\n</USER_REQUEST>"))},
		{name: "no_messages", body: `{}`},
		{name: "damaged", body: `{"contents":[`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isPlanning([]byte(test.body)); got != test.want {
				t.Errorf("isPlanning(%s) = %t, want %t", test.body, got, test.want)
			}
		})
	}
}

// planPool has a model for each kind of work: Google for planning, and OpenRouter for
// the rest because no local model is fast enough.
var planPool = []router.Model{
	{Name: "local", Provider: router.Ollama, Tier: router.TierMedium},
	{Name: paidModel, Provider: router.OpenRouter, Tier: router.TierMedium},
	{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierHigh},
}

// startPlanOrca is like startForeignOrca, with planPool. Google answers "plan" and
// OpenRouter "cloud". google may replace Google's reply.
func startPlanOrca(t *testing.T, google http.HandlerFunc, change func(*Options)) autoOrca {
	t.Helper()
	orca := startAutoOrca(t, false, func(o *Options) {
		o.GeminiURL = o.AnthropicURL
		o.GeminiKey = "google-key"
		o.Models = planPool
		o.MaxWait = 0
		if change != nil {
			change(o)
		}
	})
	// Much cheaper than Google, so that economy prefers it.
	orca.cloud.prices = strings.ReplaceAll(paidPrices, `"0.001"`, `"0.0000001"`)
	orca.replyLocally(streamSaying("local"))
	if google == nil {
		google = replyWith(http.StatusOK, "text/event-stream", planStream)
	}
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1beta/") {
			google(w, r)
			return
		}
		streamSaying("cloud")(w, r)
	}
	return orca
}

func TestPlanThenWork(t *testing.T) {
	orca := startPlanOrca(t, nil, nil)
	for _, step := range []struct {
		name, body, want string
		uri              string
	}{
		{name: "plan", body: contents(planTurn), want: "plan", uri: geminiPath},
		{name: "tool_result", body: contents(planTurn, toolCallTurn, toolResultTurn), want: "plan", uri: geminiPath},
		{name: "approved", body: contents(planTurn, toolCallTurn, toolResultTurn, replyTurn, approvedTurn), want: "cloud", uri: "/v1/messages"},
	} {
		resp, reply := orca.postGemini(t, foreignPath("orca/auto")+"&key=app-secret", orca.openKey, step.body)
		if got := said(resp, reply); got != step.want {
			t.Errorf("%s: reply says %q, want %s", step.name, got, step.want)
		}
		requests := orca.cloud.received()
		if len(requests) == 0 {
			t.Fatalf("%s: providers received no requests, want one", step.name)
		}
		last := requests[len(requests)-1]
		if last.uri != step.uri {
			t.Errorf("%s: provider received a request for %q, want %q", step.name, last.uri, step.uri)
		}
		if step.want != "plan" {
			continue
		}
		if last.body != step.body {
			t.Errorf("%s: Google received %s, want it unchanged: %s", step.name, last.body, step.body)
		}
		if got := last.header.Values(geminiKeyHeader); len(got) != 1 || got[0] != "google-key" {
			t.Errorf("%s: Google received %s = %q, want only Orca's own key", step.name, geminiKeyHeader, got)
		}
		if got, want := resp.Header.Get(destinationHeader), "gemini/gemini-4-neon"; got != want {
			t.Errorf("%s: %s = %q, want %q", step.name, destinationHeader, got, want)
		}
	}
	if n := len(orca.cloud.received()); n != 3 {
		t.Errorf("Providers received %d requests, want 3", n)
	}
	orca.waitForSpending(t, 2*planCost+0.25)
	for i, want := range []string{"gemini-4-neon", "gemini-4-neon", paidModel} {
		if rec := waitForRecords(t, orca.usageDir, 3)[i]; rec.Requested != "orca/auto" || rec.Model != want {
			t.Errorf("Record %d = %+v, want orca/auto answered by %s", i, rec, want)
		}
	}
	if logs := orca.logs.String(); strings.Contains(logs, "cache") {
		t.Errorf("Log = %q, want nothing from the requests in it", logs)
	}
}

func TestPlanWithoutStream(t *testing.T) {
	const reply = `{"candidates":[{"content":{"parts":[{"text":"plan"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`
	orca := startPlanOrca(t, replyWith(http.StatusOK, "application/json", reply), nil)
	resp, got := orca.postGemini(t, "/v1beta/models/orca/auto:generateContent?key=app-secret", orca.openKey, contents(planTurn))
	if resp.StatusCode != http.StatusOK || got != reply {
		t.Errorf("Reply = %d %s, want Google's reply unchanged", resp.StatusCode, got)
	}
	requests := orca.cloud.received()
	if want := "/v1beta/models/gemini-4-neon:generateContent"; len(requests) != 1 || requests[0].uri != want {
		t.Errorf("Google received %+v, want one request for %s", requests, want)
	}
}

// A plan from a weaker model than the user asked for would look like a good one.
func TestFailedPlanIsNotDowngraded(t *testing.T) {
	busy := replyWith(http.StatusServiceUnavailable, "application/json", `{"error":{"code":503,"message":"busy","status":"UNAVAILABLE"}}`)
	tests := []struct {
		name       string
		google     http.HandlerFunc
		body       string // planTurn if empty
		local      bool   // use the local-only key
		change     func(*Options)
		wantStatus int
		want       string
		wantGoogle int // requests
	}{
		{name: "error", google: busy, wantStatus: http.StatusServiceUnavailable, want: "busy", wantGoogle: 1},
		{name: "unreachable", change: func(o *Options) { o.GeminiURL = mustParseURL(t, "http://127.0.0.1:1") }, wantStatus: http.StatusBadGateway, want: "could not reach"},
		{name: "over_limit", body: strings.Replace(contents(planTurn), "1000", "10000000", 1), wantStatus: http.StatusPaymentRequired, want: "monthly limit"}, // $150
		{name: "local_only_app", local: true, wantStatus: http.StatusForbidden, want: "local-only"},
		{name: "no_model", change: func(o *Options) { o.Models = planPool[:2] }, wantStatus: http.StatusBadRequest, want: "no model of tier high"},
		{name: "no_google_key", change: func(o *Options) { o.GeminiKey = "" }, wantStatus: http.StatusForbidden, want: "GEMINI_API_KEY"},
		{name: "no_limit", change: func(o *Options) { o.Ledger = nil }, wantStatus: http.StatusForbidden, want: "monthly_limit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startPlanOrca(t, test.google, test.change)
			orca.replyLocally(func(http.ResponseWriter, *http.Request) { t.Error("Ollama received a request, want none") })
			body, key := test.body, orca.openKey
			if body == "" {
				body = contents(planTurn)
			}
			if test.local {
				key = orca.localKey
			}
			resp, reply := orca.postGemini(t, foreignPath("orca/auto"), key, body)
			if resp.StatusCode != test.wantStatus || !strings.Contains(reply, test.want) {
				t.Errorf("Reply = %d %s, want %d and %q", resp.StatusCode, reply, test.wantStatus, test.want)
			}
			google := 0
			for _, req := range orca.cloud.received() {
				if !strings.HasPrefix(req.uri, "/v1beta/") {
					t.Errorf("OpenRouter received a request for %s, want none", req.uri)
					continue
				}
				google++
			}
			if google != test.wantGoogle {
				t.Errorf("Google received %d requests, want %d", google, test.wantGoogle)
			}
		})
	}
}

// Only /plan without a tier raises it.
func TestWorkIsNotPlanning(t *testing.T) {
	tests := []struct {
		name  string
		model string
		body  string
		want  string
	}{
		{name: "work", model: "orca/auto", body: contents(workTurn), want: "cloud"},
		{name: "batch", model: "orca/batch", body: contents(planTurn), want: "local"},
		{name: "tier_chosen_by_name", model: "orca/medium", body: contents(planTurn), want: "cloud"},
		{name: "model_chosen_by_name", model: paidModel, body: contents(planTurn), want: "cloud"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startPlanOrca(t, nil, nil)
			resp, reply := orca.postGemini(t, foreignPath(test.model), orca.openKey, test.body)
			if got := said(resp, reply); got != test.want {
				t.Errorf("Reply says %q, want %s", got, test.want)
			}
		})
	}
}

// An app may need more than planning does.
func TestPlanningNeverLowersTheTier(t *testing.T) {
	orca := startPlanOrca(t, nil, func(o *Options) {
		o.Apps = map[string]router.Preference{"open": {Tier: router.TierMax}}
	})
	resp, reply := orca.postGemini(t, foreignPath("orca"), orca.openKey, contents(planTurn))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "tier max") {
		t.Errorf("Reply = %d %s, want %d because there is no model of tier max", resp.StatusCode, reply, http.StatusBadRequest)
	}
}

// The next model for a plan can need a translation although the first one didn't.
func TestPlanFallsBackWithinItsTier(t *testing.T) {
	orca := startPlanOrca(t, replyWith(http.StatusServiceUnavailable, "application/json", `{}`), func(o *Options) {
		o.Models = []router.Model{
			{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierHigh},
			{Name: paidModel, Provider: router.OpenRouter, Tier: router.TierHigh},
		}
	})
	orca.cloud.prices = paidPrices // more expensive than Google
	resp, reply := orca.postGemini(t, foreignPath("orca"), orca.openKey, contents(planTurn))
	if got := said(resp, reply); got != "cloud" {
		t.Errorf("Reply says %q, want cloud", got)
	}
	var uris []string
	for _, req := range orca.cloud.received() {
		uris = append(uris, req.uri)
	}
	if want := []string{geminiPath, "/v1/messages"}; !slices.Equal(uris, want) {
		t.Errorf("Providers received requests for %q, want %q", uris, want)
	}
}

// Google can take requests that can't be translated for the others.
func TestUntranslatableRequest(t *testing.T) {
	body := strings.Replace(contents(workTurn, toolCallTurn, toolResultTurn), `"id":"c1","response"`, `"id":"c1","scheduling":"PRIVATE","response"`, 1)
	orca := startPlanOrca(t, nil, nil)
	resp, reply := orca.postGemini(t, foreignPath("orca"), orca.openKey, body)
	if got := said(resp, reply); got != "plan" {
		t.Errorf("Reply says %q, want plan from Google", got)
	}
	if resp, reply := orca.postGemini(t, foreignPath("orca"), orca.localKey, body); resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "scheduling") {
		t.Errorf("With a local-only key: reply = %d %s, want %d and why it can't be translated", resp.StatusCode, reply, http.StatusBadRequest)
	}
	if strings.Contains(orca.logs.String(), "PRIVATE") {
		t.Errorf("Log = %s, want nothing from the request in it", orca.logs)
	}
}
