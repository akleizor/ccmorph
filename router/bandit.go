package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
	TimeValue      = 0.05 // default dollars per minute of wait
	tieBandUSD     = 0.01
	tieBandRel     = 0.05
	maxDurationMin = 30.0 // exclude the long tail of suspended async work
	tokensPerCall  = 50_000
	coldTimeMin    = 0.25
	coldWrite      = 1.25 // cold prefix write multiplier
)

func tieBand(minCost float64) float64 {
	return max(tieBandUSD, minCost*tieBandRel)
}

func canonicalQualityModel(model string) string {
	base, _ := util.StripAgyEffortSuffix(modelid.TrimWindowMarker(model))
	return base
}

type usageKey struct{ model, domain, tier string }
type usageTotals struct {
	input, output float64
	count         int
}

// Each measurement shrinks toward one fleet-wide observation. Pool by task,
// not model: a slower task or async lifetime should not penalize a model.
type measurements struct {
	sum, n float64
	byTask map[[2]string]sample
}
type sample struct{ sum, n float64 }

func (m *measurements) add(key [2]string, v float64) {
	if m.byTask == nil {
		m.byTask = make(map[[2]string]sample)
	}
	d := m.byTask[key]
	m.byTask[key] = sample{d.sum + v, d.n + 1}
	m.sum += v
	m.n++
}

func (m measurements) estimate(domain, tier string, base float64) float64 {
	if m.n > 0 {
		base = m.sum / m.n
	}
	d := m.byTask[[2]string{domain, tier}]
	return (d.sum + base) / (d.n + 1)
}

type banditStats struct {
	usage                            map[usageKey]usageTotals
	allDur, allTokens, allCacheWrite measurements
}

func (s banditStats) expectedTokens(domain, tier string) float64 {
	return s.allTokens.estimate(domain, tier, tokensPerCall)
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

var banditStatsReader = readBanditRows
var banditStatsMemo fileMemo[fileKey, banditStats]
var banditSignalKeys = []string{`"finished"`, `"in_tok"`, `"out_tok"`, `"cache_read"`, `"cache_write"`}

func readBanditRows(path string) []banditRow {
	var rows []banditRow
	scanJSONL(path, maxBanditLedgerBytes, func(line []byte) bool {
		if slices.ContainsFunc(banditSignalKeys, func(k string) bool { return bytes.Contains(line, []byte(k)) }) {
			var r banditRow
			var typeErr *json.UnmarshalTypeError
			if err := json.Unmarshal(line, &r); err == nil || errors.As(err, &typeErr) {
				rows = append(rows, r)
			}
		}
		return true
	})
	return rows
}

func banditStatsFor(path string) banditStats {
	stats, _ := banditStatsMemo.read(1, fileIdentity(path, maxBanditLedgerBytes), func() (banditStats, error) {
		return loadBanditStats(banditStatsReader(path)), nil
	})
	return stats
}

func (r banditRow) notTheModels() bool {
	return accountRefusal(r.Outcome) || accountRefusal(r.Failure) || r.Outcome == "aborted" || r.Failure == "aborted"
}

func loadBanditStats(rows []banditRow) banditStats {
	s := banditStats{usage: make(map[usageKey]usageTotals)}
	for _, r := range rows {
		if r.Model == "" || r.Domain == "" || r.Tier == "" || r.notTheModels() {
			continue
		}
		k := [2]string{r.Domain, r.Tier}
		if r.TS != nil && r.Finished > *r.TS {
			s.allDur.add(k, min((r.Finished-*r.TS)/60, maxDurationMin))
		}
		if min(r.InTok, r.OutTok, r.CacheRead, r.CacheWrite) < 0 {
			continue
		}
		if r.CacheWrite > 0 {
			s.allCacheWrite.add(k, float64(r.CacheWrite))
		}
		base := float64(r.InTok) + float64(r.OutTok) + 0.1*float64(r.CacheRead)
		if base == 0 {
			continue
		}
		s.allTokens.add(k, base)
		if r.Outcome == "completed" || r.Outcome == "quality_fail" {
			key := usageKey{benchmarkID(r.Model), r.Domain, r.Tier}
			u := s.usage[key]
			u.input += float64(r.InTok) + 0.1*float64(r.CacheRead)
			u.output += float64(r.OutTok)
			u.count++
			s.usage[key] = u
		}
	}
	return s
}

// unpricedFallbackPrice returns a conservative per-1M token list price for
// models absent from the price book when lambda > 0.
func unpricedFallbackPrice(opts []Option, tier string) float64 {
	fallback := 10.0
	switch tier {
	case "small":
		fallback = 2
	case "top":
		fallback = 30
	}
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
	timeValue := c.TimeValue
	if !(timeValue > 0) {
		timeValue = TimeValue
	}
	fallback := unpricedFallbackPrice(opts, t.Tier)
	expTok := s.expectedTokens(t.Domain, t.Tier)
	expCW := s.allCacheWrite.estimate(t.Domain, t.Tier, tokensPerCall)
	taskMin := s.allDur.estimate(t.Domain, t.Tier, 1)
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
		opts[i].PassRate = opts[i].Quality
		opts[i].ExpectedCost = math.Round(expected*1e6) / 1e6
	}
}
