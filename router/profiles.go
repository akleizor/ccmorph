package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// QuotaInput is `ccmorph quota`'s stdin for these profiles, built by the cli,
// which owns how each profile's sign-in reaches the quota reader.
var QuotaInput func(names []string) string

const quotaTTL = 300

// subscriptionModels: what a Claude subscription serves through Claude Code's aliases.
var subscriptionModels = []string{"opus", "sonnet", "haiku"}

type served struct {
	name, class string
	models      []string
	fields      map[string]string
}

// profileNames is every valid, non-symlinked conf in the profile root,
// the one scan util.ValidConfs holds for both its readers (#848).
func profileNames() []string {
	var names []string
	for _, conf := range util.ValidConfs(paths.ProfileRoot()) {
		names = append(names, strings.TrimSuffix(filepath.Base(conf), ".conf"))
	}
	return names
}

// confOverrideError preserves the file that failed, not the nominal profile.
// Removing the nominal profile would not repair a refused override.
type confOverrideError struct {
	path string
	err  error
}

func (e *confOverrideError) Error() string { return e.err.Error() }
func (e *confOverrideError) Unwrap() error { return e.err }

type confCacheKey struct {
	path      string
	confStamp paths.FileStamp
	hasDisc   bool
	discStamp paths.FileStamp
}

var (
	profileConfRead = ctxwindow.ReadConf
	profileConfMemo struct {
		sync.RWMutex
		entries map[confCacheKey]map[string]string
	}
)

func confCacheKeyFor(path string) (confCacheKey, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return confCacheKey{}, false
	}
	confStamp, ok := paths.UsageFileStamp(info)
	if !ok {
		return confCacheKey{}, false
	}
	key := confCacheKey{path: path, confStamp: confStamp}
	dinfo, derr := os.Stat(ctxwindow.DiscoveredPath(path))
	if derr == nil {
		discStamp, ok := paths.UsageFileStamp(dinfo)
		if !ok {
			return confCacheKey{}, false
		}
		key.hasDisc = true
		key.discStamp = discStamp
	} else if !errors.Is(derr, os.ErrNotExist) {
		return confCacheKey{}, false
	}
	return key, true
}

func readProfileConf(name string) (map[string]string, error) {
	path, err := ctxwindow.ProfilePath(name)
	if err != nil {
		return nil, err
	}
	key, keyOK := confCacheKeyFor(path)
	if keyOK {
		profileConfMemo.RLock()
		cached := profileConfMemo.entries[key]
		profileConfMemo.RUnlock()
		if cached != nil {
			return cached, nil
		}
	}
	_, fields, err := profileConfRead(path)
	if err != nil {
		if path != filepath.Join(paths.ProfileRoot(), name+".conf") {
			return nil, &confOverrideError{path: path, err: err}
		}
		return nil, err
	}
	if keyOK {
		if after, ok := confCacheKeyFor(path); ok && after == key {
			profileConfMemo.Lock()
			if profileConfMemo.entries == nil || len(profileConfMemo.entries) >= 64 {
				profileConfMemo.entries = make(map[confCacheKey]map[string]string)
			}
			profileConfMemo.entries[key] = fields
			profileConfMemo.Unlock()
		}
	}
	return fields, nil
}

func profileRefusalNotice(name string, err error) string {
	var override *confOverrideError
	if errors.As(err, &override) {
		return util.SkipNotice(name, fmt.Sprintf("MODEL_WINDOW_PROFILE_CONF=%q: %v; fix that file or unset MODEL_WINDOW_PROFILE_CONF", override.path, override.err))
	}
	return util.SkipNotice(name, profile.Repair(err, name))
}

// readServed reads one profile's class and served IDs without using the network.
func readServed(name string) (served, error) {
	f, err := readProfileConf(name)
	if err != nil {
		return served{}, err
	}
	s := served{name: name, class: "api", fields: f}
	typ := f["type"]
	switch {
	case typ == "sub" || typ == "token":
		s.class, s.models = "subscription", subscriptionModels
		return s, nil
	case typ == "provider" && (f["provider"] == "codex" || f["provider"] == "antigravity" || f["provider"] == "agy"):
		s.class = "subscription"
	case f["monthly_budget_usd"] != "":
		s.class = "budget"
	}
	set := map[string]bool{}
	d := ctxwindow.ParseDiscovered(f)
	for m := range d.Values {
		set[m] = true
	}
	for m := range d.Misses {
		set[m] = true
	}
	for _, k := range modelid.TierWords {
		set[f["env."+modelid.TierEnvKey(k)]] = true
	}
	set[f["model"]] = true
	for m := range set {
		m = modelid.TrimWindowMarker(m)
		if m != "" && !ctxwindow.IsExcluded(f, m) && !slices.Contains(s.models, m) {
			s.models = append(s.models, m)
		}
	}
	sort.Strings(s.models)
	return s, nil
}

type snapshot struct {
	ReadAt        float64       `json:"read_at"`
	LastAttemptAt float64       `json:"refresh_at,omitempty"`
	Entries       []quota.Entry `json:"entries"`
}

func isStale(ts, now float64) bool { return ts <= 0 || now-ts >= quotaTTL }

func entryReadAt(snap snapshot, e quota.Entry) float64 {
	if e.ReadAt != nil && *e.ReadAt > 0 {
		return float64(*e.ReadAt)
	}
	return snap.ReadAt
}

