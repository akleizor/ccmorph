package router

// The week report's latency measure: Decide timed with and without the
// shadow on identical cached inputs, as paired offline samples.
//
//   - the seam: Decide's shadow call goes through decideShadow. The default
//     IS shadowWithin, so the production path is the one that gets timed;
//     the no-shadow side replaces it on a test-only path. Nothing ships two
//     selectors behind a flag.
//   - the inputs are one cached profile conf, one ledger and config labels:
//     no decider (NoDecider plus nil), no worker, and no live quota — the
//     test's QuotaInput is nil, so readQuota reads only its cache.
//   - the report reads p95 by nearest rank from the supplied paired samples
//     (TestShadowWeekReportGolden shows "unavailable" when they are absent),
//     and the report labels them benchmark samples, never historical route
//     duration — those are the cost report's finished-ts baseline.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// shadowWeekHome builds an isolated router home: one gateway profile serving
// a small/mid/top triple, with labels, and a history ledger.
func shadowWeekHome(t *testing.T) (state string) {
	t.Helper()
	state, xdg := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("XDG_STATE_HOME", xdg)
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "") // an operator's conf redirect must not reach the fixture
	conf := "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=terra-mid\n" +
		"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=qwen-small\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=opus-top\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		model, tier string
		n           int
	}{{"qwen-small", "small", 30}, {"terra-mid", "mid", 30}, {"opus-top", "top", 30}} {
		for i := range m.n {
			ledgerAppend(Row{"model": m.model, "kind": "code", "tier": m.tier, "ts": 1000.0 + float64(i),
				"accepted": i%4 != 0, "accepted_at": 1001.0 + float64(i), "finished": 1060.0 + float64(i)})
		}
	}
	return state
}

func shadowWeekConfig() Config {
	c, _ := LoadConfig()
	c.Profiles = map[string]ProfileConfig{"gw": {Class: "free"}}
	c.Labels = map[string]Label{
		"terra-mid":  {Tier: "mid", Family: "gpt"},
		"qwen-small": {Tier: "small", Family: "qwen"},
		"opus-top":   {Tier: "top", Family: "claude"},
	}
	return c
}

// The default seam IS the production shadow call: Decide, unaltered, still
// records the bandit pick beside the real one.
func TestShadowWeekSeamDefaultIsProductionShadow(t *testing.T) {
	shadowWeekHome(t)
	if reflect.ValueOf(decideShadow).Pointer() != reflect.ValueOf(shadowWithin).Pointer() {
		t.Fatal("Decide's shadow seam no longer defaults to shadowWithin")
	}
	c := shadowWeekConfig()
	d, err := Decide(c, Request{Prompt: "fix the bug", Kind: "code", Tier: "mid", NoDecider: true})
	if err != nil || d.Pick == nil || d.Shadow == nil {
		t.Fatalf("the production path stopped running the shadow: %+v %v", d, err)
	}
}

// Both modes run the same full Decide on identical inputs and return the
// same real pick: the seam removes the shadow's work and nothing else.
// No wall-clock threshold is asserted — CI machines vary; the p95 rule is
// judged from the supplied benchmark samples, not from this test's clock.
func TestShadowWeekDecideRunsBothModesOnIdenticalInputs(t *testing.T) {
	shadowWeekHome(t)
	c := shadowWeekConfig()
	old := decideShadow
	defer func() { decideShadow = old }()
	for _, tier := range Tiers {
		req := Request{Prompt: "fix the bug", Kind: "code", Tier: tier, NoDecider: true}
		dWith, err := Decide(c, req)
		if err != nil || dWith.Pick == nil || dWith.Shadow == nil {
			t.Fatalf("%s with shadow: %+v %v", tier, dWith, err)
		}
		decideShadow = func(time.Time, func() *Shadow) *Shadow { return nil }
		dWithout, err := Decide(c, req)
		if err != nil || dWithout.Pick == nil {
			t.Fatalf("%s without shadow: %+v %v", tier, dWithout, err)
		}
		if dWithout.Shadow != nil {
			t.Errorf("%s: the no-shadow mode still sampled: %+v", tier, dWithout.Shadow)
		}
		if dWithout.Pick.Profile != dWith.Pick.Profile || dWithout.Pick.Model != dWith.Pick.Model {
			t.Errorf("%s: the real pick moved between modes: %v/%s vs %v/%s", tier,
				dWithout.Pick.Profile, dWithout.Pick.Model, dWith.Pick.Profile, dWith.Pick.Model)
		}
		decideShadow = old
	}
}

