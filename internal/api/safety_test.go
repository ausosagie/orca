package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderToolsStayOffLocalModel(t *testing.T) {
	const search = `[{"type":"web_search_20250305","name":"web_search"}]`
	tests := []struct {
		name       string
		tools      string // the request's fields for tools
		wantStatus int
	}{
		{name: "web_search", tools: `"tools":` + search, wantStatus: http.StatusBadRequest},
		{name: "capitalized_field", tools: `"Tools":` + search, wantStatus: http.StatusBadRequest},
		{name: "both_spellings", tools: `"tools":` + search + `,"Tools":[]`, wantStatus: http.StatusBadRequest},
		{name: "capitalized_type", tools: `"tools":[{"type":"custom","Type":"web_search_20250305"}]`, wantStatus: http.StatusBadRequest},
		{name: "second_tool", tools: `"tools":[{"name":"a"},{"type":"web_search_20250305"}]`, wantStatus: http.StatusBadRequest},
		{name: "repeated_type", tools: `"tools":[{"type":"web_search_20250305","type":null}]`, wantStatus: http.StatusBadRequest},
		{name: "repeated_tools", tools: `"tools":` + search + `,"tools":[]`, wantStatus: http.StatusBadRequest},
		{name: "null_type", tools: `"tools":[{"type":null}]`, wantStatus: http.StatusBadRequest},
		{name: "app_tools", tools: `"tools":[{"name":"a"},{"type":"custom"},{"type":"function"}]`, wantStatus: http.StatusOK},
		{name: "null_tools", tools: `"tools":null`, wantStatus: http.StatusOK},
	}
	endpoints := []struct{ name, path string }{
		{name: "anthropic_format", path: "/v1/messages"},
		{name: "openai_format", path: "/v1/chat/completions"},
	}
	for _, test := range tests {
		for _, endpoint := range endpoints {
			t.Run(test.name+"_"+endpoint.name, func(t *testing.T) {
				orca := startKeyedOrca(t, "provider-key")
				resp, reply := post(t, orca.address+endpoint.path, `{"model":"orca/batch",`+test.tools+`}`, map[string]string{keyHeader: orca.localKey})

				if resp.StatusCode != test.wantStatus {
					t.Errorf("Status = %d, want %d, reply: %s", resp.StatusCode, test.wantStatus, reply)
				}
				wantRequests := 0
				if test.wantStatus == http.StatusOK {
					wantRequests = 1
				}
				if n := len(orca.ollama.received()); n != wantRequests {
					t.Errorf("Ollama received %d requests, want %d", n, wantRequests)
				}
			})
		}
	}
}

func TestOllamaNamesNeverReachAnthropic(t *testing.T) {
	orca := startKeyedOrca(t, "provider-key")
	for _, model := range []string{"claude-style:8b", "claude-fans/writer", "Claude-opus-5-5"} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
			resp, _ := post(t, orca.address+path, `{"model":"`+model+`"}`, map[string]string{keyHeader: orca.openKey})
			if got, want := resp.StatusCode, http.StatusBadRequest; got != want {
				t.Errorf("POST %s for %s: status = %d, want %d", path, model, got, want)
			}
		}
	}
	if n := len(orca.anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}
}

