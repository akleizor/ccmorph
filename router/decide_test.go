package router

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/quota"
)

const testNow int64 = 1700000000

func ptr[T any](v T) *T { return &v }

func win(id string, used float64, resetDelta int64, dur float64, models ...string) quota.Window {
	reset := testNow + resetDelta
	return quota.Window{ID: id, Used: &used, ResetsAt: &reset, DurationSeconds: dur, Models: models}
}

func route(profile, model, class, tier, family string, in, out float64, aliases ...string) Option {
	return Option{
		Profile: profile,
		Model:   model,
		Class:   class,
		Label:   Label{Tier: tier, Family: family},
		details: routeDetails{kind: "apikey", in: in, out: out, aliases: aliases},
	}
}

func baseReq(domain, tier string, routes ...Option) Request {
	return Request{
		domain: domain,
		tier:   tier,
		effort: "medium",
		snap: snapshot{
			now:     testNow,
			routes:  routes,
			entries: map[string]quota.Entry{},
			state:   map[string]record{},
			scores:  map[string]benchmark{},
		},
	}
}

func warmState(keys ...string) map[string]record {
	m := make(map[string]record, len(keys))
	for _, k := range keys {
		m[k] = record{Warm: testNow + 300}
	}
	return m
}

func assertNear(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("%s: got %.15g, want %.15g", label, got, want)
	}
}

func assertDropped(t *testing.T, drops []string, substr string) {
	t.Helper()
	if !slices.ContainsFunc(drops, func(s string) bool { return strings.Contains(s, substr) }) {
		t.Fatalf("dropped %v missing substring %q", drops, substr)
	}
}

func settled(profile, model, domain, tier string, start, end int64, in, read, out, write int) outcome {
	return outcome{
		Profile: profile,
		Model:   model,
		Domain:  domain,
		Tier:    tier,
		Start:   start,
		End:     end,
		Usage:   usage{In: in, Read: read, Out: out, Write: write},
	}
}

func TestDecide_InvalidTask(t *testing.T) {
	cases := []struct {
		name   string
		domain string
		tier   string
	}{
		{name: "unknown_domain", domain: "audio", tier: ""},
		{name: "tiered_missing_tier", domain: "code", tier: ""},
		{name: "tiered_invalid_tier", domain: "mechanical", tier: "huge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Decide(Config{}, baseReq(tc.domain, tc.tier)); err == nil || err.Error() != "invalid task" {
				t.Fatalf("Decide err = %v, want invalid task", err)
			}
		})
	}
}

