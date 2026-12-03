package util

import (
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

// ModelOrigin says where a profile's shown model came from; source is the
// conf's model_source value ("" when it has none).
func ModelOrigin(source string) string {
	if source == profile.ModelSourceSettings {
		return "from ~/.claude/settings.json"
	}
	return "saved in this profile"
}

// ServedSample is up to five chat model ids the listing serves once the
// profile's excluded_models is applied, sorted and deduplicated, then "…"
// when there are more; nil when the listing gives none or cannot be read.
func ServedSample(conf, listing string) []string {
	rows, ok := GwModels(conf, true, listing)
	if !ok {
		return nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		if len(ids) == 5 {
			return append(ids, "…")
		}
		ids = append(ids, r.ID)
	}
	return ids
}

// UnservedTierFix is the one command that repairs a tier alias the gateway does not serve.
func UnservedTierFix(name string) string {
	return "pick a model this gateway serves: ccmorph set " + name + " model -i"
}

// UnservedTier is why a launch cannot use a Claude model alias the profile
// maps to no gateway model, and its fix; served, when given, names ids it does serve.
func UnservedTier(name, tier, origin string, served []string) string {
	msg := tier + ", " + origin + ", is a Claude model alias this gateway does not serve; " + UnservedTierFix(name)
	if len(served) > 0 {
		msg += " (it serves " + strings.Join(served, ", ") + ")"
	}
	return msg
}

// NoModelReason is why a gateway profile with no saved model cannot start
// without a terminal, and the fix: the adapter's refusal and doctor's note.
func NoModelReason(name string) string {
	return name + " has no saved model, and this gateway's model list does not say which request format its models use; list them: ccmorph models " + name +
		", then save one: ccmorph set " + name + " model <model-id> (the next launch may send a few short test requests to learn its format and may incur a charge)"
}

// ExclusionsLeaveNone is whether excluded_models removes every chat model a
// readable listing serves — the state ProjectPicker refuses. False with no
// exclusions, an unreadable conf, or a body that is not a listing.
func ExclusionsLeaveNone(conf, listing string) bool {
	fields, err := readConf(conf)
	if err != nil || strings.Trim(fields["excluded_models"], ",") == "" {
		return false
	}
	if _, verdict := ctxwindow.ListingShapeBody(listing); verdict == ctxwindow.ListingNotAListing {
		return false
	}
	_, ok := GwModels(conf, true, listing)
	return !ok
}

// ExclusionsFix is the repair when excluded_models removes every served model.
func ExclusionsFix(name, conf string) string {
	return "shorten excluded_models in " + conf + " (ccmorph models " + name + " lists what the gateway serves)"
}

// ExclusionsRefusal is the launch's refusal for that state, and doctor's row.
func ExclusionsRefusal(name, conf string) string {
	return "no cached or served picker models remain after excluded_models, which removes every model this gateway serves; " + ExclusionsFix(name, conf)
}

// UnservedMapping is one env mapping in a profile's conf whose value names a
// concrete model id the route's listing does not carry: the conf env key and
// the id it points at.
type UnservedMapping struct {
	Key, Model string
}

// mappingEnvKeys are the conf env keys that pin a model: profile.MappingEnv
// (the one spelling every launch, read and sweep uses) without the display-name
// and description keys, plus the main model. Built once, so a key added to
// profile.MappingEnv is judged here too.
var mappingEnvKeys = func() []string {
	keys := make([]string, 0, len(profile.MappingEnv)+1)
	for _, k := range profile.MappingEnv {
		if strings.HasSuffix(k, "_NAME") || strings.HasSuffix(k, "_DESCRIPTION") {
			continue
		}
		keys = append(keys, k)
	}
	return append(keys, "ANTHROPIC_MODEL")
}()

// UnservedMappings reads a conf and returns every model mapping whose value is
// a concrete id the listing does not serve, in mappingEnvKeys order. A value
// that is empty, or that is still a tier word, is no mapping and is skipped.
// The verdict is util.ServedByListing's, the same reader the picker and the
// explicit --model refusal use: it translates model_map, does not read a paged
// page as an answer, and answers "cannot tell" where nothing proved absence —
// which never names a defect. Nil when the conf cannot be read, when the body
// is not a listing, or when the listing serves nothing.
func UnservedMappings(conf, listing string) []UnservedMapping {
	fields, err := readConf(conf)
	if err != nil {
		return nil
	}
	rows, ok := GwModels(conf, false, listing)
	if !ok || len(rows) == 0 {
		return nil
	}
	var out []UnservedMapping
	for _, key := range mappingEnvKeys {
		v := strings.TrimSpace(fields["env."+key])
		if v == "" || modelid.IsTier(modelid.TierWord(v)) {
			continue
		}
		if ServedByListing(listing, modelid.TrimWindowMarker(v), fields["model_map"]) == ServedNo {
			out = append(out, UnservedMapping{Key: key, Model: v})
		}
	}
	return out
}

// UnservedMappingNote is the launch's one line for such a mapping: what it
// names, why it fails, and the one place to repair it.
func UnservedMappingNote(name, conf string, m UnservedMapping) string {
	return name + " maps env." + m.Key + "=" + m.Model + ", which this route does not serve; that mapping fails when Claude Code uses it — set a served id on env." +
		m.Key + " in " + conf + " (ccmorph models " + name + " lists what it serves)"
}

// NoUsableModelFix is the repair when the gateway's model list names no chat
// model to pick: save an id the gateway serves although it does not list it.
func NoUsableModelFix(name string) string {
	return "save a model id this gateway serves: ccmorph set " + name + " model <model-id>"
}

// NoUsableModel is why no model can be picked from the gateway's answer: a
// listing with no chat model in it (an empty list, or only rows that are not
// chat models). The picker's refusal, run's, and doctor's row (#862).
func NoUsableModel(name string) string {
	return "the '" + name + "' gateway's model list names no chat model to pick; " + NoUsableModelFix(name)
}

// NoModelToPick is whether body is a model listing that leaves no chat model to
// pick for a reason other than excluded_models. False for a body that is not a
// listing, an unreadable conf, and exclusions that remove every model (that
// state has its own sentence, ExclusionsRefusal).
func NoModelToPick(conf, body string) bool {
	if _, verdict := ctxwindow.ListingShapeBody(body); verdict == ctxwindow.ListingNotAListing {
		return false
	}
	if _, err := readConf(conf); err != nil || ExclusionsLeaveNone(conf, body) {
		return false
	}
	_, ok := GwModels(conf, true, body)
	return !ok
}
