package router

import (
	"slices"
	"testing"
	"time"
)

var allTiers = []Tier{TierLow, TierMedium, TierHigh, TierMax}

func TestTierNames(t *testing.T) {
	for i, name := range []string{"low", "medium", "high", "max"} {
		tier, err := ParseTier(name)
		if err != nil || tier != allTiers[i] || tier.String() != name {
			t.Errorf("ParseTier(%q) = %v, %v, want the tier with that name", name, tier, err)
		}
	}
	for _, name := range []string{"", "Low", "high ", "4", "Tier(0)"} {
		if tier, err := ParseTier(name); err == nil {
			t.Errorf("ParseTier(%q) = %v, want an error", name, tier)
		}
	}
	if !slices.IsSorted(allTiers) {
		t.Errorf("Tiers = %v, want each one higher than the one before", allTiers)
	}
}

func TestParseStrategy(t *testing.T) {
	for _, name := range []string{"economy", "local", "quality"} {
		if got, err := ParseStrategy(name); err != nil || string(got) != name {
			t.Errorf("ParseStrategy(%q) = %q, %v, want it accepted", name, got, err)
		}
	}
	for _, name := range []string{"", "fast", "Economy"} {
		if got, err := ParseStrategy(name); err == nil {
			t.Errorf("ParseStrategy(%q) = %q, want an error", name, got)
		}
	}
}

func TestClaudeTier(t *testing.T) {
	for name, want := range map[string]Tier{
		"claude-haiku-5-5":           TierLow,
		"claude-sonnet-5-6":          TierMedium,
		"claude-opus-5-6":            TierHigh,
		"claude-fable-5-2":           TierMax,
		"claude-sonnet-4-5-20250929": TierMedium,
		"claude-3-5-haiku-latest":    TierLow,
		"claude-opus-5-6[1m]":        TierHigh,
	} {
		if got, ok := ClaudeTier(name); !ok || got != want {
			t.Errorf("ClaudeTier(%q) = %v, %t, want %v", name, got, ok, want)
		}
	}
	for _, name := range []string{"claude-next-1", "claude-opus-distill", "claude-opus-5:8b", "my-claude-opus-5", "claude-opus-orca_abc", "Claude-Opus-5", "claude-opus-5-", ""} {
		if got, ok := ClaudeTier(name); ok {
			t.Errorf("ClaudeTier(%q) = %v, want none", name, got)
		}
	}
}

// Shorthand for options. A ready local model reads 100 tokens in a second.
func local(name string, tier Tier, change func(*LocalModel)) Option {
	o := Option{Model: Model{Name: name, Provider: Ollama, Tier: tier}, Local: LocalModel{ContextTokens: 4000, TokensPerSecond: 100}}
	if change != nil {
		change(&o.Local)
	}
	return o
}

func cloud(name string, tier Tier, cost float64) Option {
	return Option{Model: Model{Name: name, Provider: OpenRouter, Tier: tier}, Cost: cost, CostKnown: true, ContextTokens: 10_000}
}

func names(options []Option) []string {
	var list []string
	for _, o := range options {
		list = append(list, o.Name)
	}
	return list
}