func TestDecide_Pricing(t *testing.T) {
	cases := []struct {
		name       string
		cfg        Config
		req        func() Request
		wantKey    string
		wantLambda float64
		wantCost   float64
		wantWarm   bool
		wantN      int
		wantWin    string
		wantRunway float64
	}{
		{
			name: "api_defaults_mid_ignores_spent_window",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "api", "mid", "other", 0, 0))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{win("5h", 1.0, 3600, 18000)}}
				return r
			},
			// fallback=10, cost=(10*50000)/1e6=0.5, wait=1, q=0.5 -> (0.5+0.05)/0.5=1.1
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   1.1,
			wantWarm:   true,
		},
		{
			name: "api_defaults_small_tier_fallback_price",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "small", route("p", "m", "api", "small", "other", 0, 0))
				r.snap.state = warmState("p/m")
				return r
			},
			// fallback=2, cost=0.1, wait=1, q=0.5 -> (0.1+0.05)/0.5=0.3
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   0.3,
			wantWarm:   true,
		},
		{
			name: "api_defaults_top_tier_fallback_price",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "top", route("p", "m", "api", "top", "other", 0, 0))
				r.snap.state = warmState("p/m")
				return r
			},
			// fallback=30, cost=1.5, wait=1, q=0.5 -> (1.5+0.05)/0.5=3.1
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.1,
			wantWarm:   true,
		},
		{
			name: "free_zero_lambda_ignores_spent_window",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "free", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{win("5h", 1.0, 3600, 18000)}}
				return r
			},
			// lambda=0 -> (0 + 0.05*1)/0.5 = 0.1
			wantKey:    "p/m",
			wantLambda: 0,
			wantCost:   0.1,
			wantWarm:   true,
		},
		{
			name: "time_value_override",
			cfg:  Config{TimeValue: 0.2},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "api", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				return r
			},
			// base=0.625, time=0.2*1, q=0.5 -> 1.65
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   1.65,
			wantWarm:   true,
		},
		{
			name: "time_value_zero_falls_back_to_default",
			cfg:  Config{TimeValue: 0},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "api", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				return r
			},
			// cmp.Or(0, 0.05)=0.05 -> (0.625+0.05)/0.5 = 1.35
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   1.35,
			wantWarm:   true,
		},
		{
			name: "cold_cache_adds_write_cost_and_wait",
			cfg:  Config{},
			req: func() Request {
				return baseReq("code", "mid", route("p", "m", "api", "mid", "other", 10, 20))
			},
			// base=0.625, write=1.25*10*50000/1e6=0.625, wait=1.25, q=0.5 -> 2.625
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   2.625,
			wantWarm:   false,
		},
		{
			name: "warm_home_route_beats_cold_route",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid",
					route("cold", "m", "api", "mid", "other", 10, 20),
					route("home", "m", "api", "mid", "other", 10, 20),
				)
				r.home, r.homeModel = "home", "m"
				return r
			},
			wantKey:    "home/m",
			wantLambda: 1,
			wantCost:   1.35,
			wantWarm:   true,
		},
		{
			name: "learned_usage_below_3_keeps_benchmark_cost",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "api", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.scores["m"] = benchmark{ID: "m", CostPerTask: 2.0}
				r.snap.history = []outcome{
					settled("p", "m", "code", "mid", 0, 2400, 10000, 0, 10000, 0),
					settled("p", "m", "code", "mid", 0, 2400, 10000, 0, 10000, 0),
				}
				return r
			},
			// wait capped at 30m -> (2.0 + 0.05*30)/0.5 = 7.0
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   7.0,
			wantWarm:   true,
			wantN:      2,
		},
		{
			name: "learned_usage_at_3_overrides_benchmark_cost_with_read_tokens",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "api", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.scores["m"] = benchmark{ID: "m", CostPerTask: 2.0}
				r.snap.history = []outcome{
					settled("p", "m", "code", "mid", 0, 2400, 5000, 5000, 10000, 0),
					settled("p", "m", "code", "mid", 0, 2400, 10000, 0, 10000, 0),
					settled("p", "m", "code", "mid", 0, 2400, 10000, 0, 10000, 0),
				}
				return r
			},
			// measured=(10000*10+10000*20)/1e6=0.3, wait=30 -> (0.3+1.5)/0.5 = 3.6
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.6,
			wantWarm:   true,
			wantN:      3,
		},
		{
			name: "budget_unread_receipt_defaults_lambda_one",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "budget", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{
					Spend: &quota.Spend{MonthUSD: 1, BudgetUSD: ptr(100.0), UnreadableReceipts: 1},
				}
				return r
			},
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   1.35,
			wantWarm:   true,
			wantWin:    "",
			wantRunway: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.cfg, tc.req())
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			p := d.Pick
			if p.key() != tc.wantKey {
				t.Fatalf("pick = %s, want %s", p.key(), tc.wantKey)
			}
			assertNear(t, "lambda", p.Lambda, tc.wantLambda)
			assertNear(t, "cost", p.Cost, tc.wantCost)
			assertNear(t, "runway", p.Runway, tc.wantRunway)
			if p.Warm != tc.wantWarm || p.Samples != tc.wantN || p.Window != tc.wantWin {
				t.Fatalf("got warm=%v samples=%d window=%q, want warm=%v samples=%d window=%q",
					p.Warm, p.Samples, p.Window, tc.wantWarm, tc.wantN, tc.wantWin)
			}
		})
	}
}

