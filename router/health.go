package router

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/paths"
)

// --- availability & capability health store ----------------------------------
//
// Capability (permanent until config/inventory changes: unserved model,
// unsupported effort) and Availability (transient health: quota, auth, error,
// timeout) are stored separately so an effort rejection never blocks working
// efforts on the same model, and a stale completion never erases a newer outage.

const (
	modelBackoff           = 15 * 60
	backoffStreakRetention = 24 * 3600
	probeLeaseSec          = 2 * 60
	capabilityRetention    = 7 * 86400
)

// backoffSteps escalates consecutive failures (15m -> 1h -> 4h -> 24h) so
// hourly callers stop re-hitting an exhausted or broken route every hour.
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

// Unavailable record reasons distinguish what a fresh live quota sweep may
// clear from what it must leave alone. Only subscription spent-window
// lockouts (and legacy records with no reason or the old shared "quota"
// reason) are quota lockouts; transient subscription backoff, gateway balance
// pauses, auth, and generic model refusals keep their streak/records.
const (
	quotaLockoutReason   = "quota-lockout"
	quotaBackoffReason   = "quota-backoff"
	balanceBackoffReason = "balance"
	legacyQuotaReason    = "quota" // provider model quota backoff; legacy subscription lockouts
)

type unavailableRecord struct {
	Key             string  `json:"key,omitempty"`
	Until           float64 `json:"until"`
	Streak          int     `json:"streak,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	UpdatedAt       float64 `json:"updated_at,omitempty"`
	ProbeLeaseUntil float64 `json:"probe_lease_until,omitempty"`
	// Rev names the write that produced the record. Every writer goes through
	// writeUnavailable, so a replacement that carries the same Key, Until,
	// Streak and Reason as the record a sweep checked is still a different
	// write and is never mistaken for it.
	Rev string `json:"rev,omitempty"`
}

// writeUnavailable is the only writer of an unavailable record: it stamps a
// fresh Rev so no later write can equal an earlier one. Callers hold the ledger lock.
func writeUnavailable(rec unavailableRecord) error {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		rec.Rev = hex.EncodeToString(b[:])
	} else {
		rec.Rev = fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return writeJSON(unavailablePath(rec.Key), rec)
}

func unavailablePath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(routerDir(), "unavailable", hex.EncodeToString(sum[:])+".json")
}

func readUnavailable(key string) unavailableRecord {
	var v unavailableRecord
	if readJSON(unavailablePath(key), &v) && !math.IsNaN(v.Until) && !math.IsInf(v.Until, 0) {
		if math.IsNaN(v.ProbeLeaseUntil) || math.IsInf(v.ProbeLeaseUntil, 0) {
			v.ProbeLeaseUntil = 0
		}
		return v
	}
	return unavailableRecord{}
}

func (r unavailableRecord) effectiveUntil() float64 {
	return max(r.Until, r.ProbeLeaseUntil)
}

// unavailableUntil returns the effective pause deadline for key (the later of
// its cooldown Until and any active single-probe lease).
func unavailableUntil(key string) float64 {
	return readUnavailable(key).effectiveUntil()
}

func isAvailabilityBlocked(key string, now float64) bool {
	return unavailableUntil(key) > now
}

// markUnavailable keeps the later reset: two sessions may block one profile at
// once, and a shorter block written last must not reopen it early.
func markUnavailable(key string, until float64) {
	markUnavailableReason(key, until, "")
}

// markUnavailableReason writes an unavailable record with reason while keeping
// the later reset and existing streak. An empty reason preserves the previous
// record's reason.
func markUnavailableReason(key string, until float64, reason string) {
	now := nowSec()
	withLock(func() {
		prev := readUnavailable(key)
		if reason == "" {
			reason = prev.Reason
		}
		rec := unavailableRecord{
			Key:       key,
			Until:     max(until, prev.Until),
			Streak:    prev.Streak,
			Reason:    reason,
			UpdatedAt: max(now, prev.UpdatedAt),
		}
		_ = writeUnavailable(rec)
	})
}

// clearQuotaLockout removes an active subscription quota lockout after a
// fresh live sweep confirms the account or pool is no longer spent. Removal
// is conditional on the record still being the exact write this sweep checked
// (its Rev included), re-verified under the ledger lock, so a concurrent auth
// or newer spent-window record is never deleted. Auth, error, timeout,
// transient quota backoff and model-keyed records ("profile/model") stay.
func clearQuotaLockout(key string, now float64) {
	if key == "" || strings.Contains(key, "/") {
		return
	}
	expected := readUnavailable(key)
	if expected.Until <= now || !clearableQuotaLockoutReason(expected.Reason) {
		return
	}
	p := unavailablePath(key)
	withLock(func() {
		if readUnavailable(key) != expected {
			return
		}
		_ = os.Remove(p)
	})
}

func clearableQuotaLockoutReason(reason string) bool {
	switch reason {
	case "", quotaLockoutReason, legacyQuotaReason:
		return true
	}
	return false
}

// markBackoff pauses key with exponential backoff (15m -> 1h -> 4h -> 24h)
// across consecutive failed probes of the same cause. Concurrent failures
// inside an active cooldown share the same streak step; switching cause starts
// a fresh streak so unrelated faults never compound to 24h.
func markBackoff(key string, now float64, reason string) float64 {
	return markBackoffWithMin(key, now, reason, 0)
}

func backoffCauseFamily(reason string) string {
	switch reason {
	case quotaBackoffReason, legacyQuotaReason:
		return legacyQuotaReason
	default:
		return reason
	}
}

func nextBackoff(prev unavailableRecord, now float64, reason string, minDur float64) (float64, int) {
	streak := prev.Streak
	if prev.Reason != "" && reason != "" && backoffCauseFamily(prev.Reason) != backoffCauseFamily(reason) {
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
	dur := max(backoffDuration(streak), minDur)
	return max(prev.Until, now+dur), streak
}

// markBackoffWithMin is markBackoff honoring an explicit upstream Retry-After
// lower bound when larger than the current step.
func markBackoffWithMin(key string, now float64, reason string, minDur float64) float64 {
	var until float64
	withLock(func() {
		prev := readUnavailable(key)
		var streak int
		until, streak = nextBackoff(prev, now, reason, minDur)
		_ = writeUnavailable(unavailableRecord{
			Key:       key,
			Until:     until,
			Streak:    streak,
			Reason:    reason,
			UpdatedAt: max(now, prev.UpdatedAt),
		})
	})
	return until
}

// claimProbeLease atomically claims a single-probe lease on key when an
// escalating cooldown has expired, preventing concurrent cron/workers from
// thundering-herding a recovering route at the same second.
func claimProbeLease(key string, now float64) bool {
	return claimProbeLeaseKeys([]string{key}, now)
}

// probeLeaseKeys returns the deduplicated set of availability keys whose probe
// leases belong to a run on (profile, routerProf, model).
func probeLeaseKeys(profile, routerProf, model string) []string {
	var keys []string
	add := func(k string) {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	add(profile)
	add(routerProf)
	if model != "" {
		if profile != "" {
			add(profile + "/" + model)
		}
		if routerProf != "" {
			add(routerProf + "/" + model)
		}
	}
	return keys
}

// claimProbeLeases atomically checks and claims single-probe leases on every
// key in probeLeaseKeys under one lock. It returns false (writing nothing)
// when any key is currently backed off or already leased by another probe,
// and true when the route is healthy or this caller won its half-open lease(s).
func claimProbeLeases(profile, routerProf, model string, now float64) bool {
	return claimProbeLeaseKeys(probeLeaseKeys(profile, routerProf, model), now)
}

func claimProbeLeaseKeys(keys []string, now float64) bool {
	var present []string
	for _, k := range keys {
		if k != "" && paths.Exists(unavailablePath(k)) {
			present = append(present, k)
		}
	}
	if len(present) == 0 {
		return true
	}
	ok := true
	withLock(func() {
		var toClaim []unavailableRecord
		for _, k := range present {
			rec := readUnavailable(k)
			if rec.effectiveUntil() > now {
				ok = false
				return
			}
			if rec.Streak > 0 {
				rec.Key = k
				rec.ProbeLeaseUntil = now + probeLeaseSec
				toClaim = append(toClaim, rec)
			}
		}
		for _, rec := range toClaim {
			_ = writeUnavailable(rec)
		}
	})
	return ok
}

// settleProbeLeases releases or re-arms active single-probe leases owned by
// startedAt under one lock. When rearmNow == 0, owned leases are cleared
// (success, abort, or non-availability refusal). When rearmNow > 0
// (availability failure), any expired half-open backoff whose lease belonged
// to startedAt escalates its streak instead of reopening immediately for
// sibling models; keys already backed off by completeClassified have
// ProbeLeaseUntil == 0 and are untouched.
func settleProbeLeases(profile, routerProf, model string, startedAt, rearmNow float64) {
	var present []string
	for _, k := range probeLeaseKeys(profile, routerProf, model) {
		if paths.Exists(unavailablePath(k)) {
			present = append(present, k)
		}
	}
	if len(present) == 0 {
		return
	}
	withLock(func() {
		for _, k := range present {
			rec := readUnavailable(k)
			if rec.ProbeLeaseUntil == 0 {
				continue
			}
			if startedAt > 0 {
				if rec.UpdatedAt > 0 && startedAt < rec.UpdatedAt {
					continue
				}
				if math.Abs(rec.ProbeLeaseUntil-(startedAt+probeLeaseSec)) > 1e-6 {
					continue
				}
			}
			if rearmNow > 0 && startedAt > 0 && rec.Streak > 0 && rec.Until <= rearmNow {
				until, streak := nextBackoff(rec, rearmNow, rec.Reason, 0)
				_ = writeUnavailable(unavailableRecord{
					Key:       k,
					Until:     until,
					Streak:    streak,
					Reason:    rec.Reason,
					UpdatedAt: max(rearmNow, rec.UpdatedAt),
				})
				continue
			}
			rec.ProbeLeaseUntil = 0
			_ = writeUnavailable(rec)
		}
	})
}

// releaseProbeLeases releases active single-probe leases on probeLeaseKeys
// owned by startedAt under a single lock, leaving another prober's live lease
// intact.
func releaseProbeLeases(profile, routerProf, model string, startedAt float64) {
	settleProbeLeases(profile, routerProf, model, startedAt, 0)
}

// withFreshUnavailable runs fn under the router lock on key's availability
// record when the file exists and was not rewritten after startedAt.
func withFreshUnavailable(key string, startedAt float64, fn func(p string, rec unavailableRecord)) {
	if key == "" {
		return
	}
	p := unavailablePath(key)
	if !paths.Exists(p) {
		return
	}
	withLock(func() {
		rec := readUnavailable(key)
		if startedAt > 0 && rec.UpdatedAt > 0 && startedAt < rec.UpdatedAt {
			return
		}
		fn(p, rec)
	})
}

// clearUnavailableAfter removes key's availability blocker after a completed
// route ONLY when the completing worker started at or after the blocker was
// recorded (so an in-flight worker that started before a new outage cannot
// erase the fresh cooldown).
func clearUnavailableAfter(key string, startedAt float64) {
	withFreshUnavailable(key, startedAt, func(p string, _ unavailableRecord) {
		_ = os.Remove(p)
	})
}

// hasActiveSiblingQuotaBackoff reports whether another model on the same router
// profile is already in an active quota backoff — empirical evidence that the
// provider account itself, not a single model, is quota-exhausted.
func hasActiveSiblingQuotaBackoff(profile, model string, now float64) bool {
	if profile == "" || model == "" {
		return false
	}
	unavailDir := filepath.Join(routerDir(), "unavailable")
	entries, err := os.ReadDir(unavailDir)
	if err != nil {
		return false
	}
	prefix := profile + "/"
	self := prefix + model
	for _, de := range entries {
		if !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		var v unavailableRecord
		if !readJSON(filepath.Join(unavailDir, de.Name()), &v) || math.IsNaN(v.Until) || math.IsInf(v.Until, 0) {
			continue
		}
		if v.Reason == legacyQuotaReason && v.Until > now && strings.HasPrefix(v.Key, prefix) && v.Key != self {
			return true
		}
	}
	return false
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

func capabilityPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(routerDir(), "capability", hex.EncodeToString(sum[:])+".json")
}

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

// markCapabilityUnsupported records a capability incompatibility for either
// (profile, model) when effort=="" or (profile, model, effort) when effort!="".
func markCapabilityUnsupported(profile, model, effort, reason string, now float64) {
	if profile == "" || model == "" {
		return
	}
	key := capabilityKey(profile, model, effort)
	mtime := confModTime(profile)
	withLock(func() {
		_ = writeJSON(capabilityPath(key), capabilityRecord{
			Key:         key,
			Profile:     profile,
			Model:       model,
			Effort:      effort,
			Reason:      reason,
			ConfModTime: mtime,
			RecordedAt:  now,
		})
	})
}

func activeCapabilityRecord(key, profile string, now float64) (capabilityRecord, bool) {
	var rec capabilityRecord
	if !readJSON(capabilityPath(key), &rec) || rec.Reason == "" {
		return capabilityRecord{}, false
	}
	if rec.RecordedAt > 0 && now-rec.RecordedAt > capabilityRetention {
		return capabilityRecord{}, false
	}
	if rec.ConfModTime > 0 {
		if cur := confModTime(profile); cur > 0 && cur != rec.ConfModTime {
			return capabilityRecord{}, false
		}
	}
	return rec, true
}

// capabilityUnsupportedReason returns a non-empty reason if (profile, model) or
// (profile, model, effort) has a recorded active capability incompatibility.
func capabilityUnsupportedReason(profile, model, effort string, now float64) string {
	if profile == "" || model == "" {
		return ""
	}
	if rec, ok := activeCapabilityRecord(capabilityKey(profile, model, ""), profile, now); ok {
		return rec.Reason
	}
	if effort != "" {
		if rec, ok := activeCapabilityRecord(capabilityKey(profile, model, effort), profile, now); ok {
			return rec.Reason
		}
	}
	return ""
}

// clearCapabilityAfter removes capability mismatch records specifically proved
// working by a completed route at (profile, model, effort). It NEVER clears
// another effort's incompatibility (e.g. low succeeding never clears medium).
func clearCapabilityAfter(profile, model, effort string, startedAt float64) {
	if profile == "" || model == "" {
		return
	}
	keys := []string{capabilityKey(profile, model, "")}
	if effort != "" {
		keys = append(keys, capabilityKey(profile, model, effort))
	}
	for _, key := range keys {
		p := capabilityPath(key)
		if !paths.Exists(p) {
			continue
		}
		withLock(func() {
			var rec capabilityRecord
			if readJSON(p, &rec) && startedAt > 0 && rec.RecordedAt > 0 && startedAt < rec.RecordedAt {
				return
			}
			_ = os.Remove(p)
		})
	}
}

// maintainHealthStore prunes expired availability and stale capability files
// under ledger.lock. Escalating availability streaks stay for
// backoffStreakRetention past Until so the next probe keeps escalating;
// fixed-deadline records (Streak == 0) are pruned once expired.
func maintainHealthStore(now float64) {
	withLock(func() {
		unavailDir := filepath.Join(routerDir(), "unavailable")
		if entries, err := os.ReadDir(unavailDir); err == nil {
			for _, de := range entries {
				if !strings.HasSuffix(de.Name(), ".json") {
					continue
				}
				p := filepath.Join(unavailDir, de.Name())
				var v unavailableRecord
				expired := !readJSON(p, &v) || math.IsNaN(v.Until) || math.IsInf(v.Until, 0) ||
					(v.Until <= now && v.ProbeLeaseUntil <= now && (v.Streak <= 0 || now-v.Until > backoffStreakRetention))
				if expired {
					_ = os.Remove(p)
				}
			}
		}
		capDir := filepath.Join(routerDir(), "capability")
		if entries, err := os.ReadDir(capDir); err == nil {
			for _, de := range entries {
				if !strings.HasSuffix(de.Name(), ".json") {
					continue
				}
				p := filepath.Join(capDir, de.Name())
				var rec capabilityRecord
				if !readJSON(p, &rec) || (rec.RecordedAt > 0 && now-rec.RecordedAt > capabilityRetention) {
					_ = os.Remove(p)
				}
			}
		}
	})
}
