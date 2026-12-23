// Package router is ccmorph's optional subagent router, off by default
// (`ccmorph router on`). It spreads subagent work across the user's
// subscription quotas, then matches the task's domain and tier to a served model.
// docs/ARCHITECTURE.md#subagent-router is its rulebook.
package router

import (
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

// constrainEfforts returns a model's accepted effort levels in ladder order, or
// nil when it accepts every level (or no usable restriction is listed). A
// thinking-only model, for example, accepts low/high/max but not medium.
func constrainEfforts(efforts []string) []string {
	want := make(map[string]bool, len(efforts))
	for _, e := range efforts {
		want[strings.ToLower(strings.TrimSpace(e))] = true
	}
	var out []string
	for _, e := range profile.Efforts {
		if want[e] {
			out = append(out, e)
		}
	}
	if len(out) == 0 || len(out) == len(profile.Efforts) {
		return nil
	}
	return out
}

// nearestEffort returns want when it is accepted, otherwise the accepted level
// nearest want on the effort ladder, using effortRank's tie-break.
func nearestEffort(want string, efforts []string) string {
	allowed := constrainEfforts(efforts)
	if len(allowed) == 0 || slices.Contains(allowed, want) {
		return want
	}
	wi := slices.Index(profile.Efforts, want)
	if wi < 0 {
		return allowed[0]
	}
	top := slices.Index(profile.Efforts, Efforts["top"])
	best, bestScore := allowed[0], math.MaxInt
	for _, e := range allowed {
		bi := slices.Index(profile.Efforts, e)
		if bi < 0 {
			continue
		}
		dist := bi - wi
		if dist < 0 {
			dist = -dist
		}
		tie := 0
		if wi >= top {
			if bi < wi {
				tie = 1
			}
		} else if bi > wi {
			tie = 1
		}
		if score := dist*2 + tie; score < bestScore {
			bestScore, best = score, e
		}
	}
	return best
}

// effortUse matches a provider naming the effort levels it accepts, e.g.
// "please use low, high, or max" from a thinking-only model rejection.
var (
	effortLevel = `(?:low|medium|high|xhigh|max)`
	effortUse   = regexp.MustCompile(`(?i)(?:please use(?:\s+(?:only|one\s+of))?|use(?:\s+(?:only|one\s+of))?|must be(?:\s+one\s+of)?|(?:supported|allowed)\s+efforts?(?:\s+levels?)?(?:\s+are)?|accepts?(?:\s+only)?)\s*[:=]?\s*(` + effortLevel + `(?:(?:\s*(?:,|/|\bor\b|\band\b))+\s*` + effortLevel + `)*)`)
	effortWord  = regexp.MustCompile(`(?i)\b(?:low|medium|high|xhigh|max)\b`)
)

func parseEffortRejection(text string) ([]string, bool) {
	m := effortUse.FindStringSubmatch(text)
	if m == nil {
		return nil, false
	}
	allowed := constrainEfforts(effortWord.FindAllString(strings.ToLower(m[1]), -1))
	return allowed, len(allowed) > 0
}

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
	UnavailableUntil float64
	QuotaReadAt      float64
}

// ConfName returns the underlying ccmorph .conf profile name.
func (p Profile) ConfName() string {
	if p.Conf != "" {
		return p.Conf
	}
	return p.Name
}