// classWithOverride applies a base profile's explicit router.json class over
// the class read from its conf. poolClassWithOverride applies a split pool's own
// override over that base class.
func classWithOverride(c Config, conf, servedClass string) string {
	if cls := c.Profiles[conf].Class; cls != "" {
		return cls
	}
	return servedClass
}

func poolClassWithOverride(c Config, conf, poolID, baseClass string) string {
	if cls := c.Profiles[poolID].Class; cls != "" {
		return cls
	}
	return baseClass
}

// effectiveProfileClass resolves the class Profiles exposes for name, which
// may be a base conf or a known split pool ID ("<conf>:<slug>").
func effectiveProfileClass(c Config, name string) string {
	base, _, isPool := splitPoolName(name)
	conf := name
	if isPool {
		conf = base
	}
	servedClass := ""
	if s, err := readServed(conf); err == nil {
		servedClass = s.class
	}
	baseClass := classWithOverride(c, conf, servedClass)
	if isPool {
		return poolClassWithOverride(c, conf, name, baseClass)
	}
	return baseClass
}

// sweepTargets returns the subscription/budget confs to poll for quota.
// Routine and background sweeps skip disabled confs (and confs whose every
// known pool is disabled); explicit --refresh passes includeDisabled=true so
// disabled confs can still seed pools.json for splitParentFlags recovery.
func sweepTargets(c Config, reg map[string]PoolRecord, names []string, includeDisabled bool) []string {
	var out []string
	for _, n := range names {
		base := c.Profiles[n]
		if !includeDisabled && base.Disabled {
			continue
		}
		cls := base.Class
		if cls == "" {
			s, err := readServed(n)
			if err != nil {
				continue
			}
			cls = classWithOverride(c, n, s.class)
		}
		if cls != "subscription" && cls != "budget" {
			continue
		}
		if !includeDisabled {
			if known := knownPoolsFrom(reg, c, n); len(known) > 0 {
				anyEnabled := false
				for _, rec := range known {
					if !c.Profiles[rec.ID()].Disabled {
						anyEnabled = true
						break
					}
				}
				if !anyEnabled {
					continue
				}
			}
		}
		out = append(out, n)
	}
	return out
}

