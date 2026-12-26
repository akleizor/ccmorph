package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"sync"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// TimeValue is US dollars per minute a caller waits: the one price that turns
// time into money. A default the user approved (2026-11-26); router.json's
// time_value replaces it.
const TimeValue = 0.05

// tieBandUSD and tieBandRel bound the cost tolerance inside which two options
// are treated as tied so runway (expiring quota), family rank, and warm cache
// spread work. Scaling with bucket minimum cost keeps small estimation noise on
// multi-dollar tasks from defeating expiring-subscription runway while real
// quality (rank 1 vs rank 2 ≈ 12.5%) or overburn cash gaps still separate cleanly.
const (
	tieBandUSD = 0.01
	tieBandRel = 0.05
)

func tieBand(minCost float64) float64 {
	return max(tieBandUSD, minCost*tieBandRel)
}

// maxDurationMin caps one route's observed duration when estimating expected
// wait time so an overnight sleep or suspended async agent cannot poison the mean.
const maxDurationMin = 30.0

// tokensPerCall prices a paid call when nothing better is known: list prices
// are per 1M tokens, and a delegated task reads and writes on this order.
const tokensPerCall = 50_000

// coldTimeMin is the latency overhead of writing a cold prompt prefix (~15 s TTFT).
const coldTimeMin = 0.25

// coldWrite is the 1.25x list input multiplier for a cold prompt-cache prefix write.
const coldWrite = 1.25

func canonicalQualityModel(model string) string {
	base, _ := util.StripAgyEffortSuffix(modelid.TrimWindowMarker(model))
	return base
}

// unknownAPIPrice conservatively prices a model absent from the price book
// (US$ per 1M tokens) when lambda > 0.
func unknownAPIPrice(tier string) float64 {
	switch tier {
	case "small":
		return 2
	case "top":
		return 30
	default:
		return 10
	}
}

func configTimeValue(c Config) float64 {
	if c.TimeValue > 0 {
		return c.TimeValue
	}
	return TimeValue
}

type usageKey struct{ model, domain, tier string }
type usageTotals struct {
	input, output float64
	count         int
}
type durations struct{ sum, n float64 }

func (d *durations) add(v float64) { d.sum += v; d.n++ }

// Only measured usage and elapsed time feed routing. Verdicts are audit data.
type banditStats struct {
	usage         map[usageKey]usageTotals
	task          map[[2]string]durations // duration in minutes per (domain, tier)
	allDur        durations
	tokens        map[[2]string]durations // base tokens (no cache write) per (domain, tier)
	allTokens     durations
	cacheWrite    map[[2]string]durations // cache_creation_input_tokens per (domain, tier)
	allCacheWrite durations
}

// taskMinutes returns the expected wait time in minutes for (domain, tier),
// shrunk toward the fleet mean (or 1 min when nothing is timed). Using the
// domain+tier mean rather than per-model times prevents task difficulty and async
// lifetimes from distorting model ranking.
func (s banditStats) taskMinutes(domain, tier string) float64 {
	base := 1.0
	if s.allDur.n > 0 {
		base = s.allDur.sum / s.allDur.n
	}
	d := s.task[[2]string{domain, tier}]
	return (d.sum + base) / (d.n + 1)
}

func shrunkTokens(m map[[2]string]durations, all durations, domain, tier string) float64 {
	base := float64(tokensPerCall)
	if all.n > 0 {
		base = all.sum / all.n
	}
	d := m[[2]string{domain, tier}]
	return (d.sum + base) / (d.n + 1)
}

func (s banditStats) expectedTokens(domain, tier string) float64 {
	return shrunkTokens(s.tokens, s.allTokens, domain, tier)
}

func (s banditStats) expectedCacheWrite(domain, tier string) float64 {
	return shrunkTokens(s.cacheWrite, s.allCacheWrite, domain, tier)
}

// Without a floor, quality depends only on family rank and capability ceiling.
func modelQuality(o Option, t Task) float64 {
	ti, ci := slices.Index(Tiers, t.Tier), slices.Index(Tiers, o.Ceiling)
	if ci >= 0 && ti > ci {
		return 1 / float64(2+ti-ci)
	}
	switch o.Rank {
	case 1:
		return .75
	case 2:
		return 2.0 / 3
	}
	return .5
}

