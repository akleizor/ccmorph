package router

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/paths"
)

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

func (r unavailableRecord) effectiveUntil() float64 {
	return max(r.Until, r.ProbeLeaseUntil)
}

func unavailablePath(key string) string { return hashedJSONPath("unavailable", key) }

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

func unavailableUntil(key string) float64                { return readUnavailable(key).effectiveUntil() }
func isAvailabilityBlocked(key string, now float64) bool { return unavailableUntil(key) > now }

func markUnavailableReason(key string, until float64, reason string) {
	now := nowSec()
	withLock(func() {
		prev := readUnavailable(key)
		if reason == "" {
			reason = prev.Reason
		}
		_ = writeUnavailable(unavailableRecord{
			Key:       key,
			Until:     max(until, prev.Until),
			Streak:    prev.Streak,
			Reason:    reason,
			UpdatedAt: max(now, prev.UpdatedAt),
		})
	})
}

func clearableQuotaLockoutReason(reason string) bool {
	return reason == "" || reason == quotaLockoutReason || reason == legacyQuotaReason
}

// clearQuotaLockout removes an active subscription quota lockout only if the
// record under lock still equals the exact write (including Rev) checked earlier.
func clearQuotaLockout(key string, now float64) {
	if key == "" || strings.Contains(key, "/") {
		return
	}
	expected := readUnavailable(key)
	if expected.Until <= now || !clearableQuotaLockoutReason(expected.Reason) {
		return
	}
	withLock(func() {
		if readUnavailable(key) == expected {
			_ = os.Remove(unavailablePath(key))
		}
	})
}

func backoffCauseFamily(reason string) string {
	if reason == quotaBackoffReason {
		return legacyQuotaReason
	}
	return reason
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
	return max(prev.Until, now+max(backoffDuration(streak), minDur)), streak
}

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

func releaseProbeLeases(profile, routerProf, model string, startedAt float64) {
	settleProbeLeases(profile, routerProf, model, startedAt, 0)
}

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
		if isFresh(startedAt, rec.UpdatedAt) {
			fn(p, rec)
		}
	})
}

func clearUnavailableAfter(key string, startedAt float64) {
	withFreshUnavailable(key, startedAt, func(p string, _ unavailableRecord) {
		_ = os.Remove(p)
	})
}

func hasActiveSiblingQuotaBackoff(profile, model string, now float64) bool {
	if profile == "" || model == "" {
		return false
	}
	prefix := profile + "/"
	self := prefix + model
	hit := false
	forEachJSON("unavailable", func(p string) {
		if hit {
			return
		}
		var v unavailableRecord
		if readJSON(p, &v) && validTime(v.Until) &&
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
			if !readJSON(p, &rec) || isFresh(startedAt, rec.RecordedAt) {
				_ = os.Remove(p)
			}
		})
	}
}

func pruneHealthDir(subdir string, stale func(path string) bool) {
	forEachJSON(subdir, func(p string) {
		if stale(p) {
			_ = os.Remove(p)
		}
	})
}

// maintainHealthStore prunes expired availability and stale capability records
// under ledger.lock, keeping escalating streaks for backoffStreakRetention.
func maintainHealthStore(now float64) {
	withLock(func() {
		pruneHealthDir("unavailable", func(p string) bool {
			var v unavailableRecord
			return !readJSON(p, &v) || !validTime(v.Until) ||
				(v.Until <= now && v.ProbeLeaseUntil <= now && (v.Streak <= 0 || now-v.Until > backoffStreakRetention))
		})
		pruneHealthDir("capability", func(p string) bool {
			var rec capabilityRecord
			return !readJSON(p, &rec) || (rec.RecordedAt > 0 && now-rec.RecordedAt > capabilityRetention)
		})
	})
}
