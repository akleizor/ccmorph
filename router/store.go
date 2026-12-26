package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// ProfileConfig is the user's say over one profile; every field is optional.
type ProfileConfig struct {
	Class          string   `json:"class,omitempty"` // free, subscription, budget, api
	Reserved       bool     `json:"reserved,omitempty"`
	Disabled       bool     `json:"disabled,omitempty"`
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
	AdvisorOnly    []string                 `json:"advisor_only,omitempty"`
	DisabledModels []string                 `json:"disabled_models,omitempty"`
	Order          []string                 `json:"order,omitempty"`
	Only           map[string][]string      `json:"only,omitempty"`
	Labels         map[string]Label         `json:"labels,omitempty"`
	TimeValue      float64                  `json:"time_value,omitempty"` // USD per minute; 0 keeps TimeValue
}

func ConfigPath() string { return filepath.Join(paths.ProfileRoot(), "router.json") }
func routerDir() string  { return filepath.Join(paths.StateDir(), "router") }
func ledgerPath() string { return filepath.Join(routerDir(), "ledger.jsonl") }
func nowSec() float64    { return float64(time.Now().UnixNano()) / 1e9 }

// LoadConfig reads router.json; a missing file is the default, which is off.
func LoadConfig() (Config, error) {
	var c Config
	if _, err := readOptionalJSON(ConfigPath(), &c); err != nil {
		return c, err
	}
	if c.Timeout <= 0 || !validTime(c.Timeout) {
		c.Timeout = 0
	}
	return c, nil
}

// Enabled reports whether the router is on, without failing a launch on a bad file.
func Enabled() bool {
	c, err := LoadConfig()
	return err == nil && c.Enabled
}

// SetEnabled flips only the enabled key, keeping every other key intact.
func SetEnabled(on bool) error {
	return editConfig(func(raw map[string]any) error {
		raw["enabled"] = on
		return nil
	})
}

// SetClassifier sets or clears the built-in profile-backed classifier in router.json.
func SetClassifier(cfg *ClassifierConfig) error {
	return editConfig(func(raw map[string]any) error {
		if !cfg.set() {
			delete(raw, "classifier")
		} else {
			raw["classifier"] = cfg
		}
		return nil
	})
}

// SetProfileEnabled toggles routing to one profile in router.json. Enabling
// clears both disabled and reserved so the profile is not left skipped.
func SetProfileEnabled(name string, on bool) error {
	if on {
		return editProfile(name, nil, nil, "disabled", "reserved")
	}
	return editProfile(name, nil, []string{"disabled"})
}

// SetProfileSettings updates a profile's class override ("" clears) and/or reserved flag.
func SetProfileSettings(name string, class *string, reserved *bool) error {
	if reserved == nil {
		return editProfile(name, class, nil)
	}
	if *reserved {
		return editProfile(name, class, []string{"reserved"})
	}
	return editProfile(name, class, nil, "reserved")
}

// splitParentFlags pushes parent disabled/reserved flags onto sibling pools when
// clearing them on one split pool ("<base>:<pool>"). Refuses when siblings are unknown.
func splitParentFlags(ps map[string]any, name string, keys ...string) error {
	base, _, isPool := splitPoolName(name)
	if !isPool {
		return nil
	}
	parent, _ := ps[base].(map[string]any)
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
		flags := strings.Join(active, "/")
		return fmt.Errorf("cannot clear %s on %s while %s is %s and its sibling pools are unknown; run ccmorph router status --refresh first",
			flags, name, base, flags)
	}
	for _, k := range active {
		delete(parent, k)
	}
	pruneMap(ps, base, parent)
	for _, sib := range sibs {
		se := ensureMap(ps, sib)
		for _, k := range active {
			se[k] = true
		}
	}
	return nil
}

func editProfile(name string, class *string, set []string, clearFlags ...string) error {
	return editConfig(func(raw map[string]any) error {
		ps := ensureMap(raw, "profiles")
		if err := splitParentFlags(ps, name, clearFlags...); err != nil {
			return err
		}
		entry := ensureMap(ps, name)
		setOptString(entry, "class", class)
		for _, k := range set {
			entry[k] = true
		}
		for _, k := range clearFlags {
			delete(entry, k)
		}
		pruneMap(ps, name, entry)
		return nil
	})
}

func setBenchmarks(file, url *string, changes map[string]string) error {
	return editConfig(func(raw map[string]any) error {
		setOptString(raw, "benchmarks_url", url)
		setOptString(raw, "benchmarks_file", file)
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
		for k, id := range changes {
			setOptString(rulers, k, &id)
		}
		pruneMap(raw, "rulers", rulers)
		return nil
	})
}