// banditRow is the part of a ledger row the scorer reads. Decoding only these
// fields skips any brief on legacy unsettled rows.
type banditRow struct {
	Model      string   `json:"model"`
	Domain     string   `json:"domain"`
	Tier       string   `json:"tier"`
	TS         *float64 `json:"ts"`
	Finished   float64  `json:"finished"`
	Outcome    string   `json:"outcome"`
	Failure    string   `json:"failure"`
	InTok      int64    `json:"in_tok"`
	CacheRead  int64    `json:"cache_read"`
	CacheWrite int64    `json:"cache_write"`
	OutTok     int64    `json:"out_tok"`
}

// maxBanditLedgerBytes bounds how much of the ledger tail readBanditRows scans
// on cold start so shrunk-mean routing stats stay O(1) inside the hook budget
// even across busy 8-week ledgers.
var maxBanditLedgerBytes int64 = 2 << 20

var (
	banditStatsReader = readBanditRows
	banditStatsMemo   struct {
		sync.RWMutex
		path  string
		stamp paths.FileStamp
		cap   int64
		valid bool
		stats banditStats
	}
)

var banditSignalKeys = [][]byte{
	[]byte(`"finished"`),
	[]byte(`"in_tok"`),
	[]byte(`"out_tok"`),
	[]byte(`"cache_read"`),
	[]byte(`"cache_write"`),
}

func lineHasBanditSignal(line []byte) bool {
	for _, k := range banditSignalKeys {
		if bytes.Contains(line, k) {
			return true
		}
	}
	return false
}

func readBanditRows(path string) []banditRow {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	tailed := false
	if limit := maxBanditLedgerBytes; limit > 0 {
		if info, err := f.Stat(); err == nil && info.Size() > limit {
			if _, err := f.Seek(info.Size()-limit, io.SeekStart); err == nil {
				tailed = true
			}
		}
	}
	var rows []banditRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	if tailed {
		// Discard the partial line landed on by the byte seek.
		if !sc.Scan() {
			return nil
		}
	}
	for sc.Scan() {
		line := sc.Bytes()
		if !lineHasBanditSignal(line) {
			continue
		}
		var r banditRow
		var typeErr *json.UnmarshalTypeError
		if err := json.Unmarshal(line, &r); err == nil || errors.As(err, &typeErr) {
			rows = append(rows, r)
		}
	}
	return rows
}

func banditStatsFor(path string) banditStats {
	capBytes := maxBanditLedgerBytes
	var stamp paths.FileStamp
	stampOK := false
	if info, err := os.Stat(path); err == nil {
		stamp, stampOK = paths.UsageFileStamp(info)
	}
	if stampOK {
		banditStatsMemo.RLock()
		if banditStatsMemo.valid && banditStatsMemo.path == path && banditStatsMemo.stamp == stamp && banditStatsMemo.cap == capBytes {
			s := banditStatsMemo.stats
			banditStatsMemo.RUnlock()
			return s
		}
		banditStatsMemo.RUnlock()
	}
	stats := loadBanditStats(banditStatsReader(path))
	if stampOK {
		if info, err := os.Stat(path); err == nil {
			if after, ok := paths.UsageFileStamp(info); ok && after == stamp {
				banditStatsMemo.Lock()
				banditStatsMemo.path = path
				banditStatsMemo.stamp = stamp
				banditStatsMemo.cap = capBytes
				banditStatsMemo.stats = stats
				banditStatsMemo.valid = true
				banditStatsMemo.Unlock()
			}
		}
	}
	return stats
}

func (r banditRow) notTheModels() bool {
	return accountRefusal(r.Outcome) || accountRefusal(r.Failure) || r.Outcome == "aborted" || r.Failure == "aborted"
}

