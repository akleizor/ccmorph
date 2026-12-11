package router

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
)

// The shadow picker is a Thompson-sampling bandit. It runs beside Choose and
// acts on nothing: the ledger records its pick next to the real one, so a week
// of traffic shows whether it would pass more tasks for less.
//
// Each (model, kind, tier) has a Beta belief that the model passes such a task.
// The pick samples one success chance p per usable option and takes the lowest
// expected cost of a passed task: (money + minutes × TimeValue) / p.

// TimeValue is US dollars per minute a caller waits: the one price that turns
// time into money. A default the user approved (2026-11-26); router.json's
// time_value replaces it.
const TimeValue = 0.05

// Evidence weights. An accepted result (merged, tests passed) is what the
// route was for; the decider only read the answer, so its verdict counts half.
// Repeated format misses still cost the caller rework, so each format verdict
// counts a quarter failure: isolated slips barely move the prior, while chronic
// format breakage pulls the model down. An unjudged clean completion counts a
// quarter pass so setups without a decider still separate reliable workhorses
// from flaky models without letting unverified runs drown out real verdicts.
// A hard failure of the model's own (timeout, error, empty) is a failed route;
// a quota or auth refusal is the account's and says nothing of the model.
const (
	acceptedWeight  = 1.0
	deciderWeight   = 0.5
	formatWeight    = 0.25
	completedWeight = 0.25
)

// maxDurationMin caps one route's observed duration when estimating expected
// wait time so an overnight sleep or suspended async agent cannot poison the mean.
const maxDurationMin = 30.0

// recencyHalfLifeSec decays older ledger evidence (7-day half-life) so a
// transient provider outage last week does not permanently blacklist a recovered model.
const recencyHalfLifeSec = 7 * 86400.0

// tokensPerCall prices a paid call when nothing better is known: list prices
// are per 1M tokens, and a delegated task reads and writes on this order.
const tokensPerCall = 50_000

// coldTimeMin is the latency and rate-limit overhead of writing a cold prompt
// prefix on a free or subscription route, in minutes (~15 s TTFT). Paid APIs
// also pay the direct token write via coldWrite.
const coldTimeMin = 0.25

// Cross-tier downshift thresholds: a model one tier below the task's tier may
// enter Options once the ledger shows enough real settled work on that target
// kind and tier passing reliably.
const (
	downshiftMinObs  = 8.0
	downshiftMinPass = 0.85
)

// unknownAPIPrice conservatively prices a paid API model absent from the price
// book (US$ per 1M tokens) so an unpriced paid model never undercuts a free,
// subscription or known-cheap route.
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

// shadowRand is one decision's generator: a *rand.Rand is not safe to share
// between two concurrent Decides.
func shadowRand() *rand.Rand { return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) }

type arm struct{ model, kind, tier string }

type belief struct{ pass, fail float64 }

// banditStats is the evidence the ledger holds: a belief per arm, the minutes
// its settled routes took, and observed token and cost receipts per task shape.
type banditStats struct {
	beliefs       map[arm]belief
	took          map[arm]durations
	task          map[[2]string]durations // every model's routes of that kind and tier
	all           durations
	tokens        map[[2]string]durations // effective billable-equivalent tokens per (kind, tier)
	allTokens     durations
	cacheWrite    map[[2]string]durations // observed cache_creation_input_tokens per (kind, tier)
	allCacheWrite durations
	cost          map[arm]durations // measured list-price USD per arm
}

type durations struct{ sum, n float64 }

func (d *durations) add(m float64) { d.sum += m; d.n++ }

