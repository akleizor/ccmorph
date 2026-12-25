package router

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// ProfileConfig is the user's say over one profile; every field is optional.
type ProfileConfig struct {
	Class    string `json:"class,omitempty"` // free, subscription, budget, api; read from the profile when unset
	Reserved bool   `json:"reserved,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// DisabledModels are never routed on this profile.
	DisabledModels []string `json:"disabled_models,omitempty"`
}

// Config is router.json beside the profiles. Missing keys take Defaults.
type Config struct {
	BenchmarksFile string                   `json:"benchmarks_file,omitempty"`
	BenchmarksURL  string                   `json:"benchmarks_url,omitempty"`
	Rulers         map[string]string        `json:"rulers,omitempty"`
	Enabled        bool                     `json:"enabled"`
	Decider        *Decider                 `json:"decider,omitempty"`
	Classifier     *ClassifierConfig        `json:"classifier,omitempty"`
	Timeout        float64                  `json:"timeout,omitempty"`
	Domains        map[string][]string      `json:"domains,omitempty"`
	TierCap        map[string]string        `json:"tier_cap,omitempty"`
	Profiles       map[string]ProfileConfig `json:"profiles,omitempty"`
	// AdvisorOnly are name fragments of models never routed, any version.
	AdvisorOnly    []string `json:"advisor_only,omitempty"`
	DisabledModels []string `json:"disabled_models,omitempty"`
	// Order is tried first among qualifying models; Only limits a tier to its models.
	Order  []string            `json:"order,omitempty"`
	Only   map[string][]string `json:"only,omitempty"`
	Labels map[string]Label    `json:"labels,omitempty"`
	// TimeValue is US dollars per minute of waiting; 0 keeps TimeValue.
	TimeValue float64 `json:"time_value,omitempty"`
}

func ConfigPath() string { return filepath.Join(paths.ProfileRoot(), "router.json") }

func routerDir() string { return filepath.Join(paths.StateDir(), "router") }

// LoadConfig reads router.json; a missing file is the default, which is off.
func LoadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(ConfigPath())
	if err != nil && !os.IsNotExist(err) {
		return c, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &c); err != nil {
			return c, err
		}
	}
	if c.Timeout <= 0 || math.IsNaN(c.Timeout) || math.IsInf(c.Timeout, 0) {
		c.Timeout = 0
	}
	return c, nil
}

// Enabled reports whether the router is on, without failing a launch on a bad file.
func Enabled() bool {
	c, err := LoadConfig()
	return err == nil && c.Enabled
}

// SetEnabled flips only the enabled key, keeping every other key the user wrote.
func SetEnabled(on bool) error {
	return editConfig(func(raw map[string]any) { raw["enabled"] = on })
}

// splitParentFlags pushes parent-level boolean flags (disabled or reserved)
// down onto sibling pools when a user explicitly clears them on one split pool
// profile ("<base>:<pool>"). If sibling pools are unknown (neither pools.json
// nor router.json names them), it returns an error rather than silently
// dropping or ignoring the parent flag.
func splitParentFlags(ps map[string]any, name string, keys ...string) error {
	base, _, isPool := splitPoolName(name)
	if !isPool {
		return nil
	}
	parent, _ := ps[base].(map[string]any)
	if len(parent) == 0 {
		return nil
	}
	var active []string
	for _, k := range keys {
		if v, _ := parent[k].(bool); v {
			active = append(active, k)
		}
	}
	if len(active) == 0 {
		return nil
	}
	sibs := siblingPools(name)
	if len(sibs) == 0 {
		return fmt.Errorf("cannot clear %s on %s while %s is %s and its sibling pools are unknown; run ccmorph router status --refresh first",
			strings.Join(active, "/"), name, base, strings.Join(active, "/"))
	}
	for _, k := range active {
		delete(parent, k)
	}
	if len(parent) == 0 {
		delete(ps, base)
	}
	for _, sib := range sibs {
		se, _ := ps[sib].(map[string]any)
		if se == nil {
			se = map[string]any{}
			ps[sib] = se
		}
		for _, k := range active {
			se[k] = true
		}
	}
	return nil
}

// SetProfileEnabled turns routing to one profile on or off in router.json,
// keeping every other key and profile setting untouched. Enabling clears both
// disabled and reserved (a reserved profile would otherwise stay skipped).
func SetProfileEnabled(name string, on bool) error {
	return editConfigE(func(raw map[string]any) error {
		ps, _ := raw["profiles"].(map[string]any)
		if ps == nil {
			ps = map[string]any{}
			raw["profiles"] = ps
		}
		entry, _ := ps[name].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
		}
		if on {
			if err := splitParentFlags(ps, name, "disabled", "reserved"); err != nil {
				return err
			}
			delete(entry, "disabled")
			delete(entry, "reserved")
			if len(entry) == 0 {
				delete(ps, name)
			} else {
				ps[name] = entry
			}
		} else {
			entry["disabled"] = true
			ps[name] = entry
		}
		return nil
	})
}

// SetProfileSettings updates one profile's class override ("" clears it back to
// the conf's default) and/or reserved flag in router.json, preserving all other
// settings.
func SetProfileSettings(name string, class *string, reserved *bool) error {
	return editConfigE(func(raw map[string]any) error {
		ps, _ := raw["profiles"].(map[string]any)
		if ps == nil {
			ps = map[string]any{}
			raw["profiles"] = ps
		}
		entry, _ := ps[name].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
		}
		if class != nil {
			if *class == "" {
				delete(entry, "class")
			} else {
				entry["class"] = *class
			}
		}
		if reserved != nil {
			if *reserved {
				entry["reserved"] = true
			} else {
				if err := splitParentFlags(ps, name, "reserved"); err != nil {
					return err
				}
				delete(entry, "reserved")
			}
		}
		if len(entry) == 0 {
			delete(ps, name)
		} else {
			ps[name] = entry
		}
		return nil
	})
}

// SetClassifier sets or clears the built-in profile-backed classifier in
// router.json, preserving every other key.
func SetClassifier(cfg *ClassifierConfig) error {
	return editConfig(func(raw map[string]any) {
		if !cfg.set() {
			delete(raw, "classifier")
			return
		}
		raw["classifier"] = cfg
	})
}

func setBenchmarks(file, url *string, changes map[string]string) error {
	return editConfigE(func(raw map[string]any) error {
		if url != nil {
			if *url == "" {
				delete(raw, "benchmarks_url")
			} else {
				raw["benchmarks_url"] = *url
			}
		}
		if file != nil {
			if *file == "" {
				delete(raw, "benchmarks_file")
			} else {
				raw["benchmarks_file"] = *file
			}
		}
		if len(changes) == 0 {
			return nil
		}
		rulers, ok := raw["rulers"].(map[string]any)
		if !ok && raw["rulers"] != nil {
			return errors.New("rulers must be an object")
		}
		if rulers == nil {
			rulers = map[string]any{}
		}
		for key, id := range changes {
			if id == "" {
				delete(rulers, key)
			} else {
				rulers[key] = id
			}
		}
		if len(rulers) == 0 {
			delete(raw, "rulers")
		} else {
			raw["rulers"] = rulers
		}
		return nil
	})
}

func editConfig(fn func(raw map[string]any)) error {
	return editConfigE(func(raw map[string]any) error {
		fn(raw)
		return nil
	})
}

func editConfigE(fn func(raw map[string]any) error) error {
	raw := map[string]any{}
	if b, err := os.ReadFile(ConfigPath()); err == nil && len(b) > 0 {
		if err := json.Unmarshal(b, &raw); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fn(raw); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(raw, "", "  ")
	return paths.AtomicWrite(paths.WriteIn{Path: ConfigPath(), Temp: ".router-*", Data: append(b, '\n'), Mode: 0o600, Mkdir: 0o700})
}

func readJSON(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".router-*", Data: append(b, '\n'), Mode: 0o600, Mkdir: 0o700})
}

func nowSec() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// --- availability: a refused account or a broken model waits out its backoff ---

const (
	modelBackoff           = 15 * 60
	backoffStreakRetention = 24 * 3600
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
	Key    string  `json:"key,omitempty"`
	Until  float64 `json:"until"`
	Streak int     `json:"streak,omitempty"`
	Reason string  `json:"reason,omitempty"`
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
		return v
	}
	return unavailableRecord{}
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
	withLock(func() {
		prev := readUnavailable(key)
		if reason == "" {
			reason = prev.Reason
		}
		rec := unavailableRecord{
			Key:    key,
			Until:  max(until, prev.Until),
			Streak: prev.Streak,
			Reason: reason,
		}
		_ = writeUnavailable(rec)
	})
}

// clearQuotaLockout removes an active subscription quota lockout after a
// fresh live sweep confirms the account or pool is no longer spent. Removal
// is conditional on the record still being the exact write this sweep checked
// (its Rev included), re-verified under the ledger lock, so a concurrent auth or newer spent-window
// record is never deleted. Auth, error, timeout, transient quota backoff and
// model-keyed records ("profile/model") stay.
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
		// Remove only the exact record this sweep checked. A concurrent writer
		// may have replaced it with an auth refusal or a newer spent-window
		// lockout while this sweep waited for the lock; that record was not
		// proven stale by this sweep and must stay until its reset.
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
// across consecutive failed probes. Concurrent failures inside an already-active
// cooldown share the same streak step; only a failure after cooldown expiry
// advances the streak, and only a completed route clears it.
func markBackoff(key string, now float64, reason string) float64 {
	var until float64
	withLock(func() {
		prev := readUnavailable(key)
		streak := prev.Streak
		if prev.Until > now {
			streak = max(1, streak)
		} else {
			if prev.Until > 0 && now-prev.Until > backoffStreakRetention {
				streak = 0
			}
			streak++
		}
		until = max(prev.Until, now+backoffDuration(streak))
		_ = writeUnavailable(unavailableRecord{
			Key:    key,
			Until:  until,
			Streak: streak,
			Reason: reason,
		})
	})
	return until
}

// clearUnavailable removes key's backoff and failure streak after a completed route.
func clearUnavailable(key string) {
	if key == "" {
		return
	}
	p := unavailablePath(key)
	if !paths.Exists(p) {
		return
	}
	withLock(func() {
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

func unavailableUntil(key string) float64 {
	return readUnavailable(key).Until
}

// --- ledger: one row per route; outcomes joined later by id, tool_use_id or agent_id ---

type Row map[string]any

func ledgerPath() string { return filepath.Join(routerDir(), "ledger.jsonl") }

const (
	// lockPoll is how often a writer retries ledger.lock.
	lockPoll = 10 * time.Millisecond
	// lockWait bounds the wait when no hook deadline owns the process.
	lockWait = 2 * time.Second
)

// ledgerDeadline is the process's budget for taking ledger.lock, as UnixNano;
// zero means lockWait from each call. armLock sets it once at the routing entry:
// a hook hands its own deadline, so every later write shares the time the hook
// has left; a dispatch hands none, so each write gets the bounded default.
var ledgerDeadline atomic.Int64

func armLock(deadline time.Time) {
	var d int64
	if !deadline.IsZero() {
		d = deadline.UnixNano()
	}
	ledgerDeadline.Store(d)
}

// withLock serializes ledger changes across the hooks and delegates of every
// session. The lock is taken without blocking and polled until this process's
// budget runs out; a write it cannot protect is refused rather than parked past
// the hook's deadline. A lock file that cannot be opened is the same refusal,
// never an unlocked write.
func withLock(fn func()) bool {
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(routerDir(), "ledger.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	deadline := time.Now().Add(lockWait)
	if d := ledgerDeadline.Load(); d != 0 {
		deadline = time.Unix(0, d)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return false
		}
		// The budget is checked after every attempt, taken or not: a spent
		// budget refuses even a free lock, and the deferred Close drops it.
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		if err == nil {
			fn()
			return true
		}
		time.Sleep(min(lockPoll, left))
	}
}

func appendLine(path string, row Row) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if b, err := json.Marshal(row); err == nil {
		_, _ = f.Write(append(b, '\n'))
	}
}

func ledgerAppend(row Row) { withLock(func() { appendLine(ledgerPath(), row) }) }

func outcomeAppend(row Row) { appendLine(filepath.Join(routerDir(), "outcomes.jsonl"), row) }

func readRows(path string) []Row {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var rows []Row
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var r Row
		if json.Unmarshal(sc.Bytes(), &r) == nil && r != nil {
			rows = append(rows, r)
		}
	}
	return rows
}

func (r Row) matches(id string) bool {
	return id != "" && (r["id"] == id || r["tool_use_id"] == id || r["agent_id"] == id)
}

// ledgerUpdate merges fields into the one row the id names, keeping every other line.
func ledgerUpdate(id string, fields Row) bool {
	found, _ := ledgerRewrite(func(r Row) bool { return r.matches(id) }, false, fields)
	return found
}

var errLedgerLocked = errors.New("the ledger stayed locked")

// ledgerRewrite merges fields into the first row match accepts (the one
// complete reads), or the last when newest, keeping every other line. found is whether a row matched; err is a lock, encode or
// write that failed, so nothing was recorded.
func ledgerRewrite(match func(Row) bool, newest bool, fields Row) (found bool, err error) {
	locked := withLock(func() {
		var b []byte
		if b, err = os.ReadFile(ledgerPath()); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
			return
		}
		lines := bytes.SplitAfter(b, []byte("\n"))
		for n := range lines {
			i := n
			if newest {
				i = len(lines) - 1 - n
			}
			var r Row
			if json.Unmarshal(lines[i], &r) != nil || !match(r) {
				continue
			}
			maps.Copy(r, fields)
			if fields["outcome"] != nil {
				delete(r, "brief")
			}
			var out []byte
			if out, err = json.Marshal(r); err != nil {
				return
			}
			lines[i] = append(out, '\n')
			found = true
			err = paths.AtomicWrite(paths.WriteIn{Path: ledgerPath(), Temp: ".ledger-*", Data: bytes.Join(lines, nil), Mode: 0o600, Mkdir: 0o700})
			return
		}
	})
	if !locked && err == nil {
		err = errLedgerLocked
	}
	return found, err
}

const (
	ledgerRetentionSec = 56 * 86400 // 8 weeks
	orphanTempAge      = 10 * time.Minute
)

// maintainRouterState prunes ledger rows older than 8 weeks (while stripping
// briefs from legacy settled rows), removes orphaned temp files in routerDir,
// and deletes expired backoff files under routerDir/unavailable.
func maintainRouterState() {
	now := nowSec()
	cutoff := now - ledgerRetentionSec
	withLock(func() {
		b, err := os.ReadFile(ledgerPath())
		if err != nil {
			return
		}
		rawLines := bytes.Split(b, []byte("\n"))
		var kept [][]byte
		changed := false
		for _, line := range rawLines {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var r Row
			if json.Unmarshal(line, &r) != nil || r == nil {
				kept = append(kept, line)
				continue
			}
			// Keep synthetic small test timestamps (< 1e9) and rows within 8 weeks.
			if ts, ok := r["ts"].(float64); ok && ts > 1e9 && ts < cutoff {
				changed = true
				continue
			}
			if r["outcome"] != nil {
				if _, hasBrief := r["brief"]; hasBrief {
					delete(r, "brief")
					if enc, err := json.Marshal(r); err == nil {
						kept = append(kept, enc)
						changed = true
						continue
					}
				}
			}
			kept = append(kept, line)
		}
		if changed {
			var buf bytes.Buffer
			for _, l := range kept {
				buf.Write(l)
				buf.WriteByte('\n')
			}
			_ = paths.AtomicWrite(paths.WriteIn{Path: ledgerPath(), Temp: ".ledger-*", Data: buf.Bytes(), Mode: 0o600, Mkdir: 0o700})
		}
	})
	// Clean orphaned temp files in routerDir older than orphanTempAge.
	if entries, err := os.ReadDir(routerDir()); err == nil {
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, ".ledger-") && !strings.HasPrefix(name, ".router-") && !strings.HasPrefix(name, ".pools-") {
				continue
			}
			if info, err := de.Info(); err == nil && time.Since(info.ModTime()) > orphanTempAge {
				_ = os.Remove(filepath.Join(routerDir(), name))
			}
		}
	}
	// Clean expired backoff files. Escalating streak records stay for
	// backoffStreakRetention past Until so the next probe escalates if it
	// fails again; fixed-deadline records (Streak == 0) are pruned once expired.
	unavailDir := filepath.Join(routerDir(), "unavailable")
	if entries, err := os.ReadDir(unavailDir); err == nil {
		for _, de := range entries {
			if !strings.HasSuffix(de.Name(), ".json") {
				continue
			}
			p := filepath.Join(unavailDir, de.Name())
			var v unavailableRecord
			expired := !readJSON(p, &v) || math.IsNaN(v.Until) || math.IsInf(v.Until, 0) ||
				(v.Until <= now && (v.Streak <= 0 || now-v.Until > backoffStreakRetention))
			if expired {
				_ = os.Remove(p)
			}
		}
	}
}
