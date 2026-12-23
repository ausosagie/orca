package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/usage"
)

// poolRequest is a request that leaves the choice of model to Orca.
type poolRequest struct {
	app       keys.App
	requested string // the name that the app asked for
	need      router.Need
	body      []byte // in any format, to estimate its size and find its conversation
	// checkFormat returns an error if a provider can't take the request in its API
	// format, even after a translation. The app gets the error if it is in the way.
	checkFormat func(provider string) error
	// send sends the request to one model, which passed all checks.
	send func(http.ResponseWriter, *http.Request, router.Model)
}

// servePool picks models for a request, and tries them in order until one replies.
func (s *Server) servePool(w http.ResponseWriter, r *http.Request, req poolRequest) {
	start := time.Now()
	req.need.Tokens = estimatedTokens(req.body)
	usable, rejected := router.Rank(req.need, s.options(r.Context(), req))
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	reason, remember := s.stayPut(r.Header, req, usable)
	choice := usage.Choice{
		Time:      start,
		App:       req.app.Name,
		Requested: req.requested,
		Tier:      req.need.Tier.String(),
		Strategy:  string(req.need.Strategy),
		Tokens:    req.need.Tokens,
		Reason:    reason,
	}
	for _, o := range usable {
		choice.Models = append(choice.Models, consideredModel(o, unusedReason(req.need, o)))
	}
	for _, o := range rejected {
		choice.Models = append(choice.Models, consideredModel(o, o.Obstacle.String()))
	}
	// Passing on a reply panics if the app disconnects, so this can't just come last.
	defer func() { s.recordChoice(choice) }()

	if len(usable) == 0 {
		s.refuse(w, r, req, rejected)
		return
	}
	s.logger.Info("Choosing a model", "app", req.app.Name, "tier", req.need.Tier, "strategy", req.need.Strategy, "first", usable[0].Model, "reason", reason, "others", len(usable)-1)
	if usable[0].IsLocal() {
		// Measuring now could unload the model that is about to answer.
		defer s.measureFor(r.Context(), req.need, usable)
	} else {
		s.measureFor(r.Context(), req.need, usable)
	}
	for i, o := range usable {
		choice.Models[i].Result = "stopped before the reply ended" // unless the next line returns
		status := s.try(w, r, req, o.Model, i == len(usable)-1)
		switch {
		case status == 0:
			return // the app disconnected
		case status < 400:
			choice.Models[i].Result, choice.Models[i].Answered = "answered", true
			if i > 0 && o.StartsInTime(req.need) {
				// Going back would mean reading everything again. A slow model is only
				// good enough for as long as the others fail.
				remember(o.Model)
			}
			return
		}
		choice.Models[i].Result = fmt.Sprintf("failed with status %d", status)
		if r.Context().Err() != nil {
			return
		}
		if i < len(usable)-1 {
			s.logger.Warn("Model failed, so another one gets the request", "model", o.Model, "status", status)
		}
	}
}

func consideredModel(o router.Option, result string) usage.Considered {
	return usage.Considered{Model: o.Name, Provider: o.Provider, Tier: o.Tier.String(), Result: result}
}

// unusedReason says why a model that may answer isn't used, unless one before it fails.
func unusedReason(need router.Need, o router.Option) string {
	if o.IsLocal() {
		if err := o.Local.CheckWait(need.Tokens, need.MaxWait); err != nil && need.Strategy != router.Local {
			return "not needed: " + err.Error()
		}
	}
	return "not needed"
}

func (s *Server) recordChoice(c usage.Choice) {
	if s.usage == nil {
		return
	}
	if err := s.usage.AddChoice(c); err != nil {
		s.logger.Error("Recording a choice", "error", err)
	}
}

// optionsTimeout limits the time to find out about models before a choice.
const optionsTimeout = 2 * time.Second