func TestRankByStrategy(t *testing.T) {
	busy := func(m *LocalModel) { m.Busy = true }
	unmeasured := func(m *LocalModel) { *m = LocalModel{} }
	unknownCost := cloud("unknown", TierLow, 0)
	unknownCost.CostKnown = false

	tests := []struct {
		name     string
		strategy Strategy
		options  []Option
		want     []string
	}{
		{name: "local_is_cheapest", strategy: Economy, options: []Option{cloud("a", TierHigh, 1), local("b", TierLow, nil)}, want: []string{"b", "a"}},
		{name: "local_before_free_cloud", strategy: Economy, options: []Option{cloud("free", TierHigh, 0), local("b", TierLow, nil)}, want: []string{"b", "free"}},
		{name: "busy_local_is_last", strategy: Economy, options: []Option{local("b", TierHigh, busy), cloud("a", TierLow, 1)}, want: []string{"a", "b"}},
		{name: "unmeasured_local_is_last", strategy: Economy, options: []Option{local("b", TierHigh, unmeasured), cloud("a", TierLow, 1)}, want: []string{"a", "b"}},
		{name: "ready_local_before_busy", strategy: Economy, options: []Option{local("a", TierLow, busy), local("b", TierLow, nil)}, want: []string{"b", "a"}},
		{name: "cheapest_cloud", strategy: Economy, options: []Option{cloud("a", TierHigh, 3), cloud("b", TierLow, 1), cloud("c", TierMax, 2)}, want: []string{"b", "c", "a"}},
		{name: "unknown_cost_is_not_cheap", strategy: Economy, options: []Option{unknownCost, cloud("a", TierLow, 5)}, want: []string{"a", "unknown"}},
		{name: "unknown_cost_before_slow_local", strategy: Economy, options: []Option{local("b", TierLow, busy), unknownCost}, want: []string{"unknown", "b"}},
		{name: "equal_keeps_order", strategy: Economy, options: []Option{cloud("a", TierLow, 1), cloud("b", TierHigh, 1), local("c", TierLow, nil), local("d", TierHigh, nil)}, want: []string{"c", "d", "a", "b"}},
		{name: "local_even_if_busy", strategy: Local, options: []Option{cloud("a", TierHigh, 0), local("b", TierLow, busy), local("c", TierLow, nil)}, want: []string{"c", "b", "a"}},
		{name: "local_then_cheapest", strategy: Local, options: []Option{cloud("a", TierHigh, 2), cloud("b", TierLow, 1)}, want: []string{"b", "a"}},
		{name: "highest_tier", strategy: Quality, options: []Option{local("a", TierLow, nil), cloud("b", TierMedium, 1), cloud("c", TierMax, 9)}, want: []string{"c", "b", "a"}},
		{name: "same_tier_like_economy", strategy: Quality, options: []Option{cloud("a", TierHigh, 2), cloud("b", TierHigh, 1), local("c", TierHigh, busy), local("d", TierHigh, nil)}, want: []string{"d", "b", "a", "c"}},
		{name: "none", strategy: Economy},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			need := Need{Tier: TierLow, Strategy: test.strategy, Tokens: 1000, MaxWait: 15 * time.Second}
			usable, rejected := Rank(need, test.options)
			if got := names(usable); !slices.Equal(got, test.want) || len(rejected) != 0 {
				t.Errorf("Rank = %q and rejected %q, want %q and none", got, names(rejected), test.want)
			}
		})
	}
}

// The context of an unloaded model may have grown, but finding out takes a load.
func TestRankUnloadedModelThatWasTooSmall(t *testing.T) {
	small := func(m *LocalModel) { m.ContextTokens, m.ContextUnknown = 100, true }
	slow := func(m *LocalModel) { small(m); m.LoadTime = time.Minute }
	unmeasured := func(m *LocalModel) { *m = LocalModel{ContextUnknown: true} }
	tests := []struct {
		name         string
		options      []Option
		want         []string
		wantRejected []string
	}{
		{name: "after_cloud", options: []Option{local("b", TierLow, slow), cloud("a", TierLow, 1)}, want: []string{"a"}, wantRejected: []string{"b"}},
		{name: "before_cloud", options: []Option{local("b", TierLow, small), cloud("a", TierLow, 1)}, want: []string{"b", "a"}},
		{name: "without_cloud", options: []Option{local("b", TierLow, slow)}, want: []string{"b"}},
		{name: "never_measured", options: []Option{local("b", TierLow, unmeasured), cloud("a", TierLow, 1)}, want: []string{"a", "b"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			need := Need{Tier: TierLow, Strategy: Economy, Tokens: 1000, MaxWait: 15 * time.Second}
			usable, rejected := Rank(need, test.options)
			if got := names(usable); !slices.Equal(got, test.want) {
				t.Errorf("Rank = %q, want %q", got, test.want)
			}
			if got := names(rejected); !slices.Equal(got, test.wantRejected) {
				t.Errorf("Rejected = %q, want %q", got, test.wantRejected)
			}
			for _, o := range rejected {
				if o.Obstacle != TooLong {
					t.Errorf("Obstacle of %s = %v, want %v", o.Name, o.Obstacle, TooLong)
				}
			}
		})
	}
}

