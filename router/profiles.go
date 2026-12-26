package router

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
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
	confs := util.ValidConfs(paths.ProfileRoot())
	names := make([]string, 0, len(confs))
	for _, conf := range confs {
		names = append(names, strings.TrimSuffix(filepath.Base(conf), ".conf"))
	}
	return names
}

// trimModels trims window markers, drops empty IDs (and any excluded by conf
// fields when excluded != nil), and returns a sorted, deduplicated slice.
func trimModels(raw []string, excluded map[string]string) []string {
	var out []string
	for _, r := range raw {
		if m := modelid.TrimWindowMarker(r); m != "" && (excluded == nil || !ctxwindow.IsExcluded(excluded, m)) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// confOverrideError preserves the file that failed, not the nominal profile.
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

// servedClassFromFields derives a profile's default class from its conf fields.
// Missing, unknown, and apikey/proxy profiles NEVER default to "free"; only an
// explicit router.json class override may mark a profile "free".
func servedClassFromFields(f map[string]string) string {
	switch strings.TrimSpace(f["type"]) {
	case "sub", "token":
		return "subscription"
	case "provider":
		switch strings.TrimSpace(f["provider"]) {
		case "codex", "antigravity", "agy":
			return "subscription"
		}
	}
	if _, ok := quota.MonthlyBudget(strings.TrimSpace(f["monthly_budget_usd"])); ok {
		return "budget"
	}
	return "api"
}

// readServed reads one profile's class and served IDs without using the network.
func readServed(name string) (served, error) {
	f, err := readProfileConf(name)
	if err != nil {
		return served{}, err
	}
	cls := servedClassFromFields(f)
	if typ := strings.TrimSpace(f["type"]); typ == "sub" || typ == "token" {
		return served{name: name, class: cls, models: subscriptionModels, fields: f}, nil
	}
	d := ctxwindow.ParseDiscovered(f)
	raw := make([]string, 0, len(d.Values)+len(d.Misses)+len(modelid.TierWords)+1)
	for m := range d.Values {
		raw = append(raw, m)
	}
	for m := range d.Misses {
		raw = append(raw, m)
	}
	for _, k := range modelid.TierWords {
		raw = append(raw, f["env."+modelid.TierEnvKey(k)])
	}
	raw = append(raw, f["model"])
	return served{name: name, class: cls, models: trimModels(raw, f), fields: f}, nil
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

func resolveClass(override, fallback string, allowFreeFallback bool) string {
	cls := strings.ToLower(strings.TrimSpace(override))
	if cls == "" {
		cls = strings.ToLower(strings.TrimSpace(fallback))
		if cls == "free" && !allowFreeFallback {
			return "api"
		}
	}
	if !slices.Contains(ValidClasses, cls) {
		return "api"
	}
	return cls
}

// classWithOverride applies a base profile's explicit router.json class over
// the class read from its conf. Missing, unknown, or unexplicit "free" values
// fail closed to "api" so nothing defaults free by accident.
func classWithOverride(c Config, conf, servedClass string) string {
	return resolveClass(c.Profiles[conf].Class, servedClass, false)
}

// poolClassWithOverride applies a split pool's explicit override over its
// resolved base class, failing closed to "api" on missing or unknown classes.
func poolClassWithOverride(c Config, conf, poolID, baseClass string) string {
	return resolveClass(c.Profiles[poolID].Class, baseClass, true)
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
		var cls string
		if strings.TrimSpace(base.Class) != "" {
			cls = classWithOverride(c, n, "")
		} else {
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
				if !slices.ContainsFunc(known, func(rec PoolRecord) bool {
					return !c.Profiles[rec.ID()].Disabled
				}) {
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
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

// maybeTriggerBackgroundRefresh starts at most one detached refresh when any
// target is stale and no refresh attempt ran within quotaTTL.
func maybeTriggerBackgroundRefresh(targets []string, readAts map[string]float64, lastAttempt, now float64) {
	if QuotaInput == nil || len(targets) == 0 || !isStale(lastAttempt, now) {
		return
	}
	if !slices.ContainsFunc(targets, func(n string) bool { return isStale(readAts[n], now) }) || refreshLocked() {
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
	_, _, _ = readQuotaFor(c, loadPoolRegistry(), profileNames(), true, false, false)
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
		if !have {
			for _, n := range names {
				existing[n] = quota.Entry{Profile: n, Error: "not read yet: no stored quota reading"}
			}
		}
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
		needsSweep = slices.ContainsFunc(targets, func(n string) bool { return isStale(readAts[n], now) })
	}
	if !needsSweep {
		return existing, readAts, reg
	}
	if len(targets) == 0 && refresh {
		targets = names
	}
	if len(targets) == 0 {
		return existing, readAts, reg
	}
	entries := quota.ReadEntries(strings.NewReader(QuotaInput(targets)))
	sweepNow := nowSec()
	sweepUnix := int64(sweepNow)
	poolUpdates := map[string][]quotaPool{}
	freshPools := map[string][]quotaPool{}
	for _, e := range entries {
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
	for _, e := range entries {
		clearQuotaLockouts(c, reg, e, freshPools[e.Profile], sweepNow)
	}
	merged := slices.Collect(maps.Values(existing))
	slices.SortFunc(merged, func(a, b quota.Entry) int { return cmp.Compare(a.Profile, b.Profile) })
	snap.ReadAt = sweepNow
	snap.LastAttemptAt = sweepNow
	snap.Entries = merged
	_ = writeJSON(path, snap)
	return existing, readAts, reg
}

// monthSpendUSD reads a profile's local calendar-month spend from the usage
// receipt store. Replaced in tests so cachedOnly and disabled paths prove they
// never walk the receipt tree.
var monthSpendUSD = quota.MonthSpendUSD

func monthWindow(spent, limit, now float64) Window {
	t := time.Unix(int64(now), 0)
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	end := start.AddDate(0, 1, 0)
	return Window{
		Name:     "month",
		Used:     math.Min(1, spent/limit),
		ResetsAt: float64(end.Unix()),
		Length:   end.Sub(start).Seconds(),
	}
}

// attachLocalBudgetSpend populates e.Spend from the local usage store during a
// live sweep when the profile declares monthly_budget_usd and the quota reader left
// Spend unset. Caching it in quota.json lets cachedOnly reads enforce the cap
// without scanning the usage tree synchronously.
func attachLocalBudgetSpend(e *quota.Entry) {
	if e.Spend != nil {
		return
	}
	s, err := readServed(e.Profile)
	if err != nil {
		return
	}
	lim, ok := quota.MonthlyBudget(strings.TrimSpace(s.fields["monthly_budget_usd"]))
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

func allWindowsBelowSpent(ws []Window) bool {
	if len(ws) == 0 {
		return false
	}
	return !slices.ContainsFunc(ws, func(w Window) bool { return w.Used >= 1 })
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
		if len(w.Models) == 0 || slices.ContainsFunc(w.Models, func(raw string) bool {
			return want[modelid.TrimWindowMarker(raw)]
		}) {
			out = append(out, w)
		}
	}
	return out
}

// clearQuotaLockouts lifts stale subscription quota lockouts after a fresh
// live sweep proves every active covering window is below 100%. Only
// subscription classes qualify, and only real quota windows (not local budget
// Spend) are evidence.
func clearQuotaLockouts(c Config, reg map[string]PoolRecord, e quota.Entry, fresh []quotaPool, now float64) {
	if e.Error != "" {
		return
	}
	baseClass := effectiveProfileClass(c, e.Profile)
	if baseClass == "subscription" {
		if allWindowsBelowSpent(quotaWindows(e, now)) {
			clearQuotaLockout(e.Profile, now)
		}
	}
	freshModels := make(map[string][]string, len(fresh))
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
			continue
		}
		covering := windowsCoveringModels(e.Windows, models)
		if allWindowsBelowSpent(quotaWindows(quota.Entry{Windows: covering}, now)) {
			clearQuotaLockout(poolID, now)
		}
	}
}

// windowsWithAge converts e into active router windows. On a cached-only read
// whose snapshot is older than quotaTTL, an expired window is dropped instead
// of rolled over to 0% used so stale cache never masquerades as free quota.
func windowsWithAge(e quota.Entry, now, readAt float64, cachedOnly bool) []Window {
	staleCache := cachedOnly && readAt > 0 && isStale(readAt, now)
	var out []Window
	for _, w := range e.Windows {
		if w.DisplayOnly {
			continue
		}
		length := parseWindowLength(w)
		if length == 0 || w.ResetsAt == nil || w.Used == nil {
			continue
		}
		x := Window{Name: w.ID, Used: math.Max(0, math.Min(1, *w.Used)), ResetsAt: float64(*w.ResetsAt), Length: length, Models: w.Models}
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
	if s := e.Spend; s != nil && s.BudgetUSD != nil && *s.BudgetUSD > 0 && !s.AllUnpriced() {
		out = append(out, monthWindow(s.MonthUSD, *s.BudgetUSD, now))
	}
	return out
}

// knownRouterProfile reports whether name is either a real ccmorph .conf
// profile or a split pool profile ("<base>:<pool>") known from pools.json,
// the cached quota snapshot, or router.json.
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
// window (e.g. agy). Returns nil otherwise so explicit pins stay unconstrained.
func enumeratedProviderModels(conf string) []string {
	e, ok := readQuota([]string{conf}, false, true)[conf]
	if !ok || e.Error != "" || e.Stale {
		return nil
	}
	var raw []string
	windowsFound := 0
	for _, w := range e.Windows {
		if w.DisplayOnly || w.ID == "month" {
			continue
		}
		windowsFound++
		if len(w.Models) == 0 {
			return nil
		}
		raw = append(raw, w.Models...)
	}
	if windowsFound == 0 {
		return nil
	}
	out := trimModels(raw, nil)
	if len(out) == 0 {
		return nil
	}
	return out
}

// normModelKey normalizes a model ID for policy comparisons (disabled_models,
// advisor_only) by trimming whitespace, un-cloaking translator disguises, and
// applying modelid.TierWord (lowercase + trailing [1m] stripped).
func normModelKey(m string) string {
	return modelid.TierWord(ctxwindow.RealID(strings.TrimSpace(m)))
}

func modelDisabled(list []string, normModel string) bool {
	for _, entry := range list {
		k := normModelKey(entry)
		if k != "" && (k == normModel || k == canonicalQualityModel(normModel) || modelid.IsTier(normModel) && strings.HasPrefix(k, "claude-"+normModel+"-")) {
			return true
		}
	}
	return false
}

func advisor(model string, fragments []string) bool {
	low := normModelKey(model)
	for _, a := range fragments {
		if f := strings.ToLower(strings.TrimSpace(a)); f != "" && (strings.Contains(low, f) || modelid.IsTier(low) && strings.HasPrefix(f, "claude-"+low)) {
			return true
		}
	}
	return false
}

// modelRoutable reports whether model m passes disabled and advisor
// checks for a profile (plus an optional split pool override).
func modelRoutable(c Config, base, ov ProfileConfig, m string) bool {
	norm := normModelKey(m)
	if norm == "" {
		return false
	}
	return !modelDisabled(c.DisabledModels, norm) && !modelDisabled(base.DisabledModels, norm) && !modelDisabled(ov.DisabledModels, norm) && !advisor(m, c.AdvisorOnly)
}

func filterRoutableModels(c Config, base, ov ProfileConfig, fields map[string]string, models []string) []string {
	var out []string
	for _, m := range models {
		if !ctxwindow.IsExcluded(fields, m) && modelRoutable(c, base, ov, m) {
			out = append(out, m)
		}
	}
	return out
}

// Profiles is every ccmorph profile as the router sees it, with the notes a
// missing reading left. A multi-pool provider whose quota windows partition its
// models into disjoint pools is exposed as separate router profiles
// ("<profile>:<pool>") backed by pools.json, failing closed to known pools
// whenever a reading is cold, stale, or errored.
func Profiles(c Config, refresh, cachedOnly bool, only []string) ([]Profile, []string) {
	names := profileNames()
	reg := loadPoolRegistry()
	readings, readAts, reg := readQuotaFor(c, reg, names, refresh, cachedOnly, true)
	now := nowSec()
	var notes []string
	var servedProfiles []served
	pending := map[string][]quotaPool{}
	live := map[string]quotaPool{}
	for _, n := range names {
		if only != nil && !slices.ContainsFunc(only, func(w string) bool { base, _, _ := splitPoolName(w); return n == base }) {
			continue
		}
		s, err := readServed(n)
		if err != nil {
			notes = append(notes, profileRefusalNotice(n, err))
			continue
		}
		s.class = classWithOverride(c, n, s.class)
		servedProfiles = append(servedProfiles, s)
		e, ok := readings[n]
		if !ok || s.class != "subscription" && s.class != "budget" {
			continue
		}
		if e.Error != "" {
			notes = append(notes, n+": "+e.Error)
		}
		pools, changed := reconcilePoolsInMemory(reg, n, e)
		for _, pool := range pools {
			live[n+":"+pool.slug] = pool
		}
		if changed {
			pending[n] = pools
		}
	}
	if len(pending) > 0 {
		reg = persistReconciledPools(pending)
	}
	var out []Profile
	for _, s := range servedProfiles {
		n := s.name
		base, e, readAt := c.Profiles[n], readings[n], readAts[n]
		e.Profile = n
		p := Profile{Name: n, Class: s.class, Reserved: base.Reserved, Enabled: !base.Disabled,
			AuthError: profileAuthError(e), ProbeError: profileProbeError(e, !isStale(readAt, now)),
			UnavailableUntil: unavailableUntil(n), QuotaReadAt: readAt}
		// A shared monthly cap applies to every split pool, even when the
		// router class is explicitly free. Hooks only use cached spend.
		if !cachedOnly && p.Enabled && s.fields["monthly_budget_usd"] != "" {
			attachLocalBudgetSpend(&e)
		}
		budget := windowsWithAge(quota.Entry{Spend: e.Spend}, now, readAt, cachedOnly)
		pools := knownPoolsFrom(reg, c, n)
		if len(pools) == 0 {
			if only != nil && !slices.Contains(only, n) {
				continue
			}
			models := s.models
			p.Windows = budget
			if s.class == "subscription" || s.class == "budget" {
				p.Windows = windowsWithAge(e, now, readAt, cachedOnly)
				if s.fields["type"] == "provider" {
					for _, w := range p.Windows {
						models = append(models, w.Models...)
					}
					models = trimModels(models, s.fields)
				}
			}
			p.Models = filterRoutableModels(c, base, ProfileConfig{}, s.fields, models)
			out = append(out, p)
			continue
		}
		for _, rec := range pools {
			id := rec.ID()
			if only != nil && !slices.Contains(only, n) && !slices.Contains(only, id) {
				continue
			}
			q, ov := p, c.Profiles[id]
			q.Name, q.Conf = id, n
			q.Class = poolClassWithOverride(c, n, id, s.class)
			q.Enabled = q.Enabled && !ov.Disabled
			q.Reserved = q.Reserved || ov.Reserved
			q.UnavailableUntil = max(q.UnavailableUntil, unavailableUntil(id))
			q.Windows = budget
			models := rec.Models
			if lp, ok := live[id]; ok {
				q.Windows = windowsWithAge(quota.Entry{Windows: lp.raw, Spend: e.Spend}, now, readAt, cachedOnly)
				models = lp.models
			}
			q.Models = filterRoutableModels(c, base, ov, s.fields, models)
			out = append(out, q)
		}
	}
	return out, notes
}

// labeler is every routable model's label: aliases by their own words, other
// IDs by a cached decider label, the user's labels over both, and prices from
// ccmorph's price book. readOnly skips decider calls and cache writes (#1212).
func labeler(c Config, profiles []Profile, d *Decider, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	return labelerWith(c, profiles, d, c.Classifier, deadline, readOnly)
}

// tierWordCeilings maps modelid.TierWords (fable, opus, sonnet, haiku) to router task tiers.
var tierWordCeilings = []string{"top", "top", "mid", "small"}

// confAliasMap builds a lowercased-model → tier lookup from one profile conf's
// declared tier alias slots (highest ceiling wins). Returns nil when every
// populated slot points to the same single model (no tier signal).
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

func bareTierWordCeiling(model string) string {
	if i := slices.Index(modelid.TierWords, modelid.TierWord(model)); i >= 0 && i < len(tierWordCeilings) {
		return tierWordCeilings[i]
	}
	return ""
}

// configLabel looks up an explicit router.json label for m, falling back to its
// canonical base model when no exact variant override exists.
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
	if fixed.ImageGen != nil {
		l.ImageGen = fixed.ImageGen
	}
	return l
}

func labelerWith(c Config, profiles []Profile, d *Decider, cls *ClassifierConfig, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	type key struct{ profile, model string }
	// All variants of a canonical model share one bounded lookup. Keep alias
	// labels per profile, then overlay manual fields last on every path.
	labels := map[key]*Label{}
	pending := map[string]*Label{}
	for _, p := range profiles {
		if p.Reserved || !p.Enabled {
			continue
		}
		f, _ := readProfileConf(p.ConfName())
		aliases := confAliasMap(f)
		for _, m := range p.Models {
			k := key{p.Name, m}
			fixed, _ := configLabel(c.Labels, m)
			tier := aliases[modelid.TierWord(m)]
			if tier == "" && p.Class == "subscription" {
				tier = bareTierWordCeiling(m)
			}
			if fixed.Tier != "" || tier != "" {
				l := HeuristicLabel(m)
				l.Tier, l.Source = tier, "alias"
				labels[k] = &l
				continue
			}
			cm := canonicalQualityModel(m)
			if pending[cm] == nil {
				pending[cm] = new(Label)
			}
			labels[k] = pending[cm]
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for model, dst := range pending {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			timeout := judgeTimeout
			if !deadline.IsZero() {
				timeout = min(timeout, time.Until(deadline))
			}
			*dst = labelModel(model, d, cls, timeout, readOnly)
		})
	}
	wg.Wait()
	book := shim.CachedOwnedPriceBook("")
	return func(name, m string) (Label, bool) {
		l := labels[key{name, m}]
		if l == nil {
			return Label{}, false
		}
		fixed, _ := configLabel(c.Labels, m)
		result := applyConfigLabel(*l, fixed)
		if in, out, ok := book.Lookup(m); ok {
			result.Price = (3*in + out) / 4
		}
		return result, true
	}
}

// SessionProfile is the profile this Claude Code session's inference runs on.
func SessionProfile() string { return sessionProfile("") }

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