func TestWebPagesAreRefused(t *testing.T) {
	provider := newFakeProvider(t)
	orca := startOrca(t, provider.url, provider.url, false)
	tests := []struct {
		name         string
		host, origin string
		wantStatus   int
	}{
		{name: "program", wantStatus: http.StatusOK},
		{name: "page_on_this_device", origin: "http://localhost:3000", wantStatus: http.StatusOK},
		{name: "ipv6", host: "[::1]:4141", wantStatus: http.StatusOK},
		{name: "other_page", origin: "https://example.com", wantStatus: http.StatusForbidden},
		{name: "hidden_page", origin: "null", wantStatus: http.StatusForbidden},
		{name: "name_that_points_here", host: "example.com:4141", wantStatus: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, orca+"/v1/messages", strings.NewReader(`{"model":"orca/batch"}`))
			if err != nil {
				t.Fatalf("Creating request: %v", err)
			}
			req.Host = test.host // empty means the address in the URL
			if test.origin != "" {
				req.Header.Set("Origin", test.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Sending request: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != test.wantStatus {
				t.Errorf("Status = %d, want %d", resp.StatusCode, test.wantStatus)
			}
		})
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	elsewhere := newFakeProvider(t)
	elsewhere.reply = goodTitle
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			writeReply(t, w, `{"models":[{"name":"local:latest","context_length":1000}]}`)
		case "/api/generate":
			writeReply(t, w, `{"prompt_eval_count":500,"prompt_eval_duration":1000000000}`)
		default:
			http.Redirect(w, r, elsewhere.url.String()+r.URL.Path, http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(redirecting.Close)
	provider := &fakeProvider{url: mustParseURL(t, redirecting.URL)}
	orca := startFastOrca(t, provider, provider, 5*time.Second)

	for _, body := range []string{claudeRequest, titleRequest, `{"model":"orca/batch"}`} {
		resp, _ := post(t, orca+"/v1/messages", body, map[string]string{classHeader: "auxiliary"})
		if got, want := resp.StatusCode, http.StatusBadGateway; got != want {
			t.Errorf("POST %s: status = %d, want %d", body, got, want)
		}
	}
	if n := len(elsewhere.received()); n != 0 {
		t.Errorf("Redirect target received %d requests, want 0", n)
	}
}

func TestFastModelSkipsHiddenTools(t *testing.T) {
	const search = `[{"type":"web_search_20250305","name":"web_search"}]`
	for _, tools := range []string{
		`"tools":` + search,
		`"tools":` + search + `,"Tools":[]`,
		`"tools":` + search + `,"Tools":null`,
		`"tools":` + search + `,"tools":[]`,
		`"mcp_servers":[{"authorization_token":"secret"}],"MCP_servers":[]`,
	} {
		orca := startKeyedOrca(t, "provider-key")
		orca.ollama.reply = goodTitle
		post(t, orca.address+"/v1/messages", `{"model":"claude-sonnet-5-6","messages":[],`+tools+`}`, map[string]string{
			keyHeader:   orca.openKey,
			classHeader: "auxiliary",
		})
		if n := len(orca.ollama.received()); n != 0 {
			t.Errorf("Request with %s: Ollama received %d requests, want 0", tools, n)
		}
		if n := len(orca.anthropic.received()); n != 1 {
			t.Errorf("Request with %s: Anthropic received %d requests, want 1", tools, n)
		}
	}
}

func TestLongNumbersAreNotCutShort(t *testing.T) {
	orca := startKeyedOrca(t, "") // the fake model holds 1000 tokens
	body := `{"model":"orca/batch","messages":[{"role":"user","content":"` + strings.Repeat("10.25,", 350) + `"}]}`
	resp, reply := post(t, orca.address+"/v1/messages", body, map[string]string{keyHeader: orca.localKey})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "too long") {
		t.Errorf("Reply = %d %s, want %d and a message that the prompt is too long", resp.StatusCode, reply, http.StatusBadRequest)
	}
	if n := len(orca.ollama.received()); n != 0 {
		t.Errorf("Ollama received %d requests, want 0", n)
	}
}

func TestClaudeTokenNeedsOptIn(t *testing.T) {
	const token = "sk-ant-oat01-example"
	tests := []struct {
		name   string
		header map[string]string
	}{
		{name: "bearer_token", header: map[string]string{"Authorization": "Bearer " + token}},
		{name: "api_key", header: map[string]string{"Authorization": "", "X-Api-Key": token}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startKeyedOrca(t, "provider-key")
			test.header[keyHeader] = orca.openKey
			resp, _ := post(t, orca.address+"/v1/messages", claudeRequest, test.header)
			if got, want := resp.StatusCode, http.StatusForbidden; got != want {
				t.Errorf("Status = %d, want %d", got, want)
			}
			if n := len(orca.anthropic.received()); n != 0 {
				t.Errorf("Anthropic received %d requests, want 0", n)
			}
		})
	}
}