func pruneMap(parent map[string]any, key string, child map[string]any) {
	if len(child) == 0 {
		delete(parent, key)
	} else {
		parent[key] = child
	}
}

func ensureMap(m map[string]any, key string) map[string]any {
	sub, _ := m[key].(map[string]any)
	if sub == nil {
		sub = map[string]any{}
		m[key] = sub
	}
	return sub
}

func setOptString(m map[string]any, key string, val *string) {
	if val == nil {
		return
	}
	if *val == "" {
		delete(m, key)
	} else {
		m[key] = *val
	}
}

func editConfig(fn func(raw map[string]any) error) error {
	raw := map[string]any{}
	if _, err := readOptionalJSON(ConfigPath(), &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("router.json must be an object")
	}
	if err := fn(raw); err != nil {
		return err
	}
	return writeIndented(ConfigPath(), ".router-*", raw)
}

func writeIndented(path, temp string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, temp, append(b, '\n'))
}

// fileMemo shares immutable snapshots, never errors or reads that raced a change.
// Identity includes the path and any inputs beyond the primary file's stamp.
type fileMemo[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]V
}

func (m *fileMemo[K, V]) read(limit int, identity func() (K, bool), load func() (V, error)) (V, error) {
	key, ok := identity()
	if !ok {
		return load()
	}
	m.mu.Lock()
	v, hit := m.entries[key]
	m.mu.Unlock()
	if hit {
		return v, nil
	}
	v, err := load()
	if err != nil {
		return v, err
	}
	if after, ok := identity(); ok && after == key {
		m.mu.Lock()
		if m.entries == nil || len(m.entries) >= limit {
			m.entries = make(map[K]V)
		}
		m.entries[key] = v
		m.mu.Unlock()
	}
	return v, nil
}

type fileKey struct {
	path  string
	stamp paths.FileStamp
	tail  int64
}

func fileIdentity(path string, tail int64) func() (fileKey, bool) {
	return func() (fileKey, bool) {
		info, _ := os.Stat(path)
		stamp, ok := paths.UsageFileStamp(info)
		return fileKey{path, stamp, tail}, ok
	}
}

func readOptionalJSON(path string, v any) (bool, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(b) == 0) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

func readJSON(path string, v any) bool {
	ok, err := readOptionalJSON(path, v)
	return ok && err == nil
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return atomicWrite(path, ".router-*", append(b, '\n'))
}

func atomicWrite(path, temp string, data []byte) error {
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: temp, Data: data, Mode: 0o600, Mkdir: 0o700})
}

// --- ledger: one row per route; outcomes joined by id, tool_use_id or agent_id ---

type Row map[string]any

const (
	lockPoll           = 10 * time.Millisecond
	lockWait           = 2 * time.Second
	ledgerRetentionSec = 56 * 86400 // 8 weeks
	orphanTempAge      = 10 * time.Minute
)

var (
	// ledgerDeadline is the absolute UnixNano budget for acquiring ledger.lock;
	// zero means lockWait per call.
	ledgerDeadline  atomic.Int64
	ledgerStderr    io.Writer = os.Stderr
	errLedgerLocked           = errors.New("the ledger stayed locked")
	orphanPrefixes            = []string{".ledger-", ".router-", ".pools-", ".benchmarks-"}
)

func armLock(deadline time.Time) {
	if deadline.IsZero() {
		ledgerDeadline.Store(0)
	} else {
		ledgerDeadline.Store(deadline.UnixNano())
	}
}

// A zero deadline is a single non-blocking attempt (background refresh).
// Ledger mutations must have time left even if the lock was free.
func routerLock(name string, deadline time.Time) *os.File {
	if os.MkdirAll(routerDir(), 0o700) != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(routerDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil && (deadline.IsZero() || time.Until(deadline) > 0) {
			return f
		}
		if time.Until(deadline) <= 0 || !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			break
		}
		time.Sleep(min(lockPoll, time.Until(deadline)))
	}
	_ = f.Close()
	return nil
}

func withLock(fn func()) bool {
	deadline := time.Now().Add(lockWait)
	if d := ledgerDeadline.Load(); d != 0 {
		deadline = time.Unix(0, d)
	}
	f := routerLock("ledger.lock", deadline)
	if f == nil {
		return false
	}
	defer f.Close()
	fn()
	return true
}

func withLockErr(fn func() error) error {
	var err error
	if !withLock(func() { err = fn() }) {
		return errLedgerLocked
	}
	return err
}

func appendLine(path string, row Row) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func ledgerAppend(row Row) error {
	return withLockErr(func() error { return appendLine(ledgerPath(), row) })
}
func outcomeAppend(row Row) error {
	return appendLine(filepath.Join(routerDir(), "outcomes.jsonl"), row)
}

