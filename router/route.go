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
	Name             string
	Class            string // free, subscription, budget, api
	Models           []string
	Windows          []Window
	Reserved         bool
	Enabled          bool
	UnavailableUntil float64
	// Antigravity identifies the provider independently of the quota reading
	// — carried beside the class, never as it: a configured api or free class
	// stays the routing class and only says quota is not being applied.
	// Served, Exemptions, Coverage and QuotaStale are what the last reading
	// reported: the unfiltered ids the profile served, the per-id exemptions
	// from local pacing, a coverage failure, and whether the reading (or the
	// snapshot holding it) is stale. They feed ModelPacing, never model
	// selection (#1250).
	Antigravity bool
	Served      []string
	Exemptions  map[string]string
	Coverage    string
	QuotaStale  bool
}

// Per-model Antigravity verdicts. An exempt or unknown model is never shown
// as a healthy zero slack: the first is the reader's explicit exemption from
// local pacing (which never claims the provider imposes no limit), the second
// has no usable reading to pace on.
const (
	QuotaPaced   = "paced"
	QuotaExempt  = "exempt"
	QuotaUnknown = "unknown"
)

// ModelPacing is the one answer `Options` and status share for one model of an
// Antigravity profile: paced, naming its applicable windows and the tightest
// slack across them; exempt, naming the reader's reason; or unknown. It
// consults only the windows the shared quota predicate accepted and the
// reader's own exemptions — a Claude window never paces a Gemini option, and
// no verdict is invented here (#1250). The zero value answers for every other
// profile: this is not how they are paced.
func ModelPacing(p Profile, model string, now float64) Pacing {
	if !p.Antigravity {
		return Pacing{}
	}
	m := Pacing{Stale: p.QuotaStale}
	if outsideQuotaInventory(p, model) {
		m.Status, m.Reason = QuotaUnknown, "model not in the quota reading’s served inventory"
		return m
	}
	var names []string
	for _, w := range p.Windows {
		if w.Length > 0 && slices.Contains(w.Models, model) && !slices.Contains(names, w.Name) {
			names = append(names, w.Name)
		}
	}
	if len(names) > 0 {
		m.Status, m.Windows, m.Slack = QuotaPaced, names, Slack(p, now, model)
		return m
	}
	if reason, ok := p.Exemptions[model]; ok {
		m.Status, m.Reason = QuotaExempt, reason
		return m
	}
	m.Status = QuotaUnknown
	switch {
	case p.Coverage != "":
		m.Reason = p.Coverage
	case len(p.Windows) == 0:
		m.Reason = "no quota reading"
	default:
		m.Reason = "no usable quota window names this model and the reader reported no exemption"
	}
	return m
}

// An explicit inventory bounds the reading. A legacy row without one can
// still pace the IDs it names in its windows.
func outsideQuotaInventory(p Profile, model string) bool {
	return p.Antigravity && model != "" && len(p.Served) > 0 && !slices.Contains(p.Served, model)
}

// Label is what the router knows of one served model.
type Label struct {
	Family   string  `json:"family"`
	Tier     string  `json:"tier"`
	Vision   *bool   `json:"vision,omitempty"`
	ImageGen bool    `json:"image_gen,omitempty"`
	Price    float64 `json:"-"` // blended $ per 1M tokens; +Inf when unknown
}

// Pacing is the per-model Antigravity verdict Options and status share.
type Pacing struct {
	Status  string   `json:"status"`            // paced, exempt or unknown
	Windows []string `json:"windows,omitempty"` // window labels pacing the model
	Reason  string   `json:"reason,omitempty"`  // the reader's exemption, or why nothing paces
	Stale   bool     `json:"stale,omitempty"`
	Slack   float64  `json:"slack"`
}

type Option struct {
	Profile      string  `json:"profile"`
	Model        string  `json:"model"`
	Effort       string  `json:"effort"`
	Class        string  `json:"class"`
	Family       string  `json:"family"`
	Tier         string  `json:"tier"`
	Slack        float64 `json:"slack"`
	Rank         int     `json:"rank"`
	QuotaUnknown bool    `json:"quota_unknown"`
	// QuotaStatus, QuotaWindows and QuotaReason carry the per-model Antigravity
	// verdict on eligible options (#1250); they stay empty for every other
	// provider, whose windows pace the whole profile as they always have.
	QuotaStatus  string   `json:"quota_status,omitempty"`
	QuotaWindows []string `json:"quota_windows,omitempty"`
	QuotaReason  string   `json:"quota_reason,omitempty"`
	QuotaStale   bool     `json:"quota_stale,omitempty"`
	Price        float64  `json:"-"`
	// Cold is a route that shares no prompt cache with the caller: another
	// profile, or a model its profile does not run as one of Claude Code's
	// aliases. Its first request writes the whole prefix to a cache that
	// account and model have never seen.
	Cold bool `json:"cold,omitempty"`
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
}

