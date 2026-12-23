// Package api serves the HTTP endpoints that apps connect to, and forwards each
// request to the model that should answer it.
package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/lmstudio"
	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

const (
	// destinationHeader tells the app which model answered.
	destinationHeader = "X-Orca-Destination"
	// classHeader is Claude Code's label for the kind of request.
	classHeader = "X-Claude-Code-Request-Class"
	// sideClass is the label of small side requests, such as naming a session.
	sideClass = "auxiliary"
	// keyHeader carries an app's Orca key when the app also sends a credential
	// for the provider. movePathKey puts a key from the address here too.
	keyHeader = "X-Orca-Key"

	countTokensPath = "/v1/messages/count_tokens"
)

// HealthPath answers any program on this device with HealthReply, which shows
// that Orca is running.
const (
	HealthPath  = "/orca/health"
	HealthReply = "Orca is running\n"
)

// Options configures a Server. AnthropicURL, Models, Keys and Logger are required,
// along with either OllamaURL or LMStudioURL.
type Options struct {
	AnthropicURL *url.URL
	OllamaURL    *url.URL
	LMStudioURL  *url.URL // uses LM Studio instead of Ollama when set
	Keys         *keys.Store
	Logger       *slog.Logger

	// Models is the pool. Apps can't use any others, except Claude models that they
	// pay for themselves or that AnthropicKey pays for. Each has its own name.
	// Local ones must have the provider whose address is set.
	Models []router.Model
	// Strategy is what matters most when several models can answer. If it is empty, it
	// is router.Economy.
	Strategy router.Strategy
	// Apps has preferences by the name of an app's key.
	Apps map[string]router.Preference

	// NoLocalThinking asks the local program not to let models in the pool think before they
	// answer requests that don't use tools, whatever the app asks for. Some models
	// always think. Otherwise the app or the model decides.
	NoLocalThinking bool

	// AnthropicKey is Orca's own API key. It pays for requests from apps that
	// have an Orca key and send no credential for Anthropic.
	AnthropicKey string

	// OpenRouterKey pays for the models from OpenRouter in Models. If there are any,
	// OpenRouterURL is required.
	OpenRouterURL *url.URL
	OpenRouterKey string

	// GeminiKey pays for the models from Google in Models, which only take requests in
	// Gemini's format. If it is set, GeminiURL is required.
	GeminiURL *url.URL
	GeminiKey string

	// Ledger limits what Orca's own keys may spend. If it is nil, they may not
	// spend anything.
	Ledger *spending.Ledger

	// Usage keeps a record of requests and choices. If it is nil, there is none.
	Usage *usage.Log

	// ForwardClaudeLogin allows requests signed in with a Claude account, and
	// not an API key, to be passed on to Anthropic. The sign-in is never stored
	// or logged.
	ForwardClaudeLogin bool

	// FastModel is a local model that answers Claude Code's side requests,
	// such as naming a session, when it can do so within MaxWait. Claude answers
	// the rest. If FastModel is empty or MaxWait is zero, Claude answers them all.
	// MaxWait also decides whether a local model in Models counts as being in time.
	FastModel string
	MaxWait   time.Duration
}

// Server is an http.Handler that routes requests to models. It is safe for
// concurrent use.
type Server struct {
	mux          *http.ServeMux
	anthropic    *httputil.ReverseProxy
	localURL     *url.URL
	localBackend localBackend
	// localProvider is router.Ollama or router.LMStudio.
	localProvider string
	keys          *keys.Store
	anthropicURL  *url.URL
	anthropicKey  string
	forwardLogin  bool
	logger        *slog.Logger
	usage         *usage.Log // nil if nothing is recorded

	pool       []router.Model
	local      map[string]*localModel // the ones in pool, by name
	strategy   router.Strategy
	apps       map[string]router.Preference
	noThinking bool // applies to local, for requests that don't use tools

	openRouterURL    *url.URL
	openRouterKey    string
	openRouterPrices *prices.OpenRouter // nil if there are no such models
	ledger           *spending.Ledger   // nil if Orca may not spend anything
	geminiURL        *url.URL
	geminiKey        string

	measuring     sync.RWMutex // locked while a model in local is measured
	maxWait       time.Duration
	conversations conversations // that leave the choice of model to Orca

	fast          *fastModel   // nil if side requests always go to Claude
	localRequests atomic.Int32 // requests that local models are working on
}

