package router

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	if refresh && deadline.IsZero() {
		if index := fetchBenchmarks(c, cache); index != nil {
			return index
		}
		if cached := readBenchmarkIndex(cache); cached != nil {
			return cached
		}
		return readBenchmarkIndex(bundledBenchmarksPath())
	}
	info, err := os.Stat(cache)
	cached := readBenchmarkIndex(cache)
	stale := cached == nil || err != nil || time.Since(info.ModTime()) >= benchmarksTTL
	if !deadline.IsZero() {
		if refresh || stale {
			refreshBenchmarksInBackground(c, cache)
		}
	} else if cached != nil {
		if stale {
			refreshBenchmarksInBackground(c, cache)
		}
	} else if index := fetchBenchmarks(c, cache); index != nil {
		return index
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
	if lock, ok := tryRouterLock("benchmarks.lock"); ok {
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
	if paths.AtomicWrite(paths.WriteIn{Path: cache, Temp: ".benchmarks-*", Data: data, Mode: 0o600, Mkdir: 0o700}) != nil {
		return nil
	}
	return indexBenchmarks(snapshot)
}

type benchmarkMemoEntry struct {
	stamp paths.FileStamp
	index *benchmarkIndex
}

const maxBenchmarkMemoEntries = 16

var benchmarkMemo struct {
	mu      sync.Mutex
	entries map[string]benchmarkMemoEntry
}

func readBenchmarkIndex(path string) *benchmarkIndex {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, path[2:])
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	stamp, ok := paths.UsageFileStamp(info)
	if ok {
		benchmarkMemo.mu.Lock()
		if e, hit := benchmarkMemo.entries[path]; hit && e.stamp == stamp {
			benchmarkMemo.mu.Unlock()
			return e.index
		}
		benchmarkMemo.mu.Unlock()
	}
	var snapshot BenchmarkSnapshot
	if !readJSON(path, &snapshot) || len(snapshot.Models) == 0 {
		return nil
	}
	idx := indexBenchmarks(snapshot)
	if ok {
		benchmarkMemo.mu.Lock()
		if benchmarkMemo.entries == nil || len(benchmarkMemo.entries) >= maxBenchmarkMemoEntries {
			benchmarkMemo.entries = make(map[string]benchmarkMemoEntry, 4)
		}
		benchmarkMemo.entries[path] = benchmarkMemoEntry{stamp: stamp, index: idx}
		benchmarkMemo.mu.Unlock()
	}
	return idx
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
			return boolDiff(a.Cold, b.Cold), "warm cache"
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
