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
	"strings"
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
	return editConfig(func(raw map[string]any) { raw["enabled"] = on })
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

func editProfile(name string, fn func(ps, entry map[string]any) error) error {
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
		if err := fn(ps, entry); err != nil {
			return err
		}
		if len(entry) == 0 {
			delete(ps, name)
		} else {
			ps[name] = entry
		}
		return nil
	})
}

// SetProfileEnabled toggles routing to one profile in router.json. Enabling
// clears both disabled and reserved so the profile is not left skipped.
func SetProfileEnabled(name string, on bool) error {
	return editProfile(name, func(ps, entry map[string]any) error {
		if !on {
			entry["disabled"] = true
			return nil
		}
		if err := splitParentFlags(ps, name, "disabled", "reserved"); err != nil {
			return err
		}
		delete(entry, "disabled")
		delete(entry, "reserved")
		return nil
	})
}

// SetProfileSettings updates a profile's class override ("" clears) and/or reserved flag.
func SetProfileSettings(name string, class *string, reserved *bool) error {
	return editProfile(name, func(ps, entry map[string]any) error {
		setOptString(entry, "class", class)
		if reserved == nil {
			return nil
		}
		if *reserved {
			entry["reserved"] = true
			return nil
		}
		if err := splitParentFlags(ps, name, "reserved"); err != nil {
			return err
		}
		delete(entry, "reserved")
		return nil
	})
}

// SetClassifier sets or clears the built-in profile-backed classifier in router.json.
func SetClassifier(cfg *ClassifierConfig) error {
	return editConfig(func(raw map[string]any) {
		if !cfg.set() {
			delete(raw, "classifier")
			return
		}
		raw["classifier"] = cfg
	})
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

func setBenchmarks(file, url *string, changes map[string]string) error {
	return editConfigE(func(raw map[string]any) error {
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
			v := id
			setOptString(rulers, k, &v)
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

// --- ledger: one row per route; outcomes joined by id, tool_use_id or agent_id ---

type Row map[string]any

func ledgerPath() string { return filepath.Join(routerDir(), "ledger.jsonl") }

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
)

func armLock(deadline time.Time) {
	if deadline.IsZero() {
		ledgerDeadline.Store(0)
		return
	}
	ledgerDeadline.Store(deadline.UnixNano())
}

// withLock serializes router state mutations across processes via non-blocking
// flock polled until ledgerDeadline (or lockWait). A spent budget or unopenable
// lock file refuses rather than blocking or running unlocked.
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
		// Recheck after every attempt so a spent budget refuses even a free lock.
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
	var err error
	if !withLock(func() { err = appendLine(ledgerPath(), row) }) {
		return errLedgerLocked
	}
	return err
}

func outcomeAppend(row Row) error {
	return appendLine(filepath.Join(routerDir(), "outcomes.jsonl"), row)
}

func scanJSONL(path string, fn func(line []byte) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() && fn(sc.Bytes()) {
	}
}

func readRows(path string) []Row {
	var rows []Row
	scanJSONL(path, func(line []byte) bool {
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
	if id == "" {
		return nil
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c >= 0x7f {
			return nil
		}
	}
	return []byte(id)
}

func findLedgerRow(id string) Row {
	if id == "" {
		return nil
	}
	needle := plainIDNeedle(id)
	var found Row
	scanJSONL(ledgerPath(), func(line []byte) bool {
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
			if json.Unmarshal(line, &r) != nil || r == nil {
				buf.Write(line)
				buf.WriteByte('\n')
				continue
			}
			if ts, ok := r["ts"].(float64); ok && ts > 1e9 && ts < cutoff {
				changed = true
				continue
			}
			if r["outcome"] != nil {
				if _, hasBrief := r["brief"]; hasBrief {
					delete(r, "brief")
					if enc, err := json.Marshal(r); err == nil {
						buf.Write(enc)
						buf.WriteByte('\n')
						changed = true
						continue
					}
				}
			}
			buf.Write(line)
			buf.WriteByte('\n')
		}
		if changed {
			_ = paths.AtomicWrite(paths.WriteIn{Path: ledgerPath(), Temp: ".ledger-*", Data: buf.Bytes(), Mode: 0o600, Mkdir: 0o700})
		}
	})
	if entries, err := os.ReadDir(routerDir()); err == nil {
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, ".ledger-") && !strings.HasPrefix(name, ".router-") &&
				!strings.HasPrefix(name, ".pools-") && !strings.HasPrefix(name, ".benchmarks-") {
				continue
			}
			if info, err := de.Info(); err == nil && time.Since(info.ModTime()) > orphanTempAge {
				_ = os.Remove(filepath.Join(routerDir(), name))
			}
		}
	}
	maintainHealthStore(now)
}