// New returns a Server configured by opts.
func New(opts Options) *Server {
	localURL := opts.OllamaURL
	localProvider := router.Ollama
	var backend localBackend
	if opts.LMStudioURL != nil {
		localURL = opts.LMStudioURL
		localProvider = router.LMStudio
		backend = lmstudioBackend{client: lmstudio.New(opts.LMStudioURL)}
	} else {
		backend = ollamaBackend{client: ollama.New(opts.OllamaURL)}
	}
	s := &Server{
		mux:           http.NewServeMux(),
		localURL:      localURL,
		localBackend:  backend,
		localProvider: localProvider,
		keys:          opts.Keys,
		anthropicURL:  opts.AnthropicURL,
		anthropicKey:  opts.AnthropicKey,
		forwardLogin:  opts.ForwardClaudeLogin,
		logger:        opts.Logger,
		usage:         opts.Usage,

		pool:       opts.Models,
		local:      make(map[string]*localModel),
		strategy:   opts.Strategy,
		apps:       opts.Apps,
		noThinking: opts.NoLocalThinking,
		maxWait:    opts.MaxWait,

		openRouterURL: opts.OpenRouterURL,
		openRouterKey: opts.OpenRouterKey,
		ledger:        opts.Ledger,
		geminiURL:     opts.GeminiURL,
		geminiKey:     opts.GeminiKey,
	}
	for _, m := range opts.Models {
		switch m.Provider {
		case router.Ollama, router.LMStudio:
			s.local[m.Name] = &localModel{name: m.Name, backend: s.localBackend}
		case router.OpenRouter:
			if s.openRouterPrices == nil {
				s.openRouterPrices = prices.NewOpenRouter(opts.OpenRouterURL)
			}
		}
	}
	s.anthropic = s.newProxy(opts.AnthropicURL, "anthropic")

	if opts.FastModel != "" {
		s.fast = &fastModel{
			localModel: localModel{name: opts.FastModel, backend: s.localBackend},
			maxWait:    opts.MaxWait,
			url:        localURL.JoinPath("/v1/messages"),
		}
	}

	s.mux.HandleFunc("POST /v1/messages", s.identified(s.serveMessages))
	s.mux.HandleFunc("POST "+countTokensPath, s.identified(s.serveCountTokens))
	s.mux.HandleFunc("POST /v1/chat/completions", s.identified(s.serveChatCompletions))
	s.mux.HandleFunc("POST /v1beta/models/{call...}", s.identified(s.serveGemini))
	s.mux.HandleFunc("GET /v1/models", s.identified(serveModels))
	s.mux.HandleFunc("GET "+HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, HealthReply) // fails only if nobody is waiting for it
	})
	return s
}

// MeasureLocalModels times the fast model, if there is one, which can take several
// seconds. The Server works before and during the call, but doesn't use the fast
// model until it succeeds. Models in the pool are timed when a choice first needs it.
func (s *Server) MeasureLocalModels(ctx context.Context) error {
	if s.fast == nil {
		return nil
	}
	s.localRequests.Add(1) // or another model could be timed together with it
	defer s.localRequests.Add(-1)
	return s.fast.measure(ctx)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = movePathKey(r)
	if err := checkSender(r); err != nil {
		s.logger.Warn("Refused a request", "reason", err)
		writeError(w, r, http.StatusForbidden, err.Error())
		return
	}
	s.mux.ServeHTTP(w, r)
}

