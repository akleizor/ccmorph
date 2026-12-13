package router

import (
	"bufio"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

// TimeValue is US dollars per minute a caller waits: the one price that turns
// time into money. A default the user approved (2026-11-26); router.json's
// time_value replaces it.
const TimeValue = 0.05

// Quality evidence weights. An accepted outcome (merged, tests passed) counts
// full weight; the decider only read the answer, so its verdict counts half.
// Format verdicts and unjudged completions are not quality evidence.
const (
	acceptedWeight = 1.0
	deciderWeight  = 0.5
)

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

// recencyHalfLifeSec decays older ledger evidence (7-day half-life) so a
// transient provider outage last week does not permanently blacklist a recovered model.
const recencyHalfLifeSec = 7 * 86400.0

// tokensPerCall prices a paid call when nothing better is known: list prices
// are per 1M tokens, and a delegated task reads and writes on this order.
const tokensPerCall = 50_000

// coldTimeMin is the latency overhead of writing a cold prompt prefix (~15 s TTFT).
const coldTimeMin = 0.25

// coldWrite is the 1.25x list input multiplier for a cold prompt-cache prefix write.
const coldWrite = 1.25

// reliabilityPriorN is the optimistic healthy-route pseudo-count (Beta(N, 0))
// so untested routes start at parity (r = 1.0) with proven clean routes without
// other providers' outages bleeding in, while a first failure drops r immediately
// (e.g. 0 pass, 1 fail → 2/3 ≈ 0.667).
const reliabilityPriorN = 2.0

// canonicalQualityModel strips any trailing context-window marker ([1m]) and
// provider effort suffix via util.StripAgyEffortSuffix so effort-variant IDs
// such as gemini-4-neon-xhigh share quality observations with gemini-4-neon
// inside the same (kind, tier) bucket.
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

type routeKey struct{ profile, model string }
type qualityKey struct{ model, kind, tier string }
type belief struct{ pass, fail float64 }
type durations struct{ sum, n float64 }

func (d *durations) add(v float64) { d.sum += v; d.n++ }

// banditStats holds the ledger evidence used by scoreOptions:
//   - reliability per (routerProfile, model) across all kinds, with optimistic healthy prior;
//   - quality per (canonicalModel, kind, tier) from accepted + decider rows only;
//   - expected duration per (kind, tier) — never per model;
//   - base billable tokens (excluding cache writes) and cache-write tokens per (kind, tier).
type banditStats struct {
	reliability   map[routeKey]belief
	quality       map[qualityKey]belief
	task          map[[2]string]durations // duration in minutes per (kind, tier)
	allDur        durations
	tokens        map[[2]string]durations // base tokens (no cache write) per (kind, tier)
	allTokens     durations
	cacheWrite    map[[2]string]durations // cache_creation_input_tokens per (kind, tier)
	allCacheWrite durations
}

// taskMinutes returns the expected wait time in minutes for (kind, tier),
// shrunk toward the fleet mean (or 1 min when nothing is timed). Using the
// kind+tier mean rather than per-model times prevents task difficulty and async
// lifetimes from distorting model ranking.
func (s banditStats) taskMinutes(kind, tier string) float64 {
	base := 1.0
	if s.allDur.n > 0 {
		base = s.allDur.sum / s.allDur.n
	}
	d := s.task[[2]string{kind, tier}]
	return (d.sum + base) / (d.n + 1)
}

func shrunkTokens(m map[[2]string]durations, all durations, kind, tier string) float64 {
	base := float64(tokensPerCall)
	if all.n > 0 {
		base = all.sum / all.n
	}
	d := m[[2]string{kind, tier}]
	return (d.sum + base) / (d.n + 1)
}

func (s banditStats) expectedTokens(kind, tier string) float64 {
	return shrunkTokens(s.tokens, s.allTokens, kind, tier)
}

func (s banditStats) expectedCacheWrite(kind, tier string) float64 {
	return shrunkTokens(s.cacheWrite, s.allCacheWrite, kind, tier)
}

// routeReliability returns r in (0, 1] for (routerProfile, model) under an
// optimistic healthy-route prior Beta(reliabilityPriorN, 0) so uncalled routes
// start at parity (1.0) with proven clean routes and other providers' outages
// never bleed in, while hard failures demote the route on its first error.
func (s banditStats) routeReliability(routerProfile, model string) float64 {
	b := s.reliability[routeKey{routerProfile, model}]
	return (b.pass + reliabilityPriorN) / (b.pass + b.fail + reliabilityPriorN)
}

// familyPrior maps a model's 1-indexed family rank for the task's kind to its
// Beta prior for quality q: rank 1 Beta(3,1), rank 2 Beta(2,1), else Beta(1,1).
func familyPrior(rank int) belief {
	switch rank {
	case 1:
		return belief{3, 1}
	case 2:
		return belief{2, 1}
	default:
		return belief{1, 1}
	}
}

// qualityPrior returns the Day-0 Beta prior for (rank, ceiling, taskTierIdx).
// Tasks at or below the model's ceiling (or with no ceiling yet) use the
// family-rank prior; tasks above the ceiling start penalized at Beta(1, 1+gap)
// with no family-rank lift so the model must earn promotion via real passes.
func qualityPrior(rank int, ceiling string, ti int) belief {
	if ceiling == "" || ti < 0 {
		return familyPrior(rank)
	}
	ci := slices.Index(Tiers, ceiling)
	if ci < 0 || ti <= ci {
		return familyPrior(rank)
	}
	return belief{1, 1 + float64(ti-ci)}
}

// pooledQuality aggregates monotone quality evidence for (canonicalModel, kind,
// ti): passes at harder tiers count downward and fails at easier tiers count
// upward.
func (s banditStats) pooledQuality(model, kind string, ti int) belief {
	if ti < 0 {
		return belief{}
	}
	var out belief
	m := canonicalQualityModel(model)
	for i, tier := range Tiers {
		e := s.quality[qualityKey{m, kind, tier}]
		if i >= ti {
			out.pass += e.pass
		}
		if i <= ti {
			out.fail += e.fail
		}
	}
	return out
}

// modelQuality returns q in (0, 1] for (canonicalModel, kind, taskTier) from
// qualityPrior plus monotonically pooled accepted and decider verdicts.
func (s banditStats) modelQuality(o Option, t Task) float64 {
	ti := slices.Index(Tiers, t.Tier)
	p := qualityPrior(o.Rank, o.Ceiling, ti)
	e := s.pooledQuality(o.Model, t.Kind, ti)
	return (p.pass + e.pass) / (p.pass + p.fail + e.pass + e.fail)
}

func (s banditStats) observations(o Option, t Task) float64 {
	r := s.reliability[routeKey{o.RouterProfile(), o.Model}]
	e := s.pooledQuality(o.Model, t.Kind, slices.Index(Tiers, t.Tier))
	return r.pass + r.fail + e.pass + e.fail
}

// banditRow is the part of a ledger row the scorer reads. Decoding only these
// fields skips any brief on legacy unsettled rows.
type banditRow struct {
	Profile    string   `json:"profile"`
	Pool       string   `json:"pool"`
	Model      string   `json:"model"`
	Kind       string   `json:"kind"`
	Tier       string   `json:"tier"`
	TS         *float64 `json:"ts"`
	Finished   float64  `json:"finished"`
	Outcome    string   `json:"outcome"`
	Failure    string   `json:"failure"`
	Verdict    string   `json:"verdict"`
	Accepted   *bool    `json:"accepted"`
	Quality    *bool    `json:"quality"`
	InTok      int64    `json:"in_tok"`
	CacheRead  int64    `json:"cache_read"`
	CacheWrite int64    `json:"cache_write"`
	OutTok     int64    `json:"out_tok"`
}

func readBanditRows(path string) []banditRow {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var rows []banditRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var r banditRow
		var typeErr *json.UnmarshalTypeError
		if err := json.Unmarshal(sc.Bytes(), &r); err == nil || errors.As(err, &typeErr) {
			rows = append(rows, r)
		}
	}
	return rows
}