func TestDecide_RunwayMultiWindow(t *testing.T) {
	cases := []struct {
		name       string
		req        func() Request
		wantErr    bool
		wantDrop   string
		wantKey    string
		wantWin    string
		wantRunway float64
		wantLambda float64
	}{
		{
			name: "picks_binding_minimum_runway",
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "budget", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{
					win("7d", 0.2, 3*86400+43200, 7*86400), // 0.8 / 0.5 = 1.6
					win("5h", 0.6, 14400, 18000),           // 0.4 / 0.8 = 0.5
				}}
				return r
			},
			wantKey:    "p/m",
			wantWin:    "5h",
			wantRunway: 0.5,
			wantLambda: 0.5,
		},
		{
			name: "skips_display_only_expired_nil_other_model_and_zero_duration",
			req: func() Request {
				display := win("5h", 0.9, 9000, 18000)
				display.DisplayOnly = true
				nilUsed := quota.Window{ID: "5h", ResetsAt: ptr(testNow + 9000), DurationSeconds: 18000}
				r := baseReq("code", "mid", route("p", "sonnet-4", "budget", "mid", "other", 10, 20, "sonnet"))
				r.snap.state = warmState("p/sonnet-4")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{
					display,
					win("5h", 0.9, -10, 18000),         // expired
					nilUsed,                            // nil used
					win("1d_opus", 0.95, 43200, 86400), // different model alias
					win("month", 0.9, 86400, 0),        // zero duration
					win("7d", 0.5, 7*86400, 7*86400),   // valid: 0.5 / 1.0 = 0.5
				}}
				return r
			},
			wantKey:    "p/sonnet-4",
			wantWin:    "7d",
			wantRunway: 0.5,
			wantLambda: 0.5,
		},
		{
			name: "runway_ge_1_beats_tighter_runway_in_tie_band",
			req: func() Request {
				r := baseReq("code", "mid",
					route("tight", "m", "subscription", "mid", "other", 10, 20),
					route("slack", "m", "subscription", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("tight/m", "slack/m")
				r.snap.scores["m"] = benchmark{ID: "m", CostPerTask: 0.1}
				r.snap.entries["tight"] = quota.Entry{Windows: []quota.Window{win("5h", 0.6, 9000, 18000)}} // runway 0.8, lambda 0.2
				r.snap.entries["slack"] = quota.Entry{Windows: []quota.Window{win("5h", 0.2, 9000, 18000)}} // runway 1.6, lambda 0
				return r
			},
			wantKey:    "slack/m",
			wantWin:    "5h",
			wantRunway: 1.6,
			wantLambda: 0,
		},
		{
			name: "both_runways_below_1_defers_to_cost",
			req: func() Request {
				r := baseReq("code", "mid",
					route("high", "mh", "subscription", "mid", "other", 10, 20),
					route("low", "ml", "subscription", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("high/mh", "low/ml")
				r.snap.scores["mh"] = benchmark{ID: "mh", CostPerTask: 0.1}
				r.snap.scores["ml"] = benchmark{ID: "ml", CostPerTask: 0.01}
				r.snap.entries["high"] = quota.Entry{Windows: []quota.Window{win("5h", 0.55, 9000, 18000)}} // runway 0.9, lambda 0.1
				r.snap.entries["low"] = quota.Entry{Windows: []quota.Window{win("5h", 0.8, 9000, 18000)}}   // runway 0.4, lambda 0.6
				return r
			},
			// high cost=(0.01+0.05)/0.5=0.12, low cost=(0.006+0.05)/0.5=0.112 -> same tie band, low wins on cost
			wantKey:    "low/ml",
			wantWin:    "5h",
			wantRunway: 0.4,
			wantLambda: 0.6,
		},
		{
			name: "subscription_without_windows_has_lambda_zero",
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "subscription", "mid", "other", 10, 20))
				r.snap.state = warmState("p/m")
				return r
			},
			wantKey:    "p/m",
			wantWin:    "",
			wantRunway: 0,
			wantLambda: 0,
		},
		{
			name: "spent_window_drops_budget",
			req: func() Request {
				r := baseReq("code", "mid", route("p", "m", "budget", "mid", "other", 10, 20))
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{win("5h", 1.0, 9000, 18000)}}
				return r
			},
			wantErr:  true,
			wantDrop: "spent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(Config{}, tc.req())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got pick %s", d.Pick.key())
				}
				assertDropped(t, d.Dropped, tc.wantDrop)
				return
			}
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			p := d.Pick
			if p.key() != tc.wantKey || p.Window != tc.wantWin {
				t.Fatalf("got %s window=%q, want %s window=%q", p.key(), p.Window, tc.wantKey, tc.wantWin)
			}
			assertNear(t, "runway", p.Runway, tc.wantRunway)
			assertNear(t, "lambda", p.Lambda, tc.wantLambda)
		})
	}
}

func TestDecide_UCB(t *testing.T) {
	cases := []struct {
		name        string
		req         func() Request
		wantKey     string
		wantSamples int
	}{
		{
			name: "fewer_samples_wins_exact_tie_despite_later_key",
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "b", "api", "mid", "other", 10, 20),
					route("p", "z", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/b", "p/z")
				r.snap.scores["b"] = benchmark{ID: "b", CostPerTask: 0.5}
				r.snap.scores["z"] = benchmark{ID: "z", CostPerTask: 0.5}
				r.snap.history = []outcome{
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
				}
				return r
			},
			wantKey:     "p/z",
			wantSamples: 0,
		},
		{
			name: "samples_from_other_tier_do_not_count",
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "a", "api", "mid", "other", 10, 20),
					route("p", "z", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/a", "p/z")
				r.snap.scores["a"] = benchmark{ID: "a", CostPerTask: 0.5}
				r.snap.scores["z"] = benchmark{ID: "z", CostPerTask: 0.5}
				r.snap.history = []outcome{
					settled("p", "a", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "z", "code", "small", 1, 61, 50000, 0, 0, 0),
					settled("p", "z", "code", "small", 1, 61, 50000, 0, 0, 0),
					settled("p", "z", "code", "small", 1, 61, 50000, 0, 0, 0),
				}
				return r
			},
			wantKey:     "p/z",
			wantSamples: 0,
		},
		{
			name: "lower_cost_beats_fewer_samples_within_tie_band",
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "a", "api", "mid", "other", 10, 20),
					route("p", "b", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/a", "p/b")
				r.snap.scores["a"] = benchmark{ID: "a", CostPerTask: 0.51} // cost 1.12, inside tie band of 1.1 (1.155)
				r.snap.scores["b"] = benchmark{ID: "b", CostPerTask: 0.5}
				r.snap.history = []outcome{
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
				}
				return r
			},
			wantKey:     "p/b",
			wantSamples: 3,
		},
		{
			name: "lower_cost_beats_fewer_samples_outside_tie_band",
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "a", "api", "mid", "other", 10, 20),
					route("p", "b", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/a", "p/b")
				r.snap.scores["a"] = benchmark{ID: "a", CostPerTask: 0.6} // cost 1.3, outside tie band of 1.1 (1.155)
				r.snap.scores["b"] = benchmark{ID: "b", CostPerTask: 0.5}
				r.snap.history = []outcome{
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
					settled("p", "b", "code", "mid", 1, 61, 50000, 0, 0, 0),
				}
				return r
			},
			wantKey:     "p/b",
			wantSamples: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(Config{}, tc.req())
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if d.Pick.key() != tc.wantKey || d.Pick.Samples != tc.wantSamples {
				t.Fatalf("pick = %s (samples=%d), want %s (samples=%d)",
					d.Pick.key(), d.Pick.Samples, tc.wantKey, tc.wantSamples)
			}
		})
	}
}

