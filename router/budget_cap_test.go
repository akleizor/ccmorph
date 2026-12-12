package router

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBudgetCapDropsExhaustedProfile(t *testing.T) {
	now := float64(time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC).Unix())
	reset := now + 10*86400
	profiles := []Profile{
		{
			Name:    "capped",
			Class:   "budget",
			Enabled: true,
			Models:  []string{"claude-opus-5-5"},
			Windows: []Window{{Name: "month", Used: 1, ResetsAt: reset, Length: 31 * 86400}},
		},
		{
			Name:    "open",
			Class:   "budget",
			Enabled: true,
			Models:  []string{"claude-opus-5-5"},
			Windows: []Window{{Name: "month", Used: 0.4, ResetsAt: reset, Length: 31 * 86400}},
		},
	}
	labels := func(_, _ string) (Label, bool) {
		return Label{Family: "claude", Tier: "top", Price: 15}, true
	}
	opts, dropped, err := Options(Task{Kind: "code", Tier: "top"}, profiles, labels, defaultKinds, now, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].Profile != "open" {
		t.Fatalf("opts = %+v, want only open", opts)
	}
	found := false
	for _, d := range dropped {
		if strings.Contains(d, "capped: monthly budget cap reached") {
			found = true
		}
	}
	if !found {
		t.Fatalf("dropped = %v, want capped monthly budget cap reached", dropped)
	}
}

func TestHardFailureRecognizesMonthlyBudgetCap(t *testing.T) {
	got := hardFailure("monthly budget cap reached for profile 'capped' ($500.00 / $500.00)", false, "")
	if got != "quota" {
		t.Fatalf("hardFailure = %q, want quota", got)
	}
}

func TestCachedOnlyAndDisabledProfilesSkipUsageSpendScan(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	for name, conf := range map[string]string{
		"off": "type=apikey\nbase_url=https://example.test\nmodel=sonnet\nmonthly_budget_usd=20\n",
		"on":  "type=sub\nmonthly_budget_usd=50\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Profiles: map[string]ProfileConfig{
		"off": {Disabled: true},
	}}

	var scanned []string
	prev := monthSpendUSD
	monthSpendUSD = func(name string) (float64, error) {
		scanned = append(scanned, name)
		return 60, nil
	}
	t.Cleanup(func() { monthSpendUSD = prev })

	// cachedOnly (status, report, PreToolUse hooks) must never scan the usage store.
	_, _ = Profiles(cfg, false, true, nil)
	if len(scanned) != 0 {
		t.Fatalf("cachedOnly Profiles scanned usage store for %v, want none", scanned)
	}

	// Non-cached Profiles scans only enabled profiles missing a month window,
	// never disabled profiles, and synthesizes the exhausted month window.
	ps, _ := Profiles(cfg, false, false, nil)
	if len(scanned) != 1 || scanned[0] != "on" {
		t.Fatalf("live Profiles scanned %v, want [on]", scanned)
	}
	for _, p := range ps {
		if p.Name == "on" && !budgetSpent(p, nowSec()) {
			t.Fatalf("enabled profile over monthly_budget_usd must report budgetSpent: %+v", p.Windows)
		}
	}
}