// movePathKey returns r with an Orca key at the start of its path moved to
// keyHeader, as in "/key/orca_.../v1/messages". Some apps have no setting for a
// key, but let the user change the address. The key must not stay in the path,
// which is logged. A key in the path replaces one in a header.
func movePathKey(r *http.Request) *http.Request {
	// The mux redirects a path with extra slashes, which are easy to add by
	// mistake. That would lose the key, or make the app send it on in a Referer.
	rest, ok := strings.CutPrefix(path.Clean(r.URL.Path), "/key/"+keys.Prefix)
	if !ok {
		return r
	}
	key, endpoint, _ := strings.Cut(rest, "/")
	moved := r.Clone(r.Context())
	moved.URL.Path, moved.URL.RawPath = "/"+endpoint, ""
	moved.RequestURI = moved.URL.RequestURI()
	moved.Header.Set(keyHeader, keys.Prefix+key)
	return moved
}

// identified returns a handler that finds out which app sent a request before
// passing it to next. It refuses requests with an unknown key.
func (s *Server) identified(next func(http.ResponseWriter, *http.Request, keys.App)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		app, err := s.keys.Identify(takeKey(r.Header))
		if errors.Is(err, keys.ErrUnknownKey) {
			writeError(w, r, http.StatusUnauthorized, "missing or unknown Orca key, create one with: orca keys create <app name>")
			return
		}
		if err != nil {
			s.logger.Error("Checking an app key", "error", err)
			writeError(w, r, http.StatusInternalServerError, "Orca could not check its app keys, see its log")
			return
		}
		next(w, r, app)
	}
}

// appRequest is a request from an app that Orca may change before sending it on.
type appRequest struct {
	app       keys.App
	body      []byte
	requested string // the model that the app asked for
	// translated says that the app uses another API format. Its output limit is
	// then meant for another model, so Orca can lower it.
	translated bool
}

// serveMessages handles requests in Anthropic's format.
func (s *Server) serveMessages(w http.ResponseWriter, r *http.Request, app keys.App) {
	body, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !s.wantsClaude(r.Header, app, model) {
		s.serveFromPool(w, r, appRequest{app: app, body: body, requested: model})
		return
	}
	if !app.AllowCloud {
		s.refuseCloud(w, r, app, model)
		return
	}
	if s.answerFast(w, r, app, body, model) {
		return
	}
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	s.sendToAnthropic(w, r, app, body, model)
}

// serveFromPool handles a request in Anthropic's or OpenAI's format that leaves the
// choice of model to Orca.
func (s *Server) serveFromPool(w http.ResponseWriter, r *http.Request, req appRequest) {
	need, ok := s.readNeed(req.app, req.requested)
	if !ok {
		writeUnknownModel(w, r, req.requested)
		return
	}
	s.servePool(w, r, poolRequest{
		app:       req.app,
		requested: req.requested,
		need:      need,
		body:      req.body,
		checkFormat: func(provider string) error {
			if provider == router.Gemini {
				return errors.New("Google's own API only takes requests in Gemini's format")
			}
			return nil
		},
		send: func(w http.ResponseWriter, r *http.Request, m router.Model) { s.sendTo(w, r, req, m) },
	})
}

func writeUnknownModel(w http.ResponseWriter, r *http.Request, model string) {
	writeError(w, r, http.StatusBadRequest, fmt.Sprintf("unknown model %q, available: %s", model, strings.Join(offeredModels, ", ")))
}

// serveModels lists the names that apps can ask for. The reply has the fields of both
// OpenAI's and Anthropic's format.
func serveModels(w http.ResponseWriter, _ *http.Request, _ keys.App) {
	type model struct {
		ID          string    `json:"id"`
		Object      string    `json:"object"`
		Type        string    `json:"type"`
		DisplayName string    `json:"display_name"`
		OwnedBy     string    `json:"owned_by"`
		Created     int64     `json:"created"`
		CreatedAt   time.Time `json:"created_at"`
	}
	reply := struct {
		Object  string  `json:"object"`
		Data    []model `json:"data"`
		HasMore bool    `json:"has_more"`
		FirstID string  `json:"first_id"`
		LastID  string  `json:"last_id"`
	}{Object: "list", FirstID: offeredModels[0], LastID: offeredModels[len(offeredModels)-1]}
	for _, name := range offeredModels {
		// The names have no date, and both formats use this one for that.
		reply.Data = append(reply.Data, model{ID: name, Object: "model", Type: "model", DisplayName: name, OwnedBy: "orca", CreatedAt: time.Unix(0, 0).UTC()})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply) // fails only if the app has gone
}

