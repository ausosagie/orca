package router

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"
)

// Tier says how capable a model is. Higher tiers compare as greater. The zero
// value means that none was given.
type Tier int

// The tiers.
const (
	TierLow Tier = iota + 1
	TierMedium
	TierHigh
	TierMax
)

var tierNames = map[Tier]string{TierLow: "low", TierMedium: "medium", TierHigh: "high", TierMax: "max"}

// ParseTier returns the tier with a name, such as "low".
func ParseTier(name string) (Tier, error) {
	for tier, n := range tierNames {
		if n == name {
			return tier, nil
		}
	}
	return 0, fmt.Errorf("%q is not a tier, want low, medium, high or max", name)
}

// String returns the name of t.
func (t Tier) String() string {
	if name, ok := tierNames[t]; ok {
		return name
	}
	return fmt.Sprintf("Tier(%d)", int(t))
}

// Strategy is what matters most when several models can answer.
type Strategy string

// The strategies.
const (
	Economy Strategy = "economy" // the cheapest that can start in time
	Local   Strategy = "local"   // a local model, even if it is slow, then the cheapest
	Quality Strategy = "quality" // the highest tier, then the cheapest
)

// ParseStrategy returns the strategy with a name, such as "economy".
func ParseStrategy(name string) (Strategy, error) {
	switch s := Strategy(name); s {
	case Economy, Local, Quality:
		return s, nil
	default:
		return "", fmt.Errorf("%q is not a strategy, want economy, local or quality", name)
	}
}

// The providers of models.
const (
	Ollama     = "ollama"   // on this device
	LMStudio   = "lmstudio" // local, but it may run a model on a device linked to this one
	OpenRouter = "openrouter"
	Gemini     = "gemini" // Google itself
)

// Model is a model in the pool.
type Model struct {
	Name     string
	Provider string
	Tier     Tier
}

// IsLocal reports whether a program on this device runs m, or has a device that is
// linked to this one run it. Such a model costs nothing, and its speed can be measured.
func (m Model) IsLocal() bool { return m.Provider == Ollama || m.Provider == LMStudio }

// staysHere reports whether prompts for m are sure to stay on this device.
func (m Model) staysHere() bool { return m.Provider == Ollama }

// String returns the provider and name of m, as in "ollama/llama3.1:latest".
func (m Model) String() string { return m.Provider + "/" + m.Name }

// Preference is what the user set for one app. Empty fields mean the default.
type Preference struct {
	Tier     Tier // for requests that don't ask for one
	Strategy Strategy
}

// Need is what a request needs from a model.
type Need struct {
	Tier      Tier // the lowest that may answer
	LocalOnly bool // whether the request must stay on this device, because its app is local-only
	NoCloud   bool // whether the request must not go to the cloud, though LM Studio may run it on a linked device
	Strategy  Strategy
	Tokens    int           // estimated size of the prompt
	MaxWait   time.Duration // longest wait for a local model that counts as being in time
}

// Obstacle is why a model can't answer a request. They are in the order in which
// they are checked, so the highest one belongs to the model that came closest.
type Obstacle int

// The obstacles.
const (
	NoObstacle    Obstacle = iota
	BelowTier              // the model is weaker than the request needs
	NotLocal               // the request must not go to the cloud
	MayLeave               // the request must stay on this device, which LM Studio can't promise
	NoAppKey               // the app has no Orca key, so Orca can't pay for it
	NoProviderKey          // Orca has no key for the provider
	NoLimit                // there is no spending limit
	NoPrice                // the price isn't known
	WrongFormat            // the provider doesn't accept the request's API format
	TooLong                // the prompt doesn't fit
	Unavailable            // Ollama or LM Studio doesn't answer, or reports an error
)

var obstacleTexts = map[Obstacle]string{
	BelowTier:     "below the tier",
	NotLocal:      "not a local model",
	MayLeave:      "LM Studio may run it on another device",
	NoAppKey:      "the app has no Orca key",
	NoProviderKey: "Orca has no API key for the provider",
	NoLimit:       "there is no monthly_limit",
	NoPrice:       "its price is not known",
	WrongFormat:   "can't take a request in this API format",
	TooLong:       "the prompt is too long for it",
	Unavailable:   "the program that runs it doesn't answer, or reports an error",
}

// String says what is wrong, for people. It has nothing from the request in it.
func (o Obstacle) String() string { return obstacleTexts[o] }

// Check returns the obstacle that a model's place in the pool causes, before
// anything else is known about it.
func (n Need) Check(m Model) Obstacle {
	switch {
	case m.Tier < n.Tier:
		return BelowTier
	case (n.LocalOnly || n.NoCloud) && !m.IsLocal():
		return NotLocal
	case n.LocalOnly && !m.staysHere():
		return MayLeave
	default:
		return NoObstacle
	}
}

// Option is a model in the pool, with what is known about it right now.
type Option struct {
	Model
	Obstacle Obstacle // found by the caller
	Err      error    // why it is Unavailable

	Local LocalModel // only if IsLocal

	// Cost is what the request is likely to cost in US dollars, if CostKnown.
	Cost      float64
	CostKnown bool
	// ContextTokens is the size of a cloud model's context, or 0 if unknown.
	ContextTokens int
}

