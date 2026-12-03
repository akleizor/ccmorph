package router

// What the blocked verdict freezes until the week is judged: production
// eligibility is still the legacy gated shortlist, and the shapes a later
// switch would rely on behave as the plan pinned them. These tests fail if
// someone switches the picker over, deletes a gate, or stops recording the
// shadow — each is a change that must wait for a switch verdict.

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func weekLabels(ls map[string]Label) func(string, string) (Label, bool) {
	return func(_, m string) (Label, bool) { l, ok := ls[m]; return l, ok }
}

// The legacy gates still veto in production eligibility: tier equality, the
// kind's top-two families on a top task, disabled/reserved/unavailable/
// spent-pool profiles, and one model per family.
func TestShadowWeekBlockedVerdictKeepsTheLegacyGates(t *testing.T) {
	kinds := map[string][]string{"code": {"claude", "gpt", "gemini"}}
	labels := weekLabels(map[string]Label{
		"terra-mid":  {Tier: "mid", Family: "gpt"},
		"qwen-small": {Tier: "small", Family: "qwen"},
		"gem-top":    {Tier: "top", Family: "gemini"},
		"cl-top":     {Tier: "top", Family: "claude"},
		"s-pend":     {Tier: "mid", Family: "gpt"},
	})
	profiles := []Profile{
		{Name: "gw", Class: "subscription", Enabled: true, Models: []string{"terra-mid", "qwen-small"}},
		{Name: "off", Enabled: false, Models: []string{"terra-mid"}},
		{Name: "resv", Reserved: true, Enabled: true, Models: []string{"terra-mid"}},
		{Name: "cool", Enabled: true, UnavailableUntil: 2000, Models: []string{"terra-mid"}},
		{Name: "spent", Enabled: true, Models: []string{"s-pend"},
			Windows: []Window{{Models: []string{"s-pend"}, Used: 1, ResetsAt: 2000}}},
	}
	has := func(out []Option, m string) bool {
		return slices.ContainsFunc(out, func(o Option) bool { return o.Model == m })
	}
	out, dropped, err := Options(Task{Kind: "code", Tier: "mid"}, profiles, labels, kinds, 1000, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if !has(out, "terra-mid") {
		t.Fatalf("the eligible model was dropped: %v", dropped)
	}
	for want := range map[string]bool{"qwen-small: not mid tier": true, "off: disabled": true,
		"resv: reserved": true, "cool: unavailable": true, "s-pend: its quota pool is used up": true} {
		if !slices.Contains(dropped, "gw/"+want) && !slices.Contains(dropped, want) {
			// pool/tier drops are reported as profile/model: reason, profiles as name: reason
			found := false
			for _, d := range dropped {
				if strings.Contains(d, want) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected the drop %q, got %v", want, dropped)
			}
		}
	}
	out, dropped, err = Options(Task{Kind: "code", Tier: "top"}, []Profile{
		{Name: "gw", Enabled: true, Models: []string{"gem-top", "cl-top"}},
	}, labels, kinds, 1000, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if has(out, "gem-top") || !slices.Contains(dropped, "gw/gem-top: outside the kind's top two families") {
		t.Errorf("the third family reached a top task: %v / %v", out, dropped)
	}
	if !has(out, "cl-top") {
		t.Errorf("an ordered family was dropped from top: %v", dropped)
	}
}

// The switch-mode shape (the shadow pool, pin.AnyTier) stays as pinned: every
// usable model whatever its tier, each served version its own arm, while
// only/model pins and usability still filter. If a switch ever lands, this is
// the eligibility it must keep.
func TestShadowWeekSwitchModeListStaysFrozenUntilASwitch(t *testing.T) {
	kinds := map[string][]string{"code": {"claude", "gpt"}}
	labels := weekLabels(map[string]Label{
		"qwen-small": {Tier: "small", Family: "qwen"},
		"flash-old":  {Tier: "mid", Family: "gemini-flash"},
		"flash-new":  {Tier: "mid", Family: "gemini-flash"},
	})
	profiles := []Profile{{Name: "gw", Class: "free", Enabled: true,
		Models: []string{"qwen-small", "flash-old", "flash-new"}}}
	out, _, err := Options(Task{Kind: "code", Tier: "top"}, profiles, labels, kinds, 1000, Pin{AnyTier: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"qwen-small", "flash-old", "flash-new"} {
		if !slices.ContainsFunc(out, func(o Option) bool { return o.Model == m }) {
			t.Errorf("the shadow pool lost %s: %v", m, out)
		}
	}
	// Production (no AnyTier) still collapses to one per family and keeps the
	// newest: the freeze is about the shadow pool, not a licence to widen Decide.
	out, _, err = Options(Task{Kind: "code", Tier: "mid"}, profiles, labels, kinds, 1000, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	gemini := 0
	for _, o := range out {
		if o.Family == "gemini-flash" {
			gemini++
		}
	}
	if gemini != 1 {
		t.Errorf("production eligibility kept %d models of one family", gemini)
	}
	// Pins still bind inside the shadow pool.
	out, _, err = Options(Task{Kind: "code", Tier: "top"}, profiles, labels, kinds, 1000, Pin{AnyTier: true, Only: []string{"flash-old"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Model != "flash-old" {
		t.Errorf("pin.Only did not bind the shadow pool: %v", out)
	}
}

// Evidence, not labels, moves the pick: an older served model with earned
// passes beats an unseen newer one at equal cost, and a label that only
// changes the prior never removes an arm from eligibility.
func TestShadowWeekEvidencePicksTheOlderModelWhenHistorySaysSo(t *testing.T) {
	oldArm := arm{"flash-old", "code", "mid"}
	newArm := arm{"flash-new", "code", "mid"}
	s := banditStats{
		beliefs: map[arm]belief{oldArm: {pass: 6, fail: 0}},
		took:    map[arm]durations{oldArm: {60, 6}, newArm: {60, 6}},
		task:    map[[2]string]durations{{"code", "mid"}: {120, 12}},
		all:     durations{120, 12},
	}
	opt := func(m string) Option {
		return Option{Profile: "gw", Model: m, Family: "gemini-flash", Tier: "mid", Class: "free", Effort: Efforts["mid"]}
	}
	task := Task{Kind: "code", Tier: "mid"}
	c := Config{Labels: map[string]Label{"flash-old": {Tier: "mid", Family: "gemini-flash"},
		"flash-new": {Tier: "mid", Family: "gemini-flash"}}}
	got := shadowPick(c, []Option{opt("flash-new"), opt("flash-old")}, task, s, rand.New(rand.NewPCG(1, 1)))
	if got == nil || got.Model != "flash-old" {
		t.Fatalf("six earned passes did not beat an unseen newer model of equal cost: %+v", got)
	}
	// The same arm lowered in the labels: the prior moves, eligibility does not.
	c.Labels["flash-old"] = Label{Tier: "small", Family: "gemini-flash"}
	lowered := shadowPick(c, []Option{opt("flash-new"), opt("flash-old")}, task, s, rand.New(rand.NewPCG(1, 1)))
	if lowered == nil {
		t.Fatal("a lowered label removed an arm from the picker")
	}
	if lowered.Model == "flash-old" && lowered.P == got.P {
		t.Errorf("the label prior did not move the sampled belief: %v then %v", got.P, lowered.P)
	}
	if _, ok := s.beliefs[oldArm]; !ok {
		t.Fatal("fixture lost the earned evidence")
	}
}
