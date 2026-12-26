// Package router is ccmorph's optional subagent router, off by default
// (`ccmorph router on`). It spreads subagent work across the user's
// subscription quotas, then matches the task's domain and tier to a served model.
// docs/ARCHITECTURE.md#subagent-router is its rulebook.
package router

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

type DomainSpec struct {
	Name   string
	Tiered bool
	Metric string
}

var domainTable = []DomainSpec{
	{Name: "writing", Metric: "writingElo"},
	{Name: "search", Metric: "searchElo"},
	{Name: "mechanical", Tiered: true, Metric: "intel"},
	{Name: "code", Tiered: true, Metric: "eng"},
	{Name: "design", Metric: "webdevElo"},
	{Name: "vision", Metric: "visionElo"},
}

var Domains, DomainSpecs = func() ([]string, map[string]DomainSpec) {
	names := make([]string, 0, len(domainTable))
	specs := make(map[string]DomainSpec, len(domainTable))
	for _, spec := range domainTable {
		names = append(names, spec.Name)
		specs[spec.Name] = spec
	}
	return names, specs
}()

func IsTiered(domain string) bool { return DomainSpecs[domain].Tiered }

func (t Task) Label() string {
	if IsTiered(t.Domain) && t.Tier != "" {
		return t.Domain + "/" + t.Tier
	}
	return t.Domain
}

func defaultEffort(t Task) string {
	if IsTiered(t.Domain) {
		return Efforts[t.Tier]
	}
	return "medium"
}

// Tiers in order, each with the effort it runs at.
var Tiers = []string{"small", "mid", "top"}
var Efforts = map[string]string{"small": "low", "mid": "medium", "top": "high"}

type Task struct {
	Lang   string `json:"lang,omitempty"`
	Domain string `json:"domain"`
	Tier   string `json:"tier,omitempty"`
	Source string `json:"source"`
}

// Window is one quota window: Used is the share spent (0..1), times are Unix seconds.
type Window struct {
	Name     string   `json:"name"`
	Used     float64  `json:"used"`
	ResetsAt float64  `json:"resets_at"`
	Length   float64  `json:"length"`
	Models   []string `json:"models,omitempty"`
}

type Profile struct {
	Name string
	// Conf is the underlying ccmorph .conf profile name when a multi-pool
	// provider is split into separate router profiles (e.g. Name "agy:gemini",
	// Conf "agy"). Empty means Name itself is the .conf profile.
	Conf             string
	Class            string // free, subscription, budget, api
	Models           []string
	Windows          []Window
	Reserved         bool
	Enabled          bool
	AuthError        string
	ProbeError       string
	UnavailableUntil float64
	QuotaReadAt      float64
}

// ConfName returns the underlying ccmorph .conf profile name.
func (p Profile) ConfName() string { return cmp.Or(p.Conf, p.Name) }

// Label's ceiling is a spend limit for lower tiers and a quality prior for
// harder tasks. Nil capability flags mean unknown, not an explicit denial.
type Label struct {
	Family   string  `json:"family"`
	Tier     string  `json:"tier"`
	Source   string  `json:"source,omitempty"`
	Vision   *bool   `json:"vision,omitempty"`
	ImageGen *bool   `json:"image_gen,omitempty"`
	Price    float64 `json:"-"` // blended $ per 1M tokens; +Inf when unknown
}

