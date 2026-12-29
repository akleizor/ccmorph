package router

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/agymodel"
	"github.com/akleizor/ccmorph/util/modelid"
)

var tiers = []string{"small", "mid", "top"}

func aliasTier(alias string) string {
	words := modelid.TierWords()
	if i := slices.Index(words, alias); i >= 0 {
		return tiers[min(2, len(words)-1-i)]
	}
	return ""
}

func level(t string) int { return slices.Index(tiers, t) }
func servedClass(override string, f map[string]string) string {
	switch override {
	case "free", "subscription", "budget":
		return override
	case "":
		if f["type"] == "sub" || f["type"] == "token" || f["type"] == "provider" && slices.Contains([]string{"codex", "agy", "antigravity"}, f["provider"]) {
			return "subscription"
		}
		if f["monthly_budget_usd"] != "" {
			return "budget"
		}
	}
	return "api"
}

type Request struct {
	prompt, domain, tier, lang, effort, ruler string
	profile, model, family, home, homeModel   string
	mode                                      requestMode
	maxTier                                   string
	exclude                                   map[string]bool
	snap                                      snapshot
}

type requestMode struct {
	fullPin, edge, native, preview, refresh, noJudge bool
}

func (o Option) key() string { return o.Profile + "/" + o.Model }
func (o Option) matches(m string) bool {
	m = modelid.TrimWindowMarker(m)
	if modelid.IsTier(m) {
		return slices.Contains(o.details.aliases, m)
	}
	return o.Model == m
}
func (o Option) blocked(list []string, fragment bool) bool {
	base, _ := agymodel.StripAgyEffortSuffix(o.Model)
	for _, v := range list {
		if v == "" {
			continue
		}
		if fragment {
			if strings.Contains(strings.ToLower(o.Model), strings.ToLower(v)) {
				return true
			}
			continue
		}
		if o.matches(v) || strings.EqualFold(base, v) {
			return true
		}
	}
	return false
}

// staticDrop evaluates policy checks that do not depend on o.Label.
func staticDrop(c Config, r Request, o *Option) string {
	o.Effort = r.effort
	p, e := c.Profiles[o.Profile], r.snap.entries[o.Profile]
	pace(o, e, r.snap.now)
	switch {
	case !slices.Contains([]string{"sub", "token", "proxy", "apikey", "provider"}, o.details.kind):
		return "unsupported profile"
	case r.exclude[o.key()] || quotaUnavailable(e):
		return "unavailable"
	case r.backingOff(*o):
		return "backoff"
	case o.details.spent:
		return "spent"
	case r.mode.fullPin && r.profile != "" && r.model != "":
		return ""
	case p.Disabled:
		return "disabled"
	case p.Reserved:
		return "reserved"
	case o.blocked(p.DisabledModels, false) || o.blocked(c.DisabledModels, false):
		return "disabled model"
	case o.blocked(c.AdvisorOnly, true):
		return "advisor only"
	}
	return ""
}

func (r Request) backingOff(o Option) bool {
	key := o.key()
	return r.snap.state[o.Profile].Until > r.snap.now || r.snap.state[key].Until > r.snap.now || r.snap.state[key+"/"+o.Effort].Until > r.snap.now
}

func quotaUnavailable(e quota.Entry) bool {
	return e.GatewayProbeError != nil && e.GatewayProbeError.Status == 401 ||
		strings.Contains(e.Error, "401") || strings.Contains(e.Error, "not signed in") || quota.BalanceDepleted(e.Balance)
}

func eligibleForLabel(c Config, r Request, o Option) bool {
	if r.profile != "" && o.Profile != r.profile || r.model != "" && !o.matches(r.model) {
		return false
	}
	if staticDrop(c, r, &o) != "" {
		return false
	}
	if only, limited := c.Only[r.tier]; limited && !slices.Contains(only, o.Model) {
		return false
	}
	return true
}

func matchesRequestFilter(r Request, o Option) bool {
	if r.profile != "" && o.Profile != r.profile {
		return false
	}
	if r.model != "" && !o.matches(r.model) {
		return false
	}
	return r.family == "" || o.Label.Family == r.family
}

func labelDrop(c Config, r Request, o Option, maxTier int, only []string, limited bool) string {
	switch {
	case level(o.Label.Tier) > maxTier || maxTier < 0 || o.Label.Tier != "" && level(o.Label.Tier) < 0:
		return "tier ceiling"
	case limited && !slices.Contains(only, o.Model):
		return "not on only list"
	case o.Label.ImageGen != nil && *o.Label.ImageGen:
		return "image generation only"
	case r.domain == "vision" && o.Label.Vision != nil && !*o.Label.Vision:
		return "no vision"
	case r.domain == "search" && len(c.Domains[r.domain]) > 0 && !slices.Contains(c.Domains[r.domain], o.Label.Family):
		return "no search"
	}
	return ""
}

// Authorize is the only producer of eligible routes. Only the directive
// parser can grant an exception; combining two independent filters cannot.
func Authorize(c Config, r Request) ([]Option, []string) {
	var allowed []Option
	var dropped []string
	maxTier := min(level(cmp.Or(r.maxTier, "top")), level(cmp.Or(r.tier, "top")))
	if cap := c.TierCap[r.domain]; cap != "" {
		maxTier = min(maxTier, level(cap))
	}
	only, limited := c.Only[r.tier]
	pinned := r.mode.fullPin && r.profile != "" && r.model != ""
	for _, o := range r.snap.routes {
		if !matchesRequestFilter(r, o) {
			continue
		}
		reason := staticDrop(c, r, &o)
		if reason == "" && !pinned {
			reason = labelDrop(c, r, o, maxTier, only, limited)
		}
		if reason != "" {
			dropped = append(dropped, fmt.Sprintf("%s: %s", o.Profile, reason))
			continue
		}
		allowed = append(allowed, o)
	}
	return allowed, dropped
}
