package router

import (
	"bytes"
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

func readProfileConf(name string) (map[string]string, error) {
	path, err := ctxwindow.ProfilePath(name)
	if err != nil {
		return nil, err
	}
	_, fields, err := ctxwindow.ReadConf(path)
	if err != nil && path != filepath.Join(paths.ProfileRoot(), name+".conf") {
		return nil, &confOverrideError{path: path, err: err}
	}
	return fields, err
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
	for m := range ctxwindow.DiscoveredValues(f) {
		set[m] = true
	}
	for m := range ctxwindow.DiscoveredMisses(f) {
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
	if len(s.models) == 0 && f["provider"] == "codex" {
		s.models = []string{"luna", "terra", "sol"}
	}
	return s, nil
}

type snapshot struct {
	ReadAt  float64       `json:"read_at"`
	Entries []quota.Entry `json:"entries"`
}

// readQuota is every profile's windows and spend as `ccmorph quota --json` reads
// them, kept for quotaTTL seconds. cachedOnly never starts a live sweep: it
// takes any stored reading, however old, so a hook never waits on a usage
// endpoint, and a fresh state dir answers with the missing-reading note.
func readQuota(names []string, refresh, cachedOnly bool) map[string]quota.Entry {
	path := filepath.Join(routerDir(), "quota.json")
	var snap snapshot
	have := readJSON(path, &snap)
	if cachedOnly && !have {
		byName := make(map[string]quota.Entry, len(names))
		for _, n := range names {
			byName[n] = quota.Entry{Profile: n, Error: "not read yet: no stored quota reading"}
		}
		return byName
	}
	if !cachedOnly && (refresh || !have || nowSec()-snap.ReadAt >= quotaTTL) && QuotaInput != nil {
		var out bytes.Buffer
		quota.Main([]string{"--json"}, strings.NewReader(QuotaInput(names)), &out, io.Discard)
		var got struct{ Profiles []quota.Entry }
		if json.Unmarshal(out.Bytes(), &got) == nil {
			snap = snapshot{ReadAt: nowSec(), Entries: got.Profiles}
			_ = writeJSON(path, snap)
		}
	}
	byName := map[string]quota.Entry{}
	for _, e := range snap.Entries {
		byName[e.Profile] = e
	}
	return byName
}

var windowLength = map[string]float64{"5h": 5 * 3600, "7d": 7 * 86400}

// windows turns a quota entry into router windows. A window past its reset
// starts again empty; a budget is one window over the calendar month.
func windows(e quota.Entry, now float64) []Window {
	var out []Window
	for _, w := range e.Windows {
		// A display-only window is measured but unattributed: the view shows
		// it, and no model is paced on it. Skipped before any reset or
		// implicit model handling, since neither can make it attributable.
		if w.DisplayOnly {
			continue
		}
		length := windowLength[w.ID[:min(2, len(w.ID))]]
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
	slug   string
	models []string
	raw    []quota.Window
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
	if len(parts) > 1 && windowLength[parts[0][:min(2, len(parts[0]))]] > 0 {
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

// quotaPools splits a provider profile whose non-display-only quota windows
// partition its models into 2+ disjoint pools (e.g. agy's "Gemini Models" and
// "Claude and GPT models") with no profile-wide window. Returns nil for single-
// pool profiles (Claude subscriptions, Codex, budgets, APIs) so they stay whole.
func quotaPools(e quota.Entry) []quotaPool {
	type group struct {
		models []string
		raw    []quota.Window
		label  string
	}
	byKey := map[string]*group{}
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
			g = &group{models: ms, label: w.Label}
			byKey[key] = g
			keys = append(keys, key)
		} else if g.label == "" && w.Label != "" {
			g.label = w.Label
		}
		g.raw = append(g.raw, w)
	}
	if len(keys) < 2 {
		return nil
	}
	// Require pairwise disjoint pools so each model belongs unambiguously to one.
	seenModel := map[string]bool{}
	for _, k := range keys {
		for _, m := range byKey[k].models {
			if seenModel[m] {
				return nil
			}
			seenModel[m] = true
		}
	}
	shorts := make([]string, len(keys))
	fulls := make([]string, len(keys))
	shortCount := map[string]int{}
	for i, k := range keys {
		g := byKey[k]
		shorts[i], fulls[i] = poolSlug(g.label, g.models)
		shortCount[shorts[i]]++
	}
	seenSlug := map[string]bool{}
	pools := make([]quotaPool, 0, len(keys))
	for i, k := range keys {
		g := byKey[k]
		slug := shorts[i]
		if shortCount[slug] > 1 {
			slug = fulls[i]
		}
		if seenSlug[slug] {
			return nil // ambiguous pool labels: keep single profile rather than inventing numbered names
		}
		seenSlug[slug] = true
		pools = append(pools, quotaPool{slug: slug, models: g.models, raw: g.raw})
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].slug < pools[j].slug })
	return pools
}

// cachedPoolIDs returns the split pool IDs ("<base>:<slug>") known from the
// cached quota snapshot for base, without ever triggering a network fetch.
func cachedPoolIDs(base string) []string {
	readings := readQuota([]string{base}, false, true)
	pools := quotaPools(readings[base])
	if len(pools) < 2 {
		return nil
	}
	out := make([]string, 0, len(pools))
	for _, p := range pools {
		out = append(out, base+":"+p.slug)
	}
	return out
}

// knownRouterProfile reports whether name is either a real ccmorph .conf
// profile or a split pool profile ("<base>:<pool>") known for a real profile.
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

// siblingPools returns the other pool profile IDs sharing the same base conf as
// name (e.g. for "agy:gemini", returns ["agy:claude"]).
func siblingPools(name string) []string {
	base, _, isPool := splitPoolName(name)
	if !isPool {
		return nil
	}
	var out []string
	for _, id := range cachedPoolIDs(base) {
		if id != name {
			out = append(out, id)
		}
	}
	return out
}

// modelRoutable reports whether model m passes disabled, advisor, and backoff
// checks for a profile (plus an optional split pool override).
func modelRoutable(c Config, base, ov ProfileConfig, conf, poolID, m string, now float64) bool {
	if slices.Contains(c.DisabledModels, m) ||
		slices.Contains(base.DisabledModels, m) ||
		slices.Contains(ov.DisabledModels, m) ||
		advisor(m, c.AdvisorOnly) ||
		unavailableUntil(conf+"/"+m) > now {
		return false
	}
	if poolID != "" && poolID != conf && unavailableUntil(poolID+"/"+m) > now {
		return false
	}
	return true
}

// Profiles is every ccmorph profile as the router sees it, with the notes a
// missing reading left. A multi-pool provider whose quota windows partition its
// models into disjoint pools (such as agy's Gemini and Claude pools) is exposed
// as separate router profiles ("<profile>:<pool>") sharing the underlying conf.
func Profiles(c Config, refresh, cachedOnly bool, only []string) ([]Profile, []string) {
	names := profileNames()
	readings := readQuota(names, refresh, cachedOnly) // the stored snapshot always covers every profile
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
	var out []Profile
	var notes []string
	for _, n := range names {
		s, err := readServed(n)
		if err != nil {
			notes = append(notes, profileRefusalNotice(n, err))
			continue
		}
		base := c.Profiles[n]
		baseClass := s.class
		if base.Class != "" {
			baseClass = base.Class
		}
		e, hasReading := readings[n]
		if hasReading && (baseClass == "subscription" || baseClass == "budget") {
			if e.Error != "" {
				notes = append(notes, n+": "+e.Error)
			}
			if pools := quotaPools(e); len(pools) >= 2 {
				baseUnavail := unavailableUntil(n)
				for _, pool := range pools {
					poolID := n + ":" + pool.slug
					if only != nil && !slices.Contains(only, n) && !slices.Contains(only, poolID) {
						continue
					}
					ov := c.Profiles[poolID]
					cls := baseClass
					if ov.Class != "" {
						cls = ov.Class
					}
					p := Profile{
						Name:             poolID,
						Conf:             n,
						Class:            cls,
						Reserved:         base.Reserved || ov.Reserved,
						Enabled:          !base.Disabled && !ov.Disabled,
						UnavailableUntil: max(baseUnavail, unavailableUntil(poolID)),
						Windows:          windows(quota.Entry{Windows: pool.raw}, now),
					}
					for _, m := range pool.models {
						if !ctxwindow.IsExcluded(s.fields, m) && modelRoutable(c, base, ov, n, poolID, m, now) {
							p.Models = append(p.Models, m)
						}
					}
					out = append(out, p)
				}
				continue
			}
		}
		if only != nil && !slices.Contains(only, n) {
			continue
		}
		p := Profile{Name: n, Class: baseClass, Reserved: base.Reserved, Enabled: !base.Disabled,
			UnavailableUntil: unavailableUntil(n)}
		candidates := slices.Clone(s.models)
		if hasReading && (p.Class == "subscription" || p.Class == "budget") {
			p.Windows = windows(e, now)
			// A provider route's quota pools (e.g. agy) list every model the plan
			// serves even before a probe runs or when only one family is pinned in
			// env.*; include those non-excluded models so the router can use pools
			// with remaining headroom.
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
		// Any profile declaring monthly_budget_usd (including native token/sub
		// profiles whose quota reading carries no Spend block) gets a local
		// calendar-month budget window so Options() drops it once spent.
		if rawBudget := strings.TrimSpace(s.fields["monthly_budget_usd"]); rawBudget != "" {
			if lim, berr := strconv.ParseFloat(rawBudget, 64); berr == nil && lim > 0 && !math.IsNaN(lim) && !math.IsInf(lim, 0) {
				hasMonth := false
				for _, w := range p.Windows {
					if w.Name == "month" {
						hasMonth = true
						break
					}
				}
				if !hasMonth {
					if spent, serr := quota.MonthSpendUSD(n); serr == nil && spent > 0 {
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
			if modelRoutable(c, base, ProfileConfig{}, n, "", m, now) {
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

func labelerWith(c Config, profiles []Profile, d *Decider, cls *ClassifierConfig, deadline time.Time, readOnly bool) func(string, string) (Label, bool) {
	labels := map[string]Label{}
	var models []string
	for _, p := range profiles {
		if p.Reserved || !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if _, done := labels[m]; done {
				continue
			}
			models = append(models, m)
			if p.Class == "subscription" && namedTier(m) {
				labels[m] = HeuristicLabel(m)
				continue
			}
			left := time.Until(deadline)
			if deadline.IsZero() {
				left = 3 * time.Second
			}
			labels[m] = labelModel(m, d, cls, min(left, 3*time.Second), readOnly)
		}
	}
	prices := blendedPrices(models)
	for m, l := range labels {
		if fixed, ok := c.Labels[m]; ok {
			if fixed.Family != "" {
				l.Family = fixed.Family
			}
			if fixed.Tier != "" {
				l.Tier = fixed.Tier
			}
			if fixed.Vision != nil {
				l.Vision = fixed.Vision
			}
			l.ImageGen = l.ImageGen || fixed.ImageGen
		}
		if p, ok := prices[m]; ok {
			l.Price = p
		}
		labels[m] = l
	}
	return func(_, m string) (Label, bool) { l, ok := labels[m]; return l, ok }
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
