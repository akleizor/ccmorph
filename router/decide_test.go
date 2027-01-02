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

func testRoute(profile, model, class, family string, in, out float64, aliases ...string) Option {
	return Option{
		Profile: profile,
		Model:   model,
		Class:   class,
		Label:   Label{Family: family},
		details: routeDetails{kind: "apikey", in: in, out: out, aliases: aliases},
	}
}

func testRequest(domain string, routes ...Option) Request {
	return Request{
		domain: domain,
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

func settled(profile, model, domain, effort string, start, end int64, in, read, out, write int) outcome {
	return outcome{
		Profile: profile,
		Model:   model,
		Domain:  domain,
		Effort:  effort,
		Start:   start,
		End:     end,
		Usage:   usage{In: in, Read: read, Out: out, Write: write},
	}
}

func TestDecide_InvalidTask(t *testing.T) {
	cases := []struct {
		name   string
		domain string
		effort string
	}{
		{name: "unknown_domain", domain: "audio"},
		{name: "invalid_effort", domain: "mechanical", effort: "huge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRequest(tc.domain)
			r.effort = tc.effort
			if _, err := Decide(Config{}, r); err == nil || err.Error() != "invalid task" {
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
			name: "api_defaults_code_ignores_spent_window",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "api", "other", 0, 0))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{win("5h", 1.0, 3600, 18000)}}
				return r
			},
			// Neutral token price gives $0.50; code rework plus medium wait costs $0.80.
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.25,
			wantWarm:   true,
		},
		{
			name: "api_defaults_mechanical_neutral_price",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("mechanical", testRoute("p", "m", "api", "other", 0, 0))
				r.snap.state = warmState("p/m")
				return r
			},
			// Neutral token price gives $0.50; mechanical rework plus low wait costs $0.125.
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   1.5625,
			wantWarm:   true,
		},
		{
			name: "api_defaults_architecture_neutral_price",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("architecture", testRoute("p", "m", "api", "other", 0, 0))
				r.snap.state = warmState("p/m")
				return r
			},
			// Neutral token price gives $0.50; architecture rework plus high wait costs $3.10.
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   9.0,
			wantWarm:   true,
		},
		{
			name: "free_zero_lambda_ignores_spent_window",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "free", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{Windows: []quota.Window{win("5h", 1.0, 3600, 18000)}}
				return r
			},
			// lambda=0 -> (0 + 0.8)/0.40 = 2.0
			wantKey:    "p/m",
			wantLambda: 0,
			wantCost:   2.0,
			wantWarm:   true,
		},
		{
			name: "time_value_override",
			cfg:  Config{TimeValue: 0.2},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "api", "other", 10, 20))
				r.snap.state = warmState("p/m")
				return r
			},
			// base=0.625, stake=0.2*16=3.2, prior P=0.40 -> 3.825/0.40 = 9.5625
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   9.5625,
			wantWarm:   true,
		},
		{
			name: "time_value_zero_falls_back_to_default",
			cfg:  Config{TimeValue: 0},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "api", "other", 10, 20))
				r.snap.state = warmState("p/m")
				return r
			},
			// cmp.Or(0, 0.05)=0.05 -> (0.625+0.8)/0.40 = 3.5625
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.5625,
			wantWarm:   true,
		},
		{
			name: "cold_route_has_no_artificial_write_surcharge",
			cfg:  Config{},
			req: func() Request {
				return testRequest("code", testRoute("p", "m", "api", "other", 10, 20))
			},
			// base=0.625, stake=0.8, prior P=0.40 -> 3.5625
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.5625,
			wantWarm:   false,
		},
		{
			name: "warm_home_route_beats_cold_route",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code",
					testRoute("cold", "m", "api", "other", 10, 20),
					testRoute("home", "m", "api", "other", 10, 20),
				)
				r.home, r.homeModel = "home", "m"
				return r
			},
			wantKey:    "home/m",
			wantLambda: 1,
			wantCost:   3.5625,
			wantWarm:   true,
		},
		{
			name: "learned_usage_below_3_keeps_benchmark_cost",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "api", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.scores["m"] = benchmark{ID: "m", CostPerTask: 2.0}
				r.snap.history = []outcome{
					settled("p", "m", "code", "medium", 0, 2400, 10000, 0, 10000, 0),
					settled("p", "m", "code", "medium", 0, 2400, 10000, 0, 10000, 0),
				}
				return r
			},
			// synthetic CostPerTask=2.0, stake=0.8, P=0.40 -> 2.8/0.40 = 7.0
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   7.0,
			wantWarm:   true,
			wantN:      2,
		},
		{
			name: "learned_usage_at_3_overrides_benchmark_cost_with_discounted_read_tokens",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "api", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.scores["m"] = benchmark{ID: "m", CostPerTask: 2.0}
				r.snap.history = []outcome{
					settled("p", "m", "code", "medium", 0, 2400, 5000, 5000, 10000, 0),
					settled("p", "m", "code", "medium", 0, 2400, 10000, 0, 10000, 0),
					settled("p", "m", "code", "medium", 0, 2400, 10000, 0, 10000, 0),
				}
				return r
			},
			// row1=(5500*10+10000*20)/1e6=0.255, rows2&3=0.300 -> avg=0.285 -> (0.285+0.8)/0.40 = 2.7125
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   2.7125,
			wantWarm:   true,
			wantN:      3,
		},
		{
			name: "budget_unread_receipt_defaults_lambda_one",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "budget", "other", 10, 20))
				r.snap.state = warmState("p/m")
				r.snap.entries["p"] = quota.Entry{
					Spend: &quota.Spend{MonthUSD: 1, BudgetUSD: ptr(100.0), UnreadableReceipts: 1},
				}
				return r
			},
			wantKey:    "p/m",
			wantLambda: 1,
			wantCost:   3.5625,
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
				r := testRequest("code", testRoute("p", "m", "budget", "other", 10, 20))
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
				r := testRequest("code", testRoute("p", "sonnet-4", "budget", "other", 10, 20, "sonnet"))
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
				r := testRequest("code",
					testRoute("tight", "m", "subscription", "other", 10, 20),
					testRoute("slack", "m", "subscription", "other", 10, 20),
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
				r := testRequest("code",
					testRoute("high", "mh", "subscription", "other", 10, 20),
					testRoute("low", "ml", "subscription", "other", 10, 20),
				)
				r.snap.state = warmState("high/mh", "low/ml")
				r.snap.scores["mh"] = benchmark{ID: "mh", CostPerTask: 0.1}
				r.snap.scores["ml"] = benchmark{ID: "ml", CostPerTask: 0.01}
				r.snap.entries["high"] = quota.Entry{Windows: []quota.Window{win("5h", 0.55, 9000, 18000)}} // runway 0.9, lambda 0.1
				r.snap.entries["low"] = quota.Entry{Windows: []quota.Window{win("5h", 0.8, 9000, 18000)}}   // runway 0.4, lambda 0.6
				return r
			},
			// Both share $0.80 time cost and P=0.40; low adds $0.006, high $0.01.
			wantKey:    "low/ml",
			wantWin:    "5h",
			wantRunway: 0.4,
			wantLambda: 0.6,
		},
		{
			name: "subscription_without_windows_has_lambda_zero",
			req: func() Request {
				r := testRequest("code", testRoute("p", "m", "subscription", "other", 10, 20))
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
				r := testRequest("code", testRoute("p", "m", "budget", "other", 10, 20))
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

func TestDecide_SeriesDedupAndImputation(t *testing.T) {
	t.Run("unmeasured_new_generation_supersedes_older_generation_before_scoring", func(t *testing.T) {
		r := testRequest("writing",
			testRoute("p", "qwen3.8-max", "api", "qwen", 2, 6),
			testRoute("p", "qwen4-max", "api", "qwen", 1.5, 4.5),
		)
		r.snap.scores[index("qwen3-8-max")] = benchmark{ID: "qwen3-8-max", WritingElo: 1484.2, PriceIn: 2, PriceOut: 6}
		r.snap.scores[index("qwen4-max")] = benchmark{ID: "qwen4-max", Eng: 46, Intel: 45, WebdevElo: 1738.1, PriceIn: 1.5, PriceOut: 4.5}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if len(d.Shortlist) != 1 || d.Pick.Model != "qwen4-max" {
			t.Fatalf("shortlist = %+v, want only qwen4-max (never resurrect qwen3.8-max)", d.Shortlist)
		}
	})

	t.Run("unbenchmarked_model_never_beats_benchmarked_frontier", func(t *testing.T) {
		r := testRequest("code",
			testRoute("p", "unknown-model", "api", "other", 1, 2),
			testRoute("p", "gemini-4-neon", "api", "gemini", 3, 15),
		)
		r.snap.scores[index("gemini-4-neon")] = benchmark{ID: "gemini-4-neon", Eng: 63, PriceIn: 3, PriceOut: 15}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if d.Pick.Model != "gemini-4-neon" {
			t.Fatalf("pick = %s, want benchmarked gemini-4-neon over unbenchmarked model", d.Pick.Model)
		}
	})

	t.Run("parameter_sizes_remain_distinct_series", func(t *testing.T) {
		r := testRequest("code",
			testRoute("p", "gpt-oss-20b", "api", "gpt", 0.2, 0.5),
			testRoute("p", "gpt-oss-120b", "api", "gpt", 1.0, 2.0),
			testRoute("p", "qwen4-35b-a3b", "api", "qwen", 0.06, 0.36),
			testRoute("p", "qwen3-5-397b-a17b", "api", "qwen", 0.6, 3.6),
		)
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if len(d.Shortlist) != 4 {
			t.Fatalf("shortlist len = %d (%+v), want all 4 distinct parameter-size models kept", len(d.Shortlist), d.Shortlist)
		}
	})

	t.Run("writing_picks_frontier_elo_over_cheaper_model", func(t *testing.T) {
		r := testRequest("writing",
			testRoute("p", "gemini-4-carbon", "api", "gemini", 4, 20),
			testRoute("p", "gemini-4-hydrogen", "api", "gemini", 1.5, 7.5),
			testRoute("p", "claude-sonnet-5-5", "api", "claude", 2, 10),
		)
		r.effort = "high"
		r.snap.scores["sonnet"] = benchmark{ID: "claude-sonnet-5-5", Eng: 55, WritingElo: 1464.4, PriceIn: 2, PriceOut: 10}
		r.snap.scores["gemini4hydrogen"] = benchmark{ID: "gemini-4-hydrogen", Eng: 52, WritingElo: 1517.0, PriceIn: 1.5, PriceOut: 7.5}
		r.snap.scores["gemini4carbon"] = benchmark{ID: "gemini-4-carbon", Eng: 60, WritingElo: 1560.3, PriceIn: 4, PriceOut: 20}
		d, err := Decide(Config{TimeValue: 0.2}, r)
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if d.Pick.Model != "gemini-4-carbon" {
			t.Fatalf("pick = %s, want gemini-4-carbon for writing", d.Pick.Model)
		}
	})

	t.Run("paid_frontier_beats_free_local_junior_on_code", func(t *testing.T) {
		r := testRequest("code",
			testRoute("local", "qwen4-35b-a3b", "free", "qwen", 0, 0),
			testRoute("api", "gemini-4-neon", "api", "gemini", 3, 15),
		)
		r.effort = "medium"
		r.snap.scores["qwen435ba3b"] = benchmark{ID: "qwen4-35b-a3b", Eng: 31}
		r.snap.scores["gemini4neon"] = benchmark{ID: "gemini-4-neon", Eng: 56, PriceIn: 3, PriceOut: 15}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if d.Pick.key() != "api/gemini-4-neon" {
			t.Fatalf("pick = %s (cost=%.4f), want api/gemini-4-neon over free local junior", d.Pick.key(), d.Pick.Cost)
		}
	})
}

// GH-2350: series dedup must not drop the only vision-eligible route. Vision
// eligibility is filtered before dedupSeries so ranking receives eligible
// routes only, while full pins keep unknown-capability routes.
func TestNightScoutSeriesVision(t *testing.T) {
	cases := []struct {
		name        string
		pin         bool
		modePin     bool
		scoreF2     bool
		visionFalse bool
		wantKey     string
	}{
		{name: "only_vision_eligible_older_version_is_picked", wantKey: "test/fixture-1"},
		{name: "both_vision_eligible_keeps_newest", scoreF2: true, wantKey: "test/fixture-2"},
		{name: "full_pin_keeps_unknown_newest", pin: true, wantKey: "test/fixture-2"},
		{name: "mode_pin_without_profile_model_keeps_unknown_newest", modePin: true, wantKey: "test/fixture-2"},
		{name: "explicit_no_vision_newest_still_uses_scored_older", visionFalse: true, wantKey: "test/fixture-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newest := testRoute("test", "fixture-2", "api", "other", 10, 20)
			if tc.visionFalse {
				newest.Label.Vision = ptr(false)
			}
			r := testRequest("vision",
				testRoute("test", "fixture-1", "api", "other", 10, 20),
				newest,
			)
			r.snap.state = warmState("test/fixture-1", "test/fixture-2")
			r.snap.scores[index("fixture-1")] = benchmark{ID: "fixture-1", VisionElo: 1278.3}
			if tc.scoreF2 {
				r.snap.scores[index("fixture-2")] = benchmark{ID: "fixture-2", VisionElo: 1300.0}
			}
			if tc.pin {
				r.profile, r.model, r.mode.fullPin = "test", "fixture-2", true
			}
			if tc.modePin {
				r.mode.fullPin = true
			}
			d, err := Decide(Config{}, r)
			if err != nil {
				t.Fatalf("Decide err = %v (dropped %v)", err, d.Dropped)
			}
			if d.Pick.key() != tc.wantKey {
				t.Fatalf("pick = %s, want %s (dropped %v)", d.Pick.key(), tc.wantKey, d.Dropped)
			}
		})
	}
}

func TestDecide_OrderAndDomainPolicy(t *testing.T) {
	cases := []struct {
		name     string
		cfg      Config
		req      func() Request
		wantKey  string
		wantDrop string
	}{
		{
			name: "order_overrides_lower_cost",
			cfg:  Config{Order: []string{"first", "second"}},
			req: func() Request {
				r := testRequest("code",
					testRoute("p", "cheap", "api", "other", 1, 1),
					testRoute("p", "first", "api", "other", 50, 50),
				)
				r.snap.state = warmState("p/cheap", "p/first")
				return r
			},
			wantKey: "p/first",
		},
		{
			name: "search_domain_requires_family_in_domain_list",
			cfg:  Config{Domains: map[string][]string{"search": {"web"}}},
			req: func() Request {
				r := testRequest("search",
					testRoute("p", "alpha", "api", "other", 10, 20),
					testRoute("p", "beta", "api", "web", 10, 20),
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
				r := testRequest("search",
					testRoute("p", "alpha", "api", "other", 10, 20),
					testRoute("p", "beta", "api", "web", 10, 20),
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
				r := testRequest("writing",
					testRoute("p", "en-only", "api", "other", 10, 20),
					testRoute("p", "zh-ok", "api", "other", 10, 20),
				)
				r.lang = "zh"
				r.snap.state = warmState("p/en-only", "p/zh-ok")
				r.snap.scores["enonly"] = benchmark{ID: "en-only", WritingElo: 1500, ChineseElo: 1100}
				r.snap.scores["zhok"] = benchmark{ID: "zh-ok", WritingElo: 900, ChineseElo: 1250}
				return r
			},
			wantKey: "p/zh-ok",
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
			cfg:  Config{Rulers: map[string]string{"code": "cfg-d"}},
			req: func() Request {
				r := testRequest("code",
					testRoute("p", "low", "api", "other", 10, 20),
					testRoute("p", "pass", "api", "other", 10, 20),
				)
				r.ruler = "req-r"
				r.snap.state = warmState("p/low", "p/pass")
				r.snap.scores["reqr"] = benchmark{ID: "req-r", Eng: 70}
				r.snap.scores["cfgd"] = benchmark{ID: "cfg-d", Eng: 90}
				r.snap.scores["low"] = benchmark{ID: "low", Eng: 69}
				r.snap.scores["pass"] = benchmark{ID: "pass", Eng: 75}
				return r
			},
			wantKey:   "p/pass",
			wantScore: 75,
			wantCost:  (0.625 + 0.8) / 0.75,
			wantDrop:  "below floor",
		},
		{
			name: "config_ruler_applies_to_domain",
			cfg:  Config{Rulers: map[string]string{"code": "cfg-d"}},
			req: func() Request {
				r := testRequest("code",
					testRoute("p", "mid-score", "api", "other", 10, 20),
					testRoute("p", "hi-score", "api", "other", 10, 20),
				)
				r.snap.state = warmState("p/mid-score", "p/hi-score")
				r.snap.scores["cfgd"] = benchmark{ID: "cfg-d", Eng: 80}
				r.snap.scores["midscore"] = benchmark{ID: "mid-score", Eng: 75}
				r.snap.scores["hiscore"] = benchmark{ID: "hi-score", Eng: 85}
				return r
			},
			wantKey:   "p/hi-score",
			wantScore: 85,
			wantCost:  (0.625 + 0.8) / 0.85,
			wantDrop:  "below floor",
		},
		{
			name: "writing_elo_ranks_by_top_level_elo_ignoring_effort_variants",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("writing",
					testRoute("p", "cand-a", "api", "other", 10, 20),
					testRoute("p", "cand-b", "api", "other", 10, 20),
				)
				r.effort = "high"
				r.snap.state = warmState("p/cand-a", "p/cand-b")
				r.snap.scores["canda"] = benchmark{
					ID: "cand-a", WritingElo: 1100,
					Variants: []benchmark{{Effort: "high", WritingElo: 1400}},
				}
				r.snap.scores["candb"] = benchmark{ID: "cand-b", WritingElo: 1250}
				return r
			},
			wantKey:   "p/cand-b",
			wantScore: 1250,
			// median Elo=(1100+1250)/2=1175 -> theta=eloK*75 -> P=sigmoid(eloK*75)
			wantCost: (0.625 + 0.85) / sigmoid(eloK*75),
		},
		{
			name: "eng_variant_matches_request_effort_and_zero_skips",
			cfg:  Config{Rulers: map[string]string{"code": "sonnet"}},
			req: func() Request {
				r := testRequest("code",
					testRoute("p", "vzero", "api", "other", 10, 20),
					testRoute("p", "vhigh", "api", "other", 10, 20),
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
			// synthetic CostPerTask=0.5, stake=0.85, P=0.85 -> 1.35/0.85
			wantKey:   "p/vhigh",
			wantScore: 85,
			wantCost:  (0.5 + 0.85) / 0.85,
			wantDrop:  "below floor",
		},
		{
			name: "effort_suffix_dedup_prefers_exact_request_effort",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("code",
					testRoute("p", "model-a-low", "api", "other", 10, 20),
					testRoute("p", "model-a", "api", "other", 10, 20),
					testRoute("p", "model-a-high", "api", "other", 10, 20),
				)
				r.effort = "high"
				r.snap.state = warmState("p/model-a-low", "p/model-a", "p/model-a-high")
				return r
			},
			wantKey:  "p/model-a-high",
			wantCost: 3.6875,
		},
		{
			name: "vision_full_pin_keeps_unknown_vision_zero_score",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("vision", testRoute("p", "m", "api", "other", 10, 20))
				r.profile, r.model, r.mode.fullPin = "p", "m", true
				r.snap.state = warmState("p/m")
				return r
			},
			wantKey:   "p/m",
			wantScore: 0,
			wantCost:  3.5625,
		},
		{
			name: "writing_uses_token_price_not_coding_suite_cost",
			cfg:  Config{},
			req: func() Request {
				r := testRequest("writing",
					testRoute("p", "gemini-4-neon", "api", "gemini", 3, 15),
				)
				r.effort = "medium"
				r.snap.state = warmState("p/gemini-4-neon")
				r.snap.scores[index("gemini-4-neon")] = benchmark{ID: "gemini-4-neon", Eng: 56, WritingElo: 1530, PriceIn: 3, PriceOut: 15, CostPerTask: 7.52}
				return r
			},
			wantKey:   "p/gemini-4-neon",
			wantScore: 1530,
			wantCost:  (0.30 + 0.8) / 0.56,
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
		ruler     string
		effort    string
		model     string
		wantScore float64
		wantErr   bool
	}{
		{name: "qwen_fp8_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8", wantScore: 24},
		{name: "qwen_bf16_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-BF16", wantScore: 24},
		{name: "qwen_int4_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-INT4", wantScore: 24},
		{name: "qwen_nvfp4_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-NVFP4", wantScore: 24},
		{name: "qwen_awq_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-AWQ", wantScore: 24},
		{name: "qwen_gptq_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-GPTQ", wantScore: 24},
		{name: "qwen_fp8_code", domain: "code", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8", wantScore: 31},
		{name: "qwen_fp8_routed_mechanical", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-FP8:auto", wantScore: 24},
		{name: "qwen_unknown_suffix_stays_below_floor", domain: "mechanical", effort: "low", model: "llmgate/Qwen4-35B-A3B-AIR", ruler: "haiku", wantErr: true},
		{name: "qwen_missing_snapshot_score_stays_below_floor", domain: "code", effort: "medium", model: "Qwen3.8-Flash-Next-FP8", ruler: "sonnet", wantErr: true},
		{name: "deepseek_routed_dated_code", domain: "code", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash-1214:auto", wantScore: 41},
		{name: "deepseek_routed_uppercase_code", domain: "code", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash-1214:AUTO", wantScore: 41},
		{name: "deepseek_routed_undated_code", domain: "code", effort: "medium", model: "ms/deepseek-ai/DeepSeek-V4.1-Flash:auto", wantScore: 41},
		{name: "deepseek_undated_code", domain: "code", effort: "medium", model: "llmgate/deepseek-v4.1-flash", wantScore: 41},
		{name: "deepseek_undated_mechanical", domain: "mechanical", effort: "medium", model: "llmgate/deepseek-v4.1-flash", wantScore: 38},
		{name: "deepseek_exact_older_date_code", domain: "code", effort: "medium", model: "llmgate/deepseek-v4.1-flash-1017", wantScore: 35},
		{name: "exact_undated_row_beats_dated_alias", domain: "code", effort: "medium", model: "llmgate/demo-model", wantScore: 44},
		{name: "colon_in_provider_path", domain: "code", effort: "medium", model: "reg:tag/demo-model", wantScore: 44},
		{name: "deepseek_undated_newest_elo", domain: "design", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1709.6},
		{name: "deepseek_undated_newest_vision", domain: "vision", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1278.3},
		{name: "deepseek_undated_conflicting_metric_uses_calendar_newest", domain: "writing", effort: "medium", model: "deepseek-v4.1-flash", wantScore: 1400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRequest(tc.domain, testRoute("p", tc.model, "api", "other", 10, 20))
			r.effort, r.ruler = tc.effort, tc.ruler
			r.snap.state = warmState("p/" + tc.model)
			r.snap.scores = scores
			cfg := Config{}
			d, err := Decide(cfg, r)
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
	r := testRequest("code", testRoute("p", "Qwen3.8-Flash-Next-FP8", "api", "other", 10, 20))
	r.ruler = "sonnet"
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
			r := testRequest("code",
				testRoute("llmgate", tc.expensive, "api", "other", 20, 40),
				testRoute("llmgate", tc.cheap, "api", "other", 0.3, 1.2),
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

func TestDecide_JointModelEffort(t *testing.T) {
	for _, tc := range []struct {
		name, domain, effort, wantEffort string
		wantScore, wantCost              float64
	}{
		{"architecture_uses_measured_xhigh", "architecture", "", "xhigh", 80, (0.52 + 0.05*(60+3.5)) / 0.80},
		{"mechanical_wait_favors_low", "mechanical", "", "low", 50, (0.20 + 0.05*(2+0.5)) / 0.50},
		{"explicit_effort_locks_low", "architecture", "low", "low", 50, (0.20 + 0.05*(60+0.5)) / 0.50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRequest(tc.domain,
				testRoute("p", "multi", "api", "other", 10, 10),
				testRoute("p", "baseline", "api", "other", 10, 10),
			)
			r.effort = tc.effort
			r.snap.scores["multi"] = benchmark{ID: "multi", Eng: 30, Intel: 30, Variants: []benchmark{
				{Effort: "low", Eng: 50, Intel: 50, CostPerTask: 0.20},
				{Effort: "high", Eng: 70, Intel: 70, CostPerTask: 0.35},
				{Effort: "xhigh", Eng: 80, Intel: 80, CostPerTask: 0.52},
				{Effort: "unsupported", Eng: 99, Intel: 99, CostPerTask: 0.01},
				{Effort: "medium", CostPerTask: 0.01},
			}}
			r.snap.scores["baseline"] = benchmark{ID: "baseline", Eng: 45, Intel: 45}
			d, err := Decide(Config{}, r)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Shortlist) != 2 || d.Pick.key() != "p/multi" || d.Pick.Effort != tc.wantEffort {
				t.Fatalf("shortlist = %+v; want two models with p/multi/%s first", d.Shortlist, tc.wantEffort)
			}
			assertNear(t, "score", d.Pick.Score, tc.wantScore)
			assertNear(t, "expected cost", d.Pick.Cost, tc.wantCost)
		})
	}
	t.Run("in_run_effort_exclude_falls_back_without_state_backoff", func(t *testing.T) {
		r := testRequest("architecture", testRoute("p", "multi", "api", "other", 10, 10))
		r.exclude = map[string]bool{effortKey("p", "multi", "xhigh"): true}
		r.snap.scores["multi"] = benchmark{ID: "multi", Eng: 30, Variants: []benchmark{
			{Effort: "high", Eng: 70, CostPerTask: 0.35},
			{Effort: "xhigh", Eng: 80, CostPerTask: 0.52},
		}}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatal(err)
		}
		if d.Pick == nil || d.Pick.Effort != "high" {
			t.Fatalf("pick = %+v, want p/multi at high after excluding xhigh", d.Pick)
		}
	})
}

func TestDecide_SoftBackoffAndExplicitPin(t *testing.T) {
	t.Run("prefers_healthy_route_when_available", func(t *testing.T) {
		r := testRequest("code",
			testRoute("llmgate", "carbon", "free", "gemini", 0, 0),
			testRoute("llmgate", "neon", "free", "gemini", 0, 0),
		)
		r.snap.scores["carbon"] = benchmark{ID: "carbon", Eng: 70}
		r.snap.scores["neon"] = benchmark{ID: "neon", Eng: 65}
		r.snap.state["llmgate/carbon"] = record{Until: r.snap.now + 120, Failures: 1}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatal(err)
		}
		if d.Pick == nil || d.Pick.key() != "llmgate/neon" {
			t.Fatalf("pick = %+v, want healthy llmgate/neon", d.Pick)
		}
		assertDropped(t, d.Dropped, "backoff")
	})

	t.Run("rescues_soft_backoff_when_only_candidate", func(t *testing.T) {
		r := testRequest("code", testRoute("llmgate", "carbon", "free", "gemini", 0, 0))
		r.profile, r.model = "llmgate", "carbon"
		r.snap.state["llmgate/carbon"] = record{Until: r.snap.now + 120, Failures: 1}
		d, err := Decide(Config{}, r)
		if err != nil {
			t.Fatalf("sole soft-backed-off route must not fail closed: %v", err)
		}
		if d.Pick == nil || d.Pick.key() != "llmgate/carbon" {
			t.Fatalf("pick = %+v, want llmgate/carbon", d.Pick)
		}
	})

	t.Run("hard_capability_backoff_fails_closed_unless_full_pin", func(t *testing.T) {
		r := testRequest("code", testRoute("llmgate", "missing", "free", "gemini", 0, 0))
		r.profile, r.model = "llmgate", "missing"
		r.snap.state["llmgate/missing"] = record{Until: r.snap.now + week, Failures: 0}
		if _, err := Decide(Config{}, r); err == nil || !strings.Contains(err.Error(), "backoff") {
			t.Fatalf("unpinned hard capability rejection err = %v, want backoff denial", err)
		}
		r.mode.fullPin = true
		d, err := Decide(Config{}, r)
		if err != nil || d.Pick == nil || d.Pick.key() != "llmgate/missing" {
			t.Fatalf("full pin over backoff: pick=%+v err=%v, want llmgate/missing", d.Pick, err)
		}
	})

	t.Run("settle_transient_short_backoff_and_model_clears_failures", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := os.MkdirAll(filepath.Dir(data("outcomes.jsonl")), 0o700); err != nil {
			t.Fatal(err)
		}
		m := map[string]record{}
		now := int64(10000)
		if err := (outcome{Profile: "llmgate", Model: "carbon", End: now, Failure: "transient"}).settle(m); err != nil {
			t.Fatal(err)
		}
		rec := m["llmgate/carbon"]
		if rec.Failures != 1 || rec.Until != now+120 {
			t.Fatalf("transient first backoff = %+v, want Failures=1 Until=%d", rec, now+120)
		}
		if err := (outcome{Profile: "llmgate", Model: "carbon", End: now + 10, Failure: "model"}).settle(m); err != nil {
			t.Fatal(err)
		}
		rec = m["llmgate/carbon"]
		if rec.Failures != 0 || rec.Until != now+10+week {
			t.Fatalf("model rejection after transient = %+v, want Failures=0 Until=%d", rec, now+10+week)
		}
	})
}