// serveCountTokens handles token counting in Anthropic's format. Only prompts
// for Claude may reach Anthropic, even to be counted.
func (s *Server) serveCountTokens(w http.ResponseWriter, r *http.Request, app keys.App) {
	body, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !s.wantsClaude(r.Header, app, model) {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("token counting is not available for %q, only for Claude models with a credential for Anthropic", model))
		return
	}
	if !app.AllowCloud {
		s.refuseCloud(w, r, app, model)
		return
	}
	s.sendToAnthropic(w, r, app, body, model)
}

// serveChatCompletions handles requests in OpenAI's format.
func (s *Server) serveChatCompletions(w http.ResponseWriter, r *http.Request, app keys.App) {
	body, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if isClaudeModel(model) && hasCredential(r.Header) {
		// The app wants this model itself, but Anthropic doesn't take this format.
		writeUnknownModel(w, r, model)
		return
	}
	s.serveFromPool(w, r, appRequest{app: app, body: body, requested: model})
}

// answerFast answers a small side request with the local model. It reports
// false, without replying, if Claude should answer instead.
func (s *Server) answerFast(w http.ResponseWriter, r *http.Request, app keys.App, body []byte, model string) bool {
	if s.fast == nil || r.Header.Get(classHeader) != sideClass {
		return false
	}

	busy := s.localRequests.Add(1) > 1
	defer s.localRequests.Add(-1)
	start := time.Now()
	reply, err := s.fast.answer(r.Context(), body, busy)
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		s.logger.Info("Local model skipped", "class", sideClass, "model", s.fast.name, "reason", err, "after", elapsed)
		return false
	}
	s.logger.Info("Request answered", "class", sideClass, "by", s.localProvider, "model", s.fast.name, "took", elapsed)
	defer s.record(usage.Record{Time: start, App: app.Name, Requested: model, Model: s.fast.name, Provider: s.localProvider}, meterReply(reply), nil)
	w.Header().Set("Content-Type", reply.contentType)
	w.Header().Set(destinationHeader, s.localProvider+"/"+s.fast.name)
	if _, err := w.Write(reply.body); err != nil {
		s.logger.Info("App disconnected before the reply was sent", "error", err)
	}
	return true
}

// refuseCloud tells a local-only app that it can't use a cloud model. It is also
// logged, because apps often report it as a problem with signing in.
func (s *Server) refuseCloud(w http.ResponseWriter, r *http.Request, app keys.App, model string) {
	s.logger.Warn("Refused a cloud model", "app", app.Name, "model", model, "reason", "app is local-only")
	message := fmt.Sprintf("app %q is local-only and %q is a cloud model", app.Name, model)
	// Local-only apps can't use LM Studio either, so don't suggest its models.
	if s.localProvider != router.LMStudio {
		message += ", available: " + strings.Join(offeredModels, ", ")
	}
	writeError(w, r, http.StatusForbidden, message)
}