// The paired benchmark: 60 alternating with/without runs per tier on the same
// cached inputs, on a regular and a scaled-up ledger, emitted as the report's
// latency input. Opt-in: CI skips it; the owner runs it against the supplied
// sanitized snapshot for the verdict. It asserts the PAIRING (same pick each
// side, samples positive), never a millisecond figure.
func TestShadowWeekPairedBenchmarkOptIn(t *testing.T) {
	out := os.Getenv("CCMORPH_SHADOW_WEEK_BENCH_OUT")
	if out == "" {
		t.Skip("set CCMORPH_SHADOW_WEEK_BENCH_OUT to a path to run 60 paired Decide runs per tier and emit the report's latency samples")
	}
	shadowWeekHome(t)
	c := shadowWeekConfig()
	if _, err := os.Stat(ledgerPath()); err != nil {
		t.Fatalf("the fixture ledger is not where the router reads it (%s): %v", ledgerPath(), err)
	}
	old := decideShadow
	defer func() { decideShadow = old }()
	// Ordered, not a map: regular runs on the small ledger first, then the
	// scaled pass grows the very ledger the router reads, so "regular" can
	// never measure the grown file.
	sizes := []struct {
		name string
		grow func()
	}{
		{"regular", func() {}},
		{"scaled", func() { // a ledger one order bigger: the shadow's cost grows with it
			for i := range 3000 {
				ledgerAppend(Row{"model": "terra-mid", "kind": "code", "tier": "mid", "ts": 2000.0 + float64(i),
					"accepted": true, "accepted_at": 2001.0 + float64(i), "finished": 2060.0 + float64(i)})
			}
		}},
	}
	report := map[string]map[string]map[string][]float64{}
	for _, sz := range sizes {
		sz.grow()
		report[sz.name] = map[string]map[string][]float64{}
		for _, tier := range Tiers {
			samples := map[string][]float64{modeWithShadow: {}, modeNoShadow: {}}
			for i := range 60 { // alternating: the same inputs, each mode, back to back
				req := Request{Prompt: "fix the bug", Kind: "code", Tier: tier, NoDecider: true}
				dWith := timeDecide(c, req)
				decideShadow = func(time.Time, func() *Shadow) *Shadow { return nil }
				dWithout := timeDecide(c, req)
				decideShadow = old
				if dWith.pick != dWithout.pick {
					t.Fatalf("%s/%s/%d: paired runs picked %s and %s", sz.name, tier, i, dWith.pick, dWithout.pick)
				}
				if dWith.shadow == nil || dWithout.shadow != nil {
					t.Fatalf("%s/%s/%d: the modes were not the modes: shadow %+v/%v", sz.name, tier, i, dWith.shadow, dWithout.shadow)
				}
				samples[modeWithShadow] = append(samples[modeWithShadow], dWith.ms)
				samples[modeNoShadow] = append(samples[modeNoShadow], dWithout.ms)
			}
			for _, name := range []string{modeWithShadow, modeNoShadow} {
				for _, ms := range samples[name] {
					if ms <= 0 {
						t.Fatalf("%s/%s/%s: a Decide run timed at %v ms", sz.name, tier, name, ms)
					}
				}
			}
			if len(samples[modeWithShadow]) != len(samples[modeNoShadow]) {
				t.Fatalf("%s/%s: modes ran %d and %d runs — not paired", sz.name, tier,
					len(samples[modeWithShadow]), len(samples[modeNoShadow]))
			}
			report[sz.name][tier] = samples
		}
	}
	b, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote paired samples to %s", out)
}

type timedDecide struct {
	pick   string
	shadow *Shadow
	ms     float64
}

func timeDecide(c Config, r Request) timedDecide {
	start := time.Now()
	d, err := Decide(c, r)
	if err != nil || d.Pick == nil {
		panic(err) // the fixture decides; a failure here is a broken fixture
	}
	return timedDecide{pick: d.Pick.Profile + "/" + d.Pick.Model, shadow: d.Shadow, ms: float64(time.Since(start)) / float64(time.Millisecond)}
}

// The benchmark entry for the same measurement, for `go test -bench`.
func BenchmarkShadowWeekDecide(b *testing.B) {
	state := b.TempDir()
	b.Setenv("CCMORPH_STATE_DIR", state)
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	b.Setenv("MODEL_WINDOW_PROFILE_CONF", "") // an operator's conf redirect must not reach the fixture
	if err := os.WriteFile(filepath.Join(state, "gw.conf"),
		[]byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=terra-mid\nenv.ANTHROPIC_DEFAULT_HAIKU_MODEL=qwen-small\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=opus-top\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	for i := range 1283 { // the day-zero ledger size
		ledgerAppend(Row{"model": "terra-mid", "kind": "code", "tier": "mid", "ts": float64(i), "accepted": true, "accepted_at": float64(i) + 1, "finished": float64(i) + 61})
	}
	c := shadowWeekConfig()
	for _, tier := range Tiers {
		r := Request{Prompt: "fix the bug", Kind: "code", Tier: tier, NoDecider: true}
		b.Run(tier, func(b *testing.B) {
			for range b.N {
				if _, err := Decide(c, r); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
