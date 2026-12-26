package router

import (
	"cmp"
	"encoding/json"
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

func poolsPath() string { return filepath.Join(routerDir(), "pools.json") }

// splitPoolName splits a router profile identity ("agy:gemini") into its
// underlying ccmorph conf name ("agy") and pool slug ("gemini").
func splitPoolName(name string) (base, pool string, isPool bool) {
	base, pool, isPool = strings.Cut(name, ":")
	return base, pool, isPool && base != "" && pool != ""
}

func sanitizeSlugWord(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// poolSlug derives a short stable pool slug (e.g. "7d Gemini Models" -> "gemini")
// plus a longer fallback slug for disambiguating colliding leading words.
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
// (consumed by pure-zsh completion in share/zsh/site-functions/_ccmorph).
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

func sortPoolRecords(recs []PoolRecord) []PoolRecord {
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
	return sortPoolRecords(out)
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
	return sortPoolRecords(slices.Collect(maps.Values(bySlug)))
}

func knownPoolsFor(c Config, conf string) []PoolRecord {
	return knownPoolsFrom(loadPoolRegistry(), c, conf)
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
	readings := readQuota([]string{base}, false, true)
	pools, needsWrite := reconcilePoolsInMemory(reg, base, readings[base])
	if len(pools) < 2 {
		return nil
	}
	if needsWrite {
		persistReconciledPools(map[string][]quotaPool{base: pools})
	}
	out := make([]string, len(pools))
	for i, p := range pools {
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
	var out []string
	add := func(id string) {
		if id != "" && id != name {
			out = append(out, id)
		}
	}
	for _, id := range cachedPoolIDs(base) {
		add(id)
	}
	if c, err := LoadConfig(); err == nil {
		for _, rec := range knownPoolsFor(c, base) {
			add(rec.ID())
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	out := make([]rawPoolGroup, len(keys))
	for i, k := range keys {
		out[i] = *byKey[k]
	}
	return out
}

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

// assignStableSlugs matches incoming disjoint pool groups to existing registered
// pools by model-set overlap so label renames keep slugs stable.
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
		slices.SortFunc(pairs, func(a, b pair) int {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.slug, b.slug))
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
			return nil // ambiguous pool labels: keep single profile
		}
		assigned[i] = slug
		usedSlug[slug] = true
	}

	pools := make([]quotaPool, len(groups))
	for i, g := range groups {
		pools[i] = quotaPool{rawPoolGroup: g, slug: assigned[i]}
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

func reconcilePoolsInMemory(reg map[string]PoolRecord, conf string, e quota.Entry) ([]quotaPool, bool) {
	groups := extractPoolGroups(e)
	if len(groups) < 2 {
		return nil, false
	}
	pools := assignStableSlugs(groups, registeredPoolsFrom(reg, conf))
	if len(pools) < 2 {
		return nil, false
	}
	return pools, e.Error == "" && !poolsMatchRegistry(reg, conf, pools)
}

func hasPoolRegistry() bool { return paths.Exists(poolsPath()) }
