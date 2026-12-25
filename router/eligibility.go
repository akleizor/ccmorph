package router

import (
	"fmt"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/modelid"
)

// profileAuthError extracts a confirmed auth refusal from a fresh quota reading
// so signed-out subscriptions and 401-refused gateways are dropped before launch.
func profileAuthError(e quota.Entry) string {
	if e.Stale {
		return ""
	}
	if e.GatewayProbeError != nil && e.GatewayProbeError.Status == 401 {
		if e.GatewayProbeError.Reason != "" {
			return "auth failed: " + e.GatewayProbeError.Reason
		}
		return "auth failed (401)"
	}
	if e.Error != "" && strings.Contains(strings.ToLower(e.Error), "not signed in") {
		return e.Error
	}
	return ""
}

// profileProbeError extracts a confirmed gateway outage (402, balance-exhausted
// 429, 5xx, unreachable) or zero account balance from a fresh quota snapshot
// so routing skips dead or empty gateways within the quota TTL while failing
// open once the snapshot goes stale.
func profileProbeError(e quota.Entry, fresh bool) string {
	if !fresh || e.Stale {
		return ""
	}
	if pe := e.GatewayProbeError; pe != nil {
		if pe.Status != 401 { // 401 belongs to profileAuthError; every other GatewayProbeError is a non-health verdict
			if pe.Reason != "" {
				return "gateway error: " + pe.Reason
			}
			return fmt.Sprintf("gateway error (%d)", pe.Status)
		}
	} else if e.Checked != nil && !*e.Checked {
		return "gateway unreachable"
	}
	if quota.BalanceDepleted(e.Balance) {
		return "account balance depleted (" + e.Balance + ")"
	}
	return ""
}

// checkProfileEligibility checks profile-level physical and policy eligibility
// for automatic routing. Returns a non-empty drop reason if ineligible.
func checkProfileEligibility(p Profile, now float64) string {
	switch {
	case p.Reserved:
		return "reserved"
	case !p.Enabled:
		return "disabled"
	case p.AuthError != "":
		return p.AuthError
	case p.ProbeError != "":
		return p.ProbeError
	case p.UnavailableUntil > now:
		return "unavailable"
	case budgetSpent(p, now):
		return "monthly budget cap reached"
	}
	return ""
}

// checkRouteEligibility is the single capability + availability gate for one
// (profile, model, effort) candidate during automatic routing.
func checkRouteEligibility(p Profile, model, effort string, now float64) string {
	if reason := capabilityUnsupportedReason(p.Name, model, effort, now); reason != "" {
		return reason
	}
	if p.Conf != "" && p.Conf != p.Name {
		if reason := capabilityUnsupportedReason(p.Conf, model, effort, now); reason != "" {
			return reason
		}
	}
	if isAvailabilityBlocked(p.Name+"/"+model, now) {
		return "cooling down"
	}
	if effort != "" && isAvailabilityBlocked(p.Name+"/"+model+"@"+effort, now) {
		return "cooling down at effort " + effort
	}
	if poolSpent(p, model, now) {
		return "its quota pool is used up"
	}
	return ""
}

// checkExplicitPin validates physical executability for an explicit
// --profile/--model pin against authoritative provider inventory (pool
// membership in pools.json or fresh enumerated provider models in quota.json).
// Policy filters (reserved, disabled, advisor-only) remain intentionally
// bypassed by explicit pins.
func checkExplicitPin(c Config, profile, model string) (conf, pool string, err error) {
	if !knownRouterProfile(profile) {
		return "", "", fmt.Errorf("no ccmorph profile %q", profile)
	}
	var slug string
	var isPool bool
	conf, slug, isPool = splitPoolName(profile)
	trimmed := modelid.TrimWindowMarker(model)
	if isPool {
		pool = profile
		for _, rec := range knownPoolsFor(c, conf) {
			if rec.Slug == slug && len(rec.Models) > 0 && !slices.Contains(rec.Models, trimmed) {
				return "", "", fmt.Errorf("model %q does not belong to pool %q", model, profile)
			}
		}
		return conf, pool, nil
	}
	if live := enumeratedProviderModels(conf); len(live) > 0 && !slices.Contains(live, trimmed) {
		return "", "", fmt.Errorf("model %q is not served by %q", model, profile)
	}
	if resolved := resolvePoolForModel(conf, model); resolved != "" {
		pool = resolved
	}
	return conf, pool, nil
}
