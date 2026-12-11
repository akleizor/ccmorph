// Package router is ccmorph's optional subagent router, off by default
// (`ccmorph router on`). It spreads subagent work across the user's
// subscription quotas, then matches the task's kind and tier to a served model.
// docs/ARCHITECTURE.md#subagent-router is its rulebook.
package router

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util/modelid"
)

var Kinds = []string{"writing", "search", "x", "mechanical", "code", "design", "image_gen", "vision"}

// Tiers in order, each with the effort it runs at.
var Tiers = []string{"small", "mid", "top"}
var Efforts = map[string]string{"small": "low", "mid": "medium", "top": "high"}

type Task struct {
	Kind   string `json:"kind"`
	Tier   string `json:"tier"`
	Source string `json:"source"`
	// Lang is "zh" for writing whose text is Chinese; its families then come
	// from the writing_zh order.
	Lang string `json:"lang,omitempty"`
}

// familyOrder is the kind's family preference: Chinese writing takes
// writing_zh when one is set, every other task its kind's own order.
func familyOrder(kinds map[string][]string, kind, lang string) []string {
	if zh := kinds["writing_zh"]; kind == "writing" && lang == "zh" && len(zh) > 0 {
		return zh
	}
	return kinds[kind]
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

// Label is what the router knows of one served model.
type Label struct {
	Family   string  `json:"family"`
	Tier     string  `json:"tier"`
	Vision   *bool   `json:"vision,omitempty"`
	ImageGen bool    `json:"image_gen,omitempty"`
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
	Slack        float64 `json:"slack"`
	Rank         int     `json:"rank"`
	QuotaUnknown bool    `json:"quota_unknown"`
	Price        float64 `json:"-"`
	// Cold is a route that shares no prompt cache with the caller: another
	// profile, or a model its profile does not run as one of Claude Code's
	// aliases. Its first request writes the whole prefix to a cache that
	// account and model have never seen.
	Cold bool `json:"cold,omitempty"`
	// Empirical scoring populated by scoreOptions before Choose (zero when unscored).
	PassRate     float64 `json:"pass_rate,omitempty"`
	ExpectedCost float64 `json:"expected_cost,omitempty"`
	Observations float64 `json:"observations,omitempty"`
	rankScore    float64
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
	Profile, Model, Effort string
	Only                   []string
	Order                  []string
	// AnyTier keeps every usable model whatever its tier or family rank: the
	// shadow picker's pool. Usability (disabled, quota, modality) still filters.
	AnyTier bool
	// CanDownshift, when set, admits a model one tier below the task's tier
	// once the ledger proves it passes the task's kind and tier reliably.
	CanDownshift func(model, family string) bool
}

func drawsOn(w Window, model string) bool {
	return model == "" || len(w.Models) == 0 || slices.Contains(w.Models, model)
}

// slackOf returns the tightest active window's elapsed-minus-used share (in
// percentage points) for model and whether at least one active window covers
// model. One scan answers both Slack and QuotaUnknown.
func slackOf(p Profile, now float64, model string) (float64, bool) {
	best, any := math.Inf(1), false
	for _, w := range p.Windows {
		if !drawsOn(w, model) || w.Length <= 0 || w.ResetsAt <= now {
			continue
		}
		elapsed := math.Max(0, math.Min(1, 1-(w.ResetsAt-now)/w.Length))
		best, any = math.Min(best, elapsed-w.Used), true
	}
	if !any {
		return 0, false
	}
	return 100 * best, true
}

// Slack is elapsed minus used, in percentage points, for the tightest active
// window the model draws on; 0 without a reading.
func Slack(p Profile, now float64, model string) float64 {
	s, _ := slackOf(p, now, model)
	return s
}

var visionWord = regexp.MustCompile(`(?:^|[-_/])(?:vl|vision)(?:$|[-_/])`)

func visionCapable(model string, l Label) bool {
	if l.Vision != nil {
		return *l.Vision
	}
	switch l.Family {
	case "claude", "gpt", "gemini", "gemini-flash":
		return true
	}
	return visionWord.MatchString(strings.ToLower(model))
}

var imageWord = regexp.MustCompile(`(?i)image|dall-e|imagen`)

// Capped stops a kind whose quality does not grow with model size at its tier.
func Capped(t Task, caps map[string]string) Task {
	c, ok := caps[t.Kind]
	if ok && slices.Index(Tiers, c) >= 0 && slices.Index(Tiers, t.Tier) > slices.Index(Tiers, c) {
		t.Tier = c
	}
	return t
}

var digits = regexp.MustCompile(`\d+`)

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

// Options is one newest served model per family on each eligible profile, with
// the reason every other model was dropped.
func Options(t Task, profiles []Profile, labels func(profile, model string) (Label, bool),
	kinds map[string][]string, now float64, pin Pin) ([]Option, []string, error) {
	if !slices.Contains(Kinds, t.Kind) || Efforts[t.Tier] == "" {
		return nil, nil, fmt.Errorf("task needs a valid kind and tier")
	}
	order := familyOrder(kinds, t.Kind, t.Lang)
	capable := order
	if len(capable) == 0 && t.Kind == "x" {
		capable = []string{"grok"}
	}
	chosen := pin.Only != nil || pin.Model != ""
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
		var families []string
		for _, m := range p.Models {
			if pin.Model != "" && m != pin.Model || pin.Only != nil && !slices.Contains(pin.Only, m) {
				continue
			}
			l, ok := labels(p.Name, m)
			downshifted := ok && l.Family != "" && Efforts[l.Tier] != "" && !chosen && !pin.AnyTier &&
				pin.CanDownshift != nil && slices.Index(Tiers, l.Tier) == slices.Index(Tiers, t.Tier)-1 &&
				pin.CanDownshift(m, l.Family)
			reason := ""
			switch {
			case !ok || l.Family == "" || Efforts[l.Tier] == "":
				reason = "no family/tier label"
			case l.Tier != t.Tier && !chosen && !pin.AnyTier && !downshifted:
				reason = "not " + t.Tier + " tier"
			case (t.Kind == "search" || t.Kind == "x" || t.Kind == "image_gen") && !slices.Contains(capable, l.Family):
				reason = "no " + t.Kind + " capability in config"
			case t.Kind == "image_gen" && !l.ImageGen && !imageWord.MatchString(m):
				reason = "cannot generate images"
			case t.Kind == "vision" && !visionCapable(m, l):
				reason = "cannot read images"
			// Mechanical work wants the cheapest families, which many profiles
			// do not serve at all: its order ranks a top pick, never empties it.
			case t.Tier == "top" && t.Kind != "mechanical" && !pin.AnyTier && !downshifted && len(order) > 0 && !slices.Contains(order[:min(2, len(order))], l.Family):
				reason = "outside the kind's top two families"
			case poolSpent(p, m, now):
				reason = "its quota pool is used up"
			}
			if reason != "" {
				dropped = append(dropped, p.Name+"/"+m+": "+reason)
				continue
			}
			// One model per family, the newest. A verified downshift keeps its
			// own key so it competes beside the native-tier model rather than
			// evicting it.
			key := l.Family
			if pin.AnyTier { // the shadow pool weighs every usable model, each version its own
				key += "/" + m
			} else if downshifted {
				key += "/" + l.Tier
			}
			prev, seen := newest[key]
			// The user's order outranks a newer version of the same family:
			// when both are ordered, the earlier entry wins; a newer model
			// only decides between two the order says nothing about.
			mPref, pPref := preferred(m, pin.Order), preferred(prev.model, pin.Order)
			better := !seen || mPref && !pPref ||
				mPref && pPref && slices.Index(pin.Order, m) < slices.Index(pin.Order, prev.model) ||
				!mPref && !pPref && newer(m, prev.model)
			if !better {
				dropped = append(dropped, p.Name+"/"+m+": older served model")
				continue
			}
			if seen {
				dropped = append(dropped, p.Name+"/"+prev.model+": older served model")
			} else {
				families = append(families, key)
			}
			newest[key] = pick{m, l.Family}
		}
		for _, k := range families {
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
			effort := Efforts[t.Tier]
			if pin.Effort != "" {
				effort = pin.Effort
			}
			slack, known := slackOf(p, now, m)
			out = append(out, Option{Profile: p.ConfName(), Pool: pool, Model: m, Effort: effort, Class: p.Class,
				Family: f, Tier: t.Tier, Slack: slack, Rank: rank,
				QuotaUnknown: !known, Price: price})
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

// classRank: zero-marginal-cost options first (perishable quota behind pace
// with positive slack so expiring quota is used, alongside free gateways),
// then unread subscriptions, then perishable quota at or ahead of pace, then
// paid API.
func classRank(o Option) int {
	p := isPerishable(o)
	switch {
	case o.Class == "free", p && !o.QuotaUnknown && o.Slack > 0:
		return 0
	case p && o.QuotaUnknown:
		return 1
	case p:
		return 2
	}
	return 3
}

// Choose sorts the options: the user's explicit model order first, then
// empirical expected cost per passed task (when scoreOptions populated it),
// else class, largest slack, warm-cache preference, kind rank and effective
// price. The first option is the pick.
func Choose(opts []Option, order []string) []Option {
	out := slices.Clone(opts)
	pos := func(m string) int {
		if i := slices.Index(order, m); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(out, func(a, b Option) int {
		if d := pos(a.Model) - pos(b.Model); d != 0 {
			return sign(float64(d))
		}
		if a.ExpectedCost > 0 && b.ExpectedCost > 0 {
			if d := a.rankScore - b.rankScore; math.Abs(d) > 1e-9 {
				return sign(d)
			}
			for _, d := range []float64{
				float64(a.Rank - b.Rank),
				b.Slack - a.Slack,
				warmRank(a, b),
				cmpInf(effPrice(a), effPrice(b)),
			} {
				if d != 0 {
					return sign(d)
				}
			}
			return strings.Compare(a.RouterProfile()+"\x00"+a.Model, b.RouterProfile()+"\x00"+b.Model)
		}
		for _, d := range []float64{
			float64(classRank(a) - classRank(b)),
			b.Slack - a.Slack,
			warmRank(a, b),
			freeRank(a, b),
			cmpInf(effPrice(a), effPrice(b)),
			float64(a.Rank - b.Rank),
		} {
			if d != 0 {
				return sign(d)
			}
		}
		return strings.Compare(a.RouterProfile()+"\x00"+a.Model, b.RouterProfile()+"\x00"+b.Model)
	})
	return out
}

// warmRank prefers a warm prompt-cache route over a cold one when both options
// sit in the same zero-cash class (free or subscription); paid APIs already
// price the prefix write through effPrice.
func warmRank(a, b Option) float64 {
	if !isZeroCashClass(a) || !isZeroCashClass(b) || a.Cold == b.Cold {
		return 0
	}
	if a.Cold {
		return 1
	}
	return -1
}

// freeRank orders two free options by the kind's preference and leaves any
// other pair to price.
func freeRank(a, b Option) float64 {
	if a.Class != "free" || b.Class != "free" {
		return 0
	}
	return float64(a.Rank - b.Rank)
}

// effPrice is the price a pick compares at: its list price, plus the prefix
// write when the route is cold. In the same per-million terms as Price.
func effPrice(o Option) float64 {
	if !o.Cold || callMoney(o) == 0 { // free and subscription spend no money on a write
		return o.Price
	}
	return o.Price * (1 + coldWrite)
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
