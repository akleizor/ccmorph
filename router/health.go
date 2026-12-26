package router

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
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
	return backoffSteps[min(max(streak-1, 0), len(backoffSteps)-1)]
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
	entries, err := os.ReadDir(filepath.Join(routerDir(), subdir))
	if err != nil {
		return
	}
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".json") {
			fn(filepath.Join(routerDir(), subdir, de.Name()))
		}
	}
}

// --- unavailable store: cooldowns and single-probe leases --------------------

// unavailableRecord persists transient cooldowns and single-probe leases under
// unavailable/<sha256(key)>.json. Rev identifies each write for CAS clearing.
type unavailableRecord struct {
	Key             string  `json:"key,omitempty"`
	Until           float64 `json:"until"`
	Streak          int     `json:"streak,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	UpdatedAt       float64 `json:"updated_at,omitempty"`
	ProbeLeaseUntil float64 `json:"probe_lease_until,omitempty"`
	Rev             string  `json:"rev,omitempty"`
}

func (r unavailableRecord) effectiveUntil() float64      { return max(r.Until, r.ProbeLeaseUntil) }
func unavailablePath(key string) string                  { return hashedJSONPath("unavailable", key) }
func unavailableUntil(key string) float64                { return readUnavailable(key).effectiveUntil() }
func isAvailabilityBlocked(key string, now float64) bool { return unavailableUntil(key) > now }

// writeUnavailable stamps a fresh Rev so concurrent writes with identical fields
// never match a prior snapshot. Callers hold the ledger lock.
func writeUnavailable(rec unavailableRecord) error {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		rec.Rev = hex.EncodeToString(b[:])
	} else {
		rec.Rev = fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return writeJSON(unavailablePath(rec.Key), rec)
}

func readUnavailable(key string) unavailableRecord {
	var v unavailableRecord
	if !readJSON(unavailablePath(key), &v) || !validTime(v.Until) {
		return unavailableRecord{}
	}
	if !validTime(v.ProbeLeaseUntil) {
		v.ProbeLeaseUntil = 0
	}
	return v
}

func markUnavailableReason(key string, until float64, reason string) {
	now := nowSec()
	withLock(func() {
		prev := readUnavailable(key)
		_ = writeUnavailable(unavailableRecord{
			Key:       key,
			Until:     max(until, prev.Until),
			Streak:    prev.Streak,
			Reason:    cmp.Or(reason, prev.Reason),
			UpdatedAt: max(now, prev.UpdatedAt),
		})
	})
}

// clearQuotaLockout removes an active subscription quota lockout only if the
// record under lock still equals the exact write (including Rev) checked earlier.
func clearQuotaLockout(key string, now float64) {
	if key == "" || strings.Contains(key, "/") {
		return
	}
	expected := readUnavailable(key)
	if expected.Until <= now || (expected.Reason != "" && expected.Reason != quotaLockoutReason && expected.Reason != legacyQuotaReason) {
		return
	}
	withLock(func() {
		if readUnavailable(key) == expected {
			_ = os.Remove(unavailablePath(key))
		}
	})
}

func nextBackoff(prev unavailableRecord, now float64, reason string, minDur float64) (float64, int) {
	streak := prev.Streak
	sameCause := prev.Reason == "" || reason == "" || prev.Reason == reason ||
		(prev.Reason == quotaBackoffReason && reason == legacyQuotaReason) ||
		(prev.Reason == legacyQuotaReason && reason == quotaBackoffReason)
	if !sameCause {
		streak = 0
	}
	if prev.Until > now {
		streak = max(1, streak)
	} else {
		if prev.Until > 0 && now-prev.Until > backoffStreakRetention {
			streak = 0
		}
		streak++
	}
	return max(prev.Until, now+max(backoffDuration(streak), minDur)), streak
}

func backoffRecord(key string, prev unavailableRecord, now float64, reason string, minDur float64) unavailableRecord {
	until, streak := nextBackoff(prev, now, reason, minDur)
	return unavailableRecord{Key: key, Until: until, Streak: streak, Reason: reason, UpdatedAt: max(now, prev.UpdatedAt)}
}

func markBackoffWithMin(key string, now float64, reason string, minDur float64) float64 {
	var until float64
	withLock(func() {
		rec := backoffRecord(key, readUnavailable(key), now, reason, minDur)
		until = rec.Until
		_ = writeUnavailable(rec)
	})
	return until
}

func probeLeaseKeys(profile, routerProf, model string) []string {
	var keys []string
	for _, k := range []string{profile, routerProf} {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if model != "" {
		for _, k := range slices.Clone(keys) {
			keys = append(keys, k+"/"+model)
		}
	}
	return keys
}

func presentUnavailableKeys(keys []string) []string {
	var present []string
	for _, k := range keys {
		if k != "" && paths.Exists(unavailablePath(k)) {
			present = append(present, k)
		}
	}
	return present
}

func claimProbeLeases(profile, routerProf, model string, now float64) bool {
	return claimProbeLeaseKeys(probeLeaseKeys(profile, routerProf, model), now)
}

func claimProbeLeaseKeys(keys []string, now float64) bool {
	present := presentUnavailableKeys(keys)
	if len(present) == 0 {
		return true
	}
	ok := false
	withLock(func() {
		var toClaim []unavailableRecord
		for _, k := range present {
			rec := readUnavailable(k)
			if rec.effectiveUntil() > now {
				return
			}
			if rec.Streak > 0 {
				rec.Key, rec.ProbeLeaseUntil = k, now+probeLeaseSec
				toClaim = append(toClaim, rec)
			}
		}
		for _, rec := range toClaim {
			if writeUnavailable(rec) != nil {
				return
			}
		}
		ok = true
	})
	return ok
}

// settleProbeLeases releases or escalates probe leases owned by startedAt under
// one lock. rearmNow == 0 releases; rearmNow > 0 escalates expired backoffs.
func settleProbeLeases(profile, routerProf, model string, startedAt, rearmNow float64) {
	present := presentUnavailableKeys(probeLeaseKeys(profile, routerProf, model))
	if len(present) == 0 {
		return
	}
	withLock(func() {
		for _, k := range present {
			rec := readUnavailable(k)
			if rec.ProbeLeaseUntil == 0 {
				continue
			}
			if startedAt > 0 && (!isFresh(startedAt, rec.UpdatedAt) || math.Abs(rec.ProbeLeaseUntil-(startedAt+probeLeaseSec)) > 1e-6) {
				continue
			}
			if rearmNow > 0 && startedAt > 0 && rec.Streak > 0 && rec.Until <= rearmNow {
				_ = writeUnavailable(backoffRecord(k, rec, rearmNow, rec.Reason, 0))
				continue
			}
			rec.ProbeLeaseUntil = 0
			_ = writeUnavailable(rec)
		}
	})
}

func releaseProbeLeases(profile, routerProf, model string, startedAt float64) {
	settleProbeLeases(profile, routerProf, model, startedAt, 0)
}

func removeIfFresh(p string, startedAt float64, recordedAt func() float64) {
	if !paths.Exists(p) {
		return
	}
	withLock(func() {
		if isFresh(startedAt, recordedAt()) {
			_ = os.Remove(p)
		}
	})
}

func clearUnavailableAfter(key string, startedAt float64) {
	if key == "" {
		return
	}
	removeIfFresh(unavailablePath(key), startedAt, func() float64 {
		return readUnavailable(key).UpdatedAt
	})
}

func hasActiveSiblingQuotaBackoff(profile, model string, now float64) bool {
	if profile == "" || model == "" {
		return false
	}
	prefix, self, hit := profile+"/", profile+"/"+model, false
	forEachJSON("unavailable", func(p string) {
		var v unavailableRecord
		if !hit && readJSON(p, &v) && validTime(v.Until) &&
			v.Reason == legacyQuotaReason && v.Until > now &&
			strings.HasPrefix(v.Key, prefix) && v.Key != self {
			hit = true
		}
	})
	return hit
}

// --- capability store: permanent mismatches (model or model@effort) ----------

type capabilityRecord struct {
	Key         string  `json:"key"`
	Profile     string  `json:"profile"`
	Model       string  `json:"model"`
	Effort      string  `json:"effort,omitempty"`
	Reason      string  `json:"reason"`
	ConfModTime int64   `json:"conf_mtime,omitempty"`
	RecordedAt  float64 `json:"recorded_at"`
}

func capabilityKey(profile, model, effort string) string {
	if effort != "" {
		return profile + "/" + model + "@" + effort
	}
	return profile + "/" + model
}

func capabilityKeys(profile, model, effort string) []string {
	if profile == "" || model == "" {
		return nil
	}
	keys := []string{capabilityKey(profile, model, "")}
	if effort != "" {
		keys = append(keys, capabilityKey(profile, model, effort))
	}
	return keys
}

func capabilityPath(key string) string { return hashedJSONPath("capability", key) }

func confModTime(profile string) int64 {
	conf, _, _ := splitPoolName(profile)
	p, err := ctxwindow.ProfilePath(conf)
	if err != nil {
		return 0
	}
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return fi.ModTime().Unix()
}

func markCapabilityUnsupported(profile, model, effort, reason string, now float64) {
	if profile == "" || model == "" {
		return
	}
	key, mtime := capabilityKey(profile, model, effort), confModTime(profile)
	withLock(func() {
		_ = writeJSON(capabilityPath(key), capabilityRecord{
			Key: key, Profile: profile, Model: model, Effort: effort,
			Reason: reason, ConfModTime: mtime, RecordedAt: now,
		})
	})
}

func capabilityUnsupportedReason(profile, model, effort string, now float64) string {
	for _, key := range capabilityKeys(profile, model, effort) {
		var rec capabilityRecord
		if !readJSON(capabilityPath(key), &rec) || rec.Reason == "" {
			continue
		}
		if rec.RecordedAt > 0 && now-rec.RecordedAt > capabilityRetention {
			continue
		}
		if rec.ConfModTime > 0 {
			if cur := confModTime(profile); cur > 0 && cur != rec.ConfModTime {
				continue
			}
		}
		return rec.Reason
	}
	return ""
}

func clearCapabilityAfter(profile, model, effort string, startedAt float64) {
	for _, key := range capabilityKeys(profile, model, effort) {
		p := capabilityPath(key)
		removeIfFresh(p, startedAt, func() float64 {
			var rec capabilityRecord
			if !readJSON(p, &rec) {
				return 0
			}
			return rec.RecordedAt
		})
	}
}

// maintainHealthStore prunes expired availability and stale capability records
// under ledger.lock, keeping escalating streaks for backoffStreakRetention.
func maintainHealthStore(now float64) {
	withLock(func() {
		forEachJSON("unavailable", func(p string) {
			var v unavailableRecord
			if !readJSON(p, &v) || !validTime(v.Until) ||
				(v.Until <= now && v.ProbeLeaseUntil <= now && (v.Streak <= 0 || now-v.Until > backoffStreakRetention)) {
				_ = os.Remove(p)
			}
		})
		forEachJSON("capability", func(p string) {
			var rec capabilityRecord
			if !readJSON(p, &rec) || (rec.RecordedAt > 0 && now-rec.RecordedAt > capabilityRetention) {
				_ = os.Remove(p)
			}
		})
	})
}

// --- route state, eligibility, and completion --------------------------------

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
	if strings.Contains(strings.ToLower(e.Error), "not signed in") {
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
	conf, slug, isPool := splitPoolName(profile)
	trimmed := modelid.TrimWindowMarker(model)
	if isPool {
		for _, rec := range knownPoolsFrom(loadPoolRegistry(), c, conf) {
			if rec.Slug == slug && len(rec.Models) > 0 && !slices.Contains(rec.Models, trimmed) {
				return "", "", fmt.Errorf("model %q does not belong to pool %q", model, profile)
			}
		}
		return conf, profile, nil
	}
	if live := enumeratedProviderModels(conf); len(live) > 0 && !slices.Contains(live, trimmed) {
		return "", "", fmt.Errorf("model %q is not served by %q", model, profile)
	}
	return conf, resolvePoolForModelFrom(loadPoolRegistry(), conf, model), nil
}

func updateLedger(id string, fields Row) {
	if _, err := ledgerUpdate(id, fields); err != nil {
		reportLedgerError(id, err)
	}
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
				updateLedger(id, uf)
			}
		}
		return ""
	}
	pool := rowPoolFrom(loadPoolRegistry(), row)
	routerProf, now, hard := cmp.Or(pool, profile), nowSec(), cf.LegacyKind
	fields := Row{"outcome": hard, "finished": now}
	var rearm float64
	defer func() {
		settleProbeLeases(profile, routerProf, model, startedAt, rearm)
		maps.Copy(fields, usage.fields(model))
		maps.Copy(fields, extra)
		updateLedger(id, fields)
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
	rearm, reason := now, hard
	if accountRefusal(hard) {
		// An unserved proxy pick is not evidence of a failure on that account.
		if row["edge"] != nil || row["proxy"] != nil {
			rearm = 0
			return fmt.Sprintf("router: %s/%s failed after %s; retry the same brief at the same tier, or a lower tier if none can serve it.", profile, model, hard)
		}
		ps, _ := Profiles(c, false, true, []string{profile})
		for _, p := range ps {
			if p.Class != "subscription" || !(p.Name == routerProf || pool == "" && len(ps) > 1 && slices.Contains(p.Models, model)) {
				continue
			}
			// Subscriptions share credentials but only the spent pool waits
			// for a reset. A lagging quota reading uses normal backoff.
			if cf.Cause == CauseAuth {
				target = profile
			} else if until, spent := spentQuotaReset(p, model, now); spent {
				markUnavailableReason(p.Name, max(until, now+cf.RetryAfter), quotaLockoutReason)
				return fmt.Sprintf("router: %s unavailable until reset after %s; retry the same brief at the same tier on the next profile, or a lower tier if none can serve it.", p.Name, hard)
			} else {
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

// --- failure classification --------------------------------------------------

// FailureCause classifies why a route attempt failed.
type FailureCause string

const (
	CauseNone              FailureCause = ""
	CauseQuota             FailureCause = "quota"
	CauseBalance           FailureCause = "balance"
	CauseAuth              FailureCause = "auth"
	CauseModelUnsupported  FailureCause = "model_unsupported"
	CauseEffortUnsupported FailureCause = "effort_unsupported"
	CauseRequestInvalid    FailureCause = "request_invalid"
	CauseTimeout           FailureCause = "timeout"
	CauseEmpty             FailureCause = "empty"
	CauseTransient         FailureCause = "transient"
	CauseRefusal           FailureCause = "refusal"
	CauseBudgetExceeded    FailureCause = "budget_exceeded"
	CauseError             FailureCause = "error"
)

// FailureScope names the narrowest resource proved faulty by a failure.
type FailureScope string

const (
	ScopeNone        FailureScope = ""
	ScopeProvider    FailureScope = "provider"
	ScopePool        FailureScope = "pool"
	ScopeModel       FailureScope = "model"
	ScopeModelEffort FailureScope = "model_effort"
)

// ExecPhase records whether inference started before a failure.
type ExecPhase string

const (
	PhaseNotStarted ExecPhase = "not_started"
	PhaseStarted    ExecPhase = "started"
	PhaseUnknown    ExecPhase = "unknown"
)

// ClassifiedFailure is the structured verdict consumed by failover and health updates.
type ClassifiedFailure struct {
	Cause      FailureCause
	Scope      FailureScope
	Phase      ExecPhase
	RetryAfter float64
	Failover   bool
	LegacyKind string
}

var (
	http400ClassRE       = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*)(?:400|404|422)\b`)
	http401RE            = regexp.MustCompile(`\b401\b`)
	http402RE            = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*|status\s*[:=]?\s*)402\b`)
	http403RE            = regexp.MustCompile(`\b403\b`)
	localTicketRefusalRE = regexp.MustCompile(`(?i)(?:ccmorph refused this request locally|nothing was sent to the provider)`)
	effortUnsupportedRE  = regexp.MustCompile(`(?i)(?:always engages in thinking|thinking[^\n]{0,40}cannot be disabled|(?:unsupported|invalid|unknown)\s+(?:reasoning[_\s]*)?effort|reasoning[_\s]*effort[^\n]{0,40}(?:unsupported|invalid|not supported)|effort[^\n]{0,40}(?:please use|must be|only supports|not supported))`)
	modelUnsupportedRE   = regexp.MustCompile(`(?i)(?:is not served by\b|has no provider supported|model[_\s]+not[_\s]+found|unrecognized[_\s]+model|unknown\s+model|model\s+['"\x60]?[^\s'"\x60]+['"\x60]?\s+(?:does not exist|not found|is not supported|is not available)|no such model)`)
	requestInvalidRE     = regexp.MustCompile(`(?i)(?:prompt is too long|context[_\s]+length[_\s]+exceeded|maximum context length|input is too long|too many tokens|exceeds[^\n]{0,30}context|malformed|json[_\s]+schema|invalid[_\s]+schema)`)
	ccmorphPreflightRE   = regexp.MustCompile(`(?m)^\s*ccmorph:\s+`)
	launcherAuthRE       = regexp.MustCompile(`(?i)(?:\bnot signed in\b|\bsign in again\b|\bccmorph login\b|was told not to use the api key)`)
	retryAfterSecRE      = regexp.MustCompile(`(?i)\bretry[-_\s]+(?:after|in)\s*[:=]?\s*(\d+(?:\.\d+)?)\s*(?:s|sec|seconds?)?\b`)
	cliErrorPrefix       = regexp.MustCompile(`(?i)^\s*(?:(?:api )?(?:error|failed)\s*:|monthly budget cap\b)`)
	protocolFailures     = []struct {
		kind string
		re   *regexp.Regexp
	}{
		{"quota", regexp.MustCompile(`(?i)\b429\b|monthly budget cap`)},
		{"auth", regexp.MustCompile(`\b(?:401|403)\b`)},
		{"timeout", regexp.MustCompile(`(?i)\b(?:timed?\s*out|timeout|deadline exceeded)\b`)},
	}
)

func parseRetryAfter(text string) float64 {
	m := retryAfterSecRE.FindStringSubmatch(text)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v <= 0 || v > 86400 {
		return 0
	}
	return v
}

func matchesBalanceError(text string) bool {
	return http402RE.MatchString(text) || shim.BalanceExhaustedText(text)
}

func isUpstreamTransient(text, apiError string) bool {
	return transientError.MatchString(text) || transientError.MatchString(apiError) ||
		slices.Contains([]string{"rate_limit", "server_error", "overloaded"}, apiError)
}

func isPrelaunchError(w workerRun) bool {
	return !w.streamParsed && !w.toolRan && w.usage.total() == 0 && w.realTurns == 0 &&
		strings.TrimSpace(w.out) == "" && (w.status == util.RCGatewayDown || ccmorphPreflightRE.MatchString(w.errText))
}

func workerExecPhase(w workerRun, text string) ExecPhase {
	if w.toolRan || w.usage.total() > 0 || w.realTurns > 0 {
		return PhaseStarted
	}
	if w.streamParsed || cliErrorPrefix.MatchString(text) || strings.Contains(text, "is not served by") || isPrelaunchError(w) {
		return PhaseNotStarted
	}
	return PhaseUnknown
}

func classifyWorkerFailure(c Config, w workerRun, resume bool) ClassifiedFailure {
	text := w.answer + "\n" + w.errText
	fullText := text + "\n" + w.apiError
	phase := workerExecPhase(w, fullText)
	switch {
	case w.status == 124 || w.status == 137:
		return ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: phase, LegacyKind: "timeout"}
	case w.status == ExitBudgetExceeded:
		return ClassifiedFailure{Cause: CauseBudgetExceeded, Phase: phase, LegacyKind: "budget_exceeded"}
	case w.status == ExitRefusal || w.apiError == "refusal" || w.stopReason == "refusal" || w.stopReason == "content_filter":
		return ClassifiedFailure{Cause: CauseRefusal, Phase: phase, LegacyKind: "refusal"}
	}
	failed := w.status != 0 || w.isError || w.apiError != ""
	if !failed && w.answer == "" && w.out != "" && strings.TrimSpace(w.errText) == "" {
		return ClassifiedFailure{Phase: phase}
	}
	if failed || cliErrorPrefix.MatchString(text) {
		if refusalError.MatchString(text) || refusalError.MatchString(w.apiError) {
			return ClassifiedFailure{Cause: CauseRefusal, Phase: phase, LegacyKind: "refusal"}
		}
		if resume && !localTicketRefusalRE.MatchString(fullText) && !matchesBalanceError(fullText) &&
			!effortUnsupportedRE.MatchString(fullText) && !modelUnsupportedRE.MatchString(fullText) &&
			isUpstreamTransient(text, w.apiError) {
			return ClassifiedFailure{Cause: CauseTransient, Phase: phase, LegacyKind: "transient"}
		}
	}
	legacy := classifyFailure(c, text, failed, "")
	if legacy == "" {
		return ClassifiedFailure{Phase: phase}
	}
	cf := classifyOutcome(fullText, legacy, phase)
	if (cf.Cause == CauseError || cf.Cause == CauseTimeout) && isPrelaunchError(w) {
		cf.Scope, cf.Failover = ScopeProvider, true
	} else if cf.Cause == CauseError && cf.Phase == PhaseNotStarted && isUpstreamTransient(text, w.apiError) {
		cf.Failover = true
	}
	return cf
}

func classifyOutcome(text, legacyHard string, phase ExecPhase) ClassifiedFailure {
	if legacyHard == "" {
		return ClassifiedFailure{Phase: phase}
	}
	cf := ClassifiedFailure{Phase: phase, LegacyKind: legacyHard}
	retryAfter := parseRetryAfter(text)
	if localTicketRefusalRE.MatchString(text) {
		cf.Cause, cf.LegacyKind = CauseBudgetExceeded, "budget_exceeded"
		return cf
	}
	if (legacyHard == "quota" || legacyHard == "auth" || legacyHard == "error") && matchesBalanceError(text) {
		cf.Cause, cf.Scope, cf.RetryAfter, cf.Failover, cf.LegacyKind = CauseBalance, ScopeProvider, retryAfter, phase != PhaseStarted, "quota"
		return cf
	}
	switch legacyHard {
	case "quota":
		cf.Cause, cf.Scope, cf.RetryAfter, cf.Failover = CauseQuota, ScopeModel, retryAfter, phase != PhaseStarted
	case "auth":
		scope := ScopeModel
		if http401RE.MatchString(text) && !http403RE.MatchString(text) {
			scope = ScopeProvider
		}
		cf.Cause, cf.Scope, cf.RetryAfter, cf.Failover = CauseAuth, scope, retryAfter, phase != PhaseStarted
	case "timeout", "empty":
		cf.Cause, cf.Scope = FailureCause(legacyHard), ScopeModel
	case "error":
		switch {
		case effortUnsupportedRE.MatchString(text) && (http400ClassRE.MatchString(text) || cliErrorPrefix.MatchString(text)):
			cf.Cause, cf.Scope, cf.Failover = CauseEffortUnsupported, ScopeModelEffort, phase == PhaseNotStarted
		case modelUnsupportedRE.MatchString(text):
			cf.Cause, cf.Scope, cf.Failover = CauseModelUnsupported, ScopeModel, phase == PhaseNotStarted
		case http400ClassRE.MatchString(text) && requestInvalidRE.MatchString(text):
			cf.Cause = CauseRequestInvalid
		case launcherAuthRE.MatchString(text):
			cf.Cause, cf.Scope, cf.RetryAfter, cf.Failover, cf.LegacyKind = CauseAuth, ScopeProvider, retryAfter, phase != PhaseStarted, "auth"
		default:
			cf.Cause, cf.Scope = CauseError, ScopeModel
		}
	default:
		cf.Cause = FailureCause(legacyHard)
	}
	return cf
}

// hardFailure detects structured protocol/transport failures (HTTP 429/401/403,
// ccmorph's own monthly budget cap notice, Go transport timeouts, empty output)
// without English keyword heuristics.
func hardFailure(text string, isError bool, status string) string {
	isError = isError || cliErrorPrefix.MatchString(text)
	for _, p := range protocolFailures {
		if p.re.MatchString(status) || isError && p.re.MatchString(text) {
			return p.kind
		}
	}
	if strings.TrimSpace(text) == "" {
		return "empty"
	}
	return ""
}

// classifyFailure identifies a failed run using protocol codes first, then
// model judgment via the configured decider/classifier for unstructured errors.
func classifyFailure(c Config, text string, isError bool, status string) string {
	if kind := hardFailure(text, isError, status); kind != "" {
		return kind
	}
	if !isError {
		return ""
	}
	if kind := judgeFailure(c.Decider, c.Classifier, text, judgeTimeout); kind != "" {
		return kind
	}
	return "error"
}