func TestDecide_OrderOnlyDomainPrior(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		req       func() Request
		wantKey   string
		wantCosts []float64
		wantDrop  string
	}{
		{
			name: "order_overrides_lower_cost",
			cfg:  Config{Order: []string{"first", "second"}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "cheap", "api", "mid", "other", 1, 1),
					route("p", "first", "api", "mid", "other", 50, 50),
				)
				r.snap.state = warmState("p/cheap", "p/first")
				return r
			},
			wantKey: "p/first",
		},
		{
			name: "only_restricts_models_and_zeroes_floor",
			cfg:  Config{Only: map[string][]string{"mid": {"allowed"}}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "blocked", "api", "mid", "other", 1, 1),
					route("p", "allowed", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/blocked", "p/allowed")
				r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-4", Eng: 80}
				r.snap.scores["blocked"] = benchmark{ID: "blocked", Eng: 99}
				r.snap.scores["allowed"] = benchmark{ID: "allowed", Eng: 0}
				return r
			},
			wantKey:  "p/allowed",
			wantDrop: "not on only list",
		},
		{
			name: "domain_prior_scales_quality_divisor",
			cfg:  Config{Domains: map[string][]string{"code": {"fam1", "fam2"}}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "gamma", "api", "mid", "other", 10, 20),
					route("p", "beta", "api", "mid", "fam2", 10, 20),
					route("p", "alpha", "api", "mid", "fam1", 10, 20),
				)
				r.snap.state = warmState("p/alpha", "p/beta", "p/gamma")
				return r
			},
			// numerator=0.675; q=0.75 -> 0.9, q=2/3 -> 1.0125, q=0.5 -> 1.35
			wantKey:   "p/alpha",
			wantCosts: []float64{0.9, 1.0125, 1.35},
		},
		{
			name: "domain_prior_beats_slightly_cheaper_in_tie_band",
			cfg:  Config{Domains: map[string][]string{"code": {"fam1", "fam2"}}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "alpha", "api", "mid", "fam1", 10, 20),
					route("p", "beta", "api", "mid", "fam2", 10, 20),
				)
				r.snap.state = warmState("p/alpha", "p/beta")
				r.snap.scores["alpha"] = benchmark{ID: "alpha", CostPerTask: 0.46} // 0.51/0.75 = 0.68
				r.snap.scores["beta"] = benchmark{ID: "beta", CostPerTask: 0.40}   // 0.45/(2/3) = 0.675
				return r
			},
			wantKey: "p/alpha",
		},
		{
			name: "search_domain_requires_family_in_domain_list",
			cfg:  Config{Domains: map[string][]string{"search": {"web"}}},
			req: func() Request {
				r := baseReq("search", "",
					route("p", "alpha", "api", "", "other", 10, 20),
					route("p", "beta", "api", "", "web", 10, 20),
				)
				r.snap.state = warmState("p/alpha", "p/beta")
				return r
			},
			wantKey:  "p/beta",
			wantDrop: "no search",
		},
		{
			name: "search_domain_without_family_list_ranks_by_search_elo",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("search", "",
					route("p", "alpha", "api", "", "other", 10, 20),
					route("p", "beta", "api", "", "web", 10, 20),
				)
				r.snap.state = warmState("p/alpha", "p/beta")
				r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-4", SearchElo: 1100}
				r.snap.scores["alpha"] = benchmark{ID: "alpha", SearchElo: 1200}
				r.snap.scores["beta"] = benchmark{ID: "beta", SearchElo: 1150}
				return r
			},
			wantKey: "p/alpha",
		},
		{
			name: "chinese_writing_uses_chinese_elo",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("writing", "",
					route("p", "en-only", "api", "", "other", 10, 20),
					route("p", "zh-ok", "api", "", "other", 10, 20),
				)
				r.lang = "zh"
				r.snap.state = warmState("p/en-only", "p/zh-ok")
				r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-4", WritingElo: 1000, ChineseElo: 1200}
				r.snap.scores["enonly"] = benchmark{ID: "en-only", WritingElo: 1500, ChineseElo: 1100}
				r.snap.scores["zhok"] = benchmark{ID: "zh-ok", WritingElo: 900, ChineseElo: 1250}
				return r
			},
			wantKey:  "p/zh-ok",
			wantDrop: "below floor",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.cfg, tc.req())
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if d.Pick.key() != tc.wantKey {
				t.Fatalf("pick = %s, want %s", d.Pick.key(), tc.wantKey)
			}
			if tc.wantDrop != "" {
				assertDropped(t, d.Dropped, tc.wantDrop)
			}
			if tc.wantCosts != nil {
				if len(d.Shortlist) != len(tc.wantCosts) {
					t.Fatalf("shortlist len = %d, want %d", len(d.Shortlist), len(tc.wantCosts))
				}
				for i, want := range tc.wantCosts {
					assertNear(t, "shortlist cost", d.Shortlist[i].Cost, want)
				}
			}
		})
	}
}

