package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"strings"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/prices"
)

// geminiKeyHeader carries the API key in Gemini's format.
const geminiKeyHeader = "X-Goog-Api-Key"

// geminiHeaders are the request headers that Google needs. Others could have
// credentials for another provider, or turn on features that cost more.
var geminiHeaders = []string{"Accept", "User-Agent", "X-Goog-Api-Client"}

// serveGemini handles requests in Gemini's format, which name the model and the
// method in the address. Orca pays for them, and forwards the body unchanged
// except for sessionField.
func (s *Server) serveGemini(w http.ResponseWriter, r *http.Request, app keys.App) {
	model, method, _ := strings.Cut(r.PathValue("call"), ":")
	var query string
	switch method {
	case "generateContent":
	case "streamGenerateContent":
		query = "alt=sse"
		if r.URL.Query().Get("alt") != "sse" {
			writeError(w, r, http.StatusBadRequest, "streaming is only available with alt=sse in the address")
			return
		}
	default:
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("method %q is not available, only generateContent and streamGenerateContent are", method))
		return
	}
	// This comes first because the model's name could be any text until then, and
	// the next checks log it.
	gemini, ok := prices.GeminiModel(model)
	if !ok {
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("Orca doesn't know the price of %q, so it can't pay for it within a spending limit", model))
		return
	}
	if !app.AllowCloud {
		s.refuseCloud(w, r, app, model)
		return
	}
	if app.Name == "" {
		writeError(w, r, http.StatusForbidden, "Gemini models need an Orca key, create one with: orca keys create <app name>")
		return
	}
	if s.geminiKey == "" {
		writeError(w, r, http.StatusForbidden, "Orca has no Gemini API key, set GEMINI_API_KEY before starting it")
		return
	}
	if !s.checkCanPay(w, r) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	size, err := checkGeminiRequest(body)
	if err != nil {
		// The reason can quote the prompt, so only the app gets it.
		s.logger.Warn("Refused a request that could add to the cost or isn't valid", "app", app.Name, "model", model)
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	body, err = withoutSession(body)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	setBody(r, body)

	proxy := s.newProxy(s.geminiURL, "gemini/"+model)
	rewrite := proxy.Rewrite
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		pr.Out.Header = pickHeaders(pr.Out.Header, geminiHeaders)
		pr.Out.Header.Set(geminiKeyHeader, s.geminiKey)
		pr.Out.Header.Set("Content-Type", "application/json") // the only format that Orca checks
		pr.Out.URL.RawQuery = query                           // the app's own could hold a credential
	}
	s.sendPaid(w, r, proxy, paidRequest{
		app:       app.Name,
		requested: model,
		provider:  "gemini",
		model:     model,
		highest:   gemini.Rates().Highest(size.input, size.output),
		bill:      &geminiBill{model: gemini},
	})
}

// geminiBill is a bill from Google, which reports tokens but not prices.
type geminiBill struct {
	model prices.Gemini
	usage prices.GeminiUsage
}

func (b *geminiBill) add(report json.RawMessage) error {
	return json.Unmarshal(report, &b.usage) // keeps the fields that report leaves out
}

// isFree implements bill. Google promises this for every error on
// https://ai.google.dev/gemini-api/docs/billing.
func (b *geminiBill) isFree(status int) bool {
	return status >= 400
}

func (b *geminiBill) cost() (float64, bool) {
	u := b.usage
	// Every request has a prompt, so without one the report isn't complete.
	known := u.Prompt > 0 && u.Cached >= 0 && u.Cached <= u.Prompt && u.ToolPrompt >= 0 && u.Reply >= 0 && u.Thoughts >= 0
	return b.model.Cost(u), known
}
