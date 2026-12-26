package router

import (
	"cmp"

	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// PoolRecord is one durable split pool identity stored in router/pools.json.
// Pool IDs ("<conf>:<slug>") survive stale, missing, errored, or relabelled
// quota readings so per-pool reserved/disabled flags never leak or detach.
type PoolRecord struct {
	Conf   string   `json:"conf"`
	Slug   string   `json:"slug"`
	Label  string   `json:"label,omitempty"`
	Models []string `json:"models,omitempty"`
}

func (r PoolRecord) ID() string { return r.Conf + ":" + r.Slug }
func poolsPath() string         { return filepath.Join(routerDir(), "pools.json") }

// splitPoolName splits "<conf>:<slug>" into its base conf name and pool slug.
func splitPoolName(name string) (base, pool string, isPool bool) {
	base, pool, isPool = strings.Cut(name, ":")
	return base, pool, isPool && base != "" && pool != ""
}

func slugWord(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// poolSlug derives a short stable slug ("7d Gemini Models" -> "gemini") plus a
// longer fallback slug for disambiguating colliding leading words.
func poolSlug(label string, models []string) (short, full string) {
	parts := strings.Fields(label)
	if len(parts) > 1 && parseWindowDuration(parts[0]) > 0 {
		parts = parts[1:]
	}
	var words []string
	for _, p := range parts {
		if w := slugWord(p); w != "" {
			words = append(words, w)
		}
	}
	if len(words) > 0 {
		return words[0], strings.Join(words, "-")
	}
	if len(models) > 0 {
		first, _, _ := strings.Cut(models[0], "-")
		if w := slugWord(first); w != "" {
			return w, w
		}
	}
	return "pool", "pool"
}

func loadPoolRegistry() map[string]PoolRecord {
	var reg map[string]PoolRecord
	if !readJSON(poolsPath(), &reg) || reg == nil {
		return map[string]PoolRecord{}
	}
	for id, rec := range reg {
		if rec.Conf != "" && rec.Slug != "" {
			continue
		}
		if base, slug, ok := splitPoolName(id); ok {
			rec.Conf, rec.Slug = base, slug
			reg[id] = rec
		} else {
			delete(reg, id)
		}
	}
	return reg
}

// savePoolRegistry writes router/pools.json atomically with indented JSON so
// each top-level "<conf>:<slug>" key sits on its own `  "<id>": {` line
// (consumed by pure-zsh completion in share/zsh/site-functions/_ccmorph).
func savePoolRegistry(reg map[string]PoolRecord) error {
	return writeIndented(poolsPath(), ".pools-*", reg)
}

func sortPools(recs []PoolRecord) []PoolRecord {
	slices.SortFunc(recs, func(a, b PoolRecord) int { return cmp.Compare(a.Slug, b.Slug) })
	return recs
}

func registeredPoolsFrom(reg map[string]PoolRecord, conf string) []PoolRecord {
	var out []PoolRecord
	for _, rec := range reg {
		if rec.Conf == conf && rec.Slug != "" {
			out = append(out, rec)
		}
	}
	return sortPools(out)
}

// knownPoolsFrom returns every split pool known for conf from either reg
// (pools.json) or router.json ("<conf>:<slug>" keys), sorted by slug. When
// non-empty, Profiles fails closed and emits these split pools instead of an
// unsplit conf.
func knownPoolsFrom(reg map[string]PoolRecord, c Config, conf string) []PoolRecord {
	bySlug := map[string]PoolRecord{}
	for _, rec := range reg {
		if rec.Conf == conf && rec.Slug != "" {
			bySlug[rec.Slug] = rec
		}
	}
	for name := range c.Profiles {
		if base, slug, ok := splitPoolName(name); ok && base == conf {
			if _, exists := bySlug[slug]; !exists {
				bySlug[slug] = PoolRecord{Conf: conf, Slug: slug}
			}
		}
	}
	if len(bySlug) == 0 {
		return nil
	}
	return sortPools(slices.Collect(maps.Values(bySlug)))
}

// cachedPoolIDs returns split pool IDs ("<base>:<slug>") known for base from
// pools.json, falling back to the cached quota snapshot without network or
// background refresh.
func cachedPoolIDs(base string) []string {
	reg := loadPoolRegistry()
	if recs := registeredPoolsFrom(reg, base); len(recs) >= 2 {
		out := make([]string, len(recs))
		for i, r := range recs {
			out[i] = r.ID()
		}
		return out
	}
	_, pools := reconcilePools(reg, map[string]quota.Entry{base: readQuota([]string{base}, false, true)[base]})
	live := pools[base]
	if len(live) < 2 {
		return nil
	}
	out := make([]string, len(live))
	for i, p := range live {
		out[i] = base + ":" + p.slug
	}
	return out
}

// siblingPools returns other pool profile IDs sharing the same base conf as name.
func siblingPools(name string) []string {
	base, _, isPool := splitPoolName(name)
	if !isPool {
		return nil
	}
	out := cachedPoolIDs(base)
	if c, err := LoadConfig(); err == nil {
		for _, rec := range knownPoolsFrom(loadPoolRegistry(), c, base) {
			out = append(out, rec.ID())
		}
	}
	slices.Sort(out)
	return slices.DeleteFunc(slices.Compact(out), func(id string) bool { return id == "" || id == name })
}

func resolvePoolForModelFrom(reg map[string]PoolRecord, conf, model string) string {
	m := modelid.TrimWindowMarker(model)
	if conf == "" || m == "" {
		return ""
	}
	for _, rec := range registeredPoolsFrom(reg, conf) {
		if slices.Contains(rec.Models, m) {
			return rec.ID()
		}
	}
	return ""
}

// rowPoolFrom returns r's pool ID, falling back to (profile, model) lookup for legacy rows.
func rowPoolFrom(reg map[string]PoolRecord, r Row) string {
	if pool, _ := r["pool"].(string); pool != "" {
		return pool
	}
	p, _ := r["profile"].(string)
	m, _ := r["model"].(string)
	return resolvePoolForModelFrom(reg, p, m)
}

type rawPoolGroup struct {
	label  string
	models []string
	raw    []quota.Window
}

type quotaPool struct {
	rawPoolGroup
	slug string
}

// extractModelGroups partitions e.Windows into disjoint model-scoped groups
// when there is no profile-wide window.
func extractModelGroups(e quota.Entry) []rawPoolGroup {
	byKey := map[string]*rawPoolGroup{}
	var keys []string
	for _, w := range e.Windows {
		if w.DisplayOnly {
			continue
		}
		if len(w.Models) == 0 {
			return nil // profile-wide window: one shared pool, never split
		}
		ms := trimModels(w.Models, nil)
		if len(ms) == 0 {
			return nil
		}
		key := strings.Join(ms, "\x00")
		g, ok := byKey[key]
		if !ok {
			g = &rawPoolGroup{models: ms, label: w.Label}
			byKey[key] = g
			keys = append(keys, key)
		} else if g.label == "" {
			g.label = w.Label
		}
		g.raw = append(g.raw, w)
	}
	seen := make(map[string]bool)
	out := make([]rawPoolGroup, len(keys))
	for i, k := range keys {
		g := *byKey[k]
		for _, m := range g.models {
			if seen[m] {
				return nil
			}
			seen[m] = true
		}
		out[i] = g
	}
	return out
}

func extractPoolGroups(e quota.Entry) []rawPoolGroup {
	if gs := extractModelGroups(e); len(gs) >= 2 {
		return gs
	}
	return nil
}

// assignStableSlugs matches incoming disjoint pool groups to existing registered
// pools by model-set overlap so label renames keep slugs stable.
func assignStableSlugs(groups []rawPoolGroup, existing []PoolRecord) []quotaPool {
	if len(groups) < 2 {
		return nil
	}
	assigned := make([]string, len(groups))
	usedSlug := make(map[string]bool)
	type pair struct {
		gi, ei, score int
		slug          string
	}
	var pairs []pair
	for gi, g := range groups {
		for ei, ex := range existing {
			score := 0
			for _, m := range g.models {
				if slices.Contains(ex.Models, m) {
					score++
				}
			}
			if score > 0 {
				pairs = append(pairs, pair{gi, ei, score, ex.Slug})
			}
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.slug, b.slug))
	})
	usedEx := make(map[int]bool)
	for _, p := range pairs {
		if assigned[p.gi] == "" && !usedEx[p.ei] && !usedSlug[p.slug] {
			assigned[p.gi], usedEx[p.ei], usedSlug[p.slug] = p.slug, true, true
		}
	}
	shorts, fulls := make([]string, len(groups)), make([]string, len(groups))
	shortCount := map[string]int{}
	for i, g := range groups {
		if assigned[i] == "" {
			shorts[i], fulls[i] = poolSlug(g.label, g.models)
			shortCount[shorts[i]]++
		}
	}
	pools := make([]quotaPool, len(groups))
	for i, g := range groups {
		slug := assigned[i]
		if slug == "" {
			slug = shorts[i]
			if shortCount[slug] > 1 || usedSlug[slug] {
				slug = fulls[i]
			}
			if usedSlug[slug] {
				return nil // ambiguous pool labels: keep single profile
			}
			usedSlug[slug] = true
		}
		pools[i] = quotaPool{rawPoolGroup: g, slug: slug}
	}
	slices.SortFunc(pools, func(a, b quotaPool) int { return cmp.Compare(a.slug, b.slug) })
	return pools
}

