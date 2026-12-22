package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/translate"
)

// geminiKeyHeader carries the API key in Gemini's format.
const geminiKeyHeader = "X-Goog-Api-Key"

// geminiHeaders are the request headers that Google needs. Others could have
// credentials for another provider, or turn on features that cost more.
var geminiHeaders = []string{"Accept", "User-Agent", "X-Goog-Api-Client"}

// serveGemini handles requests in Gemini's format, which name the model and the
// method in the address. Models that don't accept this format get a translation.
// Orca pays for the others, and forwards the body unchanged except for
// sessionField.
func (s *Server) serveGemini(w http.ResponseWriter, r *http.Request, app keys.App) {
	call := r.PathValue("call")
	// The model's name can have a colon too, as in "z-ai/glm-5.3:free".
	model, method := call, ""
	if i := strings.LastIndex(call, ":"); i >= 0 {
		model, method = call[:i], call[i+1:]
	}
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
	if model == router.BatchModel || model == router.AutoModel || slices.Contains(s.openRouterModels, model) {
		s.serveTranslated(w, r, app, model, method == "streamGenerateContent")
		return
	}
	// This comes first because the model's name could be any text until then, and
	// the next checks log it.
	gemini, ok := prices.GeminiModel(model)
	if !ok {
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("Orca doesn't know the price of %q, so it can't pay for it within a spending limit, other available models: %s", model, s.availableModels(router.AutoModel, router.BatchModel)))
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

// serveTranslated handles a request in Gemini's format for a model that doesn't
// accept it. From here on, it is like any other request in Anthropic's format, so
// the same checks apply.
func (s *Server) serveTranslated(w http.ResponseWriter, r *http.Request, app keys.App, model string, stream bool) {
	body, err := readBody(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	var translated *translate.Gemini
	// Later checks can't find a repeated field, because the translation has only the
	// last one.
	err = checkUniqueFields(json.NewDecoder(bytes.NewReader(body)))
	if err == nil {
		translated, err = translate.FromGemini(body, model, stream)
	}
	if err != nil {
		// The reason can quote the prompt, so only the app gets it.
		s.logger.Warn("Refused a request that can't be translated", "app", app.Name, "model", model)
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	out := r.Clone(r.Context())
	out.URL.Path, out.URL.RawPath, out.URL.RawQuery = "/v1/messages", "", ""
	out.Header = pickHeaders(r.Header, []string{"User-Agent"})
	out.Header.Set("Anthropic-Version", "2023-06-01")
	out.Header.Set("Content-Type", "application/json")
	setBody(out, translated.Body)

	reply := translated.Reply(w)
	req := appRequest{app: app, body: translated.Body, requested: model, translated: true}
	switch model {
	case router.BatchModel:
		s.sendToOllama(reply, out, req)
	case router.AutoModel:
		s.serveAuto(reply, out, req)
	default:
		s.sendToOpenRouter(reply, out, req, model)
	}
	// This isn't deferred, because after a panic the reply is already cut off.
	if err := reply.Finish(); err != nil {
		s.logger.Warn("Reply was cut off", "app", app.Name, "model", model)
		panic(http.ErrAbortHandler) // breaks the connection, so that the app notices
	}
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