func loadBanditStats(rows []banditRow) banditStats {
	s := banditStats{
		usage:      make(map[usageKey]usageTotals),
		task:       map[[2]string]durations{},
		tokens:     map[[2]string]durations{},
		cacheWrite: map[[2]string]durations{},
	}
	for _, r := range rows {
		if r.Model == "" || r.Domain == "" || r.Tier == "" || r.notTheModels() {
			continue
		}
		k := [2]string{r.Domain, r.Tier}
		if r.TS != nil && r.Finished > *r.TS {
			m := min((r.Finished-*r.TS)/60, maxDurationMin)
			t := s.task[k]
			t.add(m)
			s.task[k] = t
			s.allDur.add(m)
		}
		if r.InTok >= 0 && r.OutTok >= 0 && r.CacheRead >= 0 && r.CacheWrite >= 0 {
			// Base billable-equivalent tokens WITHOUT cache_write: cold routes
			// add cache_write separately so prefix writes are never double-counted.
			if base := float64(r.InTok) + float64(r.OutTok) + 0.1*float64(r.CacheRead); base > 0 {
				t := s.tokens[k]
				t.add(base)
				s.tokens[k] = t
				s.allTokens.add(base)
				if r.Outcome == "completed" || r.Outcome == "quality_fail" {
					key := usageKey{benchmarkID(r.Model), r.Domain, r.Tier}
					u := s.usage[key]
					u.input += float64(r.InTok) + 0.1*float64(r.CacheRead)
					u.output += float64(r.OutTok)
					u.count++
					s.usage[key] = u
				}
			}
			if r.CacheWrite > 0 {
				cw := s.cacheWrite[k]
				cw.add(float64(r.CacheWrite))
				s.cacheWrite[k] = cw
				s.allCacheWrite.add(float64(r.CacheWrite))
			}
		}
	}
	return s
}

// unpricedFallbackPrice returns a conservative per-1M token list price for
// models absent from the price book when lambda > 0.
func unpricedFallbackPrice(opts []Option, tier string) float64 {
	fallback := unknownAPIPrice(tier)
	for _, o := range opts {
		if !math.IsInf(o.Price, 1) && o.Price > 0 {
			fallback = max(fallback, o.Price*1.5)
		}
	}
	return fallback
}

// scoreOptions computes each option's unified expected cost per passed task:
//
//	cost = (lambda * price * tokens + time_value * (T + cold_min)) / (r * q)
func scoreOptions(c Config, opts []Option, t Task, s banditStats) {
	timeValue := configTimeValue(c)
	fallback := unpricedFallbackPrice(opts, t.Tier)
	expTok := s.expectedTokens(t.Domain, t.Tier)
	expCW := s.expectedCacheWrite(t.Domain, t.Tier)
	taskMin := s.taskMinutes(t.Domain, t.Tier)
	// UCB exploration is the final tie-break only. Never buy evidence by
	// crossing a price, quality, cache, effort or quota boundary.
	var total int
	for _, o := range opts {
		total += s.usage[usageKey{benchmarkID(o.Model), t.Domain, t.Tier}].count
	}
	for i := range opts {
		o := opts[i]
		price := o.Price
		if math.IsInf(price, 1) || price <= 0 {
			price = fallback
		}
		toks := expTok
		waitMin := taskMin
		if o.Cold {
			toks += expCW * coldWrite
			waitMin += coldTimeMin
		}
		cash := o.Lambda * price * toks / 1e6
		waitCost := timeValue * waitMin
		p := modelQuality(o, t)
		expected := (cash + waitCost) / p
		if math.IsInf(expected, 0) || math.IsNaN(expected) {
			continue
		}
		n := s.usage[usageKey{benchmarkID(o.Model), t.Domain, t.Tier}].count
		opts[i].Observations = float64(n)
		opts[i].exploration = math.Sqrt(2 * math.Log1p(float64(total)) / float64(n+1))
		opts[i].CashCost = math.Round(cash*1e6) / 1e6
		opts[i].WaitMin = math.Round(waitMin*100) / 100
		opts[i].Reliability = 1
		opts[i].Quality = math.Round(p*1000) / 1000
		opts[i].PassRate = math.Round(p*1000) / 1000
		opts[i].ExpectedCost = math.Round(expected*1e6) / 1e6
	}
}
