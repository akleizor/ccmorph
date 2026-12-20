package router

import (
	"cmp"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/shim"
)

type BenchmarkSnapshot struct {
	FetchedAt string           `json:"fetchedAt"`
	Models    []BenchmarkEntry `json:"models"`
}
type BenchmarkVariant struct {
	Effort      string   `json:"effort"`
	Intel       *float64 `json:"intel"`
	Eng         *float64 `json:"eng"`
	CostPerTask *float64 `json:"costPerTask"`
}
type BenchmarkEntry struct {
	ID          string             `json:"id"`
	Eng         *float64           `json:"eng"`
	Intel       *float64           `json:"intel"`
	WritingElo  *float64           `json:"writingElo"`
	ChineseElo  *float64           `json:"chineseElo"`
	VisionElo   *float64           `json:"visionElo"`
	WebdevElo   *float64           `json:"webdevElo"`
	SearchElo   *float64           `json:"searchElo"`
	PriceIn     *float64           `json:"priceIn"`
	PriceOut    *float64           `json:"priceOut"`
	CostPerTask *float64           `json:"costPerTask"`
	Variants    []BenchmarkVariant `json:"variants"`
}

func benchmarkBase(id string) string {
	return strings.ToLower(canonicalQualityModel(id[strings.LastIndexByte(id, '/')+1:]))
}

func benchmarkID(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, benchmarkBase(id))
}

func benchmarkMetric(t Task) string {
	switch t.Kind {
	case "code":
		return "eng"
	case "mechanical":
		return "intel"
	case "writing":
		if t.Lang == "zh" {
			return "chineseElo"
		}
		return "writingElo"
	case "vision":
		return "visionElo"
	case "design":
		return "webdevElo"
	case "search":
		return "searchElo"
	}
	return ""
}

func (e BenchmarkEntry) populated() int {
	n := 0
	for _, v := range []*float64{e.Eng, e.Intel, e.WritingElo, e.ChineseElo, e.VisionElo, e.WebdevElo, e.SearchElo} {
		if v != nil {
			n++
		}
	}
	for _, v := range e.Variants {
		if v.Eng != nil {
			n++
		}
		if v.Intel != nil {
			n++
		}
	}
	return n
}

func (e BenchmarkEntry) lookup(metric, effort string) (score, cost *float64) {
	cost = e.CostPerTask
	switch metric {
	case "eng", "intel":
		for _, v := range e.Variants {
			if !strings.EqualFold(v.Effort, effort) {
				continue
			}
			score = v.Eng
			if metric == "intel" {
				score = v.Intel
			}
			if score != nil {
				if v.CostPerTask != nil {
					cost = v.CostPerTask
				}
				return
			}
		}
		score = e.Eng
		if metric == "intel" {
			score = e.Intel
		}
	case "writingElo":
		score = e.WritingElo
	case "chineseElo":
		score = e.ChineseElo
	case "visionElo":
		score = e.VisionElo
	case "webdevElo":
		score = e.WebdevElo
	case "searchElo":
		score = e.SearchElo
	}
	return
}

type benchmarkFloor struct {
	*benchmarkIndex
	metric, ruler, effort string
	value                 float64
}

type benchmarkIndex struct {
	at     string
	models map[string]BenchmarkEntry
}

func loadBenchmarks(path string) *benchmarkIndex {
	if path == "" {
		return nil
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, path[2:])
	}
	var snapshot BenchmarkSnapshot
	if !readJSON(path, &snapshot) {
		return nil
	}
	b := &benchmarkIndex{at: snapshot.FetchedAt, models: make(map[string]BenchmarkEntry, len(snapshot.Models))}
	for _, e := range snapshot.Models {
		key := benchmarkID(e.ID)
		if key == "" {
			continue
		}
		if prev, ok := b.models[key]; !ok || e.populated() > prev.populated() {
			b.models[key] = e
		}
	}
	return b
}

func (index *benchmarkIndex) floor(c Config, t Task, r Request) *benchmarkFloor {
	metric := benchmarkMetric(t)
	if index == nil || metric == "" {
		return nil
	}
	b := &benchmarkFloor{benchmarkIndex: index, metric: metric, effort: cmp.Or(r.Effort, Efforts[t.Tier])}
	use := func(e BenchmarkEntry) bool {
		score, _ := e.lookup(metric, b.effort)
		if score == nil {
			return false
		}
		b.ruler, b.value = e.ID, *score
		return true
	}
	if id := cmp.Or(r.Ruler, c.Rulers[t.Kind+":"+t.Tier], c.Rulers[t.Tier]); id != "" {
		if use(b.models[benchmarkID(id)]) {
			return b
		}
		return nil
	}
	// Choose the release before checking the domain: never silently roll back
	// to an older generation just because the newest lacks a measurement.
	for i := slices.Index(Tiers, t.Tier); i >= 0 && i < len(Tiers); i++ {
		alias := [...]string{"haiku", "sonnet", "opus"}[i]
		var latest BenchmarkEntry
		for _, e := range b.models {
			base := benchmarkBase(e.ID)
			if !strings.Contains(base, alias) || strings.Contains(base, "-fallback") || e.populated() == 0 {
				continue
			}
			if latest.ID == "" || newer(base, benchmarkBase(latest.ID)) {
				latest = e
			}
		}
		if use(latest) {
			return b
		}
	}
	return nil
}