// options returns every model in the pool with what is known about it. It asks local
// programs and OpenRouter only about models that could answer the request.
func (s *Server) options(ctx context.Context, req poolRequest) []router.Option {
	ctx, cancel := context.WithTimeout(ctx, optionsTimeout)
	defer cancel()
	options := make([]router.Option, len(s.pool))
	for i, m := range s.pool {
		o := router.Option{Model: m, Obstacle: req.need.Check(m)}
		if o.Obstacle == router.NoObstacle {
			o.Obstacle = s.checkAccess(req, m.Provider)
		}
		options[i] = o
	}

	busy := s.localRequests.Load() > 0
	localInTime := false
	var slow []int // local models whose program didn't answer in time
	for i := range options {
		o := &options[i]
		if o.Obstacle != router.NoObstacle || !o.IsLocal() {
			continue
		}
		state, _, err := s.local[o.Name].state(ctx, busy)
		if err != nil {
			s.logger.Warn("Checking a local model", "model", o.Name, "error", err)
			o.Obstacle, o.Err = router.Unavailable, err
			if errors.Is(err, context.DeadlineExceeded) {
				slow = append(slow, i)
			}
		}
		o.Local = state
		localInTime = localInTime || err == nil && state.CheckWait(req.need.Tokens, req.need.MaxWait) == nil
	}

	if localInTime && req.need.Strategy != router.Quality {
		// A local model comes first whatever the prices are. They only put the others in
		// order, so use the ones that are known already.
		cancel()
	}
	for i := range options {
		o := &options[i]
		if o.Obstacle != router.NoObstacle || o.IsLocal() {
			continue
		}
		rates, err := s.rates(ctx, o.Model)
		switch {
		case errors.Is(err, prices.ErrLookup): // whoever sends the request asks again
		case err != nil:
			s.logger.Warn("Checking the price of a model", "model", o.Name, "error", err)
			o.Obstacle = router.NoPrice
		default:
			o.Cost, o.CostKnown = rates.Likely(req.need.Tokens), true
			o.ContextTokens = rates.Context
		}
	}

	if !slices.ContainsFunc(options, func(o router.Option) bool {
		return o.Obstacle == router.NoObstacle && o.Fits(req.need)
	}) {
		// Nothing else can answer, so a slow answer is worth waiting for.
		for _, i := range slow {
			options[i].Obstacle, options[i].Err = router.NoObstacle, nil
		}
	}
	return options
}

// checkAccess returns the obstacle that keeps an app's request from a provider, if
// there is one.
func (s *Server) checkAccess(req poolRequest, provider string) router.Obstacle {
	if provider != router.Ollama && provider != router.LMStudio {
		key := s.openRouterKey
		if provider == router.Gemini {
			key = s.geminiKey
		}
		switch {
		case req.app.Name == "":
			return router.NoAppKey
		case key == "":
			return router.NoProviderKey
		case s.ledger == nil:
			return router.NoLimit
		}
	}
	if err := req.checkFormat(provider); err != nil {
		return router.WrongFormat
	}
	return router.NoObstacle
}

// rates returns the highest prices of a cloud model.
func (s *Server) rates(ctx context.Context, m router.Model) (prices.Rates, error) {
	if m.Provider == router.OpenRouter {
		return s.openRouterPrices.Rates(ctx, m.Name)
	}
	gemini, ok := prices.GeminiModel(m.Name)
	if !ok {
		return prices.Rates{}, fmt.Errorf("Orca doesn't know the price of %q", m.Name)
	}
	return gemini.Rates(), nil
}

// stayPut moves the model that a conversation used before to the front of usable, if
// it is there. Another one would have to read the whole conversation again. It returns
// why the first model is first, and a function to call if another one gives the reply.
func (s *Server) stayPut(h http.Header, req poolRequest, usable []router.Option) (reason string, remember func(router.Model)) {
	dontRemember := func(router.Model) {}
	if len(usable) == 0 {
		return "no model can answer", dontRemember
	}
	contenders := router.Contenders(req.need, usable)
	reason = firstReason(req.need, usable, contenders)
	id, continues, ok := conversationID(h, req.app.Name, req.body)
	if !ok {
		return reason, dontRemember
	}
	key := conversationKey{id: id, tier: req.need.Tier}
	remember = func(m router.Model) { s.conversations.set(key, m) }
	if continues {
		if earlier, found := s.conversations.get(key); found {
			i := slices.IndexFunc(usable, func(o router.Option) bool { return o.Model == earlier })
			if i >= 0 {
				o := usable[i]
				copy(usable[1:i+1], usable[:i])
				usable[0] = o
				return "the conversation stays with its model", remember
			}
		}
	}
	// The next request may find a better model, once more is known. Nothing more will be
	// known soon about a local model that couldn't be measured.
	if slices.ContainsFunc(contenders, func(o router.Option) bool {
		return !o.IsLocal() || s.local[o.Name].needsMeasuring(o.Local.LoadTimeUnknown)
	}) {
		return reason, dontRemember
	}
	remember(usable[0].Model)
	return reason, remember
}

// firstReason says why the first of the ranked models is first.
func firstReason(need router.Need, usable, contenders []router.Option) string {
	switch {
	case len(usable) == 1:
		return "it is the only model that can answer"
	case slices.ContainsFunc(contenders, func(o router.Option) bool { return !o.IsLocal() }):
		return "it seems best, but some prices are not known yet"
	case need.Strategy == router.Local && usable[0].IsLocal():
		return "local models come first"
	case need.Strategy == router.Quality:
		return "it has the highest tier"
	case usable[0].IsLocal():
		return "a local model costs nothing"
	default:
		return "it is the cheapest that can start in time"
	}
}