func TestDecide_BenchmarkFloorEloVariantsEffort(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		req       func() Request
		wantKey   string
		wantScore float64
		wantCost  float64
		wantDrop  string
	}{
		{
			name: "ruler_precedence_request_over_config",
			cfg:  Config{Rulers: map[string]string{"code:mid": "cfg-dt", "mid": "cfg-t", "code": "cfg-d"}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "low", "api", "mid", "other", 10, 20),
					route("p", "pass", "api", "mid", "other", 10, 20),
				)
				r.ruler = "req-r"
				r.snap.state = warmState("p/low", "p/pass")
				r.snap.scores["reqr"] = benchmark{ID: "req-r", Eng: 70}
				r.snap.scores["cfgdt"] = benchmark{ID: "cfg-dt", Eng: 90}
				r.snap.scores["low"] = benchmark{ID: "low", Eng: 69}
				r.snap.scores["pass"] = benchmark{ID: "pass", Eng: 75}
				return r
			},
			wantKey:   "p/pass",
			wantScore: 75,
			wantCost:  1.35,
			wantDrop:  "below floor",
		},
		{
			name: "config_ruler_precedence_domain_tier_over_tier_and_domain",
			cfg:  Config{Rulers: map[string]string{"code:mid": "cfg-dt", "mid": "cfg-t", "code": "cfg-d"}},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "mid-score", "api", "mid", "other", 10, 20),
					route("p", "hi-score", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/mid-score", "p/hi-score")
				r.snap.scores["cfgdt"] = benchmark{ID: "cfg-dt", Eng: 80}
				r.snap.scores["cfgt"] = benchmark{ID: "cfg-t", Eng: 40}
				r.snap.scores["cfgd"] = benchmark{ID: "cfg-d", Eng: 40}
				r.snap.scores["midscore"] = benchmark{ID: "mid-score", Eng: 75}
				r.snap.scores["hiscore"] = benchmark{ID: "hi-score", Eng: 85}
				return r
			},
			wantKey:   "p/hi-score",
			wantScore: 85,
			wantCost:  1.35,
			wantDrop:  "below floor",
		},
		{
			name: "flat_elo_uses_mid_alias_ladder_and_ignores_variants",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("writing", "",
					route("p", "cand-a", "api", "", "other", 10, 20),
					route("p", "cand-b", "api", "", "other", 10, 20),
				)
				r.effort = "high"
				r.snap.state = warmState("p/cand-a", "p/cand-b")
				r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-4", WritingElo: 0}
				r.snap.scores["opus"] = benchmark{ID: "claude-opus-4", WritingElo: 1200}
				r.snap.scores["canda"] = benchmark{
					ID: "cand-a", WritingElo: 1100,
					Variants: []benchmark{{Effort: "high", WritingElo: 1400}},
				}
				r.snap.scores["candb"] = benchmark{ID: "cand-b", WritingElo: 1250}
				return r
			},
			wantKey:   "p/cand-b",
			wantScore: 1250,
			wantCost:  1.35,
			wantDrop:  "below floor",
		},
		{
			name: "eng_variant_matches_request_effort_and_zero_skips",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "vzero", "api", "mid", "other", 10, 20),
					route("p", "vhigh", "api", "mid", "other", 10, 20),
				)
				r.effort = "high"
				r.snap.state = warmState("p/vzero", "p/vhigh")
				r.snap.scores["sonnet"] = benchmark{
					ID: "claude-sonnet-4", Eng: 60,
					Variants: []benchmark{{Effort: "high", Eng: 80}},
				}
				r.snap.scores["vzero"] = benchmark{
					ID: "vzero", Eng: 70,
					Variants: []benchmark{{Effort: "high", Eng: 0}},
				}
				r.snap.scores["vhigh"] = benchmark{
					ID: "vhigh", Eng: 65, CostPerTask: 1.0,
					Variants: []benchmark{{Effort: "high", Eng: 85, CostPerTask: 0.5}},
				}
				return r
			},
			// cost=(0.5+0.05)/0.5=1.1
			wantKey:   "p/vhigh",
			wantScore: 85,
			wantCost:  1.1,
			wantDrop:  "below floor",
		},
		{
			name: "effort_suffix_dedup_prefers_exact_request_effort",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "mid",
					route("p", "model-a-low", "api", "mid", "other", 10, 20),
					route("p", "model-a", "api", "mid", "other", 10, 20),
					route("p", "model-a-high", "api", "mid", "other", 10, 20),
				)
				r.effort = "high"
				r.snap.state = warmState("p/model-a-low", "p/model-a", "p/model-a-high")
				return r
			},
			wantKey:  "p/model-a-high",
			wantCost: 1.35,
		},
		{
			name: "vision_full_pin_keeps_unknown_vision_zero_score",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("vision", "", route("p", "m", "api", "", "other", 10, 20))
				r.profile, r.model, r.mode.fullPin = "p", "m", true
				r.snap.state = warmState("p/m")
				return r
			},
			wantKey:   "p/m",
			wantScore: 0,
			wantCost:  1.35,
		},
		{
			name: "writing_normalizes_suite_cost_and_uses_effort_variant",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("writing", "",
					route("p", "gemini-4-neon", "api", "top", "gemini", 3, 15),
					route("p", "qwen3-8-max", "api", "top", "qwen", 2, 6),
				)
				r.effort = "medium"
				r.snap.state = warmState("p/gemini-4-neon", "p/qwen3-8-max")
				r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-5-5", WritingElo: 1464, PriceIn: 2, PriceOut: 10, CostPerTask: 12.25,
					Variants: []benchmark{{Effort: "medium", CostPerTask: 4.0}}}
				r.snap.scores["gemini4neon"] = benchmark{ID: "gemini-4-neon", WritingElo: 1530, PriceIn: 3, PriceOut: 15, CostPerTask: 7.52,
					Variants: []benchmark{{Effort: "medium", CostPerTask: 2.0}}}
				r.snap.scores["qwen38max"] = benchmark{ID: "qwen3-8-max", WritingElo: 1484, PriceIn: 2, PriceOut: 6}
				// Bench scale at medium: sonnet 4/4=1.0, neon 2/6=0.333 -> median 2/3 M tokens.
				// neon: (2.0 / (2/3)) * 0.05 = 0.15; qwen (no CostPerTask): 3.0 * 0.05 = 0.15.
				// Same cost -> higher WritingElo (neon 1530 > qwen 1484) wins.
				return r
			},
			wantKey:   "p/gemini-4-neon",
			wantScore: 1530,
			wantCost:  0.4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.cfg, tc.req())
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if d.Pick.key() != tc.wantKey {
				t.Fatalf("pick = %s, want %s", d.Pick.key(), tc.wantKey)
			}
			assertNear(t, "score", d.Pick.Score, tc.wantScore)
			assertNear(t, "cost", d.Pick.Cost, tc.wantCost)
			if tc.wantDrop != "" {
				assertDropped(t, d.Dropped, tc.wantDrop)
			}
		})
	}
}

