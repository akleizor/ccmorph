package router

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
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

func poolsPath() string { return filepath.Join(routerDir(), "pools.json") }

// loadPoolRegistry reads router/pools.json; missing or unreadable returns empty.
func loadPoolRegistry() map[string]PoolRecord {
	var reg map[string]PoolRecord
	if !readJSON(poolsPath(), &reg) || reg == nil {
		return map[string]PoolRecord{}
	}
	for id, rec := range reg {
		if rec.Conf == "" || rec.Slug == "" {
			base, slug, ok := splitPoolName(id)
			if !ok {
				delete(reg, id)
				continue
			}
			rec.Conf, rec.Slug = base, slug
			reg[id] = rec
		}
	}
	return reg
}

// savePoolRegistry writes router/pools.json atomically with indented JSON so
// each top-level "<conf>:<slug>" key sits on its own `  "<id>": {` line
// (locked by TestPoolRegistryFormatMatchesZshCompletion for pure-zsh _ccmorph).
func savePoolRegistry(reg map[string]PoolRecord) error {
	b, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{
		Path:  poolsPath(),
		Temp:  ".pools-*",
		Data:  append(b, '\n'),
		Mode:  0o600,
		Mkdir: 0o700,
	})
}

func registeredPoolsFrom(reg map[string]PoolRecord, conf string) []PoolRecord {
	var out []PoolRecord
	for _, rec := range reg {
		if rec.Conf == conf && rec.Slug != "" {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// knownPoolsFrom returns every split pool known for conf from either reg
// (pools.json) or router.json ("<conf>:<slug>" keys), sorted by slug. When
// non-empty, Profiles fails closed and emits these split pools instead of an
// unsplit conf.
func knownPoolsFrom(reg map[string]PoolRecord, c Config, conf string) []PoolRecord {
	bySlug := map[string]PoolRecord{}
	for _, rec := range registeredPoolsFrom(reg, conf) {
		bySlug[rec.Slug] = rec
	}
	for name := range c.Profiles {
		base, slug, isPool := splitPoolName(name)
		if !isPool || base != conf {
			continue
		}
		if _, exists := bySlug[slug]; !exists {
			bySlug[slug] = PoolRecord{Conf: conf, Slug: slug}
		}
	}
	if len(bySlug) == 0 {
		return nil
	}
	out := make([]PoolRecord, 0, len(bySlug))
	for _, rec := range bySlug {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

func knownPoolsFor(c Config, conf string) []PoolRecord {
	return knownPoolsFrom(loadPoolRegistry(), c, conf)
}

// resolvePoolForModelFrom returns the registered "<conf>:<slug>" owning model
// from an already-loaded registry, or "" if none matches.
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

func resolvePoolForModel(conf, model string) string {
	return resolvePoolForModelFrom(loadPoolRegistry(), conf, model)
}

// rowPoolFrom returns the split pool ID recorded on r, or resolved from reg by
// (profile, model) for legacy rows without a pool field, else "".
func rowPoolFrom(reg map[string]PoolRecord, r Row) string {
	if pool, _ := r["pool"].(string); pool != "" {
		return pool
	}
	profile, _ := r["profile"].(string)
	model, _ := r["model"].(string)
	return resolvePoolForModelFrom(reg, profile, model)
}

// rawPoolGroup is one disjoint model group extracted from a quota reading.
type rawPoolGroup struct {
	label  string
	models []string
	raw    []quota.Window
}

// extractModelGroups partitions e.Windows into disjoint model-scoped groups
// when there is no profile-wide window. A partial upstream reply can yield one
// group even though a provider is split, so callers that inspect a known pool
// use this directly; split detection requires at least two groups.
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
		var ms []string
		for _, raw := range w.Models {
			m := modelid.TrimWindowMarker(raw)
			if m != "" && !slices.Contains(ms, m) {
				ms = append(ms, m)
			}
		}
		if len(ms) == 0 {
			return nil
		}
		sort.Strings(ms)
		key := strings.Join(ms, "\x00")
		g, ok := byKey[key]
		if !ok {
			g = &rawPoolGroup{models: ms, label: w.Label}
			byKey[key] = g
			keys = append(keys, key)
		} else if g.label == "" && w.Label != "" {
			g.label = w.Label
		}
		g.raw = append(g.raw, w)
	}
	seenModel := map[string]bool{}
	for _, k := range keys {
		for _, m := range byKey[k].models {
			if seenModel[m] {
				return nil
			}
			seenModel[m] = true
		}
	}
	out := make([]rawPoolGroup, 0, len(keys))
	for _, k := range keys {
		out = append(out, *byKey[k])
	}
	return out
}

// extractPoolGroups partitions e.Windows into 2+ pairwise-disjoint model-scoped
// groups when there is no profile-wide window. Returns nil for single-pool or
// empty readings.
func extractPoolGroups(e quota.Entry) []rawPoolGroup {
	groups := extractModelGroups(e)
	if len(groups) < 2 {
		return nil
	}
	return groups
}

func modelOverlap(a, b []string) int {
	n := 0
	for _, m := range a {
		if slices.Contains(b, m) {
			n++
		}
	}
	return n
}

// assignStableSlugs matches incoming disjoint pool groups to any existing
// registered pools by model-set overlap so an upstream label rename never
// changes a pool's slug or detaches its router.json settings. Unmatched groups
// derive a new slug from their label/models.
func assignStableSlugs(groups []rawPoolGroup, existing []PoolRecord) []quotaPool {
	if len(groups) < 2 {
		return nil
	}
	assigned := make([]string, len(groups))
	usedSlug := map[string]bool{}

	if len(existing) > 0 {
		type pair struct {
			gi, ei, score int
			slug          string
		}
		var pairs []pair
		for gi, g := range groups {
			for ei, ex := range existing {
				if score := modelOverlap(g.models, ex.Models); score > 0 {
					pairs = append(pairs, pair{gi: gi, ei: ei, score: score, slug: ex.Slug})
				}
			}
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].score != pairs[j].score {
				return pairs[i].score > pairs[j].score
			}
			return pairs[i].slug < pairs[j].slug
		})
		usedExisting := map[int]bool{}
		for _, p := range pairs {
			if assigned[p.gi] != "" || usedExisting[p.ei] || usedSlug[p.slug] {
				continue
			}
			assigned[p.gi] = p.slug
			usedExisting[p.ei] = true
			usedSlug[p.slug] = true
		}
	}

	shorts := make([]string, len(groups))
	fulls := make([]string, len(groups))
	shortCount := map[string]int{}
	for i, g := range groups {
		if assigned[i] != "" {
			continue
		}
		shorts[i], fulls[i] = poolSlug(g.label, g.models)
		shortCount[shorts[i]]++
	}
	for i := range groups {
		if assigned[i] != "" {
			continue
		}
		slug := shorts[i]
		if shortCount[slug] > 1 || usedSlug[slug] {
			slug = fulls[i]
		}
		if usedSlug[slug] {
			return nil // ambiguous pool labels: keep single profile rather than inventing numbered names
		}
		assigned[i] = slug
		usedSlug[slug] = true
	}

	pools := make([]quotaPool, 0, len(groups))
	for i, g := range groups {
		pools = append(pools, quotaPool{rawPoolGroup: g, slug: assigned[i]})
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].slug < pools[j].slug })
	return pools
}

