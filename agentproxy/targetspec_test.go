package agentproxy

import (
	"strings"
	"testing"
)

// Every tier lookup outside TargetSpec and the pin hook normalizes with
// modelid.TierWord; these pins arrive raw from the caller (`@ccmorph x/OPUS`,
// `x/opus[1m]`), so TargetSpec and pinnedModel must ask the tier question the
// same way: a window-marked or uppercase alias resolves a configured tier,
// matches a first-party asked family, and a strict unconfigured one is rejected
// with ErrNoConcreteModel instead of leaking the literal (GH-1540).
func TestWindowMarkedAndUppercaseTierPins(t *testing.T) {
	gw := TargetSpec{Tiers: map[string]string{"opus": "gpt-6-astra"}}
	fp := TargetSpec{FirstParty: true}

	t.Run("local proxy Resolve", func(t *testing.T) {
		cases := []struct {
			pick, asked, want string
			spec              TargetSpec
			strict            bool
		}{
			{"opus", "claude-sonnet-5-5", "gpt-6-astra", gw, false},
			{"opus[1m]", "claude-sonnet-5-5", "gpt-6-astra", gw, false},
			{"OPUS", "claude-sonnet-5-5", "gpt-6-astra", gw, false},
			{"opus[1m]", "claude-sonnet-5-5", "gpt-6-astra", gw, true},
			{"OPUS", "claude-sonnet-5-5", "gpt-6-astra", gw, true},
			{"OPUS", "claude-opus-5-5", "claude-opus-5-5", fp, true},
			{"opus[1m]", "claude-opus-5-5", "claude-opus-5-5", fp, true},
			{"opus[1m]", "claude-opus-5-5", "claude-opus-5-5", fp, false},
		}
		for _, c := range cases {
			got, err := c.spec.Resolve(Pick{Word: "t", Model: c.pick, Strict: c.strict}, c.asked, false)
			if err != nil || got != c.want {
				t.Errorf("Resolve(%q, asked %q, strict=%v) = %q, %v; want %q", c.pick, c.asked, c.strict, got, err, c.want)
			}
		}
	})

	t.Run("unconfigured strict tier never leaks a literal upstream", func(t *testing.T) {
		none := TargetSpec{Tiers: map[string]string{"sonnet": "gpt-6-astra"}}
		for _, pick := range []string{"opus", "OPUS", "opus[1m]"} {
			got, err := none.Resolve(Pick{Word: "t", Model: pick, Strict: true}, "claude-sonnet-5-5", false)
			if err == nil || !strings.Contains(err.Error(), "no concrete model") || got != "" {
				t.Errorf("strict unconfigured %q: got %q, %v; want ErrNoConcreteModel", pick, got, err)
			}
		}
	})

	t.Run("edge resolveExplicit", func(t *testing.T) {
		for _, pick := range []string{"opus", "opus[1m]", "OPUS"} {
			if got := gw.explicitModel(Pick{Model: pick}, "", true); got != "gpt-6-astra" {
				t.Errorf("edge auto pickModel(%q) = %q, want gpt-6-astra", pick, got)
			}
			if got, err := gw.resolveExplicit(Pick{Model: pick, Strict: true}, "claude-sonnet-5-5", true); err != nil || got != "gpt-6-astra" {
				t.Errorf("edge strict %q: got %q, %v; want gpt-6-astra", pick, got, err)
			}
			if got, err := fp.resolveExplicit(Pick{Model: pick, Strict: true}, "claude-opus-5-5", true); err != nil || got != "claude-opus-5-5" {
				t.Errorf("edge first-party strict %q: got %q, %v; want claude-opus-5-5", pick, got, err)
			}
			if _, err := (TargetSpec{}).resolveExplicit(Pick{Model: pick, Strict: true}, "claude-sonnet-5-5", true); err == nil {
				t.Errorf("edge strict unconfigured %q: want ErrNoConcreteModel", pick)
			}
		}
		// Even a model_map entry the author spelled as a tier reaches the strict
		// check as the tier it is, never as a literal upstream.
		mm := TargetSpec{ModelMap: map[string]string{"gpt-x": "OPUS"}}
		if _, err := mm.resolveExplicit(Pick{Model: "gpt-x", Strict: true}, "claude-opus-5-5", true); err == nil {
			t.Error("edge strict pick mapped to a literal tier spelling: want ErrNoConcreteModel")
		}
	})

	t.Run("AdapterModel", func(t *testing.T) {
		for _, pick := range []string{"opus", "opus[1m]", "OPUS"} {
			if got, err := gw.AdapterModel(Pick{Model: pick}); err != nil || got != "gpt-6-astra" {
				t.Errorf("AdapterModel(%q) configured = %q, %v; want gpt-6-astra", pick, got, err)
			}
			if got, err := (TargetSpec{}).AdapterModel(Pick{Model: pick, Strict: true}); err == nil || got != "" {
				t.Errorf("AdapterModel(%q) strict unconfigured = %q, %v; want ErrNoConcreteModel", pick, got, err)
			}
		}
		plain, err := TargetSpec{}.AdapterModel(Pick{Model: "opus"})
		if err != nil || plain != "opus" {
			t.Fatalf("AdapterModel(opus) unconfigured non-strict = %q, %v", plain, err)
		}
		for _, pick := range []string{"opus[1m]", "OPUS"} {
			if got, err := (TargetSpec{}).AdapterModel(Pick{Model: pick}); err != nil || got != plain {
				t.Errorf("AdapterModel(%q) unconfigured non-strict = %q, %v; want the lowercase word %q", pick, got, err, plain)
			}
		}
	})

	t.Run("pinnedModel and HasTier keys", func(t *testing.T) {
		tiers := map[string]string{"opus": "claude-opus-5-1[1m]"}
		for _, in := range []string{"opus", "opus[1m]", "OPUS", "Opus[1m]"} {
			if got := pinnedModel(in, tiers); got != "claude-opus-5-1" {
				t.Errorf("pinnedModel(%q) = %q, want claude-opus-5-1", in, got)
			}
			if !gw.HasTier(in) {
				t.Errorf("HasTier(%q) = false, want true with Tiers[opus] configured", in)
			}
		}
		if got := gw.tier("OPUS"); got != "gpt-6-astra" {
			t.Errorf("tier(OPUS) = %q, want gpt-6-astra", got)
		}
	})

	t.Run("literal model ids keep their case", func(t *testing.T) {
		spec := TargetSpec{Tiers: map[string]string{"opus": "gpt-6-astra"}}
		for _, in := range []string{"Qwen3.8-Max", "Qwen3.8-Max[1m]"} {
			if got, err := spec.Resolve(Pick{Word: "t", Model: in, Strict: true}, "claude-opus-5-5", false); err != nil || got != strings.TrimSuffix(in, "[1m]") {
				t.Errorf("Resolve(%q) = %q, %v; want the literal id case-preserved", in, got, err)
			}
			if got, err := spec.AdapterModel(Pick{Model: in, Strict: true}); err != nil || got != strings.TrimSuffix(in, "[1m]") {
				t.Errorf("AdapterModel(%q) = %q, %v; want the literal id case-preserved", in, got, err)
			}
			if spec.HasTier(in) {
				t.Errorf("HasTier(%q) = true for an unconfigured literal id", in)
			}
		}
		if got := pinnedModel("Qwen3.8-Max", map[string]string{"Qwen3.8-Max": "q"}); got != "q" {
			t.Errorf("pinnedModel(Qwen3.8-Max) = %q; the literal case must reach the map", got)
		}
	})
}