func scanJSONL(path string, tail int64, fn func(line []byte) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	if tail > 0 {
		if info, err := f.Stat(); err == nil && info.Size() > tail {
			if _, err := f.Seek(-tail, io.SeekEnd); err == nil {
				sc.Scan() // skip the partial first row
			}
		}
	}
	for sc.Scan() && fn(sc.Bytes()) {
	}
}

func readRows(path string) []Row {
	var rows []Row
	scanJSONL(path, 0, func(line []byte) bool {
		var r Row
		if json.Unmarshal(line, &r) == nil && r != nil {
			rows = append(rows, r)
		}
		return true
	})
	return rows
}

func (r Row) matches(id string) bool {
	return id != "" && (r["id"] == id || r["tool_use_id"] == id || r["agent_id"] == id)
}

// plainIDNeedle returns id bytes when every byte appears unescaped in JSON
// strings, letting scans skip json.Unmarshal on non-matching lines.
func plainIDNeedle(id string) []byte {
	if id == "" || strings.ContainsFunc(id, func(r rune) bool {
		return r < 0x20 || r == '"' || r == '\\' || r == '<' || r == '>' || r == '&' || r >= 0x7f
	}) {
		return nil
	}
	return []byte(id)
}

func findLedgerRow(id string) Row {
	if id == "" {
		return nil
	}
	needle := plainIDNeedle(id)
	var found Row
	scanJSONL(ledgerPath(), 0, func(line []byte) bool {
		if needle != nil && !bytes.Contains(line, needle) {
			return true
		}
		var r Row
		if json.Unmarshal(line, &r) == nil && r != nil && r.matches(id) {
			found = r
			return false
		}
		return true
	})
	return found
}

func reportLedgerError(what string, err error) {
	if err != nil {
		fmt.Fprintf(ledgerStderr, "ccmorph: router: could not record %s: %v\n", what, err)
	}
}

func ledgerUpdate(id string, fields Row) (bool, error) {
	return ledgerRewrite(id, func(r Row) bool { return r.matches(id) }, false, fields)
}

// ledgerRewrite merges fields into the first matching row (or last when newest),
// stripping brief once outcome is set.
func ledgerRewrite(idHint string, match func(Row) bool, newest bool, fields Row) (found bool, err error) {
	needle := plainIDNeedle(idHint)
	err = withLockErr(func() error {
		b, rerr := os.ReadFile(ledgerPath())
		if errors.Is(rerr, os.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		lines := bytes.SplitAfter(b, []byte("\n"))
		for n := range lines {
			i := n
			if newest {
				i = len(lines) - 1 - n
			}
			if needle != nil && !bytes.Contains(lines[i], needle) {
				continue
			}
			var r Row
			if json.Unmarshal(lines[i], &r) != nil || !match(r) {
				continue
			}
			maps.Copy(r, fields)
			if fields["outcome"] != nil {
				delete(r, "brief")
			}
			out, merr := json.Marshal(r)
			if merr != nil {
				return merr
			}
			lines[i] = append(out, '\n')
			found = true
			return atomicWrite(ledgerPath(), ".ledger-*", bytes.Join(lines, nil))
		}
		return nil
	})
	return found && err == nil, err
}

// maintainRouterState prunes aged ledger rows (stripping briefs from legacy
// settled rows), removes orphaned temp files, and prunes health records.
func maintainRouterState() {
	now := nowSec()
	cutoff := now - ledgerRetentionSec
	withLock(func() {
		b, err := os.ReadFile(ledgerPath())
		if err != nil {
			return
		}
		var buf bytes.Buffer
		changed := false
		for _, line := range bytes.Split(b, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var r Row
			if json.Unmarshal(line, &r) == nil && r != nil {
				if ts, ok := r["ts"].(float64); ok && ts > 1e9 && ts < cutoff {
					changed = true
					continue
				}
				if _, hasBrief := r["brief"]; hasBrief && r["outcome"] != nil {
					delete(r, "brief")
					if enc, err := json.Marshal(r); err == nil {
						line, changed = enc, true
					}
				}
			}
			buf.Write(line)
			buf.WriteByte('\n')
		}
		if changed {
			_ = atomicWrite(ledgerPath(), ".ledger-*", buf.Bytes())
		}
	})
	if entries, err := os.ReadDir(routerDir()); err == nil {
		for _, de := range entries {
			name := de.Name()
			if !slices.ContainsFunc(orphanPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
				continue
			}
			if info, err := de.Info(); err == nil && time.Since(info.ModTime()) > orphanTempAge {
				_ = os.Remove(filepath.Join(routerDir(), name))
			}
		}
	}
	maintainHealthStore(now)
}