// tryRouterLock takes a non-blocking exclusive flock on routerDir()/name.
// Closing the returned file releases the lock.
func tryRouterLock(name string) (*os.File, bool) {
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		return nil, false
	}
	f, err := os.OpenFile(filepath.Join(routerDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	return f, true
}

func tryRefreshLock() (*os.File, bool) { return tryRouterLock("refresh.lock") }

// spawnRefresh launches a detached `ccmorph router _refresh` subprocess via
// paths.Ccmorph to update quota.json and pools.json without blocking status,
// report, or hooks. Replaced in tests.
var spawnRefresh = defaultSpawnRefresh

func defaultSpawnRefresh() {
	if QuotaInput == nil || !paths.Exists(paths.Core()) {
		return
	}
	cmd := paths.Ccmorph(context.Background(), "router", "_refresh")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

// refreshLocked reports whether another process currently holds refresh.lock,
// without creating the lockfile on read-only status/report calls.
func refreshLocked() bool {
	f, err := os.OpenFile(filepath.Join(routerDir(), "refresh.lock"), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	return false
}

// maybeTriggerBackgroundRefresh starts at most one detached refresh when any
// target is stale and no refresh attempt ran within quotaTTL.
func maybeTriggerBackgroundRefresh(targets []string, readAts map[string]float64, lastAttempt, now float64) {
	if QuotaInput == nil || len(targets) == 0 || !isStale(lastAttempt, now) {
		return
	}
	stale := false
	for _, n := range targets {
		if isStale(readAts[n], now) {
			stale = true
			break
		}
	}
	if !stale || refreshLocked() {
		return
	}
	spawnRefresh()
}

// runBackgroundRefresh executes one lock-guarded scoped quota sweep for
// `ccmorph router _refresh`. If another refresh holds refresh.lock, exits 0.
func runBackgroundRefresh() int {
	if QuotaInput == nil {
		return 0
	}
	f, ok := tryRefreshLock()
	if !ok {
		return 0
	}
	c, err := LoadConfig()
	if err != nil {
		_ = f.Close()
		return 1
	}
	reg := loadPoolRegistry()
	_, _, _ = readQuotaFor(c, reg, profileNames(), true, false, false)
	maintainRouterState()
	// Release refresh.lock before draining closed usage day folders so future
	// quota refreshes are never delayed by a multi-day compaction backlog.
	_ = f.Close()
	shim.CompactUsageBackground()
	return 0
}

// readQuota is every profile's windows and spend as `ccmorph quota --json` reads
// them, kept for quotaTTL seconds.
func readQuota(names []string, refresh, cachedOnly bool) map[string]quota.Entry {
	c, _ := LoadConfig()
	byName, _, _ := readQuotaFor(c, loadPoolRegistry(), names, refresh, cachedOnly, false)
	return byName
}

// readQuotaFor reads per-profile quota entries and their individual read_at
// timestamps. A live sweep polls only paced confs and merges per profile so a
// single error or subset sweep never wipes another profile's cached reading or
// replaces a good reading with an error. cachedOnly never starts a synchronous
// sweep; when allowBgRefresh is true, stale paced profiles trigger one detached
// background refresh.
func readQuotaFor(c Config, reg map[string]PoolRecord, names []string, refresh, cachedOnly, allowBgRefresh bool) (map[string]quota.Entry, map[string]float64, map[string]PoolRecord) {
	path := filepath.Join(routerDir(), "quota.json")
	var snap snapshot
	have := readJSON(path, &snap)
	now := nowSec()
	if cachedOnly && !have {
		byName := make(map[string]quota.Entry, len(names))
		readAts := make(map[string]float64, len(names))
		for _, n := range names {
			byName[n] = quota.Entry{Profile: n, Error: "not read yet: no stored quota reading"}
		}
		if allowBgRefresh {
			maybeTriggerBackgroundRefresh(sweepTargets(c, reg, names, false), readAts, 0, now)
		}
		return byName, readAts, reg
	}
	existing := map[string]quota.Entry{}
	readAts := map[string]float64{}
	for _, e := range snap.Entries {
		existing[e.Profile] = e
		if ts := entryReadAt(snap, e); ts > 0 {
			readAts[e.Profile] = ts
		}
	}
	lastAttempt := max(snap.LastAttemptAt, snap.ReadAt)
	if cachedOnly {
		if allowBgRefresh {
			maybeTriggerBackgroundRefresh(sweepTargets(c, reg, names, false), readAts, lastAttempt, now)
		}
		return existing, readAts, reg
	}
	if QuotaInput == nil {
		return existing, readAts, reg
	}
	targets := sweepTargets(c, reg, names, refresh)
	needsSweep := refresh || (!have && len(targets) > 0)
	if !needsSweep && isStale(lastAttempt, now) {
		for _, n := range targets {
			if isStale(readAts[n], now) {
				needsSweep = true
				break
			}
		}
	}
	if needsSweep {
		poll := targets
		if len(poll) == 0 && refresh {
			poll = names
		}
		if len(poll) > 0 {
			var out bytes.Buffer
			quota.Main([]string{"--json"}, strings.NewReader(QuotaInput(poll)), &out, io.Discard)
			var got struct{ Profiles []quota.Entry }
			if json.Unmarshal(out.Bytes(), &got) == nil {
				sweepNow := nowSec()
				sweepUnix := int64(sweepNow)
				poolUpdates := map[string][]quotaPool{}
				freshPools := map[string][]quotaPool{}
				for _, e := range got.Profiles {
					prev, hadPrev := existing[e.Profile]
					hasData := len(e.Windows) > 0 || e.Spend != nil || e.Checked != nil || e.GatewayProbeError != nil || e.Balance != ""
					if e.Error != "" && !hasData && hadPrev && (len(prev.Windows) > 0 || prev.Spend != nil) {
						// Preserve the last good reading and its timestamp; surface the error.
						prev.Error = e.Error
						existing[e.Profile] = prev
						continue
					}
					if !c.Profiles[e.Profile].Disabled {
						attachLocalBudgetSpend(&e)
					}
					if e.Error != "" && e.Spend == nil && hadPrev && prev.Spend != nil {
						e.Spend = prev.Spend
					}
					if e.ReadAt == nil || *e.ReadAt <= 0 {
						ts := sweepUnix
						e.ReadAt = &ts
					}
					existing[e.Profile] = e
					readAts[e.Profile] = float64(*e.ReadAt)
					if pools, needsWrite := reconcilePoolsInMemory(reg, e.Profile, e); len(pools) >= 2 {
						freshPools[e.Profile] = pools
						if needsWrite {
							poolUpdates[e.Profile] = pools
						}
					}
				}
				if len(poolUpdates) > 0 {
					reg = persistReconciledPools(poolUpdates)
				}
				for _, e := range got.Profiles {
					clearQuotaLockouts(c, reg, e, freshPools[e.Profile], sweepNow)
				}
				merged := make([]quota.Entry, 0, len(existing))
				for _, e := range existing {
					merged = append(merged, e)
				}
				sort.Slice(merged, func(i, j int) bool { return merged[i].Profile < merged[j].Profile })
				snap.ReadAt = sweepNow
				snap.LastAttemptAt = sweepNow
				snap.Entries = merged
				_ = writeJSON(path, snap)
			}
		}
	}
	return existing, readAts, reg
}

// monthSpendUSD reads a profile's local calendar-month spend from the usage
// receipt store. Replaced in tests so cachedOnly and disabled paths prove they
// never walk the receipt tree.
var monthSpendUSD = quota.MonthSpendUSD

func parseMonthlyBudget(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || !(v > 0) || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// attachLocalBudgetSpend populates e.Spend from the local usage store during a
// live sweep when the profile declares monthly_budget_usd and quota.Main left
// Spend unset (e.g. a native token/sub profile). Caching it in quota.json lets
// cachedOnly reads (status, report, hooks) enforce the cap without scanning the
// usage tree synchronously.
func attachLocalBudgetSpend(e *quota.Entry) {
	if e.Spend != nil {
		return
	}
	s, err := readServed(e.Profile)
	if err != nil {
		return
	}
	lim, ok := parseMonthlyBudget(s.fields["monthly_budget_usd"])
	if !ok {
		return
	}
	spent, err := monthSpendUSD(e.Profile)
	if err != nil || !(spent > 0) {
		return
	}
	e.Spend = &quota.Spend{MonthUSD: spent, BudgetUSD: &lim}
}

var windowLength = map[string]float64{"5h": 5 * 3600, "7d": 7 * 86400}

// parseWindowDuration parses a window duration token like "5h", "24h", "7d",
// "30m", "1w" (or a prefix before "_" such as "7d_opus") into seconds.
func parseWindowDuration(id string) float64 {
	head, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(id)), "_")
	if len(head) < 2 {
		return 0
	}
	unit := head[len(head)-1]
	n, err := strconv.Atoi(head[:len(head)-1])
	if err != nil || n <= 0 {
		return 0
	}
	switch unit {
	case 'm':
		return float64(n) * 60
	case 'h':
		return float64(n) * 3600
	case 'd':
		return float64(n) * 86400
	case 'w':
		return float64(n) * 7 * 86400
	default:
		return 0
	}
}

func parseWindowLength(w quota.Window) float64 {
	if w.DurationSeconds > 0 && !math.IsNaN(w.DurationSeconds) && !math.IsInf(w.DurationSeconds, 0) {
		return w.DurationSeconds
	}
	if d := parseWindowDuration(w.ID); d > 0 {
		return d
	}
	return windowLength[w.ID[:min(2, len(w.ID))]]
}

// windows turns a quota entry into router windows. A window past its reset
// starts again empty; a budget is one window over the calendar month.
func windows(e quota.Entry, now float64) []Window {
	return windowsWithAge(e, now, 0, false)
}

// quotaWindows converts only the quota reading's own windows, never local
// budget Spend: local budget headroom cannot prove a gateway balance or
// subscription quota recovered.
func quotaWindows(e quota.Entry, now float64) []Window {
	e.Spend = nil
	return windows(e, now)
}

// allWindowsBelowSpent reports whether ws has at least one covering window and
// none reads spent (Used >= 1).
func allWindowsBelowSpent(ws []Window) bool {
	if len(ws) == 0 {
		return false
	}
	for _, w := range ws {
		if w.Used >= 1 {
			return false
		}
	}
	return true
}

// windowsCoveringModels returns the live windows that cover models: profile-
// wide windows cover every pool, a model-scoped window covers a pool when its
// models overlap the pool's. Display-only windows are unattributed and skipped.
func windowsCoveringModels(ws []quota.Window, models []string) []quota.Window {
	want := map[string]bool{}
	for _, m := range models {
		if m = modelid.TrimWindowMarker(m); m != "" {
			want[m] = true
		}
	}
	var out []quota.Window
	for _, w := range ws {
		if w.DisplayOnly {
			continue
		}
		if len(w.Models) == 0 {
			out = append(out, w)
			continue
		}
		for _, raw := range w.Models {
			if want[modelid.TrimWindowMarker(raw)] {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// clearQuotaLockouts lifts stale subscription quota lockouts after a fresh
// live sweep proves every active covering window is below 100%. Only
// subscription classes qualify, and only real quota windows (not local budget
// Spend) are evidence. Split pools are matched against every known pool
// individually so a partial reply that returns one pool's group still clears
// that pool's lockout, while a pool with no fresh covering window keeps its.
func clearQuotaLockouts(c Config, reg map[string]PoolRecord, e quota.Entry, fresh []quotaPool, now float64) {
	if e.Error != "" {
		return
	}
	baseClass := effectiveProfileClass(c, e.Profile)
	if baseClass == "subscription" {
		if ws := quotaWindows(e, now); allWindowsBelowSpent(ws) {
			clearQuotaLockout(e.Profile, now)
		}
	}
	freshModels := map[string][]string{}
	for _, p := range fresh {
		freshModels[p.slug] = p.models
	}
	groups := extractModelGroups(e)
	for _, rec := range knownPoolsFrom(reg, c, e.Profile) {
		poolID := rec.ID()
		if poolClassWithOverride(c, e.Profile, poolID, baseClass) != "subscription" {
			continue
		}
		models := rec.Models
		if live := freshModels[rec.Slug]; len(live) > 0 {
			models = live
		} else if len(models) == 0 {
			for _, g := range groups {
				short, full := poolSlug(g.label, g.models)
				if short == rec.Slug || full == rec.Slug {
					models = g.models
					break
				}
			}
		}
		if len(models) == 0 {
			continue // no model ownership known, so nothing can be attributed to this pool
		}
		covering := windowsCoveringModels(e.Windows, models)
		if allWindowsBelowSpent(quotaWindows(quota.Entry{Windows: covering}, now)) {
			clearQuotaLockout(poolID, now)
		}
	}
}

// windowsWithAge converts e into active router windows. On a cached-only read
// whose snapshot is older than quotaTTL, an expired window is dropped instead
// of rolled over to 0% used so a stale cache never masquerades as fresh free
// quota (hooks and non-blocking status trigger a background refresh instead).
func windowsWithAge(e quota.Entry, now, readAt float64, cachedOnly bool) []Window {
	staleCache := cachedOnly && readAt > 0 && isStale(readAt, now)
	var out []Window
	for _, w := range e.Windows {
		// A display-only window is measured but unattributed: the view shows
		// it, and no model is paced on it. Skipped before any reset or
		// implicit model handling, since neither can make it attributable.
		if w.DisplayOnly {
			continue
		}
		length := parseWindowLength(w)
		// A window with no share is not a reading to pace on: a budget month
		// whose cost is unknown carries none (#795).
		if length == 0 || w.ResetsAt == nil || w.Used == nil {
			continue
		}
		x := Window{Name: w.ID, Used: math.Max(0, math.Min(1, *w.Used)), ResetsAt: float64(*w.ResetsAt), Length: length, Models: w.Models}
		// Claude's per-model weekly windows ("7d_opus") pace only that alias.
		if _, model, ok := strings.Cut(w.ID, "_"); ok && len(x.Models) == 0 {
			x.Models = []string{model}
		}
		if x.ResetsAt <= now {
			if staleCache {
				continue
			}
			x.ResetsAt += (math.Floor((now-x.ResetsAt)/length) + 1) * length
			x.Used = 0
		}
		out = append(out, x)
	}
	// A budget is the month's priced spend over the budget. When no turn this
	// month carried a price there is no share to show, so the bar carries no
	// number: the profile answers like one with no reading, quota-unknown,
	// never a 0% picture of a month with unknown spend (#301, #776).
	if s := e.Spend; s != nil && s.BudgetUSD != nil && *s.BudgetUSD > 0 && !s.AllUnpriced() {
		t := time.Unix(int64(now), 0)
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
		end := start.AddDate(0, 1, 0)
		out = append(out, Window{Name: "month", Used: math.Min(1, s.MonthUSD/(*s.BudgetUSD)),
			ResetsAt: float64(end.Unix()), Length: end.Sub(start).Seconds()})
	}
	return out
}

type quotaPool struct {
	rawPoolGroup
	slug string
}

// sanitizeSlugWord strips everything outside ASCII [a-z0-9].
func sanitizeSlugWord(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// poolSlug derives a short stable pool slug (e.g. "7d Gemini Models" -> "gemini",
// "7d Claude and GPT models" -> "claude") plus a longer fallback slug for
// disambiguating pools that share their leading word.
func poolSlug(label string, models []string) (short, full string) {
	parts := strings.Fields(label)
	if len(parts) > 1 && parseWindowDuration(parts[0]) > 0 {
		parts = parts[1:]
	}
	var words []string
	for _, p := range parts {
		if w := sanitizeSlugWord(p); w != "" {
			words = append(words, w)
		}
	}
	if len(words) > 0 {
		return words[0], strings.Join(words, "-")
	}
	if len(models) > 0 {
		first, _, _ := strings.Cut(models[0], "-")
		if w := sanitizeSlugWord(first); w != "" {
			return w, w
		}
	}
	return "pool", "pool"
}

// splitPoolName splits a router profile identity ("agy:gemini") into its
// underlying ccmorph conf name ("agy") and pool slug ("gemini"). For a plain
// profile ("codex"), base is name, pool is "", and isPool is false.
func splitPoolName(name string) (base, pool string, isPool bool) {
	base, pool, isPool = strings.Cut(name, ":")
	return base, pool, isPool && base != "" && pool != ""
}

// cachedPoolIDs returns the split pool IDs ("<base>:<slug>") known for base
// from pools.json, falling back to the cached quota snapshot without ever
// triggering a network fetch or background refresh.
func cachedPoolIDs(base string) []string {
	reg := loadPoolRegistry()
	if recs := registeredPoolsFrom(reg, base); len(recs) >= 2 {
		out := make([]string, 0, len(recs))
		for _, r := range recs {
			out = append(out, r.ID())
		}
		return out
	}
	readings := readQuota([]string{base}, false, true)
	pools, needsWrite := reconcilePoolsInMemory(reg, base, readings[base])
	if len(pools) < 2 {
		return nil
	}
	if needsWrite {
		persistReconciledPools(map[string][]quotaPool{base: pools})
	}
	out := make([]string, 0, len(pools))
	for _, p := range pools {
		out = append(out, base+":"+p.slug)
	}
	return out
}

// knownRouterProfile reports whether name is either a real ccmorph .conf
// profile or a split pool profile ("<base>:<pool>") known for a real profile
// from pools.json, the cached quota snapshot, or router.json.
func knownRouterProfile(name string) bool {
	names := profileNames()
	if slices.Contains(names, name) {
		return true
	}
	base, _, isPool := splitPoolName(name)
	if !isPool || !slices.Contains(names, base) {
		return false
	}
	if slices.Contains(cachedPoolIDs(base), name) {
		return true
	}
	if c, err := LoadConfig(); err == nil {
		if _, exists := c.Profiles[name]; exists {
			return true
		}
	}
	return false
}

// enumeratedProviderModels returns the provider's cached live model list when
// its non-errored quota reading enumerates Models on every non-display-only
// window (e.g. agy). Returns nil for profiles with profile-wide windows or no
// reading so explicit pins on those profiles stay unconstrained.
func enumeratedProviderModels(conf string) []string {
	e, ok := readQuota([]string{conf}, false, true)[conf]
	if !ok || e.Error != "" || e.Stale {
		return nil
	}
	seen := map[string]bool{}
	windowsFound := 0
	for _, w := range e.Windows {
		if w.DisplayOnly || w.ID == "month" {
			continue
		}
		windowsFound++
		if len(w.Models) == 0 {
			return nil
		}
		for _, m := range w.Models {
			if m = modelid.TrimWindowMarker(m); m != "" {
				seen[m] = true
			}
		}
	}
	if windowsFound == 0 || len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// siblingPools returns the other pool profile IDs sharing the same base conf as
// name (e.g. for "agy:gemini", returns ["agy:claude"]), drawing from pools.json
// (or a cached multi-pool snapshot) and any sibling entries in router.json.
func siblingPools(name string) []string {
	base, _, isPool := splitPoolName(name)
	if !isPool {
		return nil
	}
	seen := map[string]bool{}
	for _, id := range cachedPoolIDs(base) {
		if id != name {
			seen[id] = true
		}
	}
	if c, err := LoadConfig(); err == nil {
		for _, rec := range knownPoolsFor(c, base) {
			if id := rec.ID(); id != name {
				seen[id] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// modelRoutable reports whether model m passes disabled and advisor
// checks for a profile (plus an optional split pool override).
func modelRoutable(c Config, base, ov ProfileConfig, m string) bool {
	if slices.Contains(c.DisabledModels, m) ||
		slices.Contains(base.DisabledModels, m) ||
		slices.Contains(ov.DisabledModels, m) ||
		advisor(m, c.AdvisorOnly) {
		return false
	}
	return true
}

// Profiles is every ccmorph profile as the router sees it, with the notes a
// missing reading left. A multi-pool provider whose quota windows partition its
// models into disjoint pools (such as agy's Gemini and Claude pools) is exposed
// as separate router profiles ("<profile>:<pool>") backed by pools.json, and
// fails closed to its known pools whenever a reading is cold, stale, or errored.
func Profiles(c Config, refresh, cachedOnly bool, only []string) ([]Profile, []string) {
	names := profileNames()
	reg := loadPoolRegistry()
	readings, readAts, reg := readQuotaFor(c, reg, names, refresh, cachedOnly, true)
	if only != nil {
		baseOnly := make([]string, 0, len(only))
		for _, want := range only {
			base, _, _ := splitPoolName(want)
			if !slices.Contains(baseOnly, base) {
				baseOnly = append(baseOnly, base)
			}
		}
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(baseOnly, n) })
	}
	now := nowSec()
	// First pass: reconcile any multi-pool readings in memory and persist any
	// new/updated pools under a single lock.
	livePoolsByConf := map[string]map[string]quotaPool{}
	pendingWrites := map[string][]quotaPool{}
	servedByConf := map[string]served{}
	var notes []string
	var validNames []string
	for _, n := range names {
		s, err := readServed(n)
		if err != nil {
			notes = append(notes, profileRefusalNotice(n, err))
			continue
		}
		servedByConf[n] = s
		validNames = append(validNames, n)
		baseClass := classWithOverride(c, n, s.class)
		e, hasReading := readings[n]
		if hasReading && (baseClass == "subscription" || baseClass == "budget") {
			if e.Error != "" {
				notes = append(notes, n+": "+e.Error)
			}
			if live, needsWrite := reconcilePoolsInMemory(reg, n, e); len(live) >= 2 {
				bySlug := make(map[string]quotaPool, len(live))
				for _, p := range live {
					bySlug[p.slug] = p
				}
				livePoolsByConf[n] = bySlug
				if needsWrite {
					pendingWrites[n] = live
				}
			}
		}
	}
	if len(pendingWrites) > 0 {
		reg = persistReconciledPools(pendingWrites)
	}
	var out []Profile
	for _, n := range validNames {
		s := servedByConf[n]
		base := c.Profiles[n]
		baseClass := classWithOverride(c, n, s.class)
		e, hasReading := readings[n]
		readAt := readAts[n]
		liveBySlug := livePoolsByConf[n]
		authErr := ""
		probeErr := ""
		if hasReading {
			// Auth refusals stay active until replaced by a non-stale reading;
			// transient probe health / zero-balance drops fail open past quotaTTL.
			authErr = profileAuthError(e)
			probeErr = profileProbeError(e, !isStale(readAt, now))
		}
		// Fail closed: if pools.json or router.json knows split pools for this
		// conf, ALWAYS return split pool profiles so a cold/stale/errored reading
		// never collapses back to an unsplit base row and bypasses pool flags.
		if known := knownPoolsFrom(reg, c, n); len(known) > 0 {
			baseUnavail := unavailableUntil(n)
			for _, rec := range known {
				poolID := rec.ID()
				if only != nil && !slices.Contains(only, n) && !slices.Contains(only, poolID) {
					continue
				}
				ov := c.Profiles[poolID]
				cls := poolClassWithOverride(c, n, poolID, baseClass)
				var pWindows []Window
				models := rec.Models
				if lp, ok := liveBySlug[rec.Slug]; ok {
					pWindows = windowsWithAge(quota.Entry{Windows: lp.raw}, now, readAt, cachedOnly)
					models = lp.models
				}
				p := Profile{
					Name:             poolID,
					Conf:             n,
					Class:            cls,
					Windows:          pWindows,
					Reserved:         base.Reserved || ov.Reserved,
					Enabled:          !base.Disabled && !ov.Disabled,
					AuthError:        authErr,
					ProbeError:       probeErr,
					UnavailableUntil: max(baseUnavail, unavailableUntil(poolID)),
					QuotaReadAt:      readAt,
				}
				for _, m := range models {
					if !ctxwindow.IsExcluded(s.fields, m) && modelRoutable(c, base, ov, m) {
						p.Models = append(p.Models, m)
					}
				}
				out = append(out, p)
			}
			continue
		}
		if only != nil && !slices.Contains(only, n) {
			continue
		}
		p := Profile{
			Name:        n,
			Class:       baseClass,
			Reserved:    base.Reserved,
			Enabled:     !base.Disabled,
			AuthError:   authErr,
			ProbeError:  probeErr,
			QuotaReadAt: readAt,
		}
		candidates := slices.Clone(s.models)
		if hasReading && (p.Class == "subscription" || p.Class == "budget") {
			p.Windows = windowsWithAge(e, now, readAt, cachedOnly)
			if s.fields["type"] == "provider" {
				added := false
				for _, w := range p.Windows {
					for _, raw := range w.Models {
						m := modelid.TrimWindowMarker(raw)
						if m != "" && !ctxwindow.IsExcluded(s.fields, m) && !slices.Contains(candidates, m) {
							candidates = append(candidates, m)
							added = true
						}
					}
				}
				if added {
					sort.Strings(candidates)
				}
			}
		}
		p.UnavailableUntil = unavailableUntil(n)
		// Any enabled profile declaring monthly_budget_usd (including native
		// token/sub profiles whose quota reading carries no Spend block) gets a
		// local calendar-month budget window during live sweeps so Options()
		// drops it once spent. Skip on cachedOnly (status, report, hooks) and
		// disabled profiles: monthSpendUSD walks the usage receipt tree and
		// must never block cached reads or PreToolUse hooks.
		if !cachedOnly && p.Enabled {
			if lim, ok := parseMonthlyBudget(s.fields["monthly_budget_usd"]); ok {
				hasMonth := false
				for _, w := range p.Windows {
					if w.Name == "month" {
						hasMonth = true
						break
					}
				}
				if !hasMonth {
					if spent, serr := monthSpendUSD(n); serr == nil && spent > 0 {
						t := time.Unix(int64(now), 0)
						start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
						end := start.AddDate(0, 1, 0)
						p.Windows = append(p.Windows, Window{
							Name:     "month",
							Used:     math.Min(1, spent/lim),
							ResetsAt: float64(end.Unix()),
							Length:   end.Sub(start).Seconds(),
						})
					}
				}
			}
		}
		for _, m := range candidates {
			if modelRoutable(c, base, ProfileConfig{}, m) {
				p.Models = append(p.Models, m)
			}
		}
		out = append(out, p)
	}
	return out, notes
}

func advisor(model string, fragments []string) bool {
	for _, a := range fragments {
		if a != "" && strings.Contains(strings.ToLower(model), strings.ToLower(a)) {
			return true
		}
	}
	return false
}

// blendedPrices is list price in $ per 1M tokens at an agent's usual 3 input : 1 output.
func blendedPrices(models []string) map[string]float64 {
	book := shim.CachedOwnedPriceBook("")
	out := map[string]float64{}
	for _, m := range models {
		if in, outp, ok := book.Lookup(m); ok {
			out[m] = (3*in + outp) / 4
		}
	}
	return out
}

// labeler is every routable model's label: aliases by their own words, other
// IDs by a cached decider label, the user's labels over both, and prices from
// ccmorph's price book. A deadline stops new decider calls (the hook's budget).
// readOnly labels a screen's preview, not a route: a cache miss takes the ID's
// own words, so status never asks the decider or writes the cache (#1212).
func labeler(c Config, profiles []Profile, d *Decider, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	return labelerWith(c, profiles, d, c.Classifier, deadline, readOnly)
}

// tierWordCeilings maps modelid.TierWords (highest ceiling first: fable, opus,
// sonnet, haiku) to router task tiers without re-spelling tier words (#544).
var tierWordCeilings = []string{"top", "top", "mid", "small"}

// confAliasMap builds a lowercased-model → tier lookup from one profile conf's
// declared tier alias slots (highest ceiling wins when a model fills two slots).
// When every populated slot points to the same single model (e.g. a single-model
// conf with model_defaults=1 pinning all four slots identically), the slots
// carry no tier signal and an empty map is returned so the judge decides.
func confAliasMap(confFields map[string]string) map[string]string {
	m := map[string]string{}
	var firstTier string
	multiTier := false
	for i, word := range modelid.TierWords {
		if i >= len(tierWordCeilings) {
			break
		}
		mapped := modelid.TierWord(confFields["env."+modelid.TierEnvKey(word)])
		if mapped == "" {
			continue
		}
		tier := tierWordCeilings[i]
		if firstTier == "" {
			firstTier = tier
		} else if tier != firstTier {
			multiTier = true
		}
		if _, exists := m[mapped]; !exists {
			m[mapped] = tier
		}
	}
	if len(m) == 1 && multiTier {
		return nil
	}
	return m
}

// bareTierWordCeiling returns the ceiling for a bare Claude Code tier alias
// served directly on a subscription profile (e.g. subscriptionModels).
func bareTierWordCeiling(model string) string {
	if i := slices.Index(modelid.TierWords, modelid.TierWord(model)); i >= 0 && i < len(tierWordCeilings) {
		return tierWordCeilings[i]
	}
	return ""
}

// configLabel looks up an explicit router.json label for m, falling back to its
// canonical base model (e.g. gemini-4-carbon-medium inherits gemini-4-carbon)
// when no exact variant override exists.
func configLabel(labels map[string]Label, m string) (Label, bool) {
	if l, ok := labels[m]; ok {
		return l, true
	}
	if base := canonicalQualityModel(m); base != m {
		if l, ok := labels[base]; ok {
			return l, true
		}
	}
	return Label{}, false
}

func applyConfigLabel(l, fixed Label) Label {
	if fixed.Family != "" {
		l.Family = fixed.Family
	}
	if fixed.Tier != "" {
		l.Tier = fixed.Tier
		l.Source = "config"
	}
	if fixed.Vision != nil {
		l.Vision = fixed.Vision
	}
	if fixed.imageGenSet || fixed.ImageGen {
		l.ImageGen = fixed.ImageGen
	}
	return l
}

func labelerWith(c Config, profiles []Profile, d *Decider, cls *ClassifierConfig, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	type pmKey struct{ profile, model string }
	perProfile := map[pmKey]Label{}
	pending := map[pmKey]string{} // pmKey -> canonical model awaiting judge
	var toJudge []string
	seenJudge := map[string]bool{}
	heur := map[string]Label{}
	aliasCache := map[string]map[string]string{}
	seenModel := map[string]bool{}
	var models []string
	heurOf := func(m string) Label {
		if l, ok := heur[m]; ok {
			return l
		}
		l := HeuristicLabel(m)
		heur[m] = l
		return l
	}
	for _, p := range profiles {
		if p.Reserved || !p.Enabled {
			continue
		}
		confName := p.ConfName()
		aliases, loaded := aliasCache[confName]
		if !loaded {
			if f, err := readProfileConf(confName); err == nil {
				aliases = confAliasMap(f)
			}
			aliasCache[confName] = aliases
		}
		for _, m := range p.Models {
			if !seenModel[m] {
				seenModel[m] = true
				models = append(models, m)
			}
			// Priority 1: explicit router.json labels override (skip judge if tier is set).
			if fixed, ok := configLabel(c.Labels, m); ok && fixed.Tier != "" {
				perProfile[pmKey{p.Name, m}] = applyConfigLabel(heurOf(m), fixed)
				continue
			}
			// Priority 2: declared profile alias slot (or bare tier alias on subscription).
			tier := aliases[modelid.TierWord(m)]
			if tier == "" && p.Class == "subscription" {
				tier = bareTierWordCeiling(m)
			}
			if tier != "" {
				l := heurOf(m)
				l.Tier = tier
				l.Source = "alias"
				perProfile[pmKey{p.Name, m}] = l
				continue
			}
			// Priority 3 & 4: judge by canonical base model (cached once judged) or neutral Tier == "".
			cm := canonicalQualityModel(m)
			pending[pmKey{p.Name, m}] = cm
			if !seenJudge[cm] {
				seenJudge[cm] = true
				toJudge = append(toJudge, cm)
			}
		}
	}
	judged := make(map[string]Label, len(toJudge))
	if len(toJudge) > 0 {
		results := make([]Label, len(toJudge))
		sem := make(chan struct{}, min(8, len(toJudge)))
		var wg sync.WaitGroup
		for i, cm := range toJudge {
			wg.Add(1)
			go func(idx int, model string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				left := time.Until(deadline)
				if deadline.IsZero() {
					left = judgeTimeout
				}
				results[idx] = labelModel(model, d, cls, min(left, judgeTimeout), readOnly)
			}(i, cm)
		}
		wg.Wait()
		for i, cm := range toJudge {
			judged[cm] = results[i]
		}
		for k, cm := range pending {
			perProfile[k] = judged[cm]
		}
	}
	prices := blendedPrices(models)
	for k, l := range perProfile {
		if l.Source != "config" {
			if fixed, ok := configLabel(c.Labels, k.model); ok {
				l = applyConfigLabel(l, fixed)
			}
		}
		if p, ok := prices[k.model]; ok {
			l.Price = p
		}
		perProfile[k] = l
	}
	return func(profileName, m string) (Label, bool) { l, ok := perProfile[pmKey{profileName, m}]; return l, ok }
}

// SessionProfile is the profile this Claude Code session's inference runs on.
// Its config dir names the Claude account profile; inside a Remote Control edge
// session the edge's word decides, asked of its owner: agentproxy's shared
// switch selection answers this session's own word when it has one, and
// believes a switched-in profile's word only on that edge's published hold
// (held.<pid>.json), so a word a restart left behind answers the edge's route,
// never a profile whose aliases the hook would build for nothing (#1187; the
// ported reader this replaced was kind 59's 2026-11-24 incident). The hold is
// the proxy's last published snapshot, not a live lock: a handoff that waits
// after this read, or a pin inside a running loop, stays the proxy's to
// honour on the request itself.
func SessionProfile() string { return sessionProfile("") }

// sessionProfile is SessionProfile asked for one session id, so the hook's
// answer honours `--switch --session` the way the proxy's own routing does.
func sessionProfile(sessionID string) string {
	n := filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR"))
	if port, ok := edgePort(); ok {
		n = agentproxy.EdgeSessionProfile(rcBridge(), sessionID, n, port)
	}
	if profile.ValidName(n) {
		return n
	}
	return ""
}
