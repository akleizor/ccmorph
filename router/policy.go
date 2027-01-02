package router

import (
	"fmt"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/agymodel"
	"github.com/akleizor/ccmorph/util/modelid"
)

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
	prompt, domain, lang, effort, ruler     string
	profile, model, family, home, homeModel string
	mode                                    requestMode
	exclude                                 map[string]bool
	snap                                    snapshot
}

type requestMode struct {
	fullPin, edge, native, preview, refresh, noJudge bool
}

func effortKey(profile, model, effort string) string { return profile + "/" + model + "/" + effort }

func (o Option) key() string { return o.Profile + "/" + o.Model }
func (o Option) effortKey(effort string) string {
	return effortKey(o.Profile, o.Model, effort)
}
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
func staticDrop(c Config, r Request, o *Option, pinned bool) string {
	o.Effort = r.effort
	p, e := c.Profiles[o.Profile], r.snap.entries[o.Profile]
	pace(o, e, r.snap.now)
	switch {
	case !slices.Contains([]string{"sub", "token", "apikey", "provider"}, o.details.kind):
		return "unsupported profile"
	case r.exclude[o.key()] || o.Effort != "" && r.exclude[o.effortKey(o.Effort)] || quotaUnavailable(e):
		return "unavailable"
	case o.details.spent:
		return "spent"
	case pinned:
		return ""
	case r.hardBackingOff(*o):
		return "backoff"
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

func (r Request) activeRecord(key string) (record, bool) {
	rec := r.snap.state[key]
	return rec, rec.Until > r.snap.now
}

func (r Request) effortBackingOff(o Option) bool {
	if o.Effort == "" {
		return false
	}
	_, ok := r.activeRecord(o.effortKey(o.Effort))
	return ok
}

// hardBackingOff reports permanent capability rejections (unsupported model or
// effort, recorded with Failures == 0) that stay hard-dropped when not pinned.
func (r Request) hardBackingOff(o Option) bool {
	if rec, ok := r.activeRecord(o.Profile); ok && rec.Failures == 0 {
		return true
	}
	if rec, ok := r.activeRecord(o.key()); ok && rec.Failures == 0 {
		return true
	}
	return r.effortBackingOff(o)
}

// softBackingOff reports temporary health/quota backoffs (Failures > 0): routes
// are avoided while healthy alternatives exist, but rescued if none do.
func (r Request) softBackingOff(o Option) bool {
	if rec, ok := r.activeRecord(o.Profile); ok && rec.Failures > 0 {
		return true
	}
	rec, ok := r.activeRecord(o.key())
	return ok && rec.Failures > 0
}

func quotaUnavailable(e quota.Entry) bool {
	return e.GatewayProbeError != nil && e.GatewayProbeError.Status == 401 ||
		strings.Contains(e.Error, "401") || strings.Contains(e.Error, "not signed in") || quota.BalanceDepleted(e.Balance)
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

func labelDrop(c Config, r Request, o Option) string {
	switch {
	case o.Label.ImageGen != nil && *o.Label.ImageGen:
		return "image generation only"
	case r.domain == "vision" && o.Label.Vision != nil && !*o.Label.Vision:
		return "no vision"
	case r.domain == "vision" && !r.mode.fullPin && o.Label.Vision == nil && r.snap.scores[index(o.Model)].VisionElo == 0:
		// GH-2350: unknown capability with no measured vision score cannot
		// serve. Drop it here, before series dedup, so a newer unknown version
		// never displaces the only vision-eligible route on its line; full
		// pins keep unknown-capability routes.
		return "no vision"
	case r.domain == "search" && len(c.Domains[r.domain]) > 0 && !slices.Contains(c.Domains[r.domain], o.Label.Family):
		return "no search"
	}
	return ""
}

// Authorize is the only producer of eligible routes. Only the directive
// parser can grant an exception; combining two independent filters cannot.
func Authorize(c Config, r Request) ([]Option, []string) {
	var allowed, backedOff []Option
	var dropped []string
	pinned := r.mode.fullPin && r.profile != "" && r.model != ""
	for _, o := range r.snap.routes {
		if !matchesRequestFilter(r, o) {
			continue
		}
		reason := staticDrop(c, r, &o, pinned)
		if reason == "" && !pinned {
			reason = labelDrop(c, r, o)
		}
		if reason != "" {
			dropped = append(dropped, fmt.Sprintf("%s: %s", o.Profile, reason))
			continue
		}
		if !pinned && r.softBackingOff(o) {
			backedOff = append(backedOff, o)
			continue
		}
		allowed = append(allowed, o)
	}
	if len(allowed) == 0 && len(backedOff) > 0 {
		return backedOff, dropped
	}
	for _, o := range backedOff {
		dropped = append(dropped, fmt.Sprintf("%s: backoff", o.Profile))
	}
	return allowed, dropped
}
