package api

import (
	"net/http"
	"strings"
	"testing"
)

// Orca must not pay for a request that has the app's own credential.
func TestKeyInAddressKeepsCredential(t *testing.T) {
	orca := startPaidOrca(t, 100, 100, nil)
	post(t, orca.address+"/key/"+orca.openKey+"/v1/messages", `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`, map[string]string{"Authorization": "Bearer app-secret"})
	requests := orca.cloud.received()
	if len(requests) != 1 {
		t.Fatalf("Anthropic received %d requests, want 1", len(requests))
	}
	if got, want := requests[0].header.Get("Authorization"), "Bearer app-secret"; got != want {
		t.Errorf("Anthropic received Authorization = %q, want %q", got, want)
	}
	if got := requests[0].header.Get("X-Api-Key"); got != "" {
		t.Errorf("Anthropic received X-Api-Key = %q, want none", got)
	}
}

func TestKeyInAddress(t *testing.T) {
	const (
		claudeBody = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`
		chat       = "/v1/chat/completions"
	)
	tests := []struct {
		name       string
		prefix     string // of the path, where OPEN and LOCAL stand for the two keys
		path, body string
		header     map[string]string
		wantStatus int
		wantURI    string // that the provider receives, or empty if it receives nothing
	}{
		{name: "openai_format", prefix: "/key/OPEN", path: chat, body: paidBody, wantStatus: http.StatusOK, wantURI: chat},
		{name: "anthropic_format", prefix: "/key/OPEN", path: "/v1/messages?beta=true", body: claudeBody, wantStatus: http.StatusOK, wantURI: "/v1/messages?beta=true"},
		{name: "gemini_format", prefix: "/key/OPEN", path: geminiPath, body: geminiBody, wantStatus: http.StatusOK, wantURI: geminiPath},
		{name: "local_only", prefix: "/key/LOCAL", path: chat, body: paidBody, wantStatus: http.StatusForbidden},
		{name: "replaces_key_in_header", prefix: "/key/LOCAL", path: chat, body: paidBody, header: map[string]string{keyHeader: "OPEN"}, wantStatus: http.StatusForbidden},
		{name: "extra_slash_before", prefix: "//key/OPEN", path: chat, body: paidBody, wantStatus: http.StatusOK, wantURI: chat},
		{name: "extra_slash_after", prefix: "/key/OPEN/", path: chat, body: paidBody, wantStatus: http.StatusOK, wantURI: chat},
		{name: "extra_slash_and_key_in_header", prefix: "/key/LOCAL/", path: "/v1/messages", body: claudeBody, header: map[string]string{"Authorization": "Bearer OPEN"}, wantStatus: http.StatusForbidden},
		{name: "key_in_referer", prefix: "/key/OPEN", path: "/v1/messages", body: claudeBody, header: map[string]string{"Referer": "http://127.0.0.1/key/OPEN/v1/messages"}, wantStatus: http.StatusOK, wantURI: "/v1/messages"},
		{name: "unknown_key", prefix: "/key/orca_wrong", path: chat, body: paidBody, wantStatus: http.StatusUnauthorized},
		{name: "not_an_orca_key", prefix: "/key/other", path: chat, body: paidBody, wantStatus: http.StatusNotFound},
		{name: "no_path", prefix: "/key/OPEN", body: paidBody, wantStatus: http.StatusNotFound},
		{name: "web_page", prefix: "/key/OPEN", path: chat, body: paidBody, header: map[string]string{"Origin": "https://example.com"}, wantStatus: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startGeminiOrca(t, 100, nil)
			fill := strings.NewReplacer("OPEN", orca.openKey, "LOCAL", orca.localKey).Replace
			header := map[string]string{"Authorization": ""}
			for name, value := range test.header {
				header[name] = fill(value)
			}
			resp, reply := post(t, orca.address+fill(test.prefix)+test.path, test.body, header)

			if resp.StatusCode != test.wantStatus {
				t.Errorf("Reply = %d %q, want %d", resp.StatusCode, reply, test.wantStatus)
			}
			requests := orca.cloud.received()
			if test.wantURI == "" {
				if len(requests) != 0 {
					t.Errorf("Provider received %d requests, want 0", len(requests))
				}
			} else if len(requests) != 1 {
				t.Errorf("Provider received %d requests, want 1", len(requests))
			}
			for _, req := range requests {
				if req.uri != test.wantURI {
					t.Errorf("Provider received a request for %q, want %q", req.uri, test.wantURI)
				}
				for name, values := range req.header {
					if strings.Contains(strings.Join(values, " "), "orca_") {
						t.Errorf("Provider received an Orca key in %s", name)
					}
				}
			}
			if strings.Contains(orca.logs.String()+reply, "orca_") {
				t.Errorf("Log %q or reply %q has an Orca key in it", orca.logs, reply)
			}
		})
	}
}