// measureFor times a local model whose speed would have mattered for a choice, in the
// background, unless a local model is in use. It takes at most two minutes. It isn't
// done when Orca starts, because the model can take up a lot of memory.
func (s *Server) measureFor(ctx context.Context, need router.Need, usable []router.Option) {
	contenders := router.Contenders(need, usable)
	if len(contenders) == 0 || !s.measuring.TryLock() {
		return
	}
	l := s.nextToMeasure(contenders)
	if l == nil || !s.localRequests.CompareAndSwap(0, 1) {
		s.measuring.Unlock()
		return
	}
	go func() {
		defer s.measuring.Unlock()
		defer s.localRequests.Add(-1)
		// Later requests need the result too, so this outlives the request.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if err := l.measure(ctx); err != nil {
			s.logger.Error("Could not measure a local model, so it counts as too slow", "model", l.name, "error", err)
		}
	}()
}

// nextToMeasure returns the first local model whose speed should be measured now, or
// nil. The caller holds s.measuring.
func (s *Server) nextToMeasure(contenders []router.Option) *localModel {
	for _, o := range contenders {
		if !o.IsLocal() {
			continue
		}
		l := s.local[o.Name]
		if l.isMeasured(o.Local.LoadTimeUnknown) {
			// Another request had it measured since this choice was made. The result can
			// make the other models unnecessary.
			return nil
		}
		if l.needsMeasuring(o.Local.LoadTimeUnknown) {
			return l
		}
	}
	return nil
}

// refuse tells an app that no model can answer its request. The reason is the one of
// the model that came closest. It doesn't name any models, because apps have no use
// for them.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, req poolRequest, rejected []router.Option) {
	closest := rejected[0]
	for _, o := range rejected {
		if o.Obstacle > closest.Obstacle {
			closest = o
		}
	}
	if s.localProvider == router.LMStudio && !req.app.AllowCloud {
		closest.Obstacle = router.MayLeave // whatever tier the app asks for
	}
	tier := req.need.Tier
	advice := "change models or apps in orca.yaml"
	// Asking for less must not send a request to the cloud that would have
	// stayed out of it.
	if tier > router.TierLow && (!req.need.NoCloud || !req.app.AllowCloud) {
		advice = "ask for a lower one such as orca/low, or " + advice
	}
	status, message := http.StatusForbidden, ""
	switch closest.Obstacle {
	case router.BelowTier:
		status = http.StatusBadRequest
		message = fmt.Sprintf("Orca has no model of tier %s or better, %s", tier, advice)
	case router.NotLocal:
		if !req.app.AllowCloud {
			message = fmt.Sprintf("app %q is local-only and must stay on this device, which has no model of tier %s or better, %s", req.app.Name, tier, advice)
		} else {
			message = fmt.Sprintf("this request must not go to the cloud, and there is no local model of tier %s or better, %s", tier, advice)
		}
	case router.MayLeave:
		message = fmt.Sprintf("app %q is local-only, and LM Studio may run models on another device, use Ollama for this app", req.app.Name)
	case router.NoAppKey:
		message = "cloud models need an Orca key, create one with: orca keys create <app name>"
	case router.NoProviderKey:
		message = fmt.Sprintf("Orca has no API key for its models of tier %s or better, set OPENROUTER_API_KEY or GEMINI_API_KEY before starting it", tier)
	case router.NoLimit:
		message = "Orca only pays for requests within a spending limit, set monthly_limit in orca.yaml"
	case router.NoPrice:
		message = fmt.Sprintf("Orca doesn't know the price of its models of tier %s or better, so it can't pay for them", tier)
	case router.WrongFormat:
		status = http.StatusBadRequest
		message = req.checkFormat(closest.Provider).Error()
	case router.TooLong:
		status = http.StatusBadRequest
		message = fmt.Sprintf("prompt is too long: about %d tokens, which is more than any model of tier %s or better can take", req.need.Tokens, tier)
	default:
		status = http.StatusBadGateway
		message = "local model unavailable: " + unavailableText(closest.Provider, closest.Err)
	}
	s.logger.Warn("Refused a request that no model can answer", "app", req.app.Name, "tier", tier, "reason", closest.Obstacle)
	writeError(w, r, status, message+" (orca explain shows why each model was left out)")
}

// unavailableText tells an app why the program that runs a local model can't be used.
// It doesn't quote err, which can have text in it that the program chose.
func unavailableText(provider string, err error) string {
	program := "Ollama"
	if provider == router.LMStudio {
		program = "LM Studio"
	}
	var noReply *url.Error
	if errors.As(err, &noReply) {
		return program + " doesn't answer, check that it is running"
	}
	return program + " reported an error, see Orca's log"
}

// sendTo sends a request in Anthropic's or OpenAI's format to a model in the pool.
func (s *Server) sendTo(w http.ResponseWriter, r *http.Request, req appRequest, m router.Model) {
	if m.IsLocal() {
		s.sendToLocal(w, r, req, s.local[m.Name])
		return
	}
	var err error
	req.body, err = withModel(req.body, m.Name)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.sendToOpenRouter(w, r, req, m.Name)
}