// Label is what the router knows of one served model. Tier is the model's
// Day-0 capability ceiling (hardest task tier it handles reliably), used as a
// prior on q rather than a hard filter. Source names where Tier came from
// ("config", "alias", "decider", "classifier"); cached labels without Source
// are treated as misses and re-judged once.
type Label struct {
	Family   string   `json:"family"`
	Tier     string   `json:"tier"`
	Source   string   `json:"source,omitempty"`
	Vision   *bool    `json:"vision,omitempty"`
	ImageGen bool     `json:"image_gen,omitempty"`
	Efforts  []string `json:"efforts,omitempty"`
	Price    float64  `json:"-"` // blended $ per 1M tokens; +Inf when unknown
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
func (o Option) RouterProfile() string {
	if o.Pool != "" {
		return o.Pool
	}
	return o.Profile
}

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

// runwayOf computes the tightest active window's runway R = (1-used)/(1-elapsed)
// and largest quota price lambda = clamp(1-R, 0, 1) over every active window on
// p that model draws on. Returns (0, 0, "", false) when no active window covers
// model.
func runwayOf(p Profile, now float64, model string) (runway, lambda float64, winName string, known bool) {
	bestR := math.Inf(1)
	for _, w := range p.Windows {
		if !drawsOn(w, model) || w.Length <= 0 || w.ResetsAt <= now {
			continue
		}
		elapsed := math.Max(0, math.Min(1, 1-(w.ResetsAt-now)/w.Length))
		remTime := 1 - elapsed
		remQuota := math.Max(0, 1-w.Used)
		var r float64
		if remTime <= 1e-6 {
			if remQuota > 0 {
				r = maxRunway
			} else {
				r = 0
			}
		} else {
			r = math.Min(maxRunway, remQuota/remTime)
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

// quotaPrice returns (runway, lambda, winName, quotaUnknown) for profile p and
// model according to p.Class:
//   - free: lambda = 0, runway = 0 (known, non-expiring)
//   - api: lambda = 1, runway = 0 (known, pays list price)
//   - subscription/budget: runway R and lambda = clamp(1-R, 0, 1) from active
//     covering windows; with no reading, subscription has lambda = 0 (flat-rate
//     plan) while budget has lambda = 1 (still billed per token), both with
//     quotaUnknown = true so known readings win ties.
func quotaPrice(p Profile, now float64, model string) (runway, lambda float64, winName string, unknown bool) {
	switch p.Class {
	case "free":
		return 0, 0, "", false
	case "api":
		return 0, 1, "", false
	default:
		r, lam, name, known := runwayOf(p, now, model)
		if !known {
			if p.Class == "budget" {
				return 0, 1, "", true
			}
			return 0, 0, "", true
		}
		return r, lam, name, false
	}
}

// Slack is elapsed minus used, in percentage points, for the tightest active
// window the model draws on; 0 without a reading.
func Slack(p Profile, now float64, model string) float64 {
	best, any := math.Inf(1), false
	for _, w := range p.Windows {
		if !drawsOn(w, model) || w.Length <= 0 || w.ResetsAt <= now {
			continue
		}
		elapsed := math.Max(0, math.Min(1, 1-(w.ResetsAt-now)/w.Length))
		best, any = math.Min(best, elapsed-w.Used), true
	}
	if !any {
		return 0
	}
	return 100 * best
}

func visionCapable(l Label) bool {
	return l.Vision == nil || *l.Vision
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
	for i := 0; i < len(na) && i < len(nb); i++ {
		x, _ := strconv.Atoi(na[i])
		y, _ := strconv.Atoi(nb[i])
		if x != y {
			return x > y
		}
	}
	if len(na) != len(nb) {
		return len(na) > len(nb)
	}
	return a > b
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
	trimmed := modelid.TrimWindowMarker(m)
	base, ok := util.StripAgyEffortSuffix(trimmed)
	if !ok || len(trimmed) <= len(base)+1 {
		return ""
	}
	return strings.ToLower(trimmed[len(base)+1:])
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
	dist := bi - wi
	if dist < 0 {
		dist = -dist
	}
	// Tie-break equal distance: prefer higher effort for top-tier+ targets, lower otherwise.
	tie := 0
	if wi >= slices.Index(profile.Efforts, Efforts["top"]) {
		if bi < wi {
			tie = 1
		}
	} else if bi > wi {
		tie = 1
	}
	return 2 + dist*2 + tie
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
	if !slices.Contains(Domains, t.Domain) || (IsTiered(t.Domain) && Efforts[t.Tier] == "") || (!IsTiered(t.Domain) && t.Tier != "") {
		return nil, nil, fmt.Errorf("task needs a valid domain and tier")
	}
	order := domains[t.Domain]
	wantEffort := defaultEffort(t)
	if pin.Effort != "" {
		wantEffort = pin.Effort
	}
	var out []Option
	var dropped []string
	for _, p := range profiles {
		switch {
		case p.Reserved:
			dropped = append(dropped, p.Name+": reserved")
			continue
		case !p.Enabled:
			dropped = append(dropped, p.Name+": disabled")
			continue
		case p.UnavailableUntil > now:
			dropped = append(dropped, p.Name+": unavailable")
			continue
		case budgetSpent(p, now):
			dropped = append(dropped, p.Name+": monthly budget cap reached")
			continue
		}
		if pin.Profile != "" && p.Name != pin.Profile && p.ConfName() != pin.Profile {
			continue
		}
		type pick struct{ model, family string }
		newest := map[string]pick{}
		var lines []string
		for _, m := range p.Models {
			if pin.Model != "" && m != pin.Model || pin.Only != nil && !slices.Contains(pin.Only, m) {
				continue
			}
			if unavailableUntil(p.Name+"/"+m) > now {
				dropped = append(dropped, p.Name+"/"+m+": cooling down")
				continue
			}
			l, ok := labels(p.Name, m)
			reason := ""
			switch {
			case pin.floor == nil && (!ok || l.Family == "" || (l.Tier != "" && Efforts[l.Tier] == "")):
				reason = "no family label"
			case t.Domain == "search" && !slices.Contains(order, l.Family):
				reason = "no search capability in config"
			case l.ImageGen:
				reason = "image generation model only"
			case t.Domain == "vision" && pin.floor == nil && !visionCapable(l):
				reason = "cannot read images"
			case poolSpent(p, m, now):
				reason = "its quota pool is used up"
			}
			if reason != "" {
				dropped = append(dropped, p.Name+"/"+m+": "+reason)
				continue
			}
			// One model per line, the newest/matching effort (or earliest in pin.Order).
			// Under a floor every release competes on its own score and cost.
			if pin.floor != nil {
				lines = append(lines, m)
				newest[m] = pick{m, l.Family}
				continue
			}
			key := lineOf(m)
			prev, seen := newest[key]
			// The user's order outranks a newer version of the same line:
			// when both are ordered, the earlier entry wins; version/effort
			// only decides between two the order says nothing about.
			mPref, pPref := preferred(m, pin.Order), preferred(prev.model, pin.Order)
			better := !seen || mPref && !pPref ||
				mPref && pPref && slices.Index(pin.Order, m) < slices.Index(pin.Order, prev.model) ||
				!mPref && !pPref && betterVariant(m, prev.model, wantEffort)
			if !better {
				dropped = append(dropped, p.Name+"/"+m+": older served model")
				continue
			}
			if seen {
				dropped = append(dropped, p.Name+"/"+prev.model+": older served model")
			} else {
				lines = append(lines, key)
			}
			newest[key] = pick{m, l.Family}
		}
		for _, k := range lines {
			m, f := newest[k].model, newest[k].family
			l, _ := labels(p.Name, m)
			rank := slices.Index(order, f) + 1
			if rank == 0 {
				rank = len(order) + 1
			}
			price := l.Price
			if price == 0 || math.IsNaN(price) {
				price = math.Inf(1)
			}
			pool := ""
			if p.Conf != "" && p.Name != p.Conf {
				pool = p.Name
			}
			runway, lambda, winName, unknown := quotaPrice(p, now, m)
			effort := wantEffort
			if allowed := constrainEfforts(l.Efforts); len(allowed) > 0 && !slices.Contains(allowed, wantEffort) {
				if pin.Effort != "" {
					dropped = append(dropped, p.Name+"/"+m+": does not accept effort "+wantEffort)
					continue
				}
				effort = nearestEffort(wantEffort, allowed)
			}
			o := Option{
				Profile: p.ConfName(), Pool: pool, Model: m, Effort: effort, Class: p.Class,
				Family: f, Tier: t.Tier, Ceiling: l.Tier, Runway: runway, RunwayWindow: winName,
				Lambda: lambda, Rank: rank, QuotaUnknown: unknown, Price: price,
			}
			if pin.floor != nil {
				if reason := pin.floor.qualify(&o); reason != "" {
					dropped = append(dropped, p.Name+"/"+m+": "+reason)
					continue
				}
			}
			out = append(out, o)
		}
	}
	return out, dropped, nil
}

func preferred(m string, order []string) bool { return slices.Contains(order, m) }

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
	for _, w := range p.Windows {
		if drawsOn(w, m) && w.Used >= 1 && w.ResetsAt > now {
			return true
		}
	}
	return false
}

// quotaResetUntil picks the backoff deadline for a subscription quota refusal
// on model m: the latest reset among spent active windows m draws on; if the
// cached reading lagged behind the live 429 and none reads >= 1 yet, the most-
// used active window m draws on (tie-broken by soonest reset); else 5h.
func quotaResetUntil(p Profile, m string, now float64) float64 {
	spentFound := false
	var bestSpent float64
	bestUsed := -1.0
	bestUsedReset := math.Inf(1)
	for _, w := range p.Windows {
		if !drawsOn(w, m) || w.ResetsAt <= now {
			continue
		}
		if w.Used >= 1 {
			if !spentFound || w.ResetsAt > bestSpent {
				spentFound, bestSpent = true, w.ResetsAt
			}
		} else if w.Used > bestUsed || (w.Used == bestUsed && w.ResetsAt < bestUsedReset) {
			bestUsed, bestUsedReset = w.Used, w.ResetsAt
		}
	}
	if spentFound {
		return bestSpent
	}
	if bestUsed >= 0 {
		return bestUsedReset
	}
	return now + windowLength["5h"]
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

// Choose applies benchmark economics when a ruler is active. Otherwise:
//  1. Explicit user model order (router.json "order").
//  2. Expected cost per passed task, with options within tieBand(minCost)
//     (max($0.01, 5% of bucket minimum)) forming a winning tie band.
//  3. Inside the tie band (and to break equal costs outside it): known quota
//     before unknown, largest behind-pace runway R >= 1 (spreading work across
//     expiring subscriptions ahead of non-expiring free gateways without
//     letting overburned plans outrank free), best family rank, warm cache
//     before cold, lower exact cost, then name.
func Choose(opts []Option, order []string) []Option {
	out := slices.Clone(opts)
	if len(out) == 0 {
		return out
	}
	pos := func(m string) int {
		if i := slices.Index(order, m); i >= 0 {
			return i
		}
		return len(order)
	}
	if out[0].BenchmarkMetric != "" {
		chooseBenchmark(out, pos)
		return out
	}
	anyScored := false
	for _, o := range out {
		if o.ExpectedCost > 0 {
			anyScored = true
			break
		}
	}
	effCost := func(o Option) float64 {
		if anyScored && o.ExpectedCost <= 0 {
			return math.Inf(1)
		}
		return o.ExpectedCost
	}
	minCostByPos := map[int]float64{}
	for _, o := range out {
		p, c := pos(o.Model), effCost(o)
		if cur, ok := minCostByPos[p]; !ok || c < cur {
			minCostByPos[p] = c
		}
	}
	inBand := func(o Option) bool {
		c := effCost(o)
		if math.IsInf(c, 1) {
			return false
		}
		minCost := minCostByPos[pos(o.Model)]
		return c <= minCost+tieBand(minCost)+1e-9
	}
	boolDiff := func(a, b bool) int {
		if a == b {
			return 0
		}
		if a {
			return 1
		}
		return -1
	}
	burnRunway := func(o Option) float64 {
		if o.Runway >= 1 {
			return o.Runway
		}
		return 0
	}
	// ceilingFit prefers the smallest sufficient capability ceiling on a tie
	// (e.g. sonnet over opus for a mid task on the same behind-pace plan) so
	// alphabetical name order never hands mid/small work to an oversized model.
	tieCompare := func(a, b Option) (int, string) {
		if d := boolDiff(a.QuotaUnknown, b.QuotaUnknown); d != 0 {
			return d, "tie → known quota"
		}
		if d := burnRunway(b) - burnRunway(a); math.Abs(d) > 1e-9 {
			return sign(d), "tie → runway"
		}
		if d := a.Rank - b.Rank; d != 0 {
			return sign(float64(d)), "tie → rank"
		}
		if d := boolDiff(a.Cold, b.Cold); d != 0 {
			return d, "tie → warm"
		}
		if d := effCost(a) - effCost(b); math.Abs(d) > 1e-9 {
			return sign(d), "tie → cost"
		}
		if d := cmpInf(a.Price, b.Price); math.Abs(d) > 1e-9 {
			return sign(d), "tie → price"
		}
		if d := ceilingFit(a) - ceilingFit(b); d != 0 {
			return sign(float64(d)), "tie → ceiling"
		}
		if d := effortRank(a.Model, a.Effort) - effortRank(b.Model, b.Effort); d != 0 {
			return sign(float64(d)), "tie → effort"
		}
		return strings.Compare(a.RouterProfile()+"\x00"+a.Model, b.RouterProfile()+"\x00"+b.Model), "tie → name"
	}
	slices.SortStableFunc(out, func(a, b Option) int {
		if d := pos(a.Model) - pos(b.Model); d != 0 {
			return sign(float64(d))
		}
		aBand, bBand := inBand(a), inBand(b)
		if aBand != bBand {
			if aBand {
				return -1
			}
			return 1
		}
		if aBand {
			d, _ := tieCompare(a, b)
			return d
		}
		if d := effCost(a) - effCost(b); math.Abs(d) > 1e-9 {
			return sign(d)
		}
		d, _ := tieCompare(a, b)
		return d
	})
	// Annotate why the winning option beat its runner-up when both sat in the
	// tie band so --explain and status surface the exact fairness rule.
	if len(out) >= 2 && pos(out[0].Model) == pos(out[1].Model) && inBand(out[0]) && inBand(out[1]) {
		if _, reason := tieCompare(out[0], out[1]); reason != "" {
			out[0].TieReason = reason
		}
	}
	return out
}

// markCold marks the options that share no prompt cache with the caller: only
// the model the session's last turn ran, on the session's own profile, is
// warm. With no reading of that model, the profile's own aliases stand in, as
// every one of them may be the session's. A caller with no Home marks nothing:
// a separate run has no cache to miss.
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

func cmpInf(a, b float64) float64 {
	if a == b {
		return 0
	}
	if a < b {
		return -1
	}
	return 1
}

func sign(d float64) int {
	if d < 0 {
		return -1
	}
	return 1
}