func (b *benchmarkFloor) description() string {
	return fmt.Sprintf("benchmarks %s · %s ruler %s ≥ %g", b.at, b.metric, b.ruler, b.value)
}

func (b *benchmarkFloor) qualify(o *Option) string {
	e := b.models[benchmarkID(o.Model)]
	score, _ := e.lookup(b.metric, b.effort)
	if score == nil {
		return "not in benchmark snapshot for " + b.metric
	}
	if *score < b.value {
		return fmt.Sprintf("below ruler %s (%g < %g on %s)", b.ruler, *score, b.value, b.metric)
	}
	o.BenchmarkMetric, o.BenchmarkScore, o.RulerModel, o.RulerFloor = b.metric, *score, b.ruler, b.value
	o.Reason = fmt.Sprintf("%s %g ≥ %s %g", b.metric, *score, b.ruler, b.value)
	o.Reliability = 1
	return ""
}

func (p Pin) score(c Config, opts []Option, t Task, s banditStats) {
	if p.floor == nil {
		scoreOptions(c, opts, t, s)
		return
	}
	book := shim.CachedOwnedPriceBook("")
	expTok := s.expectedTokens(t.Kind, t.Tier)
	for i := range opts {
		o := &opts[i]
		key := benchmarkID(o.Model)
		e := p.floor.models[key]
		_, cost := e.lookup(o.BenchmarkMetric, o.Effort)
		u := s.usage[usageKey{key, t.Kind, t.Tier}]
		o.Observations = float64(u.count)
		var in, out float64
		priced := e.PriceIn != nil && e.PriceOut != nil
		if priced {
			in, out = *e.PriceIn, *e.PriceOut
		} else {
			in, out, priced = book.Lookup(o.Model)
			if !priced {
				in, out, priced = book.Lookup(e.ID)
			}
		}
		var source string
		switch {
		case u.count >= 3 && priced:
			o.orderCost = (in*u.input + out*u.output) / float64(u.count) / 1e6
			source = "measured $/request"
		case priced:
			est := ((3*in + out) / 4) * expTok / 1e6
			if cost != nil && e.CostPerTask != nil && *e.CostPerTask > 0 && *cost > 0 && cost != e.CostPerTask {
				est *= *cost / *e.CostPerTask
			}
			o.orderCost = est
			source = "est $/request"
		case !math.IsInf(o.Price, 1) && o.Price > 0:
			o.orderCost = o.Price * expTok / 1e6
			source = "est $/request"
		case cost != nil:
			o.orderCost = *cost
			source = "benchmark $/task"
		default:
			o.orderCost = math.Inf(1)
		}
		if math.IsInf(o.orderCost, 1) {
			o.Reason += " · unpriced"
		} else {
			o.Reason += fmt.Sprintf(" · %s %.4g", source, o.orderCost)
		}
	}
}

// The second key orders only plans in the same economic class.
func economicOrder(o Option) (int, float64) {
	switch {
	case o.Class == "api":
		return 4, 0
	case o.Class == "free":
		return 1, 0
	case o.QuotaUnknown:
		return 3, 0
	case o.Runway >= 1:
		return 0, -o.Runway
	default:
		return 2, o.Lambda
	}
}

func chooseBenchmark(opts []Option, pos func(string) int) {
	compare := func(a, b Option) (int, string) {
		if d := pos(a.Model) - pos(b.Model); d != 0 {
			return d, "configured order"
		}
		ac, ap := economicOrder(a)
		bc, bp := economicOrder(b)
		if ac != bc {
			return ac - bc, "profile priority"
		}
		if d := cmp.Compare(ap, bp); d != 0 {
			return d, "quota pace"
		}
		if d := cmp.Compare(a.orderCost, b.orderCost); d != 0 {
			return d, "lower cost"
		}
		if d := cmp.Compare(b.BenchmarkScore, a.BenchmarkScore); d != 0 {
			return d, "higher score"
		}
		if a.Cold != b.Cold {
			if a.Cold {
				return 1, "warm cache"
			}
			return -1, "warm cache"
		}
		if d := ceilingFit(a) - ceilingFit(b); d != 0 {
			return d, "ceiling fit"
		}
		if d := effortRank(a.Model, a.Effort) - effortRank(b.Model, b.Effort); d != 0 {
			return d, "effort fit"
		}
		return strings.Compare(a.RouterProfile()+"\x00"+a.Model, b.RouterProfile()+"\x00"+b.Model), "name"
	}
	slices.SortStableFunc(opts, func(a, b Option) int { d, _ := compare(a, b); return d })
	why := "only eligible route"
	if len(opts) > 1 {
		_, why = compare(opts[0], opts[1])
	}
	opts[0].Reason = why + " · " + opts[0].Reason
}
