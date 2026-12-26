package router

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
	modelBackoff           = 15 * 60
	backoffStreakRetention = 24 * 3600
	probeLeaseSec          = 2 * 60
	capabilityRetention    = 7 * 86400

	quotaLockoutReason   = "quota-lockout"
	quotaBackoffReason   = "quota-backoff"
	balanceBackoffReason = "balance"
	legacyQuotaReason    = "quota"
)

// backoffSteps escalates consecutive failures: 15m -> 1h -> 4h -> 24h.
var backoffSteps = [...]float64{
	modelBackoff,
	4 * modelBackoff,
	16 * modelBackoff,
	96 * modelBackoff,
}

func backoffDuration(streak int) float64 {
	if streak <= 1 {
		return backoffSteps[0]
	}
	if streak >= len(backoffSteps) {
		return backoffSteps[len(backoffSteps)-1]
	}
	return backoffSteps[streak-1]
}

// routeState is the unified read model for a route's transient cooldown/lease
// and capability status, backed by unavailable/ and capability/ JSON records.
// Rolling usage and duration stats come directly from banditStatsFor(ledgerPath()).
type routeState struct {
	unavailableRecord
	CooldownUntil    float64 `json:"cooldown_until"`
	CapabilityReason string  `json:"capability_reason,omitempty"`
}

func (s routeState) blocked(now float64) bool {
	return s.CapabilityReason != "" || s.CooldownUntil > now
}

func readRouteState(profile, model, effort string, now float64) routeState {
	key := profile
	if model != "" {
		key = capabilityKey(profile, model, effort)
	}
	rec := readUnavailable(key)
	st := routeState{unavailableRecord: rec, CooldownUntil: rec.effectiveUntil()}
	if model != "" {
		st.CapabilityReason = capabilityUnsupportedReason(profile, model, effort, now)
	}
	return st
}

func validTime(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func isFresh(startedAt, recordedAt float64) bool {
	return startedAt <= 0 || recordedAt <= 0 || startedAt >= recordedAt
}

func hashedJSONPath(subdir, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(routerDir(), subdir, hex.EncodeToString(sum[:])+".json")
}

func forEachJSON(subdir string, fn func(path string)) {
	dir := filepath.Join(routerDir(), subdir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".json") {
			fn(filepath.Join(dir, de.Name()))
		}
	}
}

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