// model_map is a separate exact-ID override, keyed as its author wrote it and
// checked before family-tier pinning (edgebody.go). Tier normalization may
// never rewrite the key before that exact map is asked: an uppercase key is
// valid (profile.go), and the override still wins over a tier mapping for the
// same alias (GH-1540 review).
func TestModelMapExactIDOverrideKeepsPrecedence(t *testing.T) {
	up := TargetSpec{ModelMap: map[string]string{"OPUS": "gpt-y"}}

	t.Run("uppercase exact key resolves", func(t *testing.T) {
		for _, pin := range []string{"OPUS", "OPUS[1m]"} {
			if got := up.explicitModel(Pick{Model: pin}, "claude-opus-5-5", true); got != "gpt-y" {
				t.Errorf("edge auto explicitModel(%q) = %q, want gpt-y", pin, got)
			}
			if got, err := up.resolveExplicit(Pick{Model: pin, Strict: true}, "claude-opus-5-5", true); err != nil || got != "gpt-y" {
				t.Errorf("edge strict %q = %q, %v; want gpt-y", pin, got, err)
			}
			if !up.HasTier(pin) {
				t.Errorf("HasTier(%q) = false with ModelMap[\"OPUS\"] configured", pin)
			}
		}
	})

	t.Run("exact override wins over the tier mapping", func(t *testing.T) {
		both := TargetSpec{Tiers: map[string]string{"opus": "gpt-t"}, ModelMap: map[string]string{"OPUS": "gpt-y"}}
		for _, pin := range []string{"OPUS", "OPUS[1m]"} {
			if got := both.explicitModel(Pick{Model: pin}, "", true); got != "gpt-y" {
				t.Errorf("edge auto %q = %q, want the model_map override gpt-y to win over the tier's gpt-t", pin, got)
			}
			if !both.HasTier(pin) {
				t.Errorf("HasTier(%q) = false with both maps configured", pin)
			}
		}
	})

	t.Run("alias spellings and literal controls", func(t *testing.T) {
		// The normalized word also reaches the exact map when nothing matched
		// as written: an alias pin finds a lowercase map entry too, and HasTier
		// asks it the same two ways so the hook's configuration check agrees
		// with what the edge resolves.
		lower := TargetSpec{ModelMap: map[string]string{"opus": "gpt-n"}}
		for _, pin := range []string{"opus", "OPUS", "opus[1m]", "OPUS[1m]"} {
			if got := lower.explicitModel(Pick{Model: pin}, "claude-opus-5-5", true); got != "gpt-n" {
				t.Errorf("edge auto explicitModel(%q) on a lowercase map key = %q, want gpt-n", pin, got)
			}
			if got, err := lower.resolveExplicit(Pick{Model: pin, Strict: true}, "claude-opus-5-5", true); err != nil || got != "gpt-n" {
				t.Errorf("strict %q on a lowercase map key = %q, %v; want gpt-n", pin, got, err)
			}
			if !lower.HasTier(pin) {
				t.Errorf("HasTier(%q) = false with ModelMap[\"opus\"] configured; resolution and the hook must agree", pin)
			}
		}
		// A literal (non-tier-word) exact key keeps its case in both directions.
		lit := TargetSpec{ModelMap: map[string]string{"Qwen3.8-Max": "gpt-q"}}
		if got := lit.explicitModel(Pick{Model: "Qwen3.8-Max"}, "", true); got != "gpt-q" {
			t.Errorf("literal exact key = %q, want gpt-q", got)
		}
		if lit.HasTier("qwen3.8-max") {
			t.Error("HasTier lowercased a literal exact key: the map lookup must keep its case")
		}
	})
}
