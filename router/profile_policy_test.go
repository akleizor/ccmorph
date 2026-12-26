package router

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/quota"
)

func TestServedClassNeverDefaultsFree(t *testing.T) {
	cases := []struct {
		name   string
		fields map[string]string
		want   string
	}{
		{"empty", map[string]string{}, "api"},
		{"unknown-type", map[string]string{"type": "mystery"}, "api"},
		{"apikey-no-budget", map[string]string{"type": "apikey", "base_url": "https://example.test"}, "api"},
		{"proxy-no-budget", map[string]string{"type": "proxy", "base_url": "https://example.test"}, "api"},
		{"unknown-provider", map[string]string{"type": "provider", "provider": "other"}, "api"},
		{"apikey-zero-budget", map[string]string{"type": "apikey", "monthly_budget_usd": "0"}, "api"},
		{"apikey-negative-budget", map[string]string{"type": "apikey", "monthly_budget_usd": "-10"}, "api"},
		{"apikey-invalid-budget", map[string]string{"type": "apikey", "monthly_budget_usd": "abc"}, "api"},
		{"apikey-nan-budget", map[string]string{"type": "apikey", "monthly_budget_usd": "NaN"}, "api"},
		{"apikey-valid-budget", map[string]string{"type": "apikey", "monthly_budget_usd": "25.5"}, "budget"},
		{"sub", map[string]string{"type": "sub"}, "subscription"},
		{"token", map[string]string{"type": "token"}, "subscription"},
		{"provider-codex", map[string]string{"type": "provider", "provider": "codex"}, "subscription"},
		{"provider-antigravity", map[string]string{"type": "provider", "provider": "antigravity"}, "subscription"},
		{"provider-agy", map[string]string{"type": "provider", "provider": "agy"}, "subscription"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := servedClassFromFields(tc.fields); got != tc.want {
				t.Fatalf("servedClassFromFields(%v) = %q, want %q", tc.fields, got, tc.want)
			}
		})
	}
}

func TestClassOverrideFailsClosedAndAllowsExplicitFree(t *testing.T) {
	t.Run("classWithOverride", func(t *testing.T) {
		cases := []struct {
			name     string
			override string
			served   string
			want     string
		}{
			{"empty-both", "", "", "api"},
			{"unknown-served", "", "unknown", "api"},
			{"unexplicit-free-served", "", "free", "api"},
			{"served-subscription", "", "subscription", "subscription"},
			{"served-budget", "", "budget", "budget"},
			{"explicit-free", "free", "api", "free"},
			{"explicit-free-case-space", " FREE ", "api", "free"},
			{"bogus-override-fails-closed", "bogus", "subscription", "api"},
			{"unknown-override-over-free-served", "unknown", "free", "api"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := Config{Profiles: map[string]ProfileConfig{"gw": {Class: tc.override}}}
				if got := classWithOverride(c, "gw", tc.served); got != tc.want {
					t.Fatalf("classWithOverride(%q, %q) = %q, want %q", tc.override, tc.served, got, tc.want)
				}
			})
		}
	})

	t.Run("poolClassWithOverride", func(t *testing.T) {
		cases := []struct {
			name     string
			override string
			base     string
			want     string
		}{
			{"inherits-explicit-parent-free", "", "free", "free"},
			{"missing-base-fails-closed", "", "", "api"},
			{"unknown-base-fails-closed", "", "bogus", "api"},
			{"explicit-pool-free", "free", "api", "free"},
			{"explicit-pool-api-overrides-free", "api", "free", "api"},
			{"bogus-pool-override-never-inherits-free", "typo", "free", "api"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := Config{Profiles: map[string]ProfileConfig{"agy:p": {Class: tc.override}}}
				if got := poolClassWithOverride(c, "agy", "agy:p", tc.base); got != tc.want {
					t.Fatalf("poolClassWithOverride(%q, %q) = %q, want %q", tc.override, tc.base, got, tc.want)
				}
			})
		}
	})

	t.Run("effectiveProfileClass-and-Profiles-lambda", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("CCMORPH_STATE_DIR", root)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
		for name, body := range map[string]string{
			"gw":    "type=apikey\nbase_url=https://example.test\nmodel=m1\n",
			"notyp": "model=m2\n",
			"free":  "type=apikey\nbase_url=https://example.test\nmodel=m3\n",
			"bogus": "type=apikey\nbase_url=https://example.test\nmodel=m4\n",
			"split": "type=apikey\nbase_url=https://example.test\nmodel=m5\n",
		} {
			if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		c := Config{Profiles: map[string]ProfileConfig{
			"free":        {Class: "free"},
			"bogus":       {Class: "cheep"},
			"split":       {Class: "free"},
			"split:sub1":  {Class: "api"},
			"split:bad1":  {Class: "typo"},
			"split:child": {},
		}}
		if got := effectiveProfileClass(c, "missing"); got != "api" {
			t.Fatalf("effectiveProfileClass(missing) = %q, want api", got)
		}
		if got := effectiveProfileClass(c, "split:child"); got != "free" {
			t.Fatalf("effectiveProfileClass(split:child) = %q, want free", got)
		}
		if got := effectiveProfileClass(c, "split:sub1"); got != "api" {
			t.Fatalf("effectiveProfileClass(split:sub1) = %q, want api", got)
		}
		if got := effectiveProfileClass(c, "split:bad1"); got != "api" {
			t.Fatalf("effectiveProfileClass(split:bad1) = %q, want api", got)
		}

		ps, _ := Profiles(c, false, true, []string{"gw", "notyp", "free", "bogus"})
		byName := map[string]Profile{}
		for _, p := range ps {
			byName[p.Name] = p
		}
		for _, name := range []string{"gw", "notyp", "bogus"} {
			p, ok := byName[name]
			if !ok {
				t.Fatalf("missing profile %q in %+v", name, ps)
			}
			if p.Class != "api" {
				t.Fatalf("profile %s class = %q, want api", name, p.Class)
			}
			if _, lam, _, _ := quotaPrice(p, nowSec(), "m1"); lam != 1 {
				t.Fatalf("profile %s lambda = %v, want 1 (never free)", name, lam)
			}
		}
		if p := byName["free"]; p.Class != "free" {
			t.Fatalf("explicit free profile class = %q, want free", p.Class)
		} else if _, lam, _, _ := quotaPrice(p, nowSec(), "m3"); lam != 0 {
			t.Fatalf("explicit free profile lambda = %v, want 0", lam)
		}
	})
}

