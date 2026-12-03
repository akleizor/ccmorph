package router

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
func TestShadowWeekRemovalKeepsTheLegacyGates(t *testing.T) {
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
	got := shadowPick(0, c, []Option{opt("flash-new"), opt("flash-old")}, task, s, rand.New(rand.NewPCG(1, 1)))
	if got == nil || got.Model != "flash-old" {
		t.Fatalf("six earned passes did not beat an unseen newer model of equal cost: %+v", got)
	}
	// The same arm lowered in the labels: the prior moves, eligibility does not.
	c.Labels["flash-old"] = Label{Tier: "small", Family: "gemini-flash"}
	lowered := shadowPick(0, c, []Option{opt("flash-new"), opt("flash-old")}, task, s, rand.New(rand.NewPCG(1, 1)))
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
