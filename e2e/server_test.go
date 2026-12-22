package e2e

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	claudeRequest = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
	batchRequest  = `{"model":"orca/batch","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
)

func TestRouting(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrca(t, []string{"ANTHROPIC_API_KEY=provider-key"},
		"-anthropic_url="+cloud.url, "-ollama_url="+local.url, "-batch_model=fake:latest")

	// The first key is created while Orca is running, and must work right away.
	open := orca.createKey(t, "open")
	private := orca.createKey(t, "-local_only", "private")

	tests := []struct {
		name                 string
		path, key, body      string
		wantStatus           int
		wantCloud, wantLocal int // requests that each provider should receive
	}{
		{name: "claude", path: "/v1/messages", key: open, body: claudeRequest, wantStatus: http.StatusOK, wantCloud: 1},
		{name: "batch", path: "/v1/messages", key: open, body: batchRequest, wantStatus: http.StatusOK, wantLocal: 1},
		{name: "batch_openai_format", path: "/v1/chat/completions", key: private, body: batchRequest, wantStatus: http.StatusOK, wantLocal: 1},
		{name: "local_only_app_asks_for_claude", path: "/v1/messages", key: private, body: claudeRequest, wantStatus: http.StatusForbidden},
		{name: "no_key", path: "/v1/messages", body: claudeRequest, wantStatus: http.StatusUnauthorized},
		{name: "wrong_key", path: "/v1/messages", key: "orca_wrong", body: batchRequest, wantStatus: http.StatusUnauthorized},
		{name: "unknown_model", path: "/v1/messages", key: open, body: `{"model":"gpt-5"}`, wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cloudBefore, localBefore := len(cloud.received()), len(local.received())

			status, reply := post(t, orca.address+test.path, bearer(test.key), test.body)

			if status != test.wantStatus {
				t.Errorf("Status = %d, want %d, reply: %s", status, test.wantStatus, reply)
			}
			wantReply := anthropicStream
			if test.path == "/v1/chat/completions" {
				wantReply = openAIStream
			}
			if status == http.StatusOK && reply != wantReply {
				t.Errorf("Reply = %q, want the provider's reply unchanged: %q", reply, wantReply)
			}
			if got := len(cloud.received()) - cloudBefore; got != test.wantCloud {
				t.Errorf("Cloud provider received %d requests, want %d", got, test.wantCloud)
			}
			if got := len(local.received()) - localBefore; got != test.wantLocal {
				t.Errorf("Local provider received %d requests, want %d", got, test.wantLocal)
			}
		})
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Cloud provider received Orca keys in headers %q, want none", got)
	}
	if got := local.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Local provider received Orca keys in headers %q, want none", got)
	}
	for _, secret := range []string{"orca_", "provider-key"} {
		if strings.Contains(orca.log.String(), secret) {
			t.Errorf("orca's log contains %q, want no keys in it", secret)
		}
	}
}

func TestDeletedKeyStopsWorking(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	orca := startOrca(t, nil, "-ollama_url="+local.url, "-batch_model=fake:latest")
	orca.createKey(t, "kept") // so that keys are still required afterwards
	key := orca.createKey(t, "removed")

	if status, reply := post(t, orca.address+"/v1/messages", bearer(key), batchRequest); status != http.StatusOK {
		t.Fatalf("Status before deleting the key = %d, want %d, reply: %s", status, http.StatusOK, reply)
	}
	orca.manageKeys(t, "delete", "removed")
	if status, _ := post(t, orca.address+"/v1/messages", bearer(key), batchRequest); status != http.StatusUnauthorized {
		t.Errorf("Status after deleting the key = %d, want %d", status, http.StatusUnauthorized)
	}
}

func TestClaudeLoginNeedsOptIn(t *testing.T) {
	t.Parallel()
	login := map[string]string{"Authorization": "Bearer login", "Anthropic-Beta": "oauth-2025-04-20"}
	tests := []struct {
		name       string
		settings   string
		wantStatus int
		wantCloud  int
	}{
		{name: "default", wantStatus: http.StatusForbidden},
		{name: "allowed_in_settings", settings: "forward_claude_login: true", wantStatus: http.StatusOK, wantCloud: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cloud := startFakeProvider(t)
			orca := startOrcaWithSettings(t, test.settings, nil, "-anthropic_url="+cloud.url)
			if status, reply := post(t, orca.address+"/v1/messages", login, claudeRequest); status != test.wantStatus {
				t.Errorf("Status = %d, want %d, reply: %s", status, test.wantStatus, reply)
			}
			if got := len(cloud.received()); got != test.wantCloud {
				t.Errorf("Cloud provider received %d requests, want %d", got, test.wantCloud)
			}
		})
	}
}

func TestFastModelFromSettings(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, "fast_model: fake:latest\nmax_wait: 5s", nil,
		"-anthropic_url="+cloud.url, "-ollama_url="+local.url)

	// Claude answers until Orca has measured the local model.
	header := map[string]string{"X-Claude-Code-Request-Class": "auxiliary"}
	for start := time.Now(); len(local.received()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Local model received no side requests after 5s")
		}
		if status, reply := post(t, orca.address+"/v1/messages", header, claudeRequest); status != http.StatusOK || reply != anthropicStream {
			t.Fatalf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, anthropicStream)
		}
	}
}

func TestStoppingFinishesOpenRequests(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	local.hold = make(chan struct{})
	orca := startOrca(t, nil, "-ollama_url="+local.url, "-batch_model=fake:latest")

	var wg sync.WaitGroup
	defer wg.Wait() // also if post ends the test early
	wg.Go(func() {
		defer close(local.hold)
		for start := time.Now(); len(local.received()) == 0; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Error("Local model received no request after 5s")
				return
			}
		}
		if err := orca.interrupt(); err != nil {
			t.Errorf("Stopping orca: %v", err)
		}
		// Wait until orca is stopping, so that the reply can only arrive after.
		for start := time.Now(); !strings.Contains(orca.log.String(), "Stopping"); time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Error("orca did not start stopping after 5s")
				return
			}
		}
		time.Sleep(50 * time.Millisecond) // long enough to cut the request off, if it were going to
	})
	status, reply := post(t, orca.address+"/v1/messages", nil, batchRequest)

	if status != http.StatusOK || reply != anthropicStream {
		t.Errorf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, anthropicStream)
	}
}
