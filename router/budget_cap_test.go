package router

import (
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