// StartsInTime reports whether o can start to reply soon enough. How fast cloud
// models are isn't known, but they need no loading and are never busy with another
// request from this device.
func (o Option) StartsInTime(n Need) bool {
	return !o.IsLocal() || o.Local.CheckWait(n.Tokens, n.MaxWait) == nil
}

// Fits reports whether the prompt fits in o's context, as far as that is known.
func (o Option) Fits(n Need) bool {
	if o.IsLocal() {
		// Without a known context, whoever sends the request makes the check.
		return o.Local.ContextTokens == 0 || o.Local.CheckFit(n.Tokens) == nil
	}
	return o.ContextTokens == 0 || n.Tokens <= o.ContextTokens
}

// Rank splits options into the ones that may answer a request, with the best one
// first, and the others, each with its Obstacle. It keeps the order of options that
// are equally good.
func Rank(n Need, options []Option) (usable, rejected []Option) {
	for _, o := range options {
		// This comes before the caller's own finding, so that a model that breaks a
		// rule is left out even if the caller missed it.
		if obstacle := n.Check(o.Model); obstacle != NoObstacle {
			o.Obstacle = obstacle
		}
		if o.Obstacle == NoObstacle && !o.Fits(n) {
			o.Obstacle = TooLong
		}
		if o.Obstacle == NoObstacle {
			usable = append(usable, o)
		} else {
			rejected = append(rejected, o)
		}
	}
	slices.SortStableFunc(usable, n.compare)

	// Loading a model to see if its context has grown is worth it if nothing else can
	// answer, but not only because a cloud model failed.
	cloud := slices.IndexFunc(usable, func(o Option) bool { return !o.IsLocal() })
	if cloud < 0 {
		return usable, rejected
	}
	kept := usable[:cloud]
	for _, o := range usable[cloud:] {
		if o.Local.ContextUnknown && o.Local.ContextTokens > 0 && n.Tokens > o.Local.MaxPromptTokens() {
			o.Obstacle = TooLong
			rejected = append(rejected, o)
		} else {
			kept = append(kept, o)
		}
	}
	return kept, rejected
}

// compare returns a negative number if x suits the request better than y, and a
// positive one if y does.
func (n Need) compare(x, y Option) int {
	var first int
	switch n.Strategy {
	case Local:
		first = trueFirst(x.IsLocal(), y.IsLocal())
	case Quality:
		first = cmp.Compare(y.Tier, x.Tier)
	}
	return cmp.Or(
		first,
		trueFirst(x.StartsInTime(n), y.StartsInTime(n)),
		trueFirst(x.IsLocal() || x.CostKnown, y.IsLocal() || y.CostKnown),
		cmp.Compare(x.Cost, y.Cost),
		trueFirst(x.IsLocal(), y.IsLocal()),
	)
}

// isUnmeasured reports whether o is a local model that may be faster than it seems.
func isUnmeasured(o Option) bool {
	return o.IsLocal() && (o.Local.TokensPerSecond <= 0 || o.Local.LoadTimeUnknown)
}

// Contenders returns the usable models that could turn out to be better than the
// first one, once their speed or price is known. The first one is among them if that
// depends on its own speed too.
func Contenders(n Need, usable []Option) []Option {
	if len(usable) < 2 {
		return nil
	}
	first := usable[0]
	first.Local.Busy = false // local models share a device, so the others are busy too
	var contenders []Option
	for _, o := range usable[1:] {
		best := o
		switch {
		case !o.IsLocal() && !o.CostKnown:
			best.Cost, best.CostKnown = 0, true
		case isUnmeasured(o) && n.Strategy != Local:
			// Local accepts a slow model, so it isn't worth loading others to compare.
			best.Local = LocalModel{ContextUnknown: true, TokensPerSecond: math.Inf(1)}
		default:
			continue
		}
		if n.compare(best, first) < 0 {
			contenders = append(contenders, o)
		}
	}
	if slices.ContainsFunc(contenders, isUnmeasured) && isUnmeasured(usable[0]) {
		// If both are fast enough, it stays first.
		contenders = slices.Insert(contenders, 0, usable[0])
	}
	return contenders
}

func trueFirst(x, y bool) int {
	switch {
	case x == y:
		return 0
	case x:
		return -1
	default:
		return 1
	}
}

// claudeName matches the whole name of a Claude model, such as "claude-opus-5-6",
// "claude-3-5-haiku-latest" or "claude-sonnet-5-6[1m]". A local model can have a similar
// name, and its prompts must not go to the cloud after a typing mistake.
var claudeName = regexp.MustCompile(`^claude-(?:[0-9]+-){0,2}(haiku|sonnet|opus|fable)(?:-[0-9]+)*(?:-latest)?(?:\[1m\])?$`)

var claudeTiers = map[string]Tier{"haiku": TierLow, "sonnet": TierMedium, "opus": TierHigh, "fable": TierMax}

// ClaudeTier returns the tier that a Claude model stands for, and false if the name
// isn't one of a known family.
func ClaudeTier(name string) (Tier, bool) {
	match := claudeName.FindStringSubmatch(name)
	if match == nil {
		return 0, false
	}
	return claudeTiers[match[1]], true
}