type Option struct {
	Profile string `json:"profile"`
	// Pool is the split router profile identity (e.g. "agy:gemini") when a
	// multi-pool provider's quota pools are routed as separate profiles.
	// Profile always stays the underlying executable ccmorph profile ("agy").
	Pool         string  `json:"pool,omitempty"`
	Model        string  `json:"model"`
	Effort       string  `json:"effort"`
	Class        string  `json:"class"`
	Family       string  `json:"family"`
	Tier         string  `json:"tier"`
	Ceiling      string  `json:"ceiling,omitempty"`
	Runway       float64 `json:"runway,omitempty"`
	RunwayWindow string  `json:"runway_window,omitempty"`
	Lambda       float64 `json:"lambda"`
	Rank         int     `json:"rank"`
	QuotaUnknown bool    `json:"quota_unknown"`
	Price        float64 `json:"-"`
	// Cold is a route that shares no prompt cache with the caller: another
	// profile, or a model its profile does not run as one of Claude Code's
	// aliases. Its first request writes the whole prefix to a cache that
	// account and model have never seen.
	Cold            bool    `json:"cold,omitempty"`
	BenchmarkMetric string  `json:"benchmark_metric,omitempty"`
	BenchmarkScore  float64 `json:"benchmark_score,omitempty"`
	RulerModel      string  `json:"ruler_model,omitempty"`
	RulerFloor      float64 `json:"ruler_floor,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	orderCost       float64
	exploration     float64
	// Legacy scoring fields populated by scoreOptions before Choose.
	CashCost     float64 `json:"cash_cost,omitempty"`
	WaitMin      float64 `json:"wait_min,omitempty"`
	Reliability  float64 `json:"reliability,omitempty"`
	Quality      float64 `json:"quality,omitempty"`
	PassRate     float64 `json:"pass_rate,omitempty"`
	ExpectedCost float64 `json:"expected_cost,omitempty"`
	Observations float64 `json:"observations,omitempty"`
	TieReason    string  `json:"tie_reason,omitempty"`
}

// RouterProfile returns the router-facing profile identity: Pool when split
// from a multi-pool provider, otherwise Profile.
func (o Option) RouterProfile() string { return cmp.Or(o.Pool, o.Profile) }

// Pin is what the caller or config fixed: a profile, a model, an allowed set
// for the tier (Only, nil when unset) and a preferred order.
type Pin struct {
	floor                  *benchmarkFloor
	Profile, Model, Effort string
	Only                   []string
	Order                  []string
}

func drawsOn(w Window, model string) bool {
	return model == "" || len(w.Models) == 0 || slices.Contains(w.Models, model)
}

const maxRunway = 999.0

// The tightest covering window sets R = remaining quota / remaining time.
func runwayOf(p Profile, now float64, model string) (runway, lambda float64, winName string, known bool) {
	bestR := math.Inf(1)
	for _, w := range p.Windows {
		if !drawsOn(w, model) || w.Length <= 0 || w.ResetsAt <= now {
			continue
		}
		remTime := min(1, (w.ResetsAt-now)/w.Length)
		remQuota := math.Max(0, 1-w.Used)
		r := 0.0
		if remTime > 1e-6 {
			r = min(maxRunway, remQuota/remTime)
		} else if remQuota > 0 {
			r = maxRunway
		}
		if !known || r < bestR {
			bestR, winName, known = r, w.Name, true
		}
	}
	if !known {
		return 0, 0, "", false
	}
	lam := math.Max(0, math.Min(1, 1-bestR))
	return math.Round(bestR*100) / 100, math.Round(lam*1000) / 1000, winName, true
}

// Without a reading only subscriptions are flat-rate. Both unknowns lose ties.
func quotaPrice(p Profile, now float64, model string) (runway, lambda float64, winName string, unknown bool) {
	switch p.Class {
	case "free":
		return 0, 0, "", false
	case "subscription", "budget":
		r, lam, name, known := runwayOf(p, now, model)
		if !known && p.Class == "budget" {
			lam = 1
		}
		return r, lam, name, !known
	default:
		return 0, 1, "", false
	}
}

func (l Label) imageOnly() bool { return l.ImageGen != nil && *l.ImageGen }

func (t Task) valid() bool {
	spec, known := DomainSpecs[t.Domain]
	if spec.Tiered {
		return Efforts[t.Tier] != ""
	}
	return known && t.Tier == ""
}

// Capped stops a domain whose quality does not grow with model size at its tier.
func Capped(t Task, caps map[string]string) Task {
	c, ok := caps[t.Domain]
	if IsTiered(t.Domain) && ok && slices.Index(Tiers, c) >= 0 && slices.Index(Tiers, t.Tier) > slices.Index(Tiers, c) {
		t.Tier = c
	}
	return t
}

var (
	digits      = regexp.MustCompile(`\d+`)
	versionSpan = regexp.MustCompile(`\d+(?:[.-]\d+)*`)
)

// newer compares served IDs by their numbers, then by name.
func newer(a, b string) bool {
	na := digits.FindAllString(modelid.TrimWindowMarker(a), -1)
	nb := digits.FindAllString(modelid.TrimWindowMarker(b), -1)
	d := slices.CompareFunc(na, nb, func(a, b string) int {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return cmp.Compare(x, y)
	})
	return d > 0 || d == 0 && a > b
}

// lineOf groups versioned releases and effort variants of one model line
// (e.g. gemini-4-neon-xhigh and gemini-3.5-neon → gemini-#-neon; claude-opus-5
// and claude-opus-5-5 → claude-opus-#) without collapsing sibling lines in the
// same family (gemini-#-neon vs gemini-#-carbon).
func lineOf(m string) string {
	return versionSpan.ReplaceAllString(strings.ToLower(canonicalQualityModel(m)), "#")
}

// bakedEffort returns the lowercased effort suffix baked into a served model ID
// (e.g. "xhigh" from "gemini-4-neon-xhigh"), or "" for a bare model ID.
func bakedEffort(m string) string {
	_, level, _ := util.SplitAgyEffortSuffix(modelid.TrimWindowMarker(m))
	return level
}

// effortRank orders variants of the same canonical base model by how closely
// their baked effort matches wantEffort: exact match (0), bare model accepting
// --effort (1), then closest distance in profile.Efforts order (encoded in one
// comparable int).
func effortRank(m, wantEffort string) int {
	baked := bakedEffort(m)
	if baked == wantEffort {
		return 0
	}
	if baked == "" {
		return 1
	}
	wi := slices.Index(profile.Efforts, wantEffort)
	bi := slices.Index(profile.Efforts, baked)
	if wi < 0 || bi < 0 {
		return 100
	}
	// At equal distance prefer more effort for high requests, less otherwise.
	tie := 0
	if (bi < wi) == (wi >= slices.Index(profile.Efforts, Efforts["top"])) {
		tie = 1
	}
	return 2 + 2*max(bi-wi, wi-bi) + tie
}

// betterVariant compares two served IDs in the same model line: newer canonical
// version wins across releases, and for effort variants of one base model the
// variant matching wantEffort wins over arbitrary ASCII order.
func betterVariant(m, prev, wantEffort string) bool {
	bm, bp := canonicalQualityModel(m), canonicalQualityModel(prev)
	if !strings.EqualFold(bm, bp) {
		return newer(bm, bp)
	}
	if rm, rp := effortRank(m, wantEffort), effortRank(prev, wantEffort); rm != rp {
		return rm < rp
	}
	return m > prev
}

// Options returns every eligible release under a floor, otherwise the newest
// best-effort model per line, with reasons for exclusions.
func Options(t Task, profiles []Profile, labels func(profile, model string) (Label, bool),
	domains map[string][]string, now float64, pin Pin) ([]Option, []string, error) {
	if !t.valid() {
		return nil, nil, fmt.Errorf("task needs a valid domain and tier")
	}
	order := domains[t.Domain]
	wantEffort := cmp.Or(pin.Effort, defaultEffort(t))
	var out []Option
	var dropped []string
	for _, p := range profiles {
		if reason := checkProfileEligibility(p, now); reason != "" {
			dropped = append(dropped, p.Name+": "+reason)
			continue
		}
		if pin.Profile != "" && p.Name != pin.Profile && p.ConfName() != pin.Profile {
			continue
		}
		pool := ""
		if p.Name != p.ConfName() {
			pool = p.Name
		}
		slots := make(map[string]int)
		var belowFloor []string
		for _, m := range p.Models {
			if pin.Model != "" && m != pin.Model || pin.Only != nil && !slices.Contains(pin.Only, m) {
				continue
			}
			if reason := checkRouteEligibility(p, m, wantEffort, now); reason != "" {
				dropped = append(dropped, p.Name+"/"+m+": "+reason)
				continue
			}
			l, ok := labels(p.Name, m)
			reason := ""
			switch {
			case pin.floor == nil && (!ok || l.Family == "" || (l.Tier != "" && Efforts[l.Tier] == "")):
				reason = "no family label"
			case t.Domain == "search" && !slices.Contains(order, l.Family):
				reason = "no search capability in config"
			case l.imageOnly():
				reason = "image generation model only"
			case t.Domain == "vision" && l.Vision != nil && !*l.Vision:
				reason = "cannot read images"
			}
			if reason != "" {
				dropped = append(dropped, p.Name+"/"+m+": "+reason)
				continue
			}
			if !(l.Price > 0) {
				l.Price = math.Inf(1)
			}
			o := Option{Profile: p.ConfName(), Pool: pool, Model: m, Effort: wantEffort, Class: p.Class,
				Family: l.Family, Tier: t.Tier, Ceiling: l.Tier, Rank: position(order, l.Family) + 1, Price: l.Price}
			o.Runway, o.Lambda, o.RunwayWindow, o.QuotaUnknown = quotaPrice(p, now, m)
			if pin.floor != nil {
				if reason := pin.floor.qualify(&o); reason != "" {
					belowFloor = append(belowFloor, p.Name+"/"+m+": "+reason)
					continue
				}
			} else {
				// Keep the first slot of each product line, replacing only its winner.
				line := lineOf(m)
				if i, seen := slots[line]; seen {
					prev := out[i].Model
					mp, pp := position(pin.Order, m), position(pin.Order, prev)
					if mp < pp || mp == pp && betterVariant(m, prev, wantEffort) {
						out[i], o = o, out[i]
					}
					dropped = append(dropped, p.Name+"/"+o.Model+": older served model")
					continue
				}
				slots[line] = len(out)
			}
			out = append(out, o)
		}
		dropped = append(dropped, belowFloor...)
	}
	return out, dropped, nil
}

func position(order []string, m string) int {
	if i := slices.Index(order, m); i >= 0 {
		return i
	}
	return len(order)
}

// budgetSpent reports whether a profile's local monthly budget cap is reached.
func budgetSpent(p Profile, now float64) bool {
	for _, w := range p.Windows {
		if w.Name == "month" && w.Used >= 1 && w.ResetsAt > now {
			return true
		}
	}
	return false
}

// poolSpent reports whether any active quota window that model m draws on
// (either profile-wide with empty Models, or a model-specific pool) is spent.
func poolSpent(p Profile, m string, now float64) bool {
	_, spent := spentQuotaReset(p, m, now)
	return spent
}

// spentQuotaReset returns the latest reset among active windows m draws on
// that read spent (Used >= 1), and whether any such window exists.
func spentQuotaReset(p Profile, m string, now float64) (float64, bool) {
	found := false
	var best float64
	for _, w := range p.Windows {
		if !drawsOn(w, m) || w.ResetsAt <= now || w.Used < 1 {
			continue
		}
		if !found || w.ResetsAt > best {
			found, best = true, w.ResetsAt
		}
	}
	return best, found
}

func ceilingFit(o Option) int {
	ti := slices.Index(Tiers, o.Tier)
	ci := slices.Index(Tiers, o.Ceiling)
	if ti < 0 || ci < 0 {
		return len(Tiers)
	}
	if ci >= ti {
		return ci - ti
	}
	return len(Tiers) + (ti - ci)
}

func boolDiff(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return 1
	}
	return -1
}

// State is the read-only snapshot for one decision. The caller resolves
// profile aliases, health, quota, cache warmth and prices before ranking.
type State struct {
	Config Config
	Pin    Pin
	stats  banditStats
	prices map[string][2]float64
}

// Decide ranks eligible candidates without mutating the snapshot or reading
// the clock, filesystem or network. Option is also the CLI's ranked row.
func Decide(task Task, candidates []Option, state State) []Option {
	if !task.valid() {
		return nil
	}
	opts := slices.Clone(candidates)
	opts = slices.DeleteFunc(opts, func(o Option) bool {
		base, pool := state.Config.Profiles[o.Profile], state.Config.Profiles[o.RouterProfile()]
		return o.Profile == "" || o.Model == "" || base.Disabled || base.Reserved || pool.Disabled || pool.Reserved ||
			!modelRoutable(state.Config, base, pool, o.Model) || aboveTier(task, o.Model, o.Ceiling)
	})
	for i := range opts {
		o := &opts[i]
		if o.Class == "api" || !slices.Contains(ValidClasses, o.Class) {
			o.Class, o.Lambda = "api", 1
		}
	}
	state.Pin.score(state.Config, opts, task, state.stats, state.prices)
	return choose(opts, state.Config.Order)
}

// The quality prior can discount an underpowered candidate; it must not
// authorize a higher spend tier. Include native aliases and their full IDs.
func aboveTier(task Task, model, ceiling string) bool {
	if !IsTiered(task.Domain) || task.Tier == "top" {
		return false
	}
	if ceiling == "" {
		base := benchmarkBase(normModelKey(model))
		for _, word := range modelid.TierWords {
			if base == word || strings.HasPrefix(base, "claude-"+word+"-") {
				ceiling = bareTierWordCeiling(word)
				break
			}
		}
	}
	return slices.Index(Tiers, ceiling) > slices.Index(Tiers, task.Tier)
}

// Choose honors explicit order first. Within each bucket, use benchmark
// economics or break ties within tieBand of the minimum expected cost.
func Choose(opts []Option, order []string) []Option {
	return choose(slices.Clone(opts), order)
}

// Each comparison returns the first differing key and its user-facing reason.
// The winner's explanation uses the same comparison as the stable sort.
type difference struct {
	order  int
	reason string
}

func firstDifference(keys ...difference) difference {
	for _, k := range keys {
		if k.order != 0 {
			return k
		}
	}
	return difference{}
}

func costDiff(a, b float64) int {
	if math.Abs(a-b) > 1e-9 {
		return cmp.Compare(a, b)
	}
	return 0
}

func choose(out []Option, order []string) []Option {
	if len(out) == 0 {
		return out
	}
	benchmark := out[0].BenchmarkMetric != ""
	pos := func(o Option) int { return position(order, o.Model) }
	scored := !benchmark && slices.ContainsFunc(out, func(o Option) bool { return o.ExpectedCost > 0 })
	cost := func(o Option) float64 {
		if scored && o.ExpectedCost <= 0 {
			return math.Inf(1)
		}
		return o.ExpectedCost
	}
	// Only the lowest-cost band in each configured order bucket is a tie.
	minimum := make(map[int]float64)
	if !benchmark {
		for _, o := range out {
			p, c := pos(o), cost(o)
			if cur, ok := minimum[p]; !ok || c < cur {
				minimum[p] = c
			}
		}
	}
	inBand := func(o Option) bool {
		m := minimum[pos(o)]
		return !math.IsInf(cost(o), 1) && cost(o) <= m+tieBand(m)+1e-9
	}
	runway := func(o Option) float64 {
		if o.Runway >= 1 {
			return o.Runway
		}
		return 0
	}
	compare := func(a, b Option) difference {
		if d := pos(a) - pos(b); d != 0 {
			return difference{d, "configured order"}
		}
		if benchmark {
			ac, ap := economicOrder(a)
			bc, bp := economicOrder(b)
			if d := firstDifference(
				difference{ac - bc, "profile priority"}, difference{cmp.Compare(ap, bp), "quota pace"},
				difference{cmp.Compare(a.orderCost, b.orderCost), "lower cost"},
				difference{cmp.Compare(b.BenchmarkScore, a.BenchmarkScore), "higher score"},
				difference{boolDiff(a.Cold, b.Cold), "warm cache"},
			); d.order != 0 {
				return d
			}
		} else {
			ab, bb := inBand(a), inBand(b)
			if ab != bb {
				return difference{boolDiff(bb, ab), ""}
			}
			delta := costDiff(cost(a), cost(b))
			if !ab && delta != 0 {
				return difference{delta, ""}
			}
			if d := firstDifference(
				difference{boolDiff(a.QuotaUnknown, b.QuotaUnknown), "known quota"},
				difference{costDiff(runway(b), runway(a)), "runway"},
				difference{a.Rank - b.Rank, "rank"}, difference{boolDiff(a.Cold, b.Cold), "warm"},
				difference{delta, "cost"}, difference{cmp.Compare(a.Price, b.Price), "price"},
			); d.order != 0 {
				return d
			}
		}
		if d := ceilingFit(a) - ceilingFit(b); d != 0 {
			return difference{d, "ceiling"}
		}
		if d := effortRank(a.Model, a.Effort) - effortRank(b.Model, b.Effort); d != 0 {
			return difference{d, "effort"}
		}
		if d := cmp.Compare(b.exploration, a.exploration); !benchmark && d != 0 {
			return difference{d, "exploration"}
		}
		return difference{strings.Compare(a.RouterProfile()+"\x00"+a.Model, b.RouterProfile()+"\x00"+b.Model), "name"}
	}
	slices.SortStableFunc(out, func(a, b Option) int { return compare(a, b).order })
	why := "only eligible route"
	if len(out) > 1 {
		why = compare(out[0], out[1]).reason
	}
	if benchmark {
		if why == "effort" || why == "ceiling" {
			why += " fit"
		}
		out[0].Reason = why + " · " + out[0].Reason
	} else if len(out) > 1 && pos(out[0]) == pos(out[1]) && inBand(out[0]) && inBand(out[1]) {
		out[0].TieReason = "tie → " + why
	}
	return out
}

// Without a last-turn model, any home alias may be warm. A standalone
// dispatch has no home and therefore no cache to lose.
func markCold(home, homeModel string, opts []Option) {
	for i := range opts {
		opts[i].Cold = home != "" && !warmOn(home, homeModel, opts[i])
	}
}

func warmOn(home, homeModel string, o Option) bool {
	if o.Profile != home {
		return false
	}
	if homeModel != "" {
		return modelid.TrimWindowMarker(o.Model) == modelid.TrimWindowMarker(homeModel)
	}
	return aliasFor(home, modelid.TrimWindowMarker(o.Model)) != ""
}