func profileProbeError(e quota.Entry, fresh bool) string {
	if !fresh || e.Stale {
		return ""
	}
	if pe := e.GatewayProbeError; pe != nil {
		if pe.Status != 401 {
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

// checkRouteEligibility evaluates capability, cooldown_until, and quota pool
// state for one (profile, model, effort) candidate during automatic routing.
func checkRouteEligibility(p Profile, model, effort string, now float64) string {
	st := readRouteState(p.Name, model, effort, now)
	if st.CapabilityReason != "" {
		return st.CapabilityReason
	}
	if p.Conf != "" && p.Conf != p.Name {
		if reason := capabilityUnsupportedReason(p.Conf, model, effort, now); reason != "" {
			return reason
		}
	}
	if effort != "" && isAvailabilityBlocked(p.Name+"/"+model, now) {
		return "cooling down"
	}
	if st.blocked(now) {
		if effort != "" {
			return "cooling down at effort " + effort
		}
		return "cooling down"
	}
	if poolSpent(p, model, now) {
		return "its quota pool is used up"
	}
	return ""
}

// checkExplicitPin validates physical executability for an explicit
// --profile/--model pin while bypassing policy filters.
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
	return conf, resolvePoolForModel(conf, model), nil
}

// complete settles a route's outcome and returns a hint for the caller, if any.
func complete(c Config, id, text, hard string) string {
	return completeWithUsage(c, id, text, hard, turnUsage{})
}

func completeWithUsage(c Config, id, text, hard string, usage turnUsage) string {
	return completeClassified(c, id, classifyOutcome(text, hard, PhaseUnknown), usage, 0, nil)
}

// All hooks and dispatch attempts settle through this transition. The disk
// schema is shared with report, including the legacy outcome and failure keys.
func completeClassified(c Config, id string, cf ClassifiedFailure, usage turnUsage, startedAt float64, extra Row) string {
	row := findLedgerRow(id)
	if row == nil {
		return ""
	}
	profile, model := fmt.Sprint(row["profile"]), fmt.Sprint(row["model"])
	effort, _ := row["effort"].(string)
	if startedAt == 0 {
		startedAt, _ = row["ts"].(float64)
	}
	if row["outcome"] != nil {
		// Sync calls settle in PostToolUse before SubagentStop reports the
		// subagent's transcript: still attach measured token usage once.
		if row["in_tok"] == nil {
			if uf := usage.fields(model); len(uf) > 0 {
				if _, err := ledgerUpdate(id, uf); err != nil {
					reportLedgerError(id, err)
				}
			}
		}
		return ""
	}
	pool := rowPoolFrom(loadPoolRegistry(), row)
	routerProf := cmp.Or(pool, profile)
	now, hard := nowSec(), cf.LegacyKind
	fields := Row{"outcome": hard, "finished": now}
	var rearm float64
	defer func() {
		settleProbeLeases(profile, routerProf, model, startedAt, rearm)
		maps.Copy(fields, usage.fields(model))
		maps.Copy(fields, extra)
		if _, err := ledgerUpdate(id, fields); err != nil {
			reportLedgerError(id, err)
		}
	}()
	if cf.Cause == CauseNone || hard == "" {
		fields["outcome"], fields["quality"] = "completed", nil
		for _, p := range []string{profile, pool} {
			if p != "" {
				clearUnavailableAfter(p, startedAt)
				clearUnavailableAfter(p+"/"+model, startedAt)
				clearCapabilityAfter(p, model, effort, startedAt)
			}
		}
		return ""
	}
	target := routerProf + "/" + model
	switch cf.Cause {
	case CauseRequestInvalid:
		return fmt.Sprintf("router: %s rejected the request (not a model outage).", target)
	case CauseEffortUnsupported:
		markCapabilityUnsupported(routerProf, model, effort, "effort "+effort+" unsupported", now)
		return fmt.Sprintf("router: %s does not support effort %s; trying another route.", target, effort)
	case CauseModelUnsupported:
		markCapabilityUnsupported(routerProf, model, "", "model unsupported", now)
		return fmt.Sprintf("router: %s is not served by upstream; trying another route.", target)
	case CauseError, CauseEmpty, CauseTimeout, CauseQuota, CauseAuth, CauseBalance:
	default:
		return ""
	}
	// An unserved proxy pick is not evidence of a failure on that account.
	if accountRefusal(hard) && (row["edge"] != nil || row["proxy"] != nil) {
		return fmt.Sprintf("router: %s/%s failed after %s; retry the same brief at the same tier, or a lower tier if none can serve it.", profile, model, hard)
	}
	rearm = now
	reason := hard
	if accountRefusal(hard) {
		ps, _ := Profiles(c, false, true, []string{profile})
		for _, p := range ps {
			if p.Class != "subscription" || !(p.Name == routerProf || pool == "" && len(ps) > 1 && slices.Contains(p.Models, model)) {
				continue
			}
			// Subscriptions share credentials but only the spent pool waits
			// for a reset. A lagging quota reading uses normal backoff.
			if cf.Cause == CauseAuth {
				target = profile
			} else {
				if until, spent := spentQuotaReset(p, model, now); spent {
					markUnavailableReason(p.Name, max(until, now+cf.RetryAfter), quotaLockoutReason)
					return fmt.Sprintf("router: %s unavailable until reset after %s; retry the same brief at the same tier on the next profile, or a lower tier if none can serve it.", p.Name, hard)
				}
				target, reason = p.Name, quotaBackoffReason
			}
			markBackoffWithMin(target, now, reason, cf.RetryAfter)
			return fmt.Sprintf("router: %s backed off after %s; retry the same brief at the same tier on the next profile, or a lower tier if none can serve it.", target, hard)
		}
	}
	switch {
	case cf.Cause == CauseBalance || cf.Cause == CauseQuota && hasActiveSiblingQuotaBackoff(routerProf, model, now):
		target, reason = profile, balanceBackoffReason
	case cf.Scope == ScopeProvider:
		target = profile
	}
	markBackoffWithMin(target, now, reason, cf.RetryAfter)
	if target == profile {
		return fmt.Sprintf("router: %s backed off after %s; retry the same brief on the next profile or another tier (lower only).", profile, hard)
	}
	return fmt.Sprintf("router: %s backed off after %s; retry the same brief at the same tier, or a lower tier if none can serve it.", target, hard)
}
