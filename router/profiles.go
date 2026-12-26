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
	names := make([]string, len(confs))
	for i, conf := range confs {
		names[i] = strings.TrimSuffix(filepath.Base(conf), ".conf")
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
	path                 string
	confStamp, discStamp paths.FileStamp
	hasDisc              bool
}

var (
	profileConfRead = ctxwindow.ReadConf
	profileConfMemo fileMemo[confCacheKey, map[string]string]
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
	if dinfo, derr := os.Stat(ctxwindow.DiscoveredPath(path)); derr == nil {
		if key.discStamp, ok = paths.UsageFileStamp(dinfo); !ok {
			return confCacheKey{}, false
		}
		key.hasDisc = true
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
	identity := func() (confCacheKey, bool) { return confCacheKeyFor(path) }
	return profileConfMemo.read(64, identity, func() (map[string]string, error) {
		_, fields, err := profileConfRead(path)
		if err != nil && path != filepath.Join(paths.ProfileRoot(), name+".conf") {
			return nil, &confOverrideError{path: path, err: err}
		}
		if err != nil {
			return nil, err
		}
		return fields, nil
	})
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
	raw := append(slices.Collect(maps.Keys(d.Values)), slices.Collect(maps.Keys(d.Misses))...)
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

// classWithOverride and poolClassWithOverride apply router.json overrides,
// failing closed to "api" on missing, unknown, or unexplicit "free" values.
func classWithOverride(c Config, conf, servedClass string) string {
	return resolveClass(c.Profiles[conf].Class, servedClass, false)
}

func poolClassWithOverride(c Config, conf, poolID, baseClass string) string {
	return resolveClass(c.Profiles[poolID].Class, baseClass, true)
}

func effectiveProfileClass(c Config, name string) string {
	base, _, isPool := splitPoolName(name)
	conf := name
	if isPool {
		conf = base
	}
	s, _ := readServed(conf)
	cls := classWithOverride(c, conf, s.class)
	if isPool {
		return poolClassWithOverride(c, conf, name, cls)
	}
	return cls
}

// sweepTargets returns subscription/budget confs to poll for quota. Routine and
// background sweeps skip disabled confs (and confs whose every known pool is
// disabled); explicit --refresh passes includeDisabled=true to seed pools.json.
func sweepTargets(c Config, reg map[string]PoolRecord, names []string, includeDisabled bool) []string {
	var out []string
	for _, n := range names {
		base := c.Profiles[n]
		if !includeDisabled && base.Disabled {
			continue
		}
		servedClass := ""
		if strings.TrimSpace(base.Class) == "" {
			s, err := readServed(n)
			if err != nil {
				continue
			}
			servedClass = s.class
		}
		if cls := classWithOverride(c, n, servedClass); cls != "subscription" && cls != "budget" {
			continue
		}
		if !includeDisabled {
			if known := knownPoolsFrom(reg, c, n); len(known) > 0 && !slices.ContainsFunc(known, func(rec PoolRecord) bool {
				return !c.Profiles[rec.ID()].Disabled
			}) {
				continue
			}
		}
		out = append(out, n)
	}
	return out
}

var spawnRefresh = func() {
	if QuotaInput == nil || !paths.Exists(paths.Core()) {
		return
	}
	cmd := paths.Ccmorph(context.Background(), "router", "_refresh")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

// refreshLocked reports whether another process holds refresh.lock without creating it.
func refreshLocked() bool {
	f, err := os.OpenFile(filepath.Join(routerDir(), "refresh.lock"), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

func targetsStale(targets []string, readAts map[string]float64, lastAttempt, now float64) bool {
	return len(targets) > 0 && isStale(lastAttempt, now) &&
		slices.ContainsFunc(targets, func(n string) bool { return isStale(readAts[n], now) })
}

// runBackgroundRefresh runs one lock-guarded scoped sweep for `router _refresh`.
func runBackgroundRefresh() int {
	if QuotaInput == nil {
		return 0
	}
	f := routerLock("refresh.lock", time.Time{})
	if f == nil {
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

func readQuota(names []string, refresh, cachedOnly bool) map[string]quota.Entry {
	c, _ := LoadConfig()
	byName, _, _ := readQuotaFor(c, loadPoolRegistry(), names, refresh, cachedOnly, false)
	return byName
}

// readQuotaFor reads per-profile quota entries and their read_at timestamps.
// A live sweep polls only paced confs and merges per profile so a single error
// or subset sweep never wipes another profile's cached reading or replaces a
// good reading with an error. cachedOnly never starts a synchronous sweep.
func readQuotaFor(c Config, reg map[string]PoolRecord, names []string, refresh, cachedOnly, allowBgRefresh bool) (map[string]quota.Entry, map[string]float64, map[string]PoolRecord) {
	path := filepath.Join(routerDir(), "quota.json")
	var snap snapshot
	have := readJSON(path, &snap)
	now := nowSec()
	existing := map[string]quota.Entry{}
	readAts := map[string]float64{}
	for _, e := range snap.Entries {
		existing[e.Profile] = e
		ts := snap.ReadAt
		if e.ReadAt != nil && *e.ReadAt > 0 {
			ts = float64(*e.ReadAt)
		}
		if ts > 0 {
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
		if allowBgRefresh && QuotaInput != nil && targetsStale(sweepTargets(c, reg, names, false), readAts, lastAttempt, now) && !refreshLocked() {
			spawnRefresh()
		}
		return existing, readAts, reg
	}
	if QuotaInput == nil {
		return existing, readAts, reg
	}
	targets := sweepTargets(c, reg, names, refresh)
	if !(refresh || (!have && len(targets) > 0) || targetsStale(targets, readAts, lastAttempt, now)) {
		return existing, readAts, reg
	}
	if len(targets) == 0 {
		targets = names
	}
	if len(targets) == 0 {
		return existing, readAts, reg
	}
	entries := quota.ReadEntries(strings.NewReader(QuotaInput(targets)))
	sweepNow := nowSec()
	sweepUnix := int64(sweepNow)
	swept := map[string]quota.Entry{}
	for _, e := range entries {
		prev, hadPrev := existing[e.Profile]
		hasData := len(e.Windows) > 0 || e.Spend != nil || e.Checked != nil || e.GatewayProbeError != nil || e.Balance != ""
		if e.Error != "" && !hasData && hadPrev && (len(prev.Windows) > 0 || prev.Spend != nil) {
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
		swept[e.Profile] = e
	}
	var freshPools map[string][]quotaPool
	reg, freshPools = reconcilePools(reg, swept)
	for _, e := range entries {
		clearQuotaLockouts(c, reg, e, freshPools[e.Profile], sweepNow)
	}
	merged := slices.Collect(maps.Values(existing))
	slices.SortFunc(merged, func(a, b quota.Entry) int { return cmp.Compare(a.Profile, b.Profile) })
	snap.ReadAt, snap.LastAttemptAt, snap.Entries = sweepNow, sweepNow, merged
	_ = writeJSON(path, snap)
	return existing, readAts, reg
}

// monthSpendUSD reads local calendar-month spend. Replaced in tests.
var monthSpendUSD = quota.MonthSpendUSD

func monthWindow(spent, limit, now float64) Window {
	t := time.Unix(int64(now), 0)
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	end := start.AddDate(0, 1, 0)
	return Window{Name: "month", Used: math.Min(1, spent/limit), ResetsAt: float64(end.Unix()), Length: end.Sub(start).Seconds()}
}

// attachLocalBudgetSpend fills e.Spend from the local usage store during a live
// sweep when monthly_budget_usd is declared and the quota reader left Spend unset.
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
	if spent, err := monthSpendUSD(e.Profile); err == nil && spent > 0 {
		e.Spend = &quota.Spend{MonthUSD: spent, BudgetUSD: &lim}
	}
}

var (
	windowUnits  = map[byte]float64{'m': 60, 'h': 3600, 'd': 86400, 'w': 7 * 86400}
	windowLength = map[string]float64{"5h": 5 * 3600, "7d": 7 * 86400}
)

// parseWindowDuration parses tokens like "5h", "24h", "7d", "30m", "1w" (or a
// prefix before "_" such as "7d_opus") into seconds.
func parseWindowDuration(id string) float64 {
	head, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(id)), "_")
	if len(head) < 2 {
		return 0
	}
	n, err := strconv.Atoi(head[:len(head)-1])
	if err != nil || n <= 0 {
		return 0
	}
	return float64(n) * windowUnits[head[len(head)-1]]
}

func parseWindowLength(w quota.Window) float64 {
	if w.DurationSeconds > 0 && validTime(w.DurationSeconds) {
		return w.DurationSeconds
	}
	if d := parseWindowDuration(w.ID); d > 0 {
		return d
	}
	return windowLength[w.ID[:min(2, len(w.ID))]]
}

func windows(e quota.Entry, now float64) []Window { return windowsWithAge(e, now, 0, false) }

// quotaWindows converts only the quota reading's own windows, never local
// budget Spend: local headroom cannot prove gateway or subscription recovery.
func quotaWindows(e quota.Entry, now float64) []Window {
	e.Spend = nil
	return windows(e, now)
}

func allWindowsBelowSpent(ws []Window) bool {
	return len(ws) > 0 && !slices.ContainsFunc(ws, func(w Window) bool { return w.Used >= 1 })
}

// windowsCoveringModels returns non-display-only windows covering models.
func windowsCoveringModels(ws []quota.Window, models []string) []quota.Window {
	want := make(map[string]bool)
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

// clearQuotaLockouts lifts stale subscription lockouts after a fresh live sweep
// proves every active covering quota window (never local Spend) is below 100%.
func clearQuotaLockouts(c Config, reg map[string]PoolRecord, e quota.Entry, fresh []quotaPool, now float64) {
	if e.Error != "" {
		return
	}
	baseClass := effectiveProfileClass(c, e.Profile)
	if baseClass == "subscription" && allWindowsBelowSpent(quotaWindows(e, now)) {
		clearQuotaLockout(e.Profile, now)
	}
	var groups []rawPoolGroup
	for _, rec := range knownPoolsFrom(reg, c, e.Profile) {
		poolID := rec.ID()
		if poolClassWithOverride(c, e.Profile, poolID, baseClass) != "subscription" {
			continue
		}
		models := rec.Models
		if i := slices.IndexFunc(fresh, func(p quotaPool) bool { return p.slug == rec.Slug }); i >= 0 && len(fresh[i].models) > 0 {
			models = fresh[i].models
		} else if len(models) == 0 {
			if groups == nil {
				groups = extractModelGroups(e)
			}
			for _, g := range groups {
				if short, full := poolSlug(g.label, g.models); short == rec.Slug || full == rec.Slug {
					models = g.models
					break
				}
			}
		}
		if len(models) > 0 && allWindowsBelowSpent(quotaWindows(quota.Entry{Windows: windowsCoveringModels(e.Windows, models)}, now)) {
			clearQuotaLockout(poolID, now)
		}
	}
}

// windowsWithAge converts e into active router windows. On a stale cached-only
// read, expired windows are dropped rather than rolled over to 0% used.
func windowsWithAge(e quota.Entry, now, readAt float64, cachedOnly bool) []Window {
	staleCache := cachedOnly && readAt > 0 && isStale(readAt, now)
	var out []Window
	for _, w := range e.Windows {
		length := parseWindowLength(w)
		if w.DisplayOnly || length == 0 || w.ResetsAt == nil || w.Used == nil {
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

// knownRouterProfile reports whether name is a real conf or a known split pool.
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
	c, err := LoadConfig()
	_, exists := c.Profiles[name]
	return err == nil && exists
}

// enumeratedProviderModels returns cached live models when every non-display-only
// non-month window enumerates Models (e.g. agy); nil otherwise.
func enumeratedProviderModels(conf string) []string {
	e, ok := readQuota([]string{conf}, false, true)[conf]
	if !ok || e.Error != "" || e.Stale {
		return nil
	}
	var raw []string
	for _, w := range e.Windows {
		if w.DisplayOnly || w.ID == "month" {
			continue
		}
		if len(w.Models) == 0 {
			return nil
		}
		raw = append(raw, w.Models...)
	}
	return trimModels(raw, nil)
}

func normModelKey(m string) string {
	return modelid.TierWord(ctxwindow.RealID(strings.TrimSpace(m)))
}

func modelDisabled(list []string, normModel string) bool {
	for _, entry := range list {
		if k := normModelKey(entry); k != "" && (k == normModel || k == canonicalQualityModel(normModel) || modelid.IsTier(normModel) && strings.HasPrefix(k, "claude-"+normModel+"-")) {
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

func modelRoutable(c Config, base, ov ProfileConfig, m string) bool {
	norm := normModelKey(m)
	return norm != "" && !modelDisabled(c.DisabledModels, norm) && !modelDisabled(base.DisabledModels, norm) &&
		!modelDisabled(ov.DisabledModels, norm) && !advisor(m, c.AdvisorOnly)
}

// Profiles is every ccmorph profile as the router sees it, with notes for
// missing or invalid readings. Multi-pool providers split into "<profile>:<pool>"
// backed by pools.json, failing closed to known pools on cold/stale/errored reads.
func Profiles(c Config, refresh, cachedOnly bool, only []string) ([]Profile, []string) {
	names := profileNames()
	readings, readAts, reg := readQuotaFor(c, loadPoolRegistry(), names, refresh, cachedOnly, true)
	now := nowSec()
	var notes []string
	var servedProfiles []served
	toReconcile := map[string]quota.Entry{}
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
		if e, ok := readings[n]; ok && (s.class == "subscription" || s.class == "budget") {
			if e.Error != "" {
				notes = append(notes, n+": "+e.Error)
			}
			toReconcile[n] = e
		}
	}
	var poolsByConf map[string][]quotaPool
	reg, poolsByConf = reconcilePools(reg, toReconcile)
	var out []Profile
	for _, s := range servedProfiles {
		n := s.name
		base, e, readAt := c.Profiles[n], readings[n], readAts[n]
		e.Profile = n
		p := Profile{Name: n, Class: s.class, Reserved: base.Reserved, Enabled: !base.Disabled,
			AuthError: profileAuthError(e), ProbeError: profileProbeError(e, !isStale(readAt, now)),
			UnavailableUntil: unavailableUntil(n), QuotaReadAt: readAt}
		// Shared monthly cap applies to every split pool, even when class is explicitly free.
		if !cachedOnly && p.Enabled && s.fields["monthly_budget_usd"] != "" {
			attachLocalBudgetSpend(&e)
		}
		p.Windows = windowsWithAge(quota.Entry{Spend: e.Spend}, now, readAt, cachedOnly)
		emit := func(q Profile, ov ProfileConfig, models []string) {
			if only != nil && !slices.Contains(only, n) && !slices.Contains(only, q.Name) {
				return
			}
			for _, m := range models {
				if !ctxwindow.IsExcluded(s.fields, m) && modelRoutable(c, base, ov, m) {
					q.Models = append(q.Models, m)
				}
			}
			out = append(out, q)
		}
		pools := knownPoolsFrom(reg, c, n)
		if len(pools) == 0 {
			models := s.models
			if s.class == "subscription" || s.class == "budget" {
				p.Windows = windowsWithAge(e, now, readAt, cachedOnly)
				if s.fields["type"] == "provider" {
					for _, w := range p.Windows {
						models = append(models, w.Models...)
					}
					models = trimModels(models, s.fields)
				}
			}
			emit(p, ProfileConfig{}, models)
			continue
		}
		live := poolsByConf[n]
		for _, rec := range pools {
			id := rec.ID()
			q, ov := p, c.Profiles[id]
			q.Name, q.Conf = id, n
			q.Class = poolClassWithOverride(c, n, id, s.class)
			q.Enabled, q.Reserved = q.Enabled && !ov.Disabled, q.Reserved || ov.Reserved
			q.UnavailableUntil = max(q.UnavailableUntil, unavailableUntil(id))
			models := rec.Models
			if i := slices.IndexFunc(live, func(lp quotaPool) bool { return lp.slug == rec.Slug }); i >= 0 {
				q.Windows = windowsWithAge(quota.Entry{Windows: live[i].raw, Spend: e.Spend}, now, readAt, cachedOnly)
				models = live[i].models
			}
			emit(q, ov, models)
		}
	}
	return out, notes
}

// labeler returns every routable model's label: aliases by slot, others by
// cached decider lookup, user config labels over both, prices from price book.
// readOnly skips decider calls and cache writes (#1212).
func labeler(c Config, profiles []Profile, d *Decider, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	return labelerWith(c, profiles, d, c.Classifier, deadline, readOnly)
}

var tierWordCeilings = []string{"top", "top", "mid", "small"}

// confAliasMap builds a lowercased-model -> tier lookup from conf alias slots
// (highest ceiling wins). Returns nil when all populated slots name one model.
func confAliasMap(fields map[string]string) map[string]string {
	m := map[string]string{}
	var first string
	multi := false
	for i, word := range modelid.TierWords[:min(len(modelid.TierWords), len(tierWordCeilings))] {
		mapped := modelid.TierWord(fields["env."+modelid.TierEnvKey(word)])
		if mapped == "" {
			continue
		}
		tier := tierWordCeilings[i]
		if first == "" {
			first = tier
		} else if tier != first {
			multi = true
		}
		if _, ok := m[mapped]; !ok {
			m[mapped] = tier
		}
	}
	if len(m) == 1 && multi {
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

// configLabel returns the explicit router.json label for m or its canonical base.
func configLabel(labels map[string]Label, m string) (Label, bool) {
	if l, ok := labels[m]; ok {
		return l, true
	}
	l, ok := labels[canonicalQualityModel(m)]
	return l, ok
}

func labelerWith(c Config, profiles []Profile, d *Decider, cls *ClassifierConfig, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	type key struct{ profile, model string }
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
		result := *l
		fixed, _ := configLabel(c.Labels, m)
		result.Family = cmp.Or(fixed.Family, result.Family)
		if fixed.Tier != "" {
			result.Tier, result.Source = fixed.Tier, "config"
		}
		result.Vision = cmp.Or(fixed.Vision, result.Vision)
		result.ImageGen = cmp.Or(fixed.ImageGen, result.ImageGen)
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