// notTheModels is a route the account refused or the caller cancelled: it
// says nothing about the model or route reliability.
func (r banditRow) notTheModels() bool {
	return accountRefusal(r.Outcome) || accountRefusal(r.Failure) || r.Outcome == "aborted" || r.Failure == "aborted"
}

// reliabilityEvidence classifies a settled row for route reliability r:
// hard failures (timeout, empty, error) fail with unit weight; any settled
// answer passes with unit weight. Unsettled or account-refused rows count nothing.
func (r banditRow) reliabilityEvidence() (pass, ok bool) {
	if r.notTheModels() {
		return false, false
	}
	switch {
	case r.Outcome == "timeout" || r.Outcome == "empty" || r.Outcome == "error":
		return false, true
	case r.Outcome != "" || r.Accepted != nil || r.Verdict != "" || r.Quality != nil:
		return true, true
	}
	return false, false
}

// qualityEvidence reads quality evidence for q: accepted (weight 1.0) overrides
// decider pass/wrong (weight 0.5) or legacy quality bool (weight 0.5). Format
// verdicts, unjudged completions, and hard failures are not quality evidence.
func (r banditRow) qualityEvidence() (pass bool, weight float64, ok bool) {
	if r.notTheModels() {
		return false, 0, false
	}
	switch {
	case r.Accepted != nil:
		return *r.Accepted, acceptedWeight, true
	case r.Verdict == "pass":
		return true, deciderWeight, true
	case r.Verdict == "wrong":
		return false, deciderWeight, true
	case r.Verdict == "format":
		return false, 0, false
	case r.Quality != nil:
		return *r.Quality, deciderWeight, true
	}
	return false, 0, false
}