func drawsOn(w Window, model string) bool {
	return model == "" || len(w.Models) == 0 || slices.Contains(w.Models, model)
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
		}
		if pin.Profile != "" && p.Name != pin.Profile {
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
			reason := ""
			switch {
			case !ok || l.Family == "" || Efforts[l.Tier] == "":
				reason = "no family/tier label"
			case l.Tier != t.Tier && !chosen && !pin.AnyTier:
				reason = "not " + t.Tier + " tier"
			case (t.Kind == "search" || t.Kind == "x" || t.Kind == "image_gen") && !slices.Contains(capable, l.Family):
				reason = "no " + t.Kind + " capability in config"
			case t.Kind == "image_gen" && !l.ImageGen && !imageWord.MatchString(m):
				reason = "cannot generate images"
			case t.Kind == "vision" && !visionCapable(m, l):
				reason = "cannot read images"
			// Mechanical work wants the cheapest families, which many profiles
			// do not serve at all: its order ranks a top pick, never empties it.
			case t.Tier == "top" && t.Kind != "mechanical" && !pin.AnyTier && len(order) > 0 && !slices.Contains(order[:min(2, len(order))], l.Family):
				reason = "outside the kind's top two families"
			case poolSpent(p, m, now):
				reason = "its quota pool is used up"
			}
			if reason != "" {
				dropped = append(dropped, p.Name+"/"+m+": "+reason)
				continue
			}
			// One model per family, the newest.
			key := l.Family
			if pin.AnyTier { // the shadow pool weighs every usable model, each version its own
				key += "/" + m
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
			o := Option{Profile: p.Name, Model: m, Effort: Efforts[t.Tier], Class: p.Class,
				Family: f, Tier: t.Tier, Slack: Slack(p, now, m), Rank: rank,
				QuotaUnknown: len(p.Windows) == 0, Price: price}
			// An Antigravity option's unknown-ness is its own: a Claude
			// window on the profile says nothing about this Gemini id.
			if p.Antigravity && (p.Class == "subscription" || p.Class == "budget") {
				mq := ModelPacing(p, m, now)
				o.QuotaStatus, o.QuotaWindows, o.QuotaReason = mq.Status, mq.Windows, mq.Reason
				o.QuotaUnknown, o.QuotaStale = mq.Status != QuotaPaced, mq.Stale
				o.Slack = mq.Slack
			}
			out = append(out, o)
		}
	}
	return out, dropped, nil
}

func preferred(m string, order []string) bool { return slices.Contains(order, m) }

func poolSpent(p Profile, m string, now float64) bool {
	if outsideQuotaInventory(p, m) {
		return false
	}
	for _, w := range p.Windows {
		if len(w.Models) > 0 && slices.Contains(w.Models, m) && w.Used >= 1 && w.ResetsAt > now {
			return true
		}
	}
	return false
}

// classRank: free first (it costs nothing), then perishable quota behind pace,
// ahead of pace, then paid API.
func classRank(o Option) int {
	if o.Class == "free" {
		return 0
	}
	// A subscription without a reading counts as behind pace: the vendor's refusal marks it unavailable.
	behind := o.Slack > 0 || o.QuotaUnknown
	// A monthly budget expires like a subscription window once its spend is read.
	perishable := o.Class == "subscription" || o.Class == "budget" && !o.QuotaUnknown
	switch {
	case perishable && behind:
		return 1
	case perishable:
		return 2
	}
	return 3
}

// Choose sorts the options: the user's order first, then class, largest slack,
// cheapest, preference rank. The first one is the pick. Between two free
// options the kind's preference comes before list price: a free model costs
// nothing, so its list price must not override the kind's family.
func Choose(opts []Option, order []string) []Option {
	out := slices.Clone(opts)
	pos := func(m string) int {
		if i := slices.Index(order, m); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(out, func(a, b Option) int {
		for _, d := range []float64{
			float64(pos(a.Model) - pos(b.Model)),
			float64(classRank(a) - classRank(b)),
			b.Slack - a.Slack,
			freeRank(a, b),
			cmpInf(effPrice(a), effPrice(b)),
			float64(a.Rank - b.Rank),
		} {
			if d != 0 {
				return sign(d)
			}
		}
		return strings.Compare(a.Profile+"\x00"+a.Model, b.Profile+"\x00"+b.Model)
	})
	return out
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