// sendToAnthropic forwards a request as received, except that Orca's own API key
// is added if the app has an Orca key and sent no other credential.
func (s *Server) sendToAnthropic(w http.ResponseWriter, r *http.Request, app keys.App, body []byte, model string) {
	if usesClaudeLogin(r.Header) && !s.forwardLogin {
		writeError(w, r, http.StatusForbidden, "this request is signed in with a Claude account, start Orca with -forward_claude_login to allow that")
		return
	}
	if hasOtherKey(r.Header) {
		writeError(w, r, http.StatusForbidden, "this request has a key for OpenRouter or Google, which can't go to Anthropic, remove it or choose another model")
		return
	}
	if app.Name != "" && !hasCredential(r.Header) {
		if s.anthropicKey == "" {
			writeError(w, r, http.StatusForbidden, "Orca has no Anthropic API key, set ANTHROPIC_API_KEY before starting it")
			return
		}
		if r.URL.Path != countTokensPath { // counting is free
			s.payAnthropic(w, r, app, body, model)
			return
		}
		r.Header.Set("X-Api-Key", s.anthropicKey)
	}
	s.logger.Info("Routing request", "app", app.Name, "path", r.URL.Path, "to", "anthropic", "class", r.Header.Get(classHeader))
	if r.URL.Path == countTokensPath {
		s.anthropic.ServeHTTP(w, r) // nothing to record, no model answers it
		return
	}
	// Without this header, Go asks for compression that it can remove again, so
	// that Orca can read how many tokens the reply took.
	r.Header.Del("Accept-Encoding")
	s.forward(w, r, s.anthropic, usage.Record{App: app.Name, Requested: model, Model: model, Provider: "anthropic"})
}

// sendToLocal sends a request to a local model, after checking that the whole prompt
// fits. Ollama would otherwise cut it short without saying so. LM Studio may run models
// on another device, so local-only apps can't use it.
func (s *Server) sendToLocal(w http.ResponseWriter, r *http.Request, req appRequest, model *localModel) {
	if s.localProvider == router.LMStudio && !req.app.AllowCloud {
		s.logger.Warn("Refused a local model on LM Studio", "app", req.app.Name, "model", model.name, "reason", "LM Studio may run models on another device")
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("app %q is local-only, and LM Studio may run %q on another device, use Ollama for this app", req.app.Name, model.name))
		return
	}
	s.localRequests.Add(1)
	defer s.localRequests.Add(-1)
	// Measuring unloads the model on Ollama, so wait for it to end. It can't
	// start again while this request counts.
	s.measuring.RLock()
	s.measuring.RUnlock()

	info, err := model.backend.ContextLength(r.Context(), model.name)
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	if err != nil {
		s.logger.Error("Checking the local model", "error", err)
		writeError(w, r, http.StatusBadGateway, "local model unavailable: "+unavailableText(s.localProvider, err))
		return
	}
	if err := checkLocalRequest(req.body); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	promptTokens := estimatedTokens(req.body)
	maxTokens := router.LocalModel{ContextTokens: info.contextTokens}.MaxPromptTokens()
	if promptTokens > maxTokens {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("prompt is too long: about %d tokens > %d maximum", promptTokens, maxTokens))
		return
	}

	body, err := withModel(req.body, cmp.Or(info.id, model.name))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if req.translated {
		body, err = withOutputLimit(body, info.contextTokens-promptTokens)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}
	// Without thinking, some models leave stray markers in their reply after using
	// a tool, as in "thought\n<channel|>Done".
	if s.noThinking && !usesTools(body) {
		body, err = withoutThinking(body)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}
	setBody(r, body)
	s.logger.Info("Routing request", "app", req.app.Name, "path", r.URL.Path, "to", s.localProvider, "model", model.name, "estimated_tokens", promptTokens)
	r.Header.Del("Accept-Encoding") // so that Orca can read the reply
	// Local programs never need the app's credentials, so they stop here.
	proxy := s.newProxy(s.localURL, s.localProvider+"/"+model.name, "Authorization", "X-Api-Key", "Cookie")
	s.forward(w, r, proxy, usage.Record{App: req.app.Name, Requested: req.requested, Model: model.name, Provider: s.localProvider})
}