func TestSweepTargetsNormalizesAndFailsClosed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	for _, name := range []string{"upper", "bogus", "api", "bud"} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte("type=apikey\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := Config{Profiles: map[string]ProfileConfig{
		"upper": {Class: " SUBSCRIPTION "},
		"bogus": {Class: "typo"},
		"bud":   {Class: "budget"},
	}}
	got := sweepTargets(c, nil, []string{"upper", "bogus", "api", "bud"}, false)
	if !slices.Equal(got, []string{"upper", "bud"}) {
		t.Fatalf("sweepTargets = %v, want [upper bud]", got)
	}
}

func TestDisabledModelsAndAdvisorOnlyNeverBypass(t *testing.T) {
	c := Config{
		DisabledModels: []string{"", "   ", "claude-opus-5", "gpt-5[1m]", "  Qwen-3  "},
		AdvisorOnly:    []string{"", "   ", " Advisor "},
	}
	base := ProfileConfig{DisabledModels: []string{"gemini-4-carbon-low"}}
	ov := ProfileConfig{DisabledModels: []string{"pool-blocked"}}

	blocked := []string{
		"",
		"   ",
		"claude-opus-5",
		"claude-opus-5[1m]",
		"CLAUDE-OPUS-5",
		" claude-opus-5[1M] ",
		"claude-fable-5-dd-5-supo-edualc", // cloaked claude-opus-5
		"gpt-5",
		"qwen-3",
		"gemini-4-carbon-low",
		"pool-blocked",
		"pool-blocked[1m]",
		"my-advisor-v2",
		"MY-ADVISOR-V2[1m]",
		"claude-fable-5-dd-2v-rosivda-ym", // cloaked my-advisor-v2
	}
	for _, m := range blocked {
		if modelRoutable(c, base, ov, m) {
			t.Errorf("modelRoutable(%q) = true, want false", m)
		}
	}
	allowed := []string{"claude-sonnet-5", "gemini-4-carbon-high", "gpt-6"}
	for _, m := range allowed {
		if !modelRoutable(c, base, ov, m) {
			t.Errorf("modelRoutable(%q) = false, want true", m)
		}
	}

	// End-to-end check on both non-split and split-pool profiles.
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	if err := os.WriteFile(filepath.Join(root, "gw.conf"),
		[]byte("type=apikey\nmodel=claude-opus-5[1m]\nenv.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5\nenv.ANTHROPIC_DEFAULT_FABLE_MODEL=my-advisor-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "agy.conf"),
		[]byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := savePoolRegistry(map[string]PoolRecord{
		"agy:mix": {Conf: "agy", Slug: "mix", Models: []string{"gemini-4-carbon-low", "gemini-4-carbon-high", "pool-blocked[1m]", "my-advisor-v2[1m]", "claude-opus-5[1m]"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DisabledModels: []string{"claude-opus-5"},
		AdvisorOnly:    []string{"advisor"},
		Profiles: map[string]ProfileConfig{
			"agy":     {DisabledModels: []string{"gemini-4-carbon-low"}},
			"agy:mix": {DisabledModels: []string{"pool-blocked"}},
		},
	}
	ps, _ := Profiles(cfg, false, true, nil)
	byName := map[string]Profile{}
	for _, p := range ps {
		byName[p.Name] = p
	}
	if got := byName["gw"].Models; !slices.Equal(got, []string{"claude-sonnet-5"}) {
		t.Fatalf("gw.Models = %v, want [claude-sonnet-5]", got)
	}
	if got := byName["agy:mix"].Models; !slices.Equal(got, []string{"gemini-4-carbon-high"}) {
		t.Fatalf("agy:mix.Models = %v, want [gemini-4-carbon-high]", got)
	}
}

func TestLabelerImageGenAndVisionPointerOverride(t *testing.T) {
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const model = "local/muse-glimmer-1.5"
	if err := writeJSON(labelCachePath(model), Label{
		Family:   "local",
		Tier:     "small",
		Source:   "decider",
		Vision:   new(false),
		ImageGen: new(true),
	}); err != nil {
		t.Fatal(err)
	}
	ps := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{model}}}

	// Explicit false/true overrides cached true/false without calling decider.
	if err := os.WriteFile(ConfigPath(), []byte(`{"labels":{"local/muse-glimmer-1.5":{"image_gen":false,"vision":true}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfgOverride, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	labels := labeler(cfgOverride, ps, nil, time.Time{}, true)
	got, ok := labels("gw", model)
	if !ok || got.Source != "decider" {
		t.Fatalf("override label = %+v, %v; want decider source", got, ok)
	}
	if got.ImageGen == nil || *got.ImageGen {
		t.Fatalf("override ImageGen = %v, want *false", got.ImageGen)
	}
	if got.Vision == nil || !*got.Vision {
		t.Fatalf("override Vision = %v, want *true", got.Vision)
	}

	// Omitting ImageGen preserves cached true.
	cfgKeep := Config{Labels: map[string]Label{
		model: {Family: "muse"},
	}}
	keep, _ := labeler(cfgKeep, ps, nil, time.Time{}, true)("gw", model)
	if keep.Family != "muse" || keep.ImageGen == nil || !*keep.ImageGen {
		t.Fatalf("omit ImageGen label = %+v, want family=muse ImageGen=*true", keep)
	}
}

func TestTrimModelsAndMonthWindow(t *testing.T) {
	got := trimModels([]string{"b[1m]", "", "a", "b", "a[1M]", "excl"}, map[string]string{"excluded_models": "excl"})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("trimModels = %v, want [a b]", got)
	}
	now := float64(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC).Unix())
	w := monthWindow(75, 50, now)
	if w.Name != "month" || w.Used != 1 || w.ResetsAt <= now || w.Length <= 0 {
		t.Fatalf("monthWindow = %+v, want clamped used=1 over active month", w)
	}
	if base, pool, isPool := splitPoolName("agy:gemini"); !isPool || base != "agy" || pool != "gemini" {
		t.Fatalf("splitPoolName(agy:gemini) = (%q, %q, %v)", base, pool, isPool)
	}
	if _, _, isPool := splitPoolName("plain"); isPool {
		t.Fatalf("splitPoolName(plain) unexpectedly reported pool")
	}
	if _, _, isPool := splitPoolName(":orphan"); isPool {
		t.Fatalf("splitPoolName(:orphan) unexpectedly reported pool")
	}
	reg := map[string]PoolRecord{
		"agy:gemini": {Conf: "agy", Slug: "gemini", Models: []string{"gemini-4-carbon"}},
	}
	if id := resolvePoolForModelFrom(reg, "agy", "gemini-4-carbon[1m]"); id != "agy:gemini" {
		t.Fatalf("resolvePoolForModelFrom = %q, want agy:gemini", id)
	}
	used := 0.1
	reset := int64(now) + 3600
	if gs := extractPoolGroups(quota.Entry{Windows: []quota.Window{
		{ID: "7d", Label: "7d A", Used: &used, ResetsAt: &reset, Models: []string{"m1[1m]", "m1"}},
		{ID: "7d", Label: "7d B", Used: &used, ResetsAt: &reset, Models: []string{"m2"}},
	}}); len(gs) != 2 || !slices.Equal(gs[0].models, []string{"m1"}) {
		t.Fatalf("extractPoolGroups = %+v, want 2 trimmed disjoint pools", gs)
	}
}
