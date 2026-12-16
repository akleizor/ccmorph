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

// Spec returns the local profile's model configuration (no edge model map).
func (t Target) Spec() TargetSpec {
	return TargetSpec{FirstParty: t.FirstParty(), Tiers: t.Tiers, DefaultModel: t.DefaultModel}
}

// HasTier reports an explicitly configured alias, not an inferred family match.
func (s TargetSpec) HasTier(tier string) bool {
	return strings.TrimSpace(s.Tiers[tier]) != "" || strings.TrimSpace(s.ModelMap[tier]) != ""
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

func (s TargetSpec) tier(tier string) string { return modelid.TrimWindowMarker(s.Tiers[tier]) }

// explicitModel resolves an explicit model. Only automatic edge picks remap a
// full Claude ID through its family. A strict pick is never resolved that way.
func (s TargetSpec) explicitModel(pick Pick, asked string, edge bool) string {
	model := pick.Model
	if model == "" {
		return ""
	}
	// Start with the literal ID. Only the edge understands exact map entries
	// and automatic family remaps; a local pin accepts only a bare tier entry.
	candidate := modelid.TrimWindowMarker(model)
	if edge && !pick.Strict {
		if mapped := mappedModel(model, s.ModelMap); mapped != "" {
			candidate = mapped
		} else if own := pinnedModel(model, s.Tiers); own != "" {
			candidate = own
		}
		model = candidate // the mapped result itself can be a tier alias
	} else {
		if edge {
			if mapped := mappedModel(model, s.ModelMap); mapped != "" {
				return mapped
			}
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
	if pick.Strict && modelid.IsTier(model) {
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
	if modelid.IsTier(m) {
		if own := s.tier(m); own != "" {
			return own, nil
		}
		if pick.Strict {
			return "", ErrNoConcreteModel(pick.Word, pick.Model, m)
		}
	}
	return m, nil
}