// newProxy returns a proxy that forwards requests to target, leaving out the
// named request headers. ReverseProxy passes streamed replies on immediately.
func (s *Server) newProxy(target *url.URL, destination string, withoutHeaders ...string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: promptTransport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Trailer = nil // headers sent after the body, which takeKey doesn't check
			for _, name := range withoutHeaders {
				pr.Out.Header.Del(name)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// An app that follows a redirect would send its prompt and Orca key
			// to an address that Orca hasn't checked.
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return errRedirect
			}
			resp.Header.Set(destinationHeader, destination)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the app disconnected, so nobody is waiting for a reply
			}
			s.logger.Error("Forwarding request", "to", destination, "error", describe(err))
			writeError(w, r, http.StatusBadGateway, "could not reach "+destination)
		},
		ErrorLog: log.New(brokenReplyLog{s.logger, destination}, "", 0),
	}
}

// promptTransport carries prompts. Orca's own questions to the same servers use other
// connections, so that text left over from a reply can't be taken for an answer.
var promptTransport = http.DefaultTransport.(*http.Transport).Clone()

var errRedirect = errors.New("unexpected redirect")

// describe says what went wrong with a request to a provider or a local program. Go's
// own error can quote the reply, and a broken server may repeat the prompt in it, so
// that text must not get into the log.
func describe(err error) string {
	var timeout interface{ Timeout() bool }
	var network *net.OpError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errRedirect):
		return errRedirect.Error()
	case errors.Is(err, context.Canceled):
		return "the app disconnected"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "it took too long"
	case errors.As(err, &network):
		return network.Error()
	case errors.As(err, &certificate):
		return "its certificate is not valid"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "the connection closed early"
	default:
		return "the connection failed, or the reply is not valid HTTP"
	}
}

// brokenReplyLog receives what ReverseProxy logs, which is only about replies that
// break off. It leaves out the text for the same reason as describe.
type brokenReplyLog struct {
	logger      *slog.Logger
	destination string
}

// Write implements io.Writer.
func (b brokenReplyLog) Write(p []byte) (int, error) {
	b.logger.Warn("A reply broke off", "from", b.destination)
	return len(p), nil
}

// takeKey returns the Orca key in h, or "" if there is none. Apps can send it in
// keyHeader or in place of the provider's credential. It is removed from all of
// those headers, so that it isn't passed on to a provider.
func takeKey(h http.Header) string {
	key := h.Get(keyHeader)
	h.Del(keyHeader)
	for _, name := range []string{"X-Api-Key", "Authorization", geminiKeyHeader} {
		// The key can follow a word such as "Bearer" and any amount of space.
		value := strings.Join(h.Values(name), " ")
		start := strings.Index(value, keys.Prefix)
		if start < 0 {
			continue
		}
		if key == "" {
			key = strings.TrimSpace(value[start:])
		}
		h.Del(name)
	}
	// The app's address can have a key in it, and then so can this header.
	if strings.Contains(strings.Join(h.Values("Referer"), " "), keys.Prefix) {
		h.Del("Referer")
	}
	h.Del(geminiKeyHeader) // Orca only uses its own, and no other provider may see it
	return key
}

// hasValue reports whether h has a value for name. Unlike Get, it looks past an
// empty first value.
func hasValue(h http.Header, name string) bool {
	return strings.Join(h.Values(name), "") != ""
}

// readRequest returns a request's body and the model it asks for. The body can
// still be forwarded afterwards.
func readRequest(r *http.Request) (body []byte, model string, err error) {
	body, err = readBody(r)
	if err != nil {
		return nil, "", err
	}
	// Decoding into a struct would also accept "Model", which providers may read
	// differently from Orca. Map keys must match exactly.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", fmt.Errorf("request body is not a valid JSON object: %w", err)
	}
	if err := json.Unmarshal(fields["model"], &model); err != nil || model == "" {
		return nil, "", errors.New("request does not name a model")
	}
	return body, model, nil
}

// readBody returns a request's body, which can still be forwarded afterwards.
func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	setBody(r, body)
	return body, nil
}

func setBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
}

// withModel returns a copy of a JSON request body that asks for another model.
// Every other field keeps its value.
func withModel(body []byte, model string) ([]byte, error) {
	return withFields(body, map[string]any{"model": model})
}