func decayWeight(ts *float64, now float64) float64 {
	if ts != nil && *ts > 1e9 && now > *ts {
		return math.Exp2(-(now - *ts) / recencyHalfLifeSec)
	}
	return 1.0
}

func loadBanditStats(rows []banditRow) banditStats {
	s := banditStats{
		reliability: map[routeKey]belief{},
		quality:     map[qualityKey]belief{},
		task:        map[[2]string]durations{},
		tokens:      map[[2]string]durations{},
		cacheWrite:  map[[2]string]durations{},
	}
	var reg map[string]PoolRecord
	regLoaded := false
	now := nowSec()
	for _, r := range rows {
		if r.Model == "" || r.Kind == "" || r.Tier == "" || r.notTheModels() {
			continue
		}
		k := [2]string{r.Kind, r.Tier}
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
			}
			if r.CacheWrite > 0 {
				cw := s.cacheWrite[k]
				cw.add(float64(r.CacheWrite))
				s.cacheWrite[k] = cw
				s.allCacheWrite.add(float64(r.CacheWrite))
			}
		}
		decay := decayWeight(r.TS, now)
		if pass, ok := r.reliabilityEvidence(); ok {
			rp := r.Pool
			if rp == "" {
				if !regLoaded {
					reg = loadPoolRegistry()
					regLoaded = true
				}
				if resolved := resolvePoolForModelFrom(reg, r.Profile, r.Model); resolved != "" {
					rp = resolved
				} else {
					rp = r.Profile
				}
			}
			rk := routeKey{rp, r.Model}
			b := s.reliability[rk]
			if pass {
				b.pass += decay
			} else {
				b.fail += decay
			}
			s.reliability[rk] = b
		}
		if pass, w, ok := r.qualityEvidence(); ok {
			qk := qualityKey{canonicalQualityModel(r.Model), r.Kind, r.Tier}
			b := s.quality[qk]
			if pass {
				b.pass += w * decay
			} else {
				b.fail += w * decay
			}
			s.quality[qk] = b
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
	expTok := s.expectedTokens(t.Kind, t.Tier)
	expCW := s.expectedCacheWrite(t.Kind, t.Tier)
	taskMin := s.taskMinutes(t.Kind, t.Tier)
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
		r := s.routeReliability(o.RouterProfile(), o.Model)
		q := s.modelQuality(o, t)
		p := max(r*q, 1e-6)
		expected := (cash + waitCost) / p
		if math.IsInf(expected, 0) || math.IsNaN(expected) {
			continue
		}
		opts[i].CashCost = math.Round(cash*1e6) / 1e6
		opts[i].WaitMin = math.Round(waitMin*100) / 100
		opts[i].Reliability = math.Round(r*1000) / 1000
		opts[i].Quality = math.Round(q*1000) / 1000
		opts[i].PassRate = math.Round(p*1000) / 1000
		opts[i].ExpectedCost = math.Round(expected*1e6) / 1e6
		opts[i].Observations = s.observations(o, t)
	}
}
