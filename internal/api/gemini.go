package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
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

// geminiRequest is a request from an app in Gemini's format.
type geminiRequest struct {
	app       keys.App
	body      []byte
	requested string // the model that the app asked for
	method    string // the end of the address, such as "generateContent"
}

func (r geminiRequest) isStream() bool { return r.method == "streamGenerateContent" }

// serveGemini handles requests in Gemini's format, which name the model and the
// method in the address. Models that don't accept this format get a translation.
func (s *Server) serveGemini(w http.ResponseWriter, r *http.Request, app keys.App) {
	call := r.PathValue("call")
	// The model's name can have a colon too, as in "z-ai/glm-5.3:free".
	model, method := call, ""
	if i := strings.LastIndex(call, ":"); i >= 0 {
		model, method = call[:i], call[i+1:]
	}
	switch method {
	case "generateContent":
	case "streamGenerateContent":
		if r.URL.Query().Get("alt") != "sse" {
			writeError(w, r, http.StatusBadRequest, "streaming is only available with alt=sse in the address")
			return
		}
	default:
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("method %q is not available, only generateContent and streamGenerateContent are", method))
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if isClaudeModel(model) && hasCredential(r.Header) {
		// The app wants this model itself, but Anthropic doesn't take this format.
		writeUnknownModel(w, r, model)
		return
	}
	need, ok := s.readNeed(app, model)
	if !ok {
		writeUnknownModel(w, r, model)
		return
	}
	if (model == anyModel || model == autoModel) && isPlanning(body) {
		need.Tier = max(need.Tier, router.TierHigh)
	}

	req := geminiRequest{app: app, body: body, requested: model, method: method}
	poolReq := poolRequest{app: app, requested: model, need: need, body: body}
	translated, translateErr := translateGemini(req)
	if translateErr == nil {
		poolReq.body = translated.Body // conversations are recognized in this format
	} else {
		// The reason can quote the prompt, so only the app gets it.
		s.logger.Warn("A request can't be translated, so only Google can take it", "app", app.Name, "model", model)
	}
	poolReq.checkFormat = func(provider string) error {
		if provider == router.Gemini {
			return nil
		}
		return translateErr
	}
	poolReq.send = func(w http.ResponseWriter, r *http.Request, m router.Model) {
		if m.Provider == router.Gemini {
			s.sendToGemini(w, r, req, m.Name)
			return
		}
		s.sendTranslated(w, r, req, translated, m)
	}
	s.servePool(w, r, poolReq)
}

// sendToGemini sends a request to one of Google's models, which Orca pays for. It
// forwards the body unchanged except for sessionField.
func (s *Server) sendToGemini(w http.ResponseWriter, r *http.Request, req geminiRequest, model string) {
	// Names in the pool have known prices, but Orca must never pay without one.
	gemini, ok := prices.GeminiModel(model)
	if !ok {
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("Orca doesn't know the price of %q, so it can't pay for it within a spending limit", model))
		return
	}
	if !req.app.AllowCloud {
		s.refuseCloud(w, r, req.app, model)
		return
	}
	if req.app.Name == "" {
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
	size, err := checkGeminiRequest(req.body)
	if err != nil {
		// The reason can quote the prompt, so only the app gets it.
		s.logger.Warn("Refused a request that could add to the cost or isn't valid", "app", req.app.Name, "model", model)
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	body, err := withoutSession(req.body)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	setBody(r, body)
	// The app may have asked for another name.
	r.URL.Path, r.URL.RawPath = "/v1beta/models/"+model+":"+req.method, ""

	proxy := s.newProxy(s.geminiURL, "gemini/"+model)
	rewrite := proxy.Rewrite
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		pr.Out.Header = pickHeaders(pr.Out.Header, geminiHeaders)
		pr.Out.Header.Set(geminiKeyHeader, s.geminiKey)
		pr.Out.Header.Set("Content-Type", "application/json") // the only format that Orca checks
		pr.Out.URL.RawQuery = ""                              // it could hold a credential too
		if req.isStream() {
			pr.Out.URL.RawQuery = "alt=sse"
		}
	}
	s.sendPaid(w, r, proxy, paidRequest{
		app:       req.app.Name,
		requested: req.requested,
		provider:  "gemini",
		model:     model,
		highest:   gemini.Rates().Highest(size.input, size.output),
		bill:      &geminiBill{model: gemini},
	})
}

// translateGemini translates a request for models that don't accept Gemini's format.
func translateGemini(req geminiRequest) (*translate.Gemini, error) {
	// Later checks can't find a repeated field, because the translation has only the
	// last one.
	if err := checkUniqueFields(json.NewDecoder(bytes.NewReader(req.body))); err != nil {
		return nil, err
	}
	return translate.FromGemini(req.body, req.requested, req.isStream())
}

// sendTranslated sends the translation of a request in Gemini's format to a model, and
// translates the reply. It is like any other request in Anthropic's format, so the
// same checks apply.
func (s *Server) sendTranslated(w http.ResponseWriter, r *http.Request, req geminiRequest, translated *translate.Gemini, m router.Model) {
	out := r.Clone(r.Context())
	out.URL.Path, out.URL.RawPath, out.URL.RawQuery = "/v1/messages", "", ""
	out.Header = pickHeaders(r.Header, []string{"User-Agent"})
	out.Header.Set("Anthropic-Version", "2023-06-01")
	out.Header.Set("Content-Type", "application/json")
	setBody(out, translated.Body)

	reply := translated.Reply(w)
	s.sendTo(reply, out, appRequest{app: req.app, body: translated.Body, requested: req.requested, translated: true}, m)
	// This isn't deferred, because after a panic the reply is already cut off.
	if err := reply.Finish(); err != nil {
		s.logger.Warn("Reply was cut off", "app", req.app.Name, "model", req.requested)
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