func poolsMatchRegistry(reg map[string]PoolRecord, conf string, pools []quotaPool) bool {
	if len(registeredPoolsFrom(reg, conf)) != len(pools) {
		return false
	}
	for _, p := range pools {
		rec, ok := reg[conf+":"+p.slug]
		if !ok || rec.Label != p.label || !slices.Equal(rec.Models, p.models) {
			return false
		}
	}
	return true
}

// reconcilePools derives split pools for each entry in entries, persists any
// changed non-errored pool sets under lock, and returns the updated registry
// alongside all resolved multi-pool slices keyed by conf.
func reconcilePools(reg map[string]PoolRecord, entries map[string]quota.Entry) (map[string]PoolRecord, map[string][]quotaPool) {
	live := map[string][]quotaPool{}
	updates := map[string][]quotaPool{}
	for conf, e := range entries {
		pools := assignStableSlugs(extractPoolGroups(e), registeredPoolsFrom(reg, conf))
		if len(pools) < 2 {
			continue
		}
		live[conf] = pools
		if e.Error == "" && !poolsMatchRegistry(reg, conf, pools) {
			updates[conf] = pools
		}
	}
	if len(updates) == 0 {
		return reg, live
	}
	var finalReg map[string]PoolRecord
	if !withLock(func() {
		disk := loadPoolRegistry()
		changed := false
		for conf, pools := range updates {
			if poolsMatchRegistry(disk, conf, pools) {
				continue
			}
			for id, rec := range disk {
				if rec.Conf == conf {
					delete(disk, id)
				}
			}
			for _, p := range pools {
				rec := PoolRecord{Conf: conf, Slug: p.slug, Label: p.label, Models: p.models}
				disk[rec.ID()] = rec
			}
			changed = true
		}
		if changed {
			_ = savePoolRegistry(disk)
		}
		finalReg = disk
	}) {
		return loadPoolRegistry(), live
	}
	return finalReg, live
}

func hasPoolRegistry() bool {
	return paths.Exists(poolsPath())
}