const benchmarkLookupFixture = `{
  "fetchedAt": "2026-12-20T15:02:06.765Z",
  "models": [
    {"id": "claude-haiku-5-5", "eng": 39, "intel": 34, "priceIn": 0.1, "priceOut": 0.5, "costPerTask": 2.28,
     "variants": [{"effort": "low", "eng": 25, "intel": 17, "costPerTask": 0.18}]},
    {"id": "claude-sonnet-5-5", "eng": 55, "intel": 52, "priceIn": 2, "priceOut": 10, "costPerTask": 12.25,
     "variants": [{"effort": "medium", "eng": 34, "intel": 28, "costPerTask": 0.94}]},
    {"id": "claude-opus-5-5", "eng": 61, "intel": 55, "priceIn": 3, "priceOut": 15, "costPerTask": 15.0},
    {"id": "qwen4-35b-a3b", "eng": 31, "intel": 24, "priceIn": 0.06, "priceOut": 0.36, "costPerTask": 0.71,
     "variants": [{"effort": "xhigh", "eng": 31, "intel": 24, "costPerTask": 0.71}]},
    {"id": "glm-5-3-flash", "eng": 32, "intel": 26, "priceIn": 0.15, "priceOut": 0.5, "costPerTask": 0.81},
    {"id": "deepseek-v4-1-flash-1214", "eng": 41, "intel": 38, "writingElo": 1400, "priceIn": 0.3, "priceOut": 1.2, "costPerTask": 0.97,
     "variants": [{"effort": "high", "eng": 39, "intel": 36, "costPerTask": 0.96},
                  {"effort": "max", "eng": 41, "intel": 38, "costPerTask": 0.97}]},
    {"id": "deepseek-v4-1-flash-1017", "eng": 35, "intel": 31, "priceIn": 0.3, "priceOut": 1.2, "costPerTask": 0.69},
    {"id": "deepseek-v4-1-flash-20261214", "webdevElo": 1709.6},
    {"id": "deepseek-v4-1-flash-20261017", "webdevElo": 1656.6, "writingElo": 1300},
    {"id": "deepseek-v4-1-flash-20260910", "visionElo": 1278.3},
    {"id": "qwen3-8-flash-next", "webdevElo": 1626.9, "priceIn": 0.15, "priceOut": 0.47},
    {"id": "demo-model", "eng": 44, "intel": 44},
    {"id": "demo-model-20260101", "eng": 10, "intel": 10},
    {"id": "gpt-6-2-sol", "eng": 57, "intel": 54, "priceIn": 2, "priceOut": 10, "costPerTask": 1.14,
     "variants": [{"effort": "medium", "eng": 51, "intel": 48, "costPerTask": 0.47}]}
  ]
}`

