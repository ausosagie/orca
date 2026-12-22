package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

// openRouterHeaders are the request headers that OpenRouter needs. Others could
// have credentials for another provider, or turn on features that cost more.
var openRouterHeaders = []string{"Accept", "Anthropic-Version", "Content-Type", "User-Agent"}

// sendToOpenRouter sends a request to a model that the user has allowed. Orca
// pays for it.
func (s *Server) sendToOpenRouter(w http.ResponseWriter, r *http.Request, req appRequest, model string) {
	if !req.app.AllowCloud {
		s.refuseCloud(w, r, req.app, model)
		return
	}
	if req.app.Name == "" {
		writeError(w, r, http.StatusForbidden, "OpenRouter models need an Orca key, create one with: orca keys create <app name>")
		return
	}
	if s.openRouterKey == "" {
		writeError(w, r, http.StatusForbidden, "Orca has no OpenRouter API key, set OPENROUTER_API_KEY before starting it")
		return
	}
	if !s.checkCanPay(w, r) {
		return
	}
	size, err := checkPaidRequest(req.body)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	rates, err := s.openRouterPrices.Rates(r.Context(), model)
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	if err != nil {
		s.logger.Error("Checking the price of a model", "model", model, "error", err)
		writeError(w, r, http.StatusBadGateway, "could not check the price: "+err.Error())
		return
	}
	body, limit := req.body, defaultOutput(rates, estimatedTokens(req.body))
	if size.output == 0 {
		size.output = limit
	}
	if req.translated && size.output > limit {
		size.output = limit
		body, err = withOutputLimit(body, limit)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}
	body, err = withPriceLimit(body, rates, size.output)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	setBody(r, body)

	proxy := s.newProxy(s.openRouterURL, "openrouter/"+model)
	rewrite := proxy.Rewrite
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		pr.Out.Header = pickHeaders(pr.Out.Header, openRouterHeaders)
		pr.Out.Header.Set("Authorization", "Bearer "+s.openRouterKey)
		pr.Out.URL.RawQuery = "" // it could hold a credential too
	}
	// The output limit covers reasoning with most providers, but not with all.
	outputTokens := size.output + size.reasoning
	s.sendPaid(w, r, proxy, paidRequest{
		app:       req.app.Name,
		requested: req.requested,
		provider:  "openrouter",
		model:     model,
		highest:   rates.Highest(size.input, outputTokens),
		bill:      new(openRouterBill),
	})
}

// pickHeaders returns the headers in h that have one of names.
func pickHeaders(h http.Header, names []string) http.Header {
	picked := make(http.Header)
	for _, name := range names {
		if values := h.Values(name); len(values) > 0 {
			picked[name] = values
		}
	}
	return picked
}

// defaultOutput returns the output limit for a request that has none. It is as
// long as the model allows, but leaves room for the prompt, because OpenRouter
// refuses requests that don't fit in the model's context.
func defaultOutput(rates prices.Rates, promptTokens int) int {
	const least = 1000 // if there is no room for this, OpenRouter should say so
	if rates.Context == 0 {
		return rates.MaxOutput
	}
	return min(rates.MaxOutput, max(least, rates.Context-promptTokens-hiddenTokens))
}

// withPriceLimit returns a copy of a request for OpenRouter that can't cost more
// than Orca calculated. OpenRouter then skips providers with higher prices, and
// the model can't write more than maxOutput tokens.
func withPriceLimit(body []byte, rates prices.Rates, maxOutput int) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	provider := make(map[string]any)
	if raw, ok := fields["provider"]; ok {
		if err := json.Unmarshal(raw, &provider); err != nil {
			return nil, fmt.Errorf("provider: %w", err)
		}
		if provider == nil { // it was null
			provider = make(map[string]any)
		}
		if provider["max_price"] != nil {
			return nil, errors.New("provider: max_price is set by Orca, so requests can't have their own")
		}
	}
	provider["max_price"] = map[string]string{ // OpenRouter's schema wants text
		"prompt":     formatPrice(prices.PerMillion(rates.Prompt)),
		"completion": formatPrice(prices.PerMillion(rates.Output)),
		"request":    formatPrice(rates.Request),
	}
	raw, err := json.Marshal(provider)
	if err != nil {
		return nil, err
	}
	fields["provider"] = raw
	if isMissing(fields["max_tokens"]) && isMissing(fields["max_completion_tokens"]) {
		fields["max_tokens"] = fmt.Append(nil, maxOutput)
	}
	return json.Marshal(fields)
}

func formatPrice(dollars float64) string {
	return strconv.FormatFloat(dollars, 'f', -1, 64)
}

func isMissing(value json.RawMessage) bool {
	return len(value) == 0 || string(value) == "null"
}

