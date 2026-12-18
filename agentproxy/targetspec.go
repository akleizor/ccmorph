package agentproxy

import (
	"strings"

	"github.com/akleizor/ccmorph/util/modelid"
)

// TargetSpec is the model configuration of a target, independent of its credentials.
type TargetSpec struct {
	FirstParty      bool
	Tiers, ModelMap map[string]string
	DefaultModel    string
}

// tierKey is how a tier lookup asks the tier question of model: the
// modelid.TierWord of it when it is one (a pin can arrive uppercased or
// window-marked: OPUS, opus[1m]), otherwise the literal ID. The maps are keyed
// by TierWords, so only a word's spellings normalize; a case-sensitive
// upstream ID (Qwen3.8-...) reaches them exactly as written (#539, GH-1540).
func tierKey(model string) string {
	if w := modelid.TierWord(model); modelid.IsTier(w) {
		return w
	}
	return model
}

// Spec returns the local profile's model configuration (no edge model map).
func (t Target) Spec() TargetSpec {
	return TargetSpec{FirstParty: t.FirstParty(), Tiers: t.Tiers, DefaultModel: t.DefaultModel}
}

// exactOverrideKey is model_map's matched key and answer for a model as pinned,
// falling back to the normalized tier word. model_map is a separate exact-ID
// override keyed as its author wrote it (uppercase keys are valid), so the
// model as pinned is asked first; only a miss on a tier word spelling (OPUS,
// opus[1m]) retries the lowercased word. A literal ID keeps its case and is
// never rewritten (GH-1540 review).
func (s TargetSpec) exactOverrideKey(model string) (key, target string) {
	trimmed := modelid.TrimWindowMarker(model)
	if m := mappedModel(trimmed, s.ModelMap); m != "" {
		return trimmed, m
	}
	if k := tierKey(model); k != model {
		if m := mappedModel(k, s.ModelMap); m != "" {
			return k, m
		}
	}
	return "", ""
}

func (s TargetSpec) exactOverride(model string) string {
	_, target := s.exactOverrideKey(model)
	return target
}

// HasTier reports an explicitly configured alias, not an inferred family
// match. It asks model_map the same way explicitModel resolves so the hook's
// configuration check and the edge's resolution never disagree (GH-1540
// review).
func (s TargetSpec) HasTier(tier string) bool {
	return strings.TrimSpace(s.exactOverride(tier)) != "" ||
		strings.TrimSpace(s.Tiers[tierKey(tier)]) != ""
}

// StagedModel supplies the cross-profile default when no tier might match.
// Otherwise the edge must wait for the request to know the incoming model.
func (s TargetSpec) StagedModel(model string, sameProfile bool) string {
	if model != "" || sameProfile || s.FirstParty {
		return model
	}
	for _, tier := range modelid.TierWords {
		if s.HasTier(tier) {
			return ""
		}
	}
	return modelid.TrimWindowMarker(s.DefaultModel)
}

func (s TargetSpec) tier(tier string) string { return modelid.TrimWindowMarker(s.Tiers[tierKey(tier)]) }

// explicitModel resolves an explicit model. Only automatic edge picks remap a
// full Claude ID through its family. A strict pick is never resolved that way.
func (s TargetSpec) explicitModel(pick Pick, asked string, edge bool) string {
	model := pick.Model
	if model == "" {
		return ""
	}
	// model_map is the separate exact-ID override, keyed as its author wrote
	// it (uppercase keys are valid), so its entry for the model exactly as
	// pinned wins before the tier question is asked of the normalized word
	// (GH-1540 review; edgebody.go keeps the same precedence).
	exact := s.exactOverride(model)
	// A pin carries its model as the caller wrote it: the tier question is
	// asked of the normalized word, while a literal ID keeps its case for the
	// exact maps (an auto pick answers the same way through the maps below).
	model = tierKey(model)
	// Start with the literal ID. Only the edge understands exact map entries
	// and automatic family remaps; a local pin accepts only a bare tier entry.
	candidate := modelid.TrimWindowMarker(model)
	if edge && !pick.Strict {
		if exact != "" {
			candidate = exact
		} else if own := pinnedModel(model, s.Tiers); own != "" {
			candidate = own
		}
		model = candidate // the mapped result itself can be a tier alias
	} else {
		if edge && exact != "" {
			return exact
		}
		if modelid.IsTier(model) {
			if own := s.tier(model); own != "" {
				return own
			}
		}
	}
	if modelid.IsTier(model) && (!pick.Strict || s.FirstParty) && strings.HasPrefix(modelid.TierWord(asked), "claude-"+model+"-") {
		return modelid.TrimWindowMarker(asked)
	}
	return candidate
}

func (s TargetSpec) resolveExplicit(pick Pick, asked string, edge bool) (string, error) {
	model := s.explicitModel(pick, asked, edge)
	if pick.Strict && modelid.IsTier(modelid.TierWord(model)) {
		return "", ErrNoConcreteModel(pick.Word, pick.Model, model)
	}
	return model, nil
}

// Resolve returns the local proxy wire model. A profile-only pin inherits its
// own session model, but consults the other profile's tiers before its default.
func (s TargetSpec) Resolve(pick Pick, asked string, sameProfile bool) (string, error) {
	if pick.Model != "" {
		return s.resolveExplicit(pick, asked, false)
	}
	if !sameProfile {
		if m := pinnedModel(asked, s.Tiers); m != "" {
			return m, nil
		}
		if !s.FirstParty && s.DefaultModel != "" {
			return modelid.TrimWindowMarker(s.DefaultModel), nil
		}
	}
	return asked, nil
}

// AdapterModel chooses what the adapter must prepare before a request exists.
func (s TargetSpec) AdapterModel(pick Pick) (string, error) {
	m := modelid.TrimWindowMarker(pick.Model)
	if m == "" {
		m = s.DefaultModel
	}
	if m == "" {
		for _, tier := range modelid.TierWords {
			if m = s.tier(tier); m != "" {
				break
			}
		}
	}
	if w := tierKey(m); modelid.IsTier(w) {
		m = w
		if own := s.tier(w); own != "" {
			return own, nil
		}
		if pick.Strict {
			return "", ErrNoConcreteModel(pick.Word, pick.Model, m)
		}
	}
	return m, nil
}
