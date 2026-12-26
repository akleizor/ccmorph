package router

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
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
	if t.Domain == "writing" && t.Lang == "zh" {
		return "chineseElo"
	}
	return DomainSpecs[t.Domain].Metric
}

func (e BenchmarkEntry) populated() int {
	metrics := []*float64{e.Eng, e.Intel, e.WritingElo, e.ChineseElo, e.VisionElo, e.WebdevElo, e.SearchElo}
	for _, v := range e.Variants {
		metrics = append(metrics, v.Eng, v.Intel)
	}
	return len(slices.DeleteFunc(metrics, func(v *float64) bool { return v == nil }))
}

func (e BenchmarkEntry) lookup(metric, effort string) (score, cost *float64) {
	if metric == "eng" || metric == "intel" {
		for _, v := range e.Variants {
			if !strings.EqualFold(v.Effort, effort) {
				continue
			}
			score = v.Eng
			if metric == "intel" {
				score = v.Intel
			}
			if score != nil {
				return score, cmp.Or(v.CostPerTask, e.CostPerTask)
			}
		}
	}
	metrics := map[string]*float64{
		"eng": e.Eng, "intel": e.Intel, "writingElo": e.WritingElo, "chineseElo": e.ChineseElo,
		"visionElo": e.VisionElo, "webdevElo": e.WebdevElo, "searchElo": e.SearchElo,
	}
	return metrics[metric], e.CostPerTask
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

const DefaultBenchmarksURL = "https://raw.githubusercontent.com/akleizor/ccmorph/benchmarks/benchmarks.json"
const benchmarksTTL = 12 * time.Hour

func loadBenchmarks(c Config, refresh bool) *benchmarkIndex {
	return loadBenchmarksForDeadline(c, refresh, time.Time{})
}

func loadBenchmarksForDeadline(c Config, refresh bool, deadline time.Time) *benchmarkIndex {
	if c.BenchmarksFile != "" {
		return readBenchmarkIndex(c.BenchmarksFile)
	}
	if c.BenchmarksURL == "off" || os.Getenv("CCMORPH_BENCHMARKS_OFF") == "1" {
		return nil
	}
	cache := filepath.Join(routerDir(), "benchmarks.json")
	cached := readBenchmarkIndex(cache)
	if deadline.IsZero() && (refresh || cached == nil) {
		if index := fetchBenchmarks(c, cache); index != nil {
			return index
		}
	} else if info, err := os.Stat(cache); refresh || cached == nil || err != nil || time.Since(info.ModTime()) >= benchmarksTTL {
		refreshBenchmarksInBackground(c, cache)
	}
	if cached != nil {
		return cached
	}
	return readBenchmarkIndex(bundledBenchmarksPath())
}

func bundledBenchmarksPath() string {
	return filepath.Join(filepath.Dir(paths.LibDir()), "share", "benchmarks.json")
}

func refreshBenchmarksInBackground(c Config, cache string) {
	if lock := routerLock("benchmarks.lock", time.Time{}); lock != nil {
		go func() { defer lock.Close(); fetchBenchmarks(c, cache) }()
	}
}

func fetchBenchmarks(c Config, cache string) *benchmarkIndex {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(cmp.Or(c.BenchmarksURL, DefaultBenchmarksURL))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil
	}
	var snapshot BenchmarkSnapshot
	if json.Unmarshal(data, &snapshot) != nil || len(snapshot.Models) == 0 {
		return nil
	}
	if atomicWrite(cache, ".benchmarks-*", data) != nil {
		return nil
	}
	return indexBenchmarks(snapshot)
}

var benchmarkMemo fileMemo[fileKey, *benchmarkIndex]

func readBenchmarkIndex(path string) *benchmarkIndex {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, path[2:])
	}
	index, _ := benchmarkMemo.read(16, fileIdentity(path, 0), func() (*benchmarkIndex, error) {
		var snapshot BenchmarkSnapshot
		if !readJSON(path, &snapshot) || len(snapshot.Models) == 0 {
			return nil, errors.New("no benchmark snapshot")
		}
		return indexBenchmarks(snapshot), nil
	})
	return index
}

func indexBenchmarks(snapshot BenchmarkSnapshot) *benchmarkIndex {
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
	b := &benchmarkFloor{benchmarkIndex: index, metric: metric, effort: cmp.Or(r.Effort, defaultEffort(t))}
	use := func(e BenchmarkEntry) bool {
		score, _ := e.lookup(metric, b.effort)
		if score == nil {
			return false
		}
		b.ruler, b.value = e.ID, *score
		return true
	}
	id := r.Ruler
	if IsTiered(t.Domain) {
		id = cmp.Or(id, c.Rulers[t.Domain+":"+t.Tier], c.Rulers[t.Tier])
	} else {
		id = cmp.Or(id, c.Rulers[t.Domain])
	}
	if id != "" {
		if use(b.models[benchmarkID(id)]) {
			return b
		}
		return nil
	}
	// Choose the release before checking the domain: never silently roll back
	// to an older generation just because the newest lacks a measurement.
	start := slices.Index(Tiers, "mid")
	if IsTiered(t.Domain) {
		start = slices.Index(Tiers, t.Tier)
	}
	for i := start; i >= 0 && i < len(Tiers); i++ {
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

// rankCandidates snapshots disk prices before entering the pure decision core.
func rankCandidates(t Task, opts []Option, c Config, pin Pin, stats banditStats) []Option {
	state := State{Config: c, Pin: pin, stats: stats}
	if pin.floor != nil {
		book := shim.CachedOwnedPriceBook("")
		state.prices = make(map[string][2]float64)
		for _, o := range opts {
			e := pin.floor.models[benchmarkID(o.Model)]
			if e.PriceIn != nil && e.PriceOut != nil {
				continue
			}
			in, out, ok := book.Lookup(o.Model)
			if !ok {
				in, out, ok = book.Lookup(e.ID)
			}
			if ok {
				state.prices[o.Model] = [2]float64{in, out}
			}
		}
	}
	return Decide(t, opts, state)
}

func (p Pin) score(c Config, opts []Option, t Task, s banditStats, prices map[string][2]float64) {
	if p.floor == nil {
		scoreOptions(c, opts, t, s)
		return
	}
	expTok := s.expectedTokens(t.Domain, t.Tier)
	for i := range opts {
		o := &opts[i]
		key := benchmarkID(o.Model)
		e := p.floor.models[key]
		_, cost := e.lookup(o.BenchmarkMetric, o.Effort)
		u := s.usage[usageKey{key, t.Domain, t.Tier}]
		o.Observations = float64(u.count)
		price, priced := prices[o.Model]
		in, out := price[0], price[1]
		if e.PriceIn != nil && e.PriceOut != nil {
			in, out, priced = *e.PriceIn, *e.PriceOut, true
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