// withOutputLimit returns a copy of a request in Anthropic's format whose output
// limit is at most limit.
func withOutputLimit(body []byte, limit int) ([]byte, error) {
	var request struct {
		MaxTokens *int `json:"max_tokens"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	if request.MaxTokens != nil && *request.MaxTokens <= limit {
		return body, nil
	}
	return withFields(body, map[string]any{"max_tokens": limit})
}

// withoutThinking returns a copy of a JSON request body, in either API format,
// that tells Ollama not to let the model think first. Models that can't think
// accept it too.
func withoutThinking(body []byte) ([]byte, error) {
	return withFields(body, map[string]any{
		"thinking":         map[string]string{"type": "disabled"}, // Anthropic's format
		"reasoning_effort": "none",                                // OpenAI's format
		// Ollama also reads this one in OpenAI's format, and prefers it to
		// reasoning_effort.
		"reasoning": map[string]string{"effort": "none"},
	})
}

// withFields returns a copy of a JSON object with some fields set to new values.
// Every other field keeps its value.
func withFields(body []byte, values map[string]any) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for name, value := range values {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		// Ollama ignores case in field names, so "Model" could override "model".
		for field := range fields {
			if strings.EqualFold(field, name) {
				delete(fields, field)
			}
		}
		fields[name] = raw
	}
	return encodeFields(fields)
}

// encodeFields returns a JSON object with these fields.
func encodeFields(fields map[string]json.RawMessage) ([]byte, error) {
	// Escaping characters such as < would make the request look larger, so paying
	// for it would set aside too much.
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(fields); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

// isClaudeModel reports whether Anthropic serves a model. Orca refuses names it
// doesn't recognize, so that a mistyped local model never sends a private prompt
// to the cloud. Colons and slashes appear only in the names of Ollama models,
// such as "claude-style:8b".
func isClaudeModel(model string) bool {
	return claudeModel.MatchString(model) && !strings.Contains(model, keys.Prefix)
}

// claudeModel leaves no room for other text, because model names are logged and
// recorded. A key that ended up in one must not be. Square brackets are for variants such as "[1m]".
var claudeModel = regexp.MustCompile(`^claude-[a-zA-Z0-9._\[\]-]{1,100}$`)

// usesClaudeLogin reports whether a request is signed in with a Claude account.
// Those requests carry an OAuth beta value, and a token that starts differently
// from an API key.
func usesClaudeLogin(h http.Header) bool {
	if strings.Contains(credentials(h), "sk-ant-oat") {
		return true
	}
	return hasValue(h, "Authorization") && strings.Contains(strings.Join(h.Values("Anthropic-Beta"), ","), "oauth")
}

// hasOtherKey reports whether a request has a key that belongs to OpenRouter or
// Google. Google also has keys that start differently, which look like any text.
func hasOtherKey(h http.Header) bool {
	c := credentials(h)
	return strings.Contains(c, "sk-or-") || slices.ContainsFunc(strings.Fields(c), func(word string) bool {
		// Another key could have these letters further on by chance.
		return strings.HasPrefix(word, "AIza")
	})
}

// credentials returns everything in the headers that carry a provider's
// credential.
func credentials(h http.Header) string {
	return strings.Join(slices.Concat(h.Values("Authorization"), h.Values("X-Api-Key")), " ")
}

// checkSender returns an error if a web page could have sent a request. Any site
// the user visits can make their browser send requests to this device, either
// openly or by giving its own name this device's address.
func checkSender(r *http.Request) error {
	if !IsThisDevice((&url.URL{Host: r.Host}).Hostname()) {
		return fmt.Errorf("address %q is not allowed, connect to Orca at localhost or 127.0.0.1", r.Host)
	}
	for _, origin := range r.Header.Values("Origin") {
		u, err := url.Parse(origin)
		if err != nil || !IsThisDevice(u.Hostname()) {
			return fmt.Errorf("requests from web pages are not allowed, and this one has the origin %q", origin)
		}
	}
	return nil
}

// IsThisDevice reports whether a host name or IP address always means the device
// that Orca runs on.
func IsThisDevice(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
