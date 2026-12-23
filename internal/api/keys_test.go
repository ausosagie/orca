package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/keys"
)

const claudeRequest = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`

// keyedOrca is a running Orca server with two apps.
type keyedOrca struct {
	address           string
	anthropic, ollama *fakeProvider
	openKey           string // for an app that may use any model
	localKey          string // for an app that is local-only
}

// startKeyedOrca runs Orca with app keys and a working fast model. anthropicKey
// is Orca's own key for Anthropic.
func startKeyedOrca(t *testing.T, anthropicKey string) keyedOrca {
	t.Helper()
	store := newKeyStore(t)
	openKey, err := store.Create("open", true)
	if err != nil {
		t.Fatalf("Creating a key: %v", err)
	}
	localKey, err := store.Create("private", false)
	if err != nil {
		t.Fatalf("Creating a local-only key: %v", err)
	}
	anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
	orca := New(Options{
		AnthropicURL: anthropic.url,
		OllamaURL:    ollama.url,
		Models:       localPool,
		Keys:         store,
		AnthropicKey: anthropicKey,
		Ledger:       newLedger(t, 1000, 1000),
		Logger:       slog.New(slog.DiscardHandler),
		FastModel:    "local",
		MaxWait:      5 * time.Second,
	})
	if err := orca.MeasureLocalModels(t.Context()); err != nil {
		t.Fatalf("Measuring the fake local model: %v", err)
	}
	server := httptest.NewServer(orca)
	t.Cleanup(server.Close)
	return keyedOrca{address: server.URL, anthropic: anthropic, ollama: ollama, openKey: openKey, localKey: localKey}
}

func TestRequestsNeedKnownKey(t *testing.T) {
	orca := startKeyedOrca(t, "provider-key")
	headers := map[string]map[string]string{
		"no key":                 nil,
		"unknown key":            {keyHeader: keys.Prefix + "wrong"},
		"unknown key as API key": {"X-Api-Key": keys.Prefix + "wrong"},
	}
	for name, header := range headers {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions"} {
			for _, body := range []string{claudeRequest, `{"model":"orca/batch"}`} {
				resp, _ := post(t, orca.address+path, body, header)
				if got, want := resp.StatusCode, http.StatusUnauthorized; got != want {
					t.Errorf("POST %s with %s: status = %d, want %d", path, name, got, want)
				}
			}
		}
	}
	if n := len(orca.anthropic.received()) + len(orca.ollama.received()); n != 0 {
		t.Errorf("Providers received %d requests, want 0", n)
	}
}

func TestLocalOnlyAppNeverReachesCloud(t *testing.T) {
	orca := startKeyedOrca(t, "provider-key")
	bodies := []string{claudeRequest, titleRequest, `{"model":"claude-opus-5-5","Model":"orca/batch"}`}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/chat/completions"} {
		for _, body := range bodies {
			resp, _ := post(t, orca.address+path, body, map[string]string{
				keyHeader:   orca.localKey,
				classHeader: "auxiliary",
				"X-Api-Key": orca.openKey, // must not override the local-only key
			})
			if resp.StatusCode < 400 {
				t.Errorf("POST %s with %s: status = %d, want an error", path, body, resp.StatusCode)
			}
		}
	}
	if n := len(orca.anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}

	resp, _ := post(t, orca.address+"/v1/chat/completions", `{"model":"orca/batch"}`, map[string]string{keyHeader: orca.localKey})
	if got, want := resp.StatusCode, http.StatusOK; got != want {
		t.Errorf("POST orca/batch with a local-only key: status = %d, want %d", got, want)
	}
}

func TestOrcaKeyIsNotForwarded(t *testing.T) {
	const providerKey = "provider-key"
	tests := []struct {
		name       string
		header     func(key string) map[string]string
		wantAPIKey string
		wantAuth   string
	}{
		{
			name:     "own_header",
			header:   func(key string) map[string]string { return map[string]string{keyHeader: key} },
			wantAuth: "Bearer secret", // the app's own credential is kept
		},
		{
			name:       "in_place_of_bearer_token",
			header:     func(key string) map[string]string { return map[string]string{"Authorization": "Bearer " + key} },
			wantAPIKey: providerKey,
		},
		{
			name:       "after_two_spaces",
			header:     func(key string) map[string]string { return map[string]string{"Authorization": "Bearer  " + key} },
			wantAPIKey: providerKey,
		},
		{
			name: "after_tab_and_in_own_header",
			header: func(key string) map[string]string {
				return map[string]string{keyHeader: key, "Authorization": "Bearer\t" + key}
			},
			wantAPIKey: providerKey,
		},
		{
			name: "in_place_of_api_key",
			header: func(key string) map[string]string {
				return map[string]string{"X-Api-Key": key, "Authorization": ""}
			},
			wantAPIKey: providerKey,
		},
		{
			name: "in_both_credential_headers",
			header: func(key string) map[string]string {
				return map[string]string{"X-Api-Key": key, "Authorization": "Bearer " + key}
			},
			wantAPIKey: providerKey,
		},
		{
			name: "app_has_its_own_api_key",
			header: func(key string) map[string]string {
				return map[string]string{keyHeader: key, "X-Api-Key": "app-key", "Authorization": ""}
			},
			wantAPIKey: "app-key",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startKeyedOrca(t, providerKey)
			post(t, orca.address+"/v1/messages", claudeRequest, test.header(orca.openKey))
			post(t, orca.address+"/v1/messages", `{"model":"orca/batch"}`, test.header(orca.openKey))

			cloud, local := orca.anthropic.received(), orca.ollama.received()
			if len(cloud) != 1 || len(local) != 1 {
				t.Fatalf("Anthropic and Ollama received %d and %d requests, want 1 each", len(cloud), len(local))
			}
			if got := cloud[0].header.Get("X-Api-Key"); got != test.wantAPIKey {
				t.Errorf("Anthropic received X-Api-Key = %q, want %q", got, test.wantAPIKey)
			}
			if got := cloud[0].header.Get("Authorization"); got != test.wantAuth {
				t.Errorf("Anthropic received Authorization = %q, want %q", got, test.wantAuth)
			}
			for _, req := range []received{cloud[0], local[0]} {
				for name, values := range req.header {
					if strings.Contains(strings.Join(values, " "), keys.Prefix) {
						t.Errorf("Provider received an Orca key in %s", name)
					}
				}
			}
			for name, values := range local[0].header {
				if strings.Contains(strings.Join(values, " "), providerKey) {
					t.Errorf("Ollama received Orca's Anthropic key in %s", name)
				}
			}
		})
	}
}

func TestClaudeLoginAfterEmptyValueNeedsOptIn(t *testing.T) {
	orca := startKeyedOrca(t, "provider-key")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, orca.address+"/v1/messages", strings.NewReader(claudeRequest))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	req.Header.Set(keyHeader, orca.openKey)
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header["Authorization"] = []string{"", "Bearer login"}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	resp.Body.Close()

	if got, want := resp.StatusCode, http.StatusForbidden; got != want {
		t.Errorf("Status = %d, want %d", got, want)
	}
	if n := len(orca.anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}
}

// Without a key for Anthropic, a Claude model's name only says what the app needs.
func TestMissingAnthropicKey(t *testing.T) {
	orca := startKeyedOrca(t, "")
	header := map[string]string{"Authorization": "Bearer " + orca.openKey}
	resp, body := post(t, orca.address+"/v1/messages", claudeRequest, header)
	if want := "no model of tier high"; resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, want) {
		t.Errorf("Reply = %d %s, want %d and %q", resp.StatusCode, body, http.StatusBadRequest, want)
	}
	if resp, body := post(t, orca.address+"/v1/messages", `{"model":"claude-sonnet-5-6"}`, header); resp.StatusCode != http.StatusOK {
		t.Errorf("Reply to a request for Sonnet = %d %s, want %d from the local model", resp.StatusCode, body, http.StatusOK)
	}
	if resp, body := post(t, orca.address+"/v1/messages/count_tokens", claudeRequest, header); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Reply to counting tokens = %d %s, want %d", resp.StatusCode, body, http.StatusBadRequest)
	}
	if n := len(orca.anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}
}

func TestAnthropicKeyNeedsAppKey(t *testing.T) {
	anthropic := newFakeProvider(t)
	server := httptest.NewServer(New(Options{
		AnthropicURL: anthropic.url,
		OllamaURL:    anthropic.url,
		Models:       localPool,
		Keys:         newKeyStore(t),
		AnthropicKey: "provider-key",
		Logger:       slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(server.Close)

	post(t, server.URL+"/v1/messages", claudeRequest, map[string]string{"Authorization": ""})

	if n := len(anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests from an app without any key, want 0", n)
	}
}

func TestDamagedKeyFileRefusesRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, []byte("[{"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := newFakeProvider(t)
	server := httptest.NewServer(New(Options{
		AnthropicURL: provider.url,
		OllamaURL:    provider.url,
		Models:       localPool,
		Keys:         keys.NewStore(path),
		Logger:       slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(server.Close)

	resp, body := post(t, server.URL+"/v1/messages", claudeRequest, nil)

	if got, want := resp.StatusCode, http.StatusInternalServerError; got != want {
		t.Errorf("Status = %d, want %d", got, want)
	}
	if strings.Contains(body, path) {
		t.Errorf("Body = %q, want it not to reveal the file path", body)
	}
	if n := len(provider.received()); n != 0 {
		t.Errorf("Providers received %d requests, want 0", n)
	}
}
