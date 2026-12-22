package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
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

// startPlanOrca is like startForeignOrca, with a plan model. Google answers "plan"
// and OpenRouter "cloud", which is the usual choice because no local model is fast
// enough. google may replace Google's reply.
func startPlanOrca(t *testing.T, google http.HandlerFunc, change func(*Options)) autoOrca {
	t.Helper()
	orca := startAutoOrca(t, false, func(o *Options) {
		o.GeminiURL = o.AnthropicURL
		o.GeminiKey = "google-key"
		o.PlanModel = "gemini-4-neon"
		o.MaxWait = 0
		if change != nil {
			change(o)
		}
	})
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

// Any problem with the plan model must leave the user with the usual choice.
func TestPlanModelFails(t *testing.T) {
	busy := replyWith(http.StatusServiceUnavailable, "application/json", `{"error":{"code":503,"message":"busy","status":"UNAVAILABLE"}}`)
	tests := []struct {
		name       string
		google     http.HandlerFunc
		body       string
		change     func(*Options)
		wantGoogle int // requests
	}{
		{name: "error", google: busy, wantGoogle: 1},
		{name: "refused", google: replyWith(http.StatusBadRequest, "application/json", `{}`), wantGoogle: 1},
		{name: "unreachable", change: func(o *Options) { o.GeminiURL = mustParseURL(t, "http://127.0.0.1:1") }},
		{name: "over_limit", body: strings.Replace(contents(planTurn), "1000", "10000000", 1)}, // $150
		{name: "no_output_limit", body: `{"contents":[` + planTurn + `]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startPlanOrca(t, test.google, test.change)
			body := test.body
			if body == "" {
				body = contents(planTurn)
			}
			resp, reply := orca.postGemini(t, foreignPath("orca/auto"), orca.openKey, body)
			if got := said(resp, reply); got != "cloud" {
				t.Errorf("Reply says %q, want cloud", got)
			}
			google := 0
			for _, req := range orca.cloud.received() {
				if strings.HasPrefix(req.uri, "/v1beta/") {
					google++
				}
			}
			if google != test.wantGoogle {
				t.Errorf("Google received %d requests, want %d", google, test.wantGoogle)
			}
			orca.waitForSpending(t, 0.25)
			if logs := orca.logs.String(); !strings.Contains(logs, "Model failed, so another one gets the request") {
				t.Errorf("Log = %q, want it to say that the plan model failed", logs)
			}
		})
	}
}

func TestPlanModelIsNotUsed(t *testing.T) {
	tests := []struct {
		name   string
		model  string // orca/auto if empty
		body   string // planTurn if empty
		local  bool   // use the local-only key
		noKey  bool   // send no Orca key
		change func(*Options)
		want   string
	}{
		{name: "work", body: contents(workTurn), want: "cloud"},
		{name: "local_only_app", local: true, want: "local"},
		{name: "batch", model: "orca/batch", want: "local"},
		{name: "model_chosen_by_name", model: paidModel, want: "cloud"},
		{name: "no_plan_model", change: func(o *Options) { o.PlanModel = "" }, want: "cloud"},
		{name: "no_google_key", change: func(o *Options) { o.GeminiKey = "" }, want: "cloud"},
		{name: "no_limit", change: func(o *Options) { o.Ledger = nil }, want: "local"},
		{name: "no_app_keys", noKey: true, change: func(o *Options) { o.Keys = newKeyStore(t) }, want: "local"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startPlanOrca(t, nil, test.change)
			model, body, key := test.model, test.body, orca.openKey
			if model == "" {
				model = "orca/auto"
			}
			if body == "" {
				body = contents(planTurn)
			}
			if test.local {
				key = orca.localKey
			}
			if test.noKey {
				key = ""
			}
			resp, reply := orca.postGemini(t, foreignPath(model), key, body)
			if got := said(resp, reply); got != test.want {
				t.Errorf("Reply says %q, want %s", got, test.want)
			}
			for _, req := range orca.cloud.received() {
				if strings.HasPrefix(req.uri, "/v1beta/") || test.want == "local" {
					t.Errorf("A cloud provider received a request for %s, want none", req.uri)
				}
			}
			if logs := orca.logs.String(); strings.Contains(logs, "plan_model=") {
				t.Errorf("Log = %q, want no plan model in it", logs)
			}
		})
	}
}

func TestPlanWithOpenRouterModel(t *testing.T) {
	const planner = "maker/planner"
	orca := startPlanOrca(t, nil, func(o *Options) {
		o.OpenRouterModels = []string{paidModel, planner}
		o.PlanModel = planner
		o.GeminiKey = ""
	})
	// The planner is a copy of the other model.
	list := strings.TrimSuffix(strings.TrimSpace(paidPrices), "]}")
	entry := strings.TrimPrefix(list, `{"data":[`)
	orca.cloud.prices = list + "," + strings.Replace(entry, paidModel, planner, 1) + "]}"
	broken := false // set between requests
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		requests := orca.cloud.received()
		text := "cloud"
		if strings.Contains(requests[len(requests)-1].body, `"model":"`+planner+`"`) {
			if broken {
				http.Error(w, "{}", http.StatusServiceUnavailable)
				return
			}
			text = "plan"
		}
		streamSaying(text)(w, r)
	}
	ask := func(messages ...string) string {
		resp, reply := orca.postGemini(t, foreignPath("orca/auto"), orca.openKey, contents(messages...))
		return said(resp, reply)
	}
	if got := ask(planTurn); got != "plan" {
		t.Errorf("Reply to a plan says %q, want plan", got)
	}
	if got := ask(planTurn, replyTurn, approvedTurn); got != "cloud" {
		t.Errorf("Reply after approval says %q, want cloud", got)
	}
	broken = true
	if got := ask(planTurn); got != "cloud" {
		t.Errorf("With a broken plan model, reply says %q, want cloud", got)
	}
	records := waitForRecords(t, orca.usageDir, 4)
	for i, want := range []string{planner, paidModel, planner, paidModel} {
		if records[i].Requested != "orca/auto" || records[i].Model != want {
			t.Errorf("Record %d = %+v, want orca/auto sent to %s", i, records[i], want)
		}
	}
}

// The Google key and a limit are enough, so plans can leave the device even if all
// other work stays on it.
func TestPlanWithoutOpenRouter(t *testing.T) {
	orca := startPlanOrca(t, nil, func(o *Options) {
		o.OpenRouterKey = ""
		o.OpenRouterModels = nil
	})
	for _, step := range []struct{ name, body, want string }{
		{name: "plan", body: contents(planTurn), want: "plan"},
		{name: "work", body: contents(workTurn), want: "local"},
	} {
		resp, reply := orca.postGemini(t, foreignPath("orca/auto"), orca.openKey, step.body)
		if got := said(resp, reply); got != step.want {
			t.Errorf("%s: reply says %q, want %s", step.name, got, step.want)
		}
	}
	if n := len(orca.cloud.received()); n != 1 {
		t.Errorf("Google received %d requests, want 1", n)
	}
}

// Asking a model that just failed again would waste time, and maybe money.
func TestFailedPlanModelIsTriedOnce(t *testing.T) {
	orca := startPlanOrca(t, nil, func(o *Options) { o.PlanModel = paidModel })
	orca.cloud.handle = replyWith(http.StatusServiceUnavailable, "application/json", `{"error":{"message":"busy"}}`)
	resp, reply := orca.postGemini(t, foreignPath("orca/auto"), orca.openKey, contents(planTurn))
	if got := said(resp, reply); got != "local" {
		t.Errorf("Reply says %q, want local", got)
	}
	if n := len(orca.cloud.received()); n != 1 {
		t.Errorf("OpenRouter received %d requests, want 1", n)
	}
}