// payAnthropic sends a request to Anthropic with Orca's own key.
func (s *Server) payAnthropic(w http.ResponseWriter, r *http.Request, app keys.App, body []byte, model string) {
	if !s.checkCanPay(w, r) {
		return
	}
	claude, ok := prices.ClaudeModel(model)
	if !ok {
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("Orca doesn't know the price of %q, so it can't pay for it within a spending limit", model))
		return
	}
	size, err := checkPaidRequest(body)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if size.output == 0 {
		writeError(w, r, http.StatusBadRequest, "max_tokens is missing")
		return
	}
	r.Header.Set("X-Api-Key", s.anthropicKey)
	// Orca must be able to read the reply. Without this header, Go still
	// asks for compression, and removes it again.
	r.Header.Del("Accept-Encoding")
	s.sendPaid(w, r, s.newProxy(s.anthropicURL, "anthropic"), paidRequest{
		app:       app.Name,
		requested: model,
		provider:  "anthropic",
		model:     model,
		highest:   claude.Rates().Highest(size.input, size.output),
		bill:      &claudeBill{model: claude},
	})
}

// checkCanPay reports whether there is a spending limit. If not, it refuses the
// request, because a lost setting must not mean unlimited spending.
func (s *Server) checkCanPay(w http.ResponseWriter, r *http.Request) bool {
	if s.ledger == nil {
		writeError(w, r, http.StatusForbidden, "Orca only pays for requests within a spending limit, set monthly_limit in orca.yaml")
		return false
	}
	return true
}

// paidRequest describes a request that Orca pays for.
type paidRequest struct {
	app       string
	requested string // the model that the app asked for
	provider  string
	model     string
	highest   float64 // most it can cost, in US dollars
	bill      bill
}

// sendPaid sends a request through proxy if the app can afford it, and records
// what it cost.
func (s *Server) sendPaid(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy, req paidRequest) {
	reservation, err := s.ledger.Reserve(req.app, spending.Dollars(req.highest))
	var limitErr *spending.LimitError
	if errors.As(err, &limitErr) {
		s.logger.Warn("Refused a paid request", "app", req.app, "model", req.model, "reason", err)
		writeError(w, r, http.StatusPaymentRequired, err.Error()+". Lower the output limit, wait for running requests or next month (UTC), or raise the limit in orca.yaml")
		return
	}
	if err != nil {
		s.logger.Error("Recording spending", "error", err)
		writeError(w, r, http.StatusInternalServerError, "Orca could not record its spending, see its log")
		return
	}

	rec := usage.Record{Time: time.Now(), App: req.app, Requested: req.requested, Model: req.model, Provider: req.provider}
	cost := reservation.Amount()
	var connected atomic.Bool // set by the transport, maybe from another goroutine
	m := &meter{bill: req.bill}
	m.done = sync.OnceFunc(func() {
		if m.status == 0 && !connected.Load() {
			cost = s.settle(reservation, req, 0, true) // the request was never sent
			return
		}
		dollars, known := m.cost()
		cost = s.settle(reservation, req, dollars, known)
	})
	// The proxy panics if the app disconnects, so this can't just come last.
	defer func() {
		m.done()
		s.record(rec, m, &cost)
	}()
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
	s.logger.Info("Routing request", "app", req.app, "path", r.URL.Path, "to", req.provider, "model", req.model, "highest_cost", reservation.Amount())
	m.attach(proxy).ServeHTTP(w, r)
}

// settle records what a request cost, and returns the amount that counts. If the
// cost isn't known, such as when the app disconnects halfway, the highest
// possible cost stays recorded.
func (s *Server) settle(reservation *spending.Reservation, req paidRequest, dollars float64, known bool) spending.Amount {
	if !known {
		s.logger.Warn("Cost is unknown, so the highest possible cost counts", "app", req.app, "model", req.model, "cost", reservation.Amount())
		return reservation.Amount()
	}
	cost := spending.Dollars(dollars)
	if cost > reservation.Amount() {
		s.logger.Error("Request cost more than Orca calculated", "app", req.app, "model", req.model, "cost", cost, "highest_cost", reservation.Amount())
	}
	if err := reservation.Settle(cost); err != nil {
		s.logger.Error("Recording spending, so the highest possible cost counts", "app", req.app, "model", req.model, "error", err)
		return reservation.Amount()
	}
	s.logger.Info("Request paid", "app", req.app, "model", req.model, "cost", cost)
	return cost
}

// availableModels lists the models an app can ask for in a message to its user.
func (s *Server) availableModels(others ...string) string {
	return strings.Join(slices.Concat(others, s.openRouterModels), ", ")
}