func loadBenchmarkFixture(t *testing.T, body string) map[string]benchmark {
	t.Helper()
	path := filepath.Join(t.TempDir(), "benchmarks.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return benchmarks(context.Background(), Config{Benchmarks: benchmarkSources{BenchmarksFile: path}}, false)
}

// GH-2145: quantization, routing and dated snapshot spellings resolve to the
// same benchmark row, and undated ids take the newest populated snapshot values.
func TestDecide_BenchmarkLookupNormalization(t *testing.T) {
	scores := loadBenchmarkFixture(t, benchmarkLookupFixture)
	cases := []struct {
		name      string
		domain    string
		tier      string
		effort    string
		model     string
		wantScore float64
		wantErr   bool
	}{
		{name: "qwen_fp8_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8", wantScore: 24},
		{name: "qwen_bf16_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-BF16", wantScore: 24},
		{name: "qwen_int4_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-INT4", wantScore: 24},
		{name: "qwen_nvfp4_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-NVFP4", wantScore: 24},
		{name: "qwen_awq_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-AWQ", wantScore: 24},
		{name: "qwen_gptq_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-GPTQ", wantScore: 24},
		{name: "qwen_fp8_small_code", domain: "code", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8", wantScore: 31},
		{name: "qwen_fp8_routed_small_mechanical", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8:auto", wantScore: 24},
		{name: "qwen_unknown_suffix_stays_below_floor", domain: "mechanical", tier: "small", effort: "low", model: "llmgate/Qwen4-35B-A3B-AIR", wantErr: true},
		{name: "qwen_missing_snapshot_score_stays_below_floor", domain: "code", tier: "mid", effort: "medium", model: "Qwen3.8-Flash-Next-FP8", wantErr: true},
		{name: "deepseek_routed_dated_mid_code", domain: "code", tier: "mid", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash-1214:auto", wantScore: 41},
		{name: "deepseek_routed_uppercase_mid_code", domain: "code", tier: "mid", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash-1214:AUTO", wantScore: 41},
		{name: "deepseek_routed_undated_mid_code", domain: "code", tier: "mid", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash:auto", wantScore: 41},
		{name: "deepseek_undated_mid_code", domain: "code", tier: "mid", effort: "medium", model: "llmgate/deepseek-v4.1-flash", wantScore: 41},
		{name: "deepseek_undated_mid_mechanical", domain: "mechanical", tier: "mid", effort: "medium", model: "llmgate/deepseek-v4.1-flash", wantScore: 38},
		{name: "deepseek_exact_older_date_mid_code", domain: "code", tier: "mid", effort: "medium", model: "llmgate/deepseek-v4.1-flash-1017", wantScore: 35},
		{name: "exact_undated_row_beats_dated_alias", domain: "code", tier: "mid", effort: "medium", model: "llmgate/demo-model", wantScore: 44},
		{name: "colon_in_provider_path", domain: "code", tier: "mid", effort: "medium", model: "reg:tag/demo-model", wantScore: 44},
		{name: "deepseek_undated_newest_elo", domain: "design", tier: "", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1709.6},
		{name: "deepseek_undated_newest_vision", domain: "vision", tier: "", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1278.3},
		{name: "deepseek_undated_conflicting_metric_uses_calendar_newest", domain: "writing", tier: "", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			routeTier := tc.tier
			if routeTier == "" {
				routeTier = "small"
			}
			r := baseReq(tc.domain, tc.tier, route("p", tc.model, "api", routeTier, "other", 10, 20))
			r.effort = tc.effort
			r.snap.state = warmState("p/" + tc.model)
			r.snap.scores = scores
			d, err := Decide(Config{}, r)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Decide picked %s, want error", d.Pick.key())
				}
				assertDropped(t, d.Dropped, "below floor")
				return
			}
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if d.Pick.Model != tc.model {
				t.Fatalf("pick model = %q, want %q", d.Pick.Model, tc.model)
			}
			assertNear(t, "score", d.Pick.Score, tc.wantScore)
		})
	}
}

// GH-2145: a suffix-normalized lookup must not invent scores the snapshot
// leaves null.
func TestBenchmarkLookupMissingScore(t *testing.T) {
	scores := loadBenchmarkFixture(t, benchmarkLookupFixture)
	b := scores[index("Qwen3.8-Flash-Next-FP8")]
	if b.ID != "qwen3-8-flash-next" {
		t.Fatalf("FP8 lookup ID = %q, want qwen3-8-flash-next", b.ID)
	}
	if b.Eng != 0 || b.Intel != 0 {
		t.Fatalf("missing scores = eng %.1f intel %.1f, want 0/0", b.Eng, b.Intel)
	}
	r := baseReq("code", "mid", route("p", "Qwen3.8-Flash-Next-FP8", "api", "mid", "other", 10, 20))
	r.snap.scores = scores
	d, err := Decide(Config{}, r)
	if err == nil {
		t.Fatalf("Decide picked %s, want below floor", d.Pick.key())
	}
	assertDropped(t, d.Dropped, "below floor")
}

// GH-2145: dated snapshot ordering uses calendar dates, not raw digit
// magnitude, and invalid date suffixes do not create undated aliases.
func TestBenchmarkDatedMergeUsesCalendarOrder(t *testing.T) {
	scores := loadBenchmarkFixture(t, `{
  "fetchedAt": "2026-01-05T12:00:00Z",
  "models": [
    {"id": "roll-1230", "writingElo": 1400},
    {"id": "roll-20251215", "writingElo": 1300},
    {"id": "bad-date-9999", "writingElo": 100},
    {"id": "invalid-day-0231", "writingElo": 100}
  ]
}`)
	if got := scores[index("roll")]; got.WritingElo != 1400 || got.ID != "roll-1230" {
		t.Fatalf("roll alias = %+v, want newest calendar row roll-1230 (writingElo 1400)", got)
	}
	if got := scores[index("bad-date-9999")]; got.WritingElo != 100 {
		t.Fatalf("exact invalid-date row = %+v, want preserved", got)
	}
	if got := scores[index("bad-date")]; got.ID != "" || got.WritingElo != 0 {
		t.Fatalf("invalid date suffix created undated alias: %+v", got)
	}
	if got := scores[index("invalid-day")]; got.ID != "" || got.WritingElo != 0 {
		t.Fatalf("invalid month/day suffix created undated alias: %+v", got)
	}
}

// GH-2145: benchmark suffix normalization is lookup-only; routes whose
// served ids differ still have distinct shortlist entries and cost ranking.
func TestDecide_ShortlistKeepsSuffixDistinctRoutes(t *testing.T) {
	scores := loadBenchmarkFixture(t, benchmarkLookupFixture)
	for _, tc := range []struct {
		name, expensive, cheap string
	}{
		{name: "quantization", expensive: "deepseek-v4.1-flash-FP8", cheap: "deepseek-v4.1-flash-BF16"},
		{name: "routing", expensive: "deepseek-v4.1-flash:auto", cheap: "deepseek-v4.1-flash:backup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := baseReq("code", "mid",
				route("llmgate", tc.expensive, "api", "mid", "other", 20, 40),
				route("llmgate", tc.cheap, "api", "mid", "other", 0.3, 1.2),
			)
			r.effort = "medium"
			r.snap.scores = scores
			d, err := Decide(Config{}, r)
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if len(d.Shortlist) != 2 {
				t.Fatalf("shortlist = %+v, want both suffix-distinct routes", d.Shortlist)
			}
			if d.Pick == nil || d.Pick.Model != tc.cheap {
				t.Fatalf("pick = %+v, want cheaper suffix-distinct route %q", d.Pick, tc.cheap)
			}
		})
	}
}

func TestDecide_TierCaps(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		req       func() Request
		wantErr   bool
		wantKey   string
		wantCosts []float64
		wantDrop  string
	}{
		{
			name: "task_tier_caps_higher_models",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "small",
					route("p", "s", "api", "small", "other", 10, 20),
					route("p", "m", "api", "mid", "other", 10, 20),
					route("p", "t", "api", "top", "other", 10, 20),
				)
				r.snap.state = warmState("p/s", "p/m", "p/t")
				return r
			},
			wantKey:  "p/s",
			wantDrop: "tier ceiling",
		},
		{
			name: "config_tier_cap_overrides_task_tier",
			cfg:  Config{TierCap: map[string]string{"code": "small"}},
			req: func() Request {
				r := baseReq("code", "top",
					route("p", "s", "api", "small", "other", 10, 20),
					route("p", "m", "api", "mid", "other", 10, 20),
				)
				r.snap.state = warmState("p/s", "p/m")
				return r
			},
			wantKey:  "p/s",
			wantDrop: "tier ceiling",
		},
		{
			name: "request_max_tier_caps_below_task_tier",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "top",
					route("p", "m", "api", "mid", "other", 10, 20),
					route("p", "t", "api", "top", "other", 10, 20),
				)
				r.maxTier = "mid"
				r.snap.state = warmState("p/m", "p/t")
				return r
			},
			wantKey:  "p/m",
			wantDrop: "tier ceiling",
		},
		{
			name: "invalid_tier_cap_drops_all",
			cfg:  Config{TierCap: map[string]string{"code": "bogus"}},
			req: func() Request {
				return baseReq("code", "mid", route("p", "s", "api", "small", "other", 10, 20))
			},
			wantErr:  true,
			wantDrop: "tier ceiling",
		},
		{
			name: "lower_tier_model_quality_divisor_penalty",
			cfg:  Config{},
			req: func() Request {
				r := baseReq("code", "top",
					route("p", "s", "api", "small", "other", 10, 20),
					route("p", "m", "api", "mid", "other", 10, 20),
					route("p", "t", "api", "top", "other", 10, 20),
				)
				r.snap.state = warmState("p/s", "p/m", "p/t")
				return r
			},
			// numerator=0.675; gap 0 q=0.5 -> 1.35, gap 1 q=1/3 -> 2.025, gap 2 q=1/4 -> 2.7
			wantKey:   "p/t",
			wantCosts: []float64{1.35, 2.025, 2.7},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.cfg, tc.req())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got pick %s", d.Pick.key())
				}
				assertDropped(t, d.Dropped, tc.wantDrop)
				return
			}
			if err != nil {
				t.Fatalf("Decide err = %v", err)
			}
			if d.Pick.key() != tc.wantKey {
				t.Fatalf("pick = %s, want %s", d.Pick.key(), tc.wantKey)
			}
			if tc.wantDrop != "" {
				assertDropped(t, d.Dropped, tc.wantDrop)
			}
			if tc.wantCosts != nil {
				if len(d.Shortlist) != len(tc.wantCosts) {
					t.Fatalf("shortlist len = %d, want %d", len(d.Shortlist), len(tc.wantCosts))
				}
				for i, want := range tc.wantCosts {
					assertNear(t, "shortlist cost", d.Shortlist[i].Cost, want)
				}
			}
		})
	}
}