// minutes is the expected minutes of one route on arm a. A model timed on a
// few routes is pulled toward the mean of every model on that kind and tier
// (one prior route at that mean), so a handful of short runs cannot make it
// look fast. 1 when nothing at all is timed.
func (s banditStats) minutes(a arm) float64 {
	base := 1.0
	if t := s.task[[2]string{a.kind, a.tier}]; t.n > 0 {
		base = t.sum / t.n
	} else if s.all.n > 0 {
		base = s.all.sum / s.all.n
	}
	d := s.took[a]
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

// expectedTokens is the empirical-Bayes expected billable-equivalent token
// volume for one route of this kind and tier, shrunk toward tokensPerCall.
func (s banditStats) expectedTokens(kind, tier string) float64 {
	return shrunkTokens(s.tokens, s.allTokens, kind, tier)
}

// expectedCacheWrite is the empirical-Bayes expected prefix-write token count
// for a cold spawn on this kind and tier, shrunk toward tokensPerCall.
func (s banditStats) expectedCacheWrite(kind, tier string) float64 {
	return shrunkTokens(s.cacheWrite, s.allCacheWrite, kind, tier)
}

// observations is the total weighted evidence recorded for arm a.
func (s banditStats) observations(a arm) float64 {
	e := s.beliefs[a]
	return e.pass + e.fail
}

// passRate is the posterior mean pass probability for option o on task t.
func (s banditStats) passRate(c Config, o Option, t Task) float64 {
	b, e := prior(c, o, t), s.beliefs[arm{o.Model, t.Kind, t.Tier}]
	return (b.pass + e.pass) / (b.pass + b.fail + e.pass + e.fail)
}

// canDownshift reports whether a model one tier below t.Tier has enough
// settled evidence passing t.Kind/t.Tier to compete alongside native-tier options.
func (s banditStats) canDownshift(c Config, model, family string, t Task) bool {
	a := arm{model, t.Kind, t.Tier}
	if s.observations(a) < downshiftMinObs {
		return false
	}
	return s.passRate(c, Option{Model: model, Family: family}, t) >= downshiftMinPass
}

// banditRow is the part of a ledger row the bandit reads. Decoding only
// these fields skips each row's brief, the bulk of the ledger.
type banditRow struct {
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
	Cost       *float64 `json:"cost"`
}

// readBanditRows reads the ledger at path as bandit rows. A field of an
// unexpected type is left at its zero value; a line that is not JSON is skipped.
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

func loadBanditStats(rows []banditRow) banditStats {
	s := banditStats{
		beliefs:    map[arm]belief{},
		took:       map[arm]durations{},
		task:       map[[2]string]durations{},
		tokens:     map[[2]string]durations{},
		cacheWrite: map[[2]string]durations{},
		cost:       map[arm]durations{},
	}
	now := nowSec()
	for _, r := range rows {
		if r.Model == "" || r.Kind == "" || r.Tier == "" || r.notTheModels() {
			continue // a refusal or a cancel: neither its time nor its result is the model's
		}
		a, k := arm{r.Model, r.Kind, r.Tier}, [2]string{r.Kind, r.Tier}
		if r.TS != nil && r.Finished > *r.TS {
			m := min((r.Finished-*r.TS)/60, maxDurationMin)
			d, t := s.took[a], s.task[k]
			d.add(m)
			t.add(m)
			s.took[a], s.task[k] = d, t
			s.all.add(m)
		}
		if r.InTok >= 0 && r.OutTok >= 0 && r.CacheRead >= 0 && r.CacheWrite >= 0 {
			if eff := float64(r.InTok) + float64(r.OutTok) + 0.1*float64(r.CacheRead) + 1.25*float64(r.CacheWrite); eff > 0 {
				t := s.tokens[k]
				t.add(eff)
				s.tokens[k] = t
				s.allTokens.add(eff)
			}
			if r.CacheWrite > 0 {
				cw := s.cacheWrite[k]
				cw.add(float64(r.CacheWrite))
				s.cacheWrite[k] = cw
				s.allCacheWrite.add(float64(r.CacheWrite))
			}
		}
		if r.Cost != nil && *r.Cost > 0 && !math.IsInf(*r.Cost, 0) && !math.IsNaN(*r.Cost) {
			c := s.cost[a]
			c.add(*r.Cost)
			s.cost[a] = c
		}
		pass, weight, ok := r.evidence()
		if !ok {
			continue
		}
		// Decay real epoch timestamps with a 7-day half-life; synthetic test timestamps
		// near 0 keep unit weight.
		if r.TS != nil && *r.TS > 1e9 && now > *r.TS {
			weight *= math.Exp2(-(now - *r.TS) / recencyHalfLifeSec)
		}
		b := s.beliefs[a]
		if pass {
			b.pass += weight
		} else {
			b.fail += weight
		}
		s.beliefs[a] = b
	}
	return s
}

// notTheModels is a route the account refused or the caller cancelled: it
// says nothing about the model, whatever else the row holds.
func (r banditRow) notTheModels() bool {
	return accountRefusal(r.Outcome) || accountRefusal(r.Failure) || r.Outcome == "aborted" || r.Failure == "aborted"
}

// evidence reads one settled row: whether it passed, and how much that counts.
// Acceptance overrides the decider; a format miss counts a quarter failure so
// chronic shape errors demote the model; an unjudged clean completion counts a
// quarter pass so deciderless setups still reward reliable models over flaky
// ones; a refusal or unsettled row counts nothing.
func (r banditRow) evidence() (pass bool, weight float64, ok bool) {
	switch {
	case r.notTheModels():
		return false, 0, false
	case r.Accepted != nil:
		return *r.Accepted, acceptedWeight, true
	case r.Outcome == "timeout" || r.Outcome == "empty" || r.Outcome == "error":
		return false, acceptedWeight, true
	case r.Verdict == "pass":
		return true, deciderWeight, true
	case r.Verdict == "wrong":
		return false, deciderWeight, true
	case r.Verdict == "format":
		return false, formatWeight, true
	case r.Quality != nil: // a row settled before verdicts
		return *r.Quality, deciderWeight, true
	case r.Outcome == "completed":
		return true, completedWeight, true
	}
	return false, 0, false
}

// prior is the belief before any evidence: the user's own judgments only. An
// explicit label in router.json at or above the task's tier leans to pass,
// below it leans to fail; a family the user ranks first or second for the kind
// leans to pass. A model nobody judged starts at Beta(1, 1): unknown.
func prior(c Config, o Option, t Task) belief {
	b := belief{1, 1}
	if l, ok := c.Labels[o.Model]; ok && Efforts[l.Tier] != "" {
		if slices.Index(Tiers, l.Tier) >= slices.Index(Tiers, t.Tier) {
			b.pass++
		} else {
			b.fail++
		}
	}
	if order := familyOrder(c.Kinds, t.Kind, t.Lang); slices.Contains(order[:min(2, len(order))], o.Family) {
		b.pass++
	}
	return b
}

// Shadow is the bandit's pick and why: the sampled pass chance and the
// expected cost of a passed task, in dollars.
type Shadow struct {
	Profile string  `json:"profile"`
	Model   string  `json:"model"`
	P       float64 `json:"p"`
	Cost    float64 `json:"cost"`
}

// callMoney is what one call costs in dollars: nothing on a free gateway or a
// subscription's perishable quota (or a measured monthly budget), list price on
// a paid API.
func callMoney(o Option) float64 {
	if isZeroCashClass(o) || math.IsInf(o.Price, 1) {
		return 0
	}
	return o.Price * tokensPerCall / 1e6
}

func isPerishable(o Option) bool {
	return o.Class == "subscription" || (o.Class == "budget" && !o.QuotaUnknown)
}

func isZeroCashClass(o Option) bool {
	return o.Class == "free" || isPerishable(o)
}

// coldWrite is what a cold route pays on top of one call: its first request
// writes the whole prefix as a cache entry, at 1.25x list input. The entry is
// about one call's tokens (measured 2026-12-01: a subagent's first request
// wrote 30–80k tokens, median 38k, against this constant's 50k).
const coldWrite = 1.25

// coldMoney is what a cold pick pays on top of its calls, in dollars. A free
// or subscription pick spends no money on it, as it spends none on a call.
func coldMoney(o Option) float64 { return callMoney(o) * coldWrite }

// unpricedFallbackPrice returns a conservative per-1M token list price for
// paid API options absent from the price book, above any known-priced option.
func unpricedFallbackPrice(opts []Option, tier string) float64 {
	fallback := unknownAPIPrice(tier)
	for _, o := range opts {
		if !isZeroCashClass(o) && !math.IsInf(o.Price, 1) && o.Price > 0 {
			fallback = max(fallback, o.Price*1.5)
		}
	}
	return fallback
}

// optionCallCost returns the direct cash + cold-cache cost (in USD) of one
// route on option o using observed ledger token and cost receipts when present.
func (s banditStats) optionCallCost(o Option, t Task, timeValue, unpricedFallback float64) float64 {
	return s.optionCallCostWith(o, t, timeValue, unpricedFallback, s.expectedTokens(t.Kind, t.Tier), s.expectedCacheWrite(t.Kind, t.Tier))
}

func (s banditStats) optionCallCostWith(o Option, t Task, timeValue, unpricedFallback, expTok, expCacheWrite float64) float64 {
	cold := 0.0
	if o.Cold {
		cold = coldTimeMin * timeValue
	}
	if isZeroCashClass(o) {
		return cold
	}
	price := o.Price
	if math.IsInf(price, 1) || price <= 0 {
		price = unpricedFallback
	}
	list := price * expTok / 1e6
	money := list
	if c := s.cost[arm{o.Model, t.Kind, t.Tier}]; c.n > 0 {
		money = (c.sum + list) / (c.n + 1)
	}
	if o.Cold {
		cold += price * expCacheWrite * coldWrite / 1e6
	}
	return money + cold
}

// paceCost turns quota pacing into a US$-equivalent tie-breaker / shadow price:
//   - perishable quota behind pace (Slack > 0) gets a small bonus so expiring
//     subscription quota is consumed instead of wasted while hammering free;
//   - an unread subscription gets a tiny offset so known-free/behind-pace go first;
//   - perishable quota at or ahead of pace (Slack <= 0) gets a shadow penalty
//     scaling with overburn so interactive quota stays protected.
func paceCost(o Option, timeValue float64) float64 {
	if !isPerishable(o) {
		return 0
	}
	if !o.QuotaUnknown && o.Slack > 0 {
		return -min(0.015, (o.Slack/100.0)*0.03)
	}
	if o.QuotaUnknown {
		return 0.005
	}
	return 0.02 + timeValue*(-o.Slack/25.0)
}

// scoreOptions populates each option's empirical PassRate, ExpectedCost (US$
// per passed task) and internal rankScore from ledger stats so Choose ranks
// candidates by real expected cost per passed task.
func scoreOptions(c Config, opts []Option, t Task, s banditStats) {
	timeValue := configTimeValue(c)
	fallback := unpricedFallbackPrice(opts, t.Tier)
	expTok := s.expectedTokens(t.Kind, t.Tier)
	expCW := s.expectedCacheWrite(t.Kind, t.Tier)
	for i := range opts {
		o := opts[i]
		a := arm{o.Model, t.Kind, t.Tier}
		p := s.passRate(c, o, t)
		direct := s.optionCallCostWith(o, t, timeValue, fallback, expTok, expCW)
		wait := s.minutes(a) * timeValue
		expected := (direct + wait) / max(p, 1e-6)
		if math.IsInf(expected, 0) || math.IsNaN(expected) {
			continue
		}
		opts[i].PassRate = math.Round(p*1000) / 1000
		opts[i].ExpectedCost = math.Round(expected*1e6) / 1e6
		opts[i].Observations = s.observations(a)
		opts[i].rankScore = expected + paceCost(o, timeValue)
	}
}

// shadowPick samples each arm's belief once, so a model two profiles serve
// draws one p, and returns the cheapest expected passed task; nil when there
// is no option or no finite cost.
func shadowPick(c Config, opts []Option, t Task, s banditStats, rng *rand.Rand) *Shadow {
	timeValue := configTimeValue(c)
	fallback := unpricedFallbackPrice(opts, t.Tier)
	expTok := s.expectedTokens(t.Kind, t.Tier)
	expCW := s.expectedCacheWrite(t.Kind, t.Tier)
	sampled := map[string]float64{}
	var best *Shadow
	for _, o := range opts {
		a := arm{o.Model, t.Kind, t.Tier}
		p, ok := sampled[o.Model]
		if !ok {
			b, e := prior(c, o, t), s.beliefs[a]
			p = betaSample(rng, b.pass+e.pass, b.fail+e.fail)
			sampled[o.Model] = p
		}
		cost := (s.optionCallCostWith(o, t, timeValue, fallback, expTok, expCW) + s.minutes(a)*timeValue) / max(p, 1e-6)
		if math.IsInf(cost, 0) || math.IsNaN(cost) {
			continue // a cost JSON cannot hold would cost the route its reservation
		}
		if best == nil || cost < best.Cost {
			best = &Shadow{Profile: o.Profile, Model: o.Model, P: p, Cost: cost}
		}
	}
	return best
}

// betaSample draws from Beta(a, b) as X/(X+Y) of two Gamma draws.
func betaSample(rng *rand.Rand, a, b float64) float64 {
	x, y := gammaSample(rng, a), gammaSample(rng, b)
	return x / (x + y)
}

// gammaSample draws from Gamma(k, 1) by Marsaglia and Tsang; k < 1 is boosted.
func gammaSample(rng *rand.Rand, k float64) float64 {
	if k < 1 {
		return gammaSample(rng, k+1) * math.Pow(rng.Float64(), 1/k)
	}
	d := k - 1.0/3
	c := 1 / math.Sqrt(9*d)
	for {
		x := rng.NormFloat64()
		v := 1 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := rng.Float64()
		if math.Log(u) < 0.5*x*x+d-d*v+d*math.Log(v) {
			return d * v
		}
	}
}

// shadowSummary is report's line on the shadow picker: how often it agreed
// with the real pick. "" when no route carries a shadow pick.
func shadowSummary(rows []Row) string {
	n, same := 0, 0
	for _, r := range rows {
		sh, ok := r["shadow"].(map[string]any)
		if !ok {
			continue
		}
		n++
		if sh["profile"] == r["profile"] && sh["model"] == r["model"] {
			same++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("shadow picker: %d routes, agreed with the real pick on %d (%.0f%%)", n, same, 100*float64(same)/float64(n))
}
