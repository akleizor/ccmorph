package cli

import (
	"github.com/akleizor/ccmorph/util/modelid"
)

// A saved model may be a tier word — opus, sonnet, haiku, fable — which is
// not a gateway id: every reader that classifies the model a launch runs
// resolves it first. The words are modelid.TierWords, the one set across util
// and cli (#520); the resolution is spelled here once (#517), where it lived
// in three hand-maintained spellings (adapterModel, contextEnv, doctor) that
// had already drifted on one edge.

// resolveTier is the one spelling of "a tier word resolves to a gateway id":
// the profile env's tier default (the key modelid.TierEnvKey builds), else the
// saved tier alias (the store's env key, which the settings layer can also
// carry). env reads a launch-env key, alias a saved tier word; a model that
// is not a tier word is the id itself, and no lookup is made — the word is
// modelid.TierWord's spelling of the model, lowercased with its window marker
// stripped, so the marker resolves in either case and a bracket that is not
// the marker leaves the id alone (#539). A value the env maps to that is
// still the same tier word leaves the alias its say, as the env named no id
// of its own. An empty value from either source is no mapping, never the
// empty id a launch would serve: the alias store already reads its own empty
// that way (tierAlias), and the env value agrees — pinned by test, after the
// three spellings answered this edge three ways (#517). Not-found (ok=false)
// is the caller's to report in its own words: adapterModel refuses the
// launch, doctor notes the missing tier, contextEnv keeps the word.
func resolveTier(model string, env func(key string) (string, bool), alias func(tier string) (string, bool)) (string, bool) {
	bare := modelid.TierWord(model)
	if !modelid.IsTier(bare) {
		return model, true
	}
	if v, ok := env(modelid.TierEnvKey(bare)); ok && v != "" {
		model = v
	}
	if modelid.TierWord(model) == bare {
		v, ok := alias(bare)
		if !ok {
			return "", false
		}
		model = v
	}
	return model, true
}

// unmappedTier is the tier word model names when this profile maps no gateway
// model to it — the model adapterModel refuses — read from the conf's env keys
// and the saved alias as doctor reads them; "" when model resolves or is no tier word.
func (flow *verbCLI) unmappedTier(name, model string) string {
	f, ok := flow.env.profiles.readQuiet(name)
	if !ok {
		return ""
	}
	if _, ok := resolveTier(model,
		func(key string) (string, bool) { v, ok := f["env."+key]; return v, ok },
		func(tier string) (string, bool) { return flow.env.profiles.tierAlias(name, tier) }); ok {
		return ""
	}
	return modelid.TierWord(model)
}