func TestContenders(t *testing.T) {
	unmeasured := func(m *LocalModel) { *m = LocalModel{} }
	busy := func(m *LocalModel) { m.Busy = true }
	slow := func(m *LocalModel) { m.TokensPerSecond = 1 }
	unloaded := func(m *LocalModel) { m.LoadTimeUnknown = true }
	unpriced := func(name string, tier Tier) Option {
		o := cloud(name, tier, 0)
		o.CostKnown = false
		return o
	}
	tests := []struct {
		name     string
		strategy Strategy
		usable   []Option
		want     []string
	}{
		{name: "unmeasured_after_cloud", strategy: Economy, usable: []Option{cloud("a", TierHigh, 1), local("b", TierLow, unmeasured)}, want: []string{"b"}},
		{name: "unmeasured_after_free_cloud", strategy: Economy, usable: []Option{cloud("a", TierHigh, 0), local("b", TierLow, unmeasured)}, want: []string{"b"}},
		{name: "unmeasured_after_slow_local", strategy: Economy, usable: []Option{local("a", TierLow, unmeasured), local("b", TierLow, unmeasured)}, want: []string{"a", "b"}},
		{name: "unmeasured_after_busy_local", strategy: Economy, usable: []Option{local("a", TierLow, busy), local("b", TierLow, unmeasured)}},
		{name: "unmeasured_after_measured_slow_local", strategy: Economy, usable: []Option{local("a", TierLow, slow), local("b", TierLow, unmeasured)}, want: []string{"b"}},
		{name: "unmeasured_after_ready_local", strategy: Economy, usable: []Option{local("a", TierLow, nil), local("b", TierLow, unmeasured)}},
		{name: "load_time_unknown", strategy: Economy, usable: []Option{cloud("a", TierHigh, 1), local("b", TierLow, unloaded)}, want: []string{"b"}},
		{name: "busy_is_known", strategy: Economy, usable: []Option{cloud("a", TierHigh, 1), local("b", TierLow, busy)}},
		{name: "unpriced_after_priced", strategy: Economy, usable: []Option{cloud("a", TierHigh, 1), unpriced("b", TierLow)}, want: []string{"b"}},
		{name: "unpriced_after_unpriced", strategy: Economy, usable: []Option{unpriced("a", TierHigh), unpriced("b", TierLow)}, want: []string{"b"}},
		{name: "unpriced_after_free", strategy: Economy, usable: []Option{cloud("a", TierHigh, 0), unpriced("b", TierLow)}},
		{name: "unpriced_after_ready_local", strategy: Economy, usable: []Option{local("a", TierLow, nil), unpriced("b", TierLow)}},
		{name: "quality_same_tier", strategy: Quality, usable: []Option{cloud("a", TierHigh, 1), local("b", TierHigh, unmeasured), unpriced("c", TierHigh)}, want: []string{"b", "c"}},
		{name: "quality_lower_tier", strategy: Quality, usable: []Option{cloud("a", TierHigh, 1), local("b", TierLow, unmeasured), unpriced("c", TierLow)}},
		{name: "local_accepts_slow", strategy: Local, usable: []Option{local("a", TierLow, unmeasured), local("b", TierLow, unmeasured), unpriced("c", TierLow)}},
		{name: "alone", strategy: Economy, usable: []Option{local("a", TierLow, unmeasured)}},
		{name: "none", strategy: Economy},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := names(Contenders(Need{Strategy: test.strategy, Tokens: 1000, MaxWait: 15 * time.Second}, test.usable))
			if !slices.Equal(got, test.want) {
				t.Errorf("Contenders = %q, want %q", got, test.want)
			}
		})
	}
}

