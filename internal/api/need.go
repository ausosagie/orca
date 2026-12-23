package api

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/router"
)

// Names that apps can ask for instead of a model. A tier's name after hintPrefix is
// one too, as in "orca/high".
const (
	anyModel   = "orca"
	autoModel  = "orca/auto"  // another name for anyModel, for older setups
	batchModel = "orca/batch" // for work that can wait and must not go to the cloud
	hintPrefix = "orca/"
)

// offeredModels are the names that Orca tells apps about.
var offeredModels = []string{
	anyModel,
	hintPrefix + router.TierLow.String(),
	hintPrefix + router.TierMedium.String(),
	hintPrefix + router.TierHigh.String(),
	hintPrefix + router.TierMax.String(),
	batchModel,
}

// readNeed works out what an app needs from the name of the model that it asks for.
// It returns false if Orca doesn't know the name. A mistyped name must not send a
// private prompt to the cloud.
//
// A name can only ask for a better model or for less access. It never gives an app
// more than its key allows.
func (s *Server) readNeed(app keys.App, name string) (router.Need, bool) {
	preference := s.apps[app.Name]
	need := router.Need{
		LocalOnly: !app.AllowCloud,
		Strategy:  cmp.Or(preference.Strategy, s.strategy, router.Economy),
		MaxWait:   s.maxWait,
	}
	switch name {
	case anyModel, autoModel:
		need.Tier = cmp.Or(preference.Tier, router.TierMedium)
		return need, true
	case batchModel:
		need.Tier = router.TierLow
		need.NoCloud = true
		need.Strategy = router.Local
		return need, true
	}
	if hint, ok := strings.CutPrefix(name, hintPrefix); ok {
		tier, err := router.ParseTier(hint)
		need.Tier = tier
		return need, err == nil
	}
	if m, ok := s.localModelNamed(name); ok {
		// Someone who names a local model doesn't expect the prompt to go to the cloud.
		need.Tier, need.NoCloud = m.Tier, true
		return need, true
	}
	if i := slices.IndexFunc(s.pool, func(m router.Model) bool { return m.Name == name }); i >= 0 {
		need.Tier = s.pool[i].Tier
		return need, true
	}
	if isClaudeModel(name) {
		tier, ok := router.ClaudeTier(name)
		need.Tier = tier
		return need, ok
	}
	return router.Need{}, false
}

// LocalName returns the name of a model in the form in which two names of the same model
// are equal, for a provider of local models.
func LocalName(provider, name string) string {
	if provider == router.Ollama {
		return ollama.FullName(name)
	}
	return strings.ToLower(strings.TrimSpace(name)) // LM Studio ignores case too
}

// localModelNamed returns the local model in the pool that would answer to a name.
func (s *Server) localModelNamed(name string) (m router.Model, ok bool) {
	for _, m := range s.pool {
		if m.IsLocal() && LocalName(m.Provider, m.Name) == LocalName(m.Provider, name) {
			return m, true
		}
	}
	return router.Model{}, false
}

// wantsClaude reports whether a request in Anthropic's format must go to Anthropic,
// for the exact model that it names. That is so if the app has its own credential,
// or if Orca has a key that can pay for it. Otherwise the name only says what the app
// needs.
func (s *Server) wantsClaude(h http.Header, app keys.App, name string) bool {
	if _, isLocal := s.localModelNamed(name); isLocal || !isClaudeModel(name) {
		return false
	}
	if hasCredential(h) {
		return true
	}
	// Without the app's own credential, the name could also be a mistyped local model.
	_, isKnown := router.ClaudeTier(name)
	return isKnown && app.Name != "" && app.AllowCloud && s.anthropicKey != ""
}

// hasCredential reports whether a request has the app's own credential for a
// provider. Call it after takeKey.
func hasCredential(h http.Header) bool {
	return hasValue(h, "Authorization") || hasValue(h, "X-Api-Key")
}