// poolsMatchRegistry reports whether every pool in pools already matches reg
// for conf (same count, slugs, labels, and models) so callers skip locking and
// rewriting pools.json on unchanged cached reads.
func poolsMatchRegistry(reg map[string]PoolRecord, conf string, pools []quotaPool) bool {
	existing := registeredPoolsFrom(reg, conf)
	if len(existing) != len(pools) {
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

// persistReconciledPools writes every updated conf in updates into pools.json
// under a single lock, returning the refreshed registry.
func persistReconciledPools(updates map[string][]quotaPool) map[string]PoolRecord {
	var finalReg map[string]PoolRecord
	if !withLock(func() {
		reg := loadPoolRegistry()
		changed := false
		for conf, pools := range updates {
			if len(pools) < 2 || poolsMatchRegistry(reg, conf, pools) {
				continue
			}
			for id, rec := range reg {
				if rec.Conf == conf {
					delete(reg, id)
				}
			}
			for _, p := range pools {
				rec := PoolRecord{Conf: conf, Slug: p.slug, Label: p.label, Models: p.models}
				reg[rec.ID()] = rec
			}
			changed = true
		}
		if changed {
			_ = savePoolRegistry(reg)
		}
		finalReg = reg
	}) {
		return loadPoolRegistry()
	}
	return finalReg
}

// reconcilePoolsInMemory extracts and matches disjoint pools for conf against
// reg without touching disk, reporting whether pools.json would change.
func reconcilePoolsInMemory(reg map[string]PoolRecord, conf string, e quota.Entry) ([]quotaPool, bool) {
	groups := extractPoolGroups(e)
	if len(groups) < 2 {
		return nil, false
	}
	pools := assignStableSlugs(groups, registeredPoolsFrom(reg, conf))
	if len(pools) < 2 {
		return nil, false
	}
	needsWrite := e.Error == "" && !poolsMatchRegistry(reg, conf, pools)
	return pools, needsWrite
}

// hasPoolRegistry reports whether pools.json exists.
func hasPoolRegistry() bool {
	return paths.Exists(poolsPath())
}