// No strategy, price or speed may let in a model below the tier.
func TestRankNeverGoesBelowTheTier(t *testing.T) {
	var options []Option
	for _, tier := range allTiers {
		options = append(options, local("local", tier, nil), cloud("cloud", tier, 0))
	}
	for _, strategy := range []Strategy{Economy, Local, Quality} {
		for i, tier := range allTiers {
			usable, rejected := Rank(Need{Tier: tier, Strategy: strategy, MaxWait: time.Minute}, options)
			if got, want := len(usable), 2*(len(allTiers)-i); got != want {
				t.Errorf("Rank for %v with %s has %d usable models, want %d", tier, strategy, got, want)
			}
			for _, o := range usable {
				if o.Tier < tier {
					t.Errorf("Rank for %v with %s may use a model of tier %v", tier, strategy, o.Tier)
				}
			}
			for _, o := range rejected {
				if o.Obstacle != BelowTier {
					t.Errorf("Rank for %v with %s rejected a model of tier %v because %q, want %q", tier, strategy, o.Tier, o.Obstacle, BelowTier)
				}
			}
		}
	}
}

func TestRankObstacles(t *testing.T) {
	withObstacle := func(o Option, obstacle Obstacle) Option { o.Obstacle = obstacle; return o }
	unknownContext := func(m *LocalModel) { m.ContextTokens = 0 }
	noContext := cloud("a", TierLow, 1)
	noContext.ContextTokens = 0
	lmStudio := local("a", TierHigh, nil)
	lmStudio.Provider = LMStudio

	tests := []struct {
		name   string
		need   Need
		option Option
		want   Obstacle
	}{
		{name: "local_only", need: Need{Tier: TierLow, LocalOnly: true}, option: cloud("a", TierHigh, 0), want: NotLocal},
		{name: "local_only_with_lm_studio", need: Need{Tier: TierLow, LocalOnly: true}, option: lmStudio, want: MayLeave},
		{name: "no_cloud", need: Need{Tier: TierLow, NoCloud: true}, option: cloud("a", TierHigh, 0), want: NotLocal},
		{name: "no_cloud_with_lm_studio", need: Need{Tier: TierLow, NoCloud: true}, option: lmStudio},
		{name: "local_only_with_local_model", need: Need{Tier: TierLow, LocalOnly: true}, option: local("a", TierLow, nil)},
		{name: "rule_before_callers_finding", need: Need{Tier: TierLow, LocalOnly: true}, option: withObstacle(cloud("a", TierHigh, 0), NoLimit), want: NotLocal},
		{name: "callers_finding", need: Need{Tier: TierLow}, option: withObstacle(cloud("a", TierHigh, 0), NoLimit), want: NoLimit},
		{name: "fits_local", need: Need{Tier: TierLow, Tokens: 3000}, option: local("a", TierLow, nil)},
		{name: "too_long_for_local", need: Need{Tier: TierLow, Tokens: 3001}, option: local("a", TierLow, nil), want: TooLong},
		{name: "context_of_local_unknown", need: Need{Tier: TierLow, Tokens: 1e6}, option: local("a", TierLow, unknownContext)},
		{name: "fits_cloud", need: Need{Tier: TierLow, Tokens: 10_000}, option: cloud("a", TierLow, 1)},
		{name: "too_long_for_cloud", need: Need{Tier: TierLow, Tokens: 10_001}, option: cloud("a", TierLow, 1), want: TooLong},
		{name: "context_of_cloud_unknown", need: Need{Tier: TierLow, Tokens: 1e6}, option: noContext},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			usable, rejected := Rank(test.need, []Option{test.option})
			if test.want == NoObstacle {
				if len(usable) != 1 {
					t.Errorf("Rank rejected %#v, want it usable", rejected)
				}
				return
			}
			if len(rejected) != 1 || rejected[0].Obstacle != test.want {
				t.Errorf("Rank rejected %#v, want one model because %q", rejected, test.want)
			}
		})
	}
}

func TestObstaclesHaveText(t *testing.T) {
	for o := BelowTier; o <= Unavailable; o++ {
		if o.String() == "" {
			t.Errorf("Obstacle %d has no text", int(o))
		}
	}
}
