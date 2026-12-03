package router

// The shadow week report: the offline measurement of issue #945, step 3.
//
// It replays the ledger of [2026-11-26T00:00:00Z, 2026-12-03T00:00:00Z) by
// reservation ts and answers, per tier, the five questions the plan names:
// pass rate, cost per passed task, selection latency, exploration share and
// regret. It changes nothing at runtime: it reads a copied ledger, a
// sanitized effective config and option/benchmark metadata, and writes a
// report. Pre-window rows are training history only.
//
// The rules it holds to, matching the historical shadow policy:
//   - production evidence weights (acceptance 1.0 over the decider's 0.5;
//     timeout/error/empty a strong fail; format and refusals and cancels
//     count nothing; unsettled counts nothing);
//   - a pick learns only from evidence usable at its own ts: acceptance and
//     settlement strictly before it, ties never training on each other, no
//     outcome that settled after the pick, no other kind or tier's evidence;
//   - the shadow side of a route is never credited with the real row's
//     result — only the shadow model's own earned evidence;
//   - dry-run reservations (route- ids) run nothing and join no execution
//     metric; edge/proxy rows are pick attribution, not proof of the serving
//     model, and are counted separately;
//   - unpriced paid work is never free and untimed work is never instant:
//     both make the estimate unavailable, not zero;
//   - the report uses its own estimator for both picks, never the sampled
//     p/cost the row records.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// The week the shadow picker shipped until the verdict is due.
const (
	shadowWeekStart = 1795651200.0 // 2026-11-26T00:00:00Z
	shadowWeekEnd   = 1796256000.0 // 2026-12-03T00:00:00Z
	explorationMax  = 5.0          // earned weight under which a pick is exploring
)

// weekMeta is what the export says one (profile, model) pick costs.
// KnownPrice separates "this paid model prices at X" from "no price is
// known", which the report must never read as free.
type weekMeta struct {
	Class      string   `json:"class"`
	Price      *float64 `json:"price,omitempty"` // $ per 1M tokens, blended
	KnownPrice bool     `json:"known_price"`
	Family     string   `json:"family,omitempty"`
}

func (m weekMeta) paid() bool { return m.Class != "free" && m.Class != "subscription" }

// callDollars distinguishes a supplied zero price from missing paid metadata.
func (m weekMeta) callDollars() (float64, bool) {
	if !m.paid() {
		return 0, true
	}
	if !m.KnownPrice || m.Price == nil || !validWeekNumber(*m.Price) {
		return 0, false
	}
	dollars := callMoney(Option{Class: m.Class, Price: *m.Price})
	return dollars, validWeekNumber(dollars)
}

func validWeekNumber(n float64) bool {
	return n >= 0 && !math.IsInf(n, 0)
}

type weekSamples []*float64

func (samples weekSamples) durations() ([]float64, bool) {
	ms := make([]float64, 0, len(samples))
	for _, sample := range samples {
		if sample == nil || !validWeekNumber(*sample) {
			return nil, false
		}
		ms = append(ms, *sample)
	}
	return ms, true
}

// weekInputs is the supplied metadata: option prices, the time value, and
// the paired Decide timing samples (size -> tier -> mode -> milliseconds).
type weekInputs struct {
	Acquisition string                                       `json:"acquisition"` // supplied | missing
	TimeValue   float64                                      `json:"time_value,omitempty"`
	Options     map[string]weekMeta                          `json:"options"`
	Benchmarks  map[string]map[string]map[string]weekSamples `json:"benchmarks,omitempty"`
}

const (
	modeWithShadow = "with_shadow"
	modeNoShadow   = "no_shadow"
)

func (in weekInputs) timeValue() float64 {
	if in.TimeValue > 0 {
		return in.TimeValue
	}
	return TimeValue
}

func (in weekInputs) meta(profile, model string) (weekMeta, bool) {
	m, ok := in.Options[profile+"/"+model]
	return m, ok
}

// --- report shape ---

type weekSideStat struct {
	Rows   int     `json:"rows"`
	Passes float64 `json:"passes"` // weighted passes credited
	Weight float64 `json:"weight"` // earned evaluation weight (estimated for shadow)
	Rate   float64 `json:"rate"`
}

type weekPassBuckets struct {
	NoShadow               int `json:"missing_shadow_rows"`
	ShadowNoEvidence       int `json:"shadow_arm_without_earned_evidence"`
	StrongShadowNoEvidence int `json:"strong_rows_without_strong_peer_evidence"`
	Unsettled              int `json:"unsettled_rows"`
	Format                 int `json:"format_rows"`
	Refused                int `json:"refused_or_cancelled_rows"`
	EdgeProxy              int `json:"edge_proxy_attributed_rows"`
}

type weekTierPass struct {
	RealAllSettled weekSideStat    `json:"real_all_settled"`
	PairedRows     int             `json:"paired_rows"`
	RealPaired     weekSideStat    `json:"real_paired"`
	ShadowPaired   weekSideStat    `json:"shadow_estimated"`
	StrongReal     weekSideStat    `json:"strong_only_real"`
	StrongShadow   weekSideStat    `json:"strong_only_shadow"`
	Missing        weekPassBuckets `json:"missing_or_excluded"`
}

type weekCostBlock struct {
	Status           string  `json:"status"` // measured | unavailable
	Reason           string  `json:"reason,omitempty"`
	CallDollars      float64 `json:"call_dollars"`
	TimeDollars      float64 `json:"time_dollars"` // minutes x the configured time value, never free
	Dollars          float64 `json:"dollars"`      // call + time
	Minutes          float64 `json:"minutes"`
	ExpectedPasses   float64 `json:"expected_passes,omitempty"`
	DollarsPerPass   float64 `json:"dollars_per_pass,omitempty"`
	DollarsPerMinute float64 `json:"dollars_per_minute,omitempty"`
}

func unavailableBlock(reason string) weekCostBlock {
	return weekCostBlock{Status: "unavailable", Reason: reason}
}

type weekCostPair struct {
	Real   weekCostBlock `json:"real"`
	Shadow weekCostBlock `json:"shadow"`
}

type weekObserved struct {
	Status         string  `json:"status"`
	Reason         string  `json:"reason,omitempty"`
	Attempts       int     `json:"attempts"`
	Dollars        float64 `json:"dollars"`
	Minutes        float64 `json:"minutes"`
	Passes         float64 `json:"observed_weighted_passes"`
	DollarsPerPass float64 `json:"dollars_per_pass"`
}

type weekTierCost struct {
	PairedRows  int          `json:"scoreable_paired_rows"`
	TimeValue   float64      `json:"time_value_dollars_per_minute"`
	Assumptions string       `json:"cold_assumption"`
	Base        weekCostPair `json:"base_warm"`
	ColdBoth    weekCostPair `json:"sensitivity_both_cold_1_25x_call"`
	ColdReal    weekCostPair `json:"bound_only_real_cold"`
	ColdShadow  weekCostPair `json:"bound_only_shadow_cold"`
	Observed    weekObserved `json:"observed_duration_baseline"`
	Unavailable struct {
		UnknownPrice   int `json:"unknown_price_rows"`
		UnknownClass   int `json:"unknown_class_rows"`
		UntimedArms    int `json:"arms_without_timed_history"`
		NoPassEvidence int `json:"arms_without_pass_evidence"`
	} `json:"unscoreable_rows"`
}

type weekLatencySize struct {
	Status           string  `json:"status"`
	Reason           string  `json:"reason,omitempty"`
	P95WithShadow    float64 `json:"p95_with_shadow_ms,omitempty"`
	P95WithoutShadow float64 `json:"p95_without_shadow_ms,omitempty"`
	WithMinus        float64 `json:"p95_with_minus_without_ms,omitempty"`
	Samples          int     `json:"paired_samples"`
}

type weekTierLatency struct {
	Sizes map[string]weekLatencySize `json:"sizes"`
}

type weekTierExplore struct {
	Status        string  `json:"status"`
	Picks         int     `json:"recorded_shadow_picks"`
	Exploring     int     `json:"pre_pick_evidence_below_5"`
	Share         float64 `json:"share"`
	MissingShadow int     `json:"missing_shadow_rows"`
}

type weekTierRegret struct {
	Status     string  `json:"status"`
	Reason     string  `json:"reason,omitempty"`
	PairedRows int     `json:"paired_rows"`
	Scoreable  int     `json:"scoreable"`
	MeanGap    float64 `json:"mean_gap_dollars_per_pass"`
	// MeanGapBound is the same mean with the adverse cold bound: the real arm
	// warm, the shadow arm charged the cold prefix. This is what the decision
	// rule judges; agreement still scores exactly zero.
	MeanGapBound float64 `json:"mean_gap_dollars_per_pass_real_warm_shadow_cold"`
	Zero         int     `json:"zero_agreement"`
	Positive     int     `json:"positive"`
	Negative     int     `json:"negative"`
	Unscoreable  struct {
		UnknownPrice   int `json:"unknown_price"`
		UnknownClass   int `json:"unknown_class"`
		UntimedArms    int `json:"untimed"`
		NoPassEvidence int `json:"no_pass_evidence"`
	} `json:"unscoreable"`
}

type weekTierCounts struct {
	WindowRows    int `json:"window_rows"`
	DryRun        int `json:"dry_run_excluded"`
	EdgeProxy     int `json:"edge_proxy_separate"`
	Execution     int `json:"execution_rows"`
	WithShadow    int `json:"with_shadow"`
	MissingShadow int `json:"missing_shadow"`
	Agreement     int `json:"agreement_profile_and_model"`
}

type weekReport struct {
	Acquisition string `json:"acquisition"`
	Window      struct {
		Start   string  `json:"start"`
		End     string  `json:"end"`
		StartTS float64 `json:"start_ts"`
		EndTS   float64 `json:"end_ts"`
	} `json:"window"`
	PreWeekHistoryRows int    `json:"pre_week_history_rows"`
	Note               string `json:"note"`
	LatencySource      string `json:"latency_source"`
	LatencyNote        string `json:"latency_note"`

	TierCounts map[string]*weekTierCounts  `json:"cohort"`
	Pass       map[string]*weekTierPass    `json:"pass"`
	Cost       map[string]*weekTierCost    `json:"cost_per_pass"`
	Latency    map[string]*weekTierLatency `json:"latency_paired_benchmark"`
	Explore    map[string]*weekTierExplore `json:"exploration"`
	Regret     map[string]*weekTierRegret  `json:"regret"`
}

func emptyWeekReport(acquisition string) *weekReport {
	r := &weekReport{Acquisition: acquisition, Note: "estimates from recorded routes, not receipts; see docs/router-shadow-week.md",
		LatencySource: "paired offline Decide benchmark on cached inputs (no decider, no worker, no live quota)",
		LatencyNote:   "benchmark samples of Decide time, not historical route duration (finished-ts); route duration is the cost report's measured block",
		TierCounts:    map[string]*weekTierCounts{}, Pass: map[string]*weekTierPass{}, Cost: map[string]*weekTierCost{},
		Latency: map[string]*weekTierLatency{}, Explore: map[string]*weekTierExplore{}, Regret: map[string]*weekTierRegret{}}
	r.Window.Start = time.Unix(int64(shadowWeekStart), 0).UTC().Format(time.RFC3339)
	r.Window.End = time.Unix(int64(shadowWeekEnd), 0).UTC().Format(time.RFC3339)
	r.Window.StartTS, r.Window.EndTS = shadowWeekStart, shadowWeekEnd
	for _, tier := range Tiers {
		r.TierCounts[tier] = &weekTierCounts{}
		r.Pass[tier] = &weekTierPass{}
		r.Cost[tier] = &weekTierCost{Assumptions: "no warm/cold status was recorded: base assumes both picks warm; " +
			"the sensitivity surcharges a 1.25x cold prefix write on every paid pick; the bounds allow one side alone to be cold"}
		r.Latency[tier] = &weekTierLatency{Sizes: map[string]weekLatencySize{}}
		r.Explore[tier] = &weekTierExplore{Status: "no shadow picks"}
		r.Regret[tier] = &weekTierRegret{Status: "unavailable", Reason: "no paired scoreable rows"}
	}
	return r
}

// --- evidence timelines ---
//
// Every ledger row yields events at the time its contribution becomes usable:
// a duration at finished, a settle verdict at the settle time, an acceptance
// at accepted_at that replaces the verdict (or first counts on its own).
// A pick sees only events strictly before its own ts, so late history and
// same-timestamp ties are missing history, never future knowledge.

type weekEvent struct {
	t      float64
	arm    arm
	kt     [2]string
	mins   float64 // duration event minutes (with dur set)
	dur    bool
	pass   bool
	weight float64
	add    bool // add (true) or remove (false) — for replace deltas
}

func applyWeekEvent(s *banditStats, e weekEvent) {
	if e.dur {
		d, k := s.took[e.arm], s.task[e.kt]
		d.add(e.mins)
		k.add(e.mins)
		s.took[e.arm], s.task[e.kt] = d, k
		s.all.add(e.mins)
		return
	}
	if e.weight == 0 {
		return
	}
	b := s.beliefs[e.arm]
	w := e.weight
	if !e.add {
		w = -w
	}
	if e.pass {
		b.pass += w
	} else {
		b.fail += w
	}
	s.beliefs[e.arm] = b
}

type weekTimeline struct {
	ev []weekEvent
	i  int
	s  banditStats
}

func newWeekTimeline(events []weekEvent) *weekTimeline {
	sort.SliceStable(events, func(a, b int) bool { return events[a].t < events[b].t })
	return &weekTimeline{ev: events,
		s: banditStats{beliefs: map[arm]belief{}, took: map[arm]durations{}, task: map[[2]string]durations{}}}
}

func (w *weekTimeline) asOf(t float64) *banditStats {
	for w.i < len(w.ev) && w.ev[w.i].t < t {
		applyWeekEvent(&w.s, w.ev[w.i])
		w.i++
	}
	return &w.s
}

// earnedMean is the arm's evidence-only pass chance: priors are not earned
// passes, so an arm with no evidence has no estimate rather than a prior.
func earnedMean(s *banditStats, a arm) (float64, bool) {
	b := s.beliefs[a]
	if b.pass+b.fail <= 0 {
		return 0, false
	}
	return b.pass / (b.pass + b.fail), true
}

func earnedWeight(s *banditStats, a arm) float64 {
	b := s.beliefs[a]
	return b.pass + b.fail
}

// weekMinutes applies the production arm shrinkage (one kind/tier-mean
// observation) but only when that kind/tier bucket actually has timed
// history; without it the estimate is missing, not one minute.
func weekMinutes(s *banditStats, a arm) (float64, bool) {
	if s.took[a].n == 0 && s.task[[2]string{a.kind, a.tier}].n == 0 {
		return 0, false
	}
	return s.minutes(a), true
}

// --- side estimator: one function for both picks ---

type weekEstimate struct {
	Dollars float64
	Minutes float64
	P       float64
	Reason  string // "" when scoreable
}

func (in weekInputs) estimateSide(profile, model, kind, tier string, sAll, sDur *banditStats, cold bool) weekEstimate {
	m, ok := in.meta(profile, model)
	if !ok {
		return weekEstimate{Reason: "unknown_class"}
	}
	d, priced := m.callDollars()
	if !priced {
		return weekEstimate{Reason: "unknown_price"}
	}
	mins, timed := weekMinutes(sDur, arm{model, kind, tier})
	if !timed {
		return weekEstimate{Reason: "untimed"}
	}
	p, has := earnedMean(sAll, arm{model, kind, tier})
	if !has || p <= 0 {
		return weekEstimate{Reason: "no_pass_evidence"} // a zero or unknown p is unscoreable, never a free pass
	}
	if cold && m.paid() {
		d += d * coldWrite
	}
	return weekEstimate{Dollars: d, Minutes: mins, P: p}
}

// --- the report ---

// weekLedgerRow contains every ledger field the report consumes. Validation
// and reporting share this decoder so an unreadable row cannot disappear from
// the report while leaving the snapshot marked supplied.
type weekLedgerRow struct {
	banditRow
	ID         string   `json:"id"`
	Profile    string   `json:"profile"`
	AcceptedAt *float64 `json:"accepted_at"`
	Shadow     *struct {
		Profile string `json:"profile"`
		Model   string `json:"model"`
	} `json:"shadow"` // sampled p and cost are deliberately ignored
	Edge  json.RawMessage `json:"edge"`
	Proxy json.RawMessage `json:"proxy"`
}

func decodeWeekRow(b []byte) (row weekLedgerRow, ok bool) {
	if err := json.Unmarshal(b, &row); err != nil {
		return row, false
	}
	return row, row.TS != nil && row.ID != "" && row.Profile != "" && row.Model != "" &&
		row.Kind != "" && slices.Contains(Tiers, row.Tier) &&
		(row.Shadow == nil || row.Shadow.Profile != "" && row.Shadow.Model != "")
}

func shadowWeekReport(rows []Row, in weekInputs) *weekReport {
	var decoded []weekLedgerRow
	for _, raw := range rows {
		b, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		if row, ok := decodeWeekRow(b); ok {
			decoded = append(decoded, row)
		}
	}
	return reportWeekRows(decoded, in)
}

func reportWeekRows(rows []weekLedgerRow, in weekInputs) *weekReport {
	r := emptyWeekReport(in.Acquisition)
	type parsed struct {
		weekLedgerRow
		ts  float64
		dry bool
	}
	var week []parsed
	var events, strongEvents, durEvents []weekEvent
	addEvidence := func(t float64, a arm, kt [2]string, pass bool, wgt float64, add bool) {
		if wgt == 0 {
			return
		}
		events = append(events, weekEvent{t: t, arm: a, kt: kt, pass: pass, weight: wgt, add: add})
		if wgt == 1.0 { // the strong timeline sees only strong-outcome units
			strongEvents = append(strongEvents, weekEvent{t: t, arm: a, kt: kt, pass: pass, weight: wgt, add: add})
		}
	}
	for _, row := range rows {
		ts := *row.TS
		p := parsed{weekLedgerRow: row, ts: ts, dry: strings.HasPrefix(row.ID, "route-")}
		// Evidence and duration events come from every row usable as history
		// — pre-week and in-week alike — never from refusals, cancels, or
		// dry-run reservations, which ran nothing and earn nothing; nor from
		// edge/proxy rows, which are attribution only and cannot prove which
		// model served them, so they train nothing either.
		if p.Model != "" && p.Kind != "" && p.Tier != "" && !p.notTheModels() && !p.dry && p.Edge == nil && p.Proxy == nil {
			a, kt := arm{p.Model, p.Kind, p.Tier}, [2]string{p.Kind, p.Tier}
			settled := p.Finished > *p.TS
			if settled {
				durEvents = append(durEvents, weekEvent{t: p.Finished, arm: a, kt: kt, mins: (p.Finished - *p.TS) / 60, dur: true})
			}
			// An outcome trains nothing at a time the export cannot establish:
			// a verdict's time is its settle time, and an acceptance is only
			// usable from an accepted_at after the reservation. Missing or
			// invalid stamps place no event, so a pick is never trained by a
			// result that the export cannot show was available before it.
			acceptedAt, atOK := 0.0, false
			if p.Accepted != nil {
				if v := p.AcceptedAt; v != nil && *v > *p.TS {
					acceptedAt, atOK = *v, true
				}
			}
			base := p.banditRow
			base.Accepted = nil // the settle verdict before any acceptance overrides it
			if pass, wgt, ok := base.evidence(); ok && settled {
				addEvidence(p.Finished, a, kt, pass, wgt, true)
				if atOK {
					addEvidence(acceptedAt, a, kt, pass, wgt, false) // the replace: undo the verdict
					addEvidence(acceptedAt, a, kt, *p.Accepted, acceptedWeight, true)
				}
			} else if atOK {
				addEvidence(acceptedAt, a, kt, *p.Accepted, acceptedWeight, true)
			}
		}
		if ts < shadowWeekStart {
			r.PreWeekHistoryRows++
			continue
		}
		if ts >= shadowWeekEnd {
			continue // after the snapshot
		}
		week = append(week, p)
	}
	sort.SliceStable(week, func(a, b int) bool { return week[a].ts < week[b].ts })

	allE, strongE, dur := newWeekTimeline(events), newWeekTimeline(strongEvents), newWeekTimeline(durEvents)
	tv := in.timeValue()
	for _, p := range week {
		tc, pass, cost, exp, reg := r.TierCounts[p.Tier], r.Pass[p.Tier], r.Cost[p.Tier], r.Explore[p.Tier], r.Regret[p.Tier]
		tc.WindowRows++
		switch {
		case p.dry:
			tc.DryRun++ // a --dry-run reservation ran nothing: no execution metric reads it
			continue
		case p.Edge != nil || p.Proxy != nil:
			tc.EdgeProxy++ // pick attribution only: the row cannot prove which model served it
			pass.Missing.EdgeProxy++
			continue
		}
		tc.Execution++
		sAll, sStrong, sDur := allE.asOf(p.ts), strongE.asOf(p.ts), dur.asOf(p.ts)
		if p.Shadow == nil {
			tc.MissingShadow++
			exp.MissingShadow++
			pass.Missing.NoShadow++
		} else {
			tc.WithShadow++
			sa := arm{p.Shadow.Model, p.Kind, p.Tier}
			if p.Shadow.Profile == p.Profile && p.Shadow.Model == p.Model {
				tc.Agreement++
			}
			exp.Picks++
			if earnedWeight(sAll, sa) < explorationMax {
				exp.Exploring++
			}
		}
		evPass, evW, evOK := p.evidence()
		if !evOK {
			switch {
			case p.notTheModels():
				pass.Missing.Refused++
			case p.Verdict == "format":
				pass.Missing.Format++
			default:
				pass.Missing.Unsettled++
			}
		} else {
			pass.RealAllSettled.Rows++
			pass.RealAllSettled.Passes += evW * b2f(evPass)
			pass.RealAllSettled.Weight += evW
		}
		if evOK && p.Shadow != nil {
			sa := arm{p.Shadow.Model, p.Kind, p.Tier}
			sp, ok := earnedMean(sAll, sa)
			if !ok {
				pass.Missing.ShadowNoEvidence++
			} else {
				pass.PairedRows++
				pass.RealPaired.Rows++
				pass.RealPaired.Passes += evW * b2f(evPass)
				pass.RealPaired.Weight += evW
				pass.ShadowPaired.Rows++
				pass.ShadowPaired.Passes += evW * sp
				pass.ShadowPaired.Weight += evW
				if evW == 1.0 {
					// Both sides of the strong-only comparison move over the
					// same routes: a strong row whose shadow arm has no
					// strong as-of history contributes to neither rate, so
					// the rates can never differ by coverage alone.
					if sps, ok := earnedMean(sStrong, sa); ok {
						pass.StrongShadow.Rows++
						pass.StrongShadow.Passes += sps
						pass.StrongShadow.Weight += 1
						pass.StrongReal.Rows++
						pass.StrongReal.Passes += b2f(evPass)
						pass.StrongReal.Weight += 1
					} else {
						pass.Missing.StrongShadowNoEvidence++
					}
				}
			}
		}
		// The cost and regret estimators run the same function on both sides.
		if evOK && p.Shadow != nil {
			realEst := in.estimateSide(p.Profile, p.Model, p.Kind, p.Tier, sAll, sDur, false)
			shadEst := in.estimateSide(p.Shadow.Profile, p.Shadow.Model, p.Kind, p.Tier, sAll, sDur, false)
			agree := p.Shadow.Profile == p.Profile && p.Shadow.Model == p.Model
			bump := func(est weekEstimate) {
				switch est.Reason {
				case "unknown_price":
					cost.Unavailable.UnknownPrice++
					reg.Unscoreable.UnknownPrice++
				case "unknown_class":
					cost.Unavailable.UnknownClass++
					reg.Unscoreable.UnknownClass++
				case "untimed":
					cost.Unavailable.UntimedArms++
					reg.Unscoreable.UntimedArms++
				case "no_pass_evidence":
					cost.Unavailable.NoPassEvidence++
					reg.Unscoreable.NoPassEvidence++
				}
			}
			reg.PairedRows++
			if realEst.Reason != "" || shadEst.Reason != "" {
				bump(realEst)
				bump(shadEst)
			} else {
				reg.Scoreable++
				gap := (shadEst.Dollars+shadEst.Minutes*tv)/shadEst.P - (realEst.Dollars+realEst.Minutes*tv)/realEst.P
				if agree {
					gap = 0 // the same pick is exactly zero by definition
				}
				reg.MeanGap += gap
				// The decision rule's adverse bound: real warm, shadow cold.
				ssCold := in.estimateSide(p.Shadow.Profile, p.Shadow.Model, p.Kind, p.Tier, sAll, sDur, true)
				gapBound := (ssCold.Dollars+ssCold.Minutes*tv)/ssCold.P - (realEst.Dollars+realEst.Minutes*tv)/realEst.P
				if agree {
					gapBound = 0
				}
				reg.MeanGapBound += gapBound
				switch {
				case gap == 0:
					reg.Zero++
				case gap > 0:
					reg.Positive++
				default:
					reg.Negative++
				}
				// Cost per passed policy: one total over the same routes, never
				// an average of per-route ratios.
				addCost := func(pair *weekCostPair, coldReal, coldShadow bool) {
					rr := in.estimateSide(p.Profile, p.Model, p.Kind, p.Tier, sAll, sDur, coldReal)
					ss := in.estimateSide(p.Shadow.Profile, p.Shadow.Model, p.Kind, p.Tier, sAll, sDur, coldShadow)
					for _, e := range []struct {
						blk *weekCostBlock
						est weekEstimate
					}{{&pair.Real, rr}, {&pair.Shadow, ss}} {
						e.blk.CallDollars += e.est.Dollars
						e.blk.TimeDollars += e.est.Minutes * tv
						e.blk.Minutes += e.est.Minutes
						e.blk.ExpectedPasses += e.est.P
					}
				}
				addCost(&cost.Base, false, false)
				addCost(&cost.ColdBoth, true, true)
				addCost(&cost.ColdReal, true, false)
				addCost(&cost.ColdShadow, false, true)
				cost.PairedRows++
			}
		}
		// The observed baseline: attempts that actually ran and settled with a
		// valid duration; failed attempts spend money and minutes and pass none.
		if evOK && p.Finished > *p.TS {
			m, ok := in.meta(p.Profile, p.Model)
			if dollars, priced := m.callDollars(); ok && priced {
				cost.Observed.Status = "measured"
				cost.Observed.Attempts++
				cost.Observed.Dollars += dollars
				cost.Observed.Minutes += (p.Finished - *p.TS) / 60
				cost.Observed.Passes += evW * b2f(evPass)
			}
		}
	}

	for _, tier := range Tiers {
		rate := func(s *weekSideStat) {
			if s.Weight > 0 {
				s.Rate = s.Passes / s.Weight
			}
		}
		pass := r.Pass[tier]
		rate(&pass.RealAllSettled)
		rate(&pass.RealPaired)
		rate(&pass.ShadowPaired)
		rate(&pass.StrongReal)
		rate(&pass.StrongShadow)
		cost := r.Cost[tier]
		cost.TimeValue = tv
		for _, pr := range []*weekCostPair{&cost.Base, &cost.ColdBoth, &cost.ColdReal, &cost.ColdShadow} {
			for _, blk := range []*weekCostBlock{&pr.Real, &pr.Shadow} {
				if cost.PairedRows == 0 {
					*blk = unavailableBlock("no paired scoreable rows")
					continue
				}
				if blk.ExpectedPasses == 0 {
					*blk = unavailableBlock("zero expected passes on the paired routes")
					continue
				}
				blk.Status = "measured"
				blk.Dollars = blk.CallDollars + blk.TimeDollars
				blk.DollarsPerPass = blk.Dollars / blk.ExpectedPasses
				blk.DollarsPerMinute = perMinute(blk.Dollars, blk.Minutes)
			}
		}
		if cost.Observed.Attempts == 0 {
			cost.Observed.Status = "unavailable"
			cost.Observed.Reason = "no actual attempts with a valid finish time and a known price"
		} else if cost.Observed.Passes > 0 {
			cost.Observed.Dollars += cost.Observed.Minutes * tv // the real wait costs the time value too
			cost.Observed.DollarsPerPass = cost.Observed.Dollars / cost.Observed.Passes
		} else {
			cost.Observed.Status = "unavailable"
			cost.Observed.Reason = "no observed passes to divide by"
		}
		exp := r.Explore[tier]
		if exp.Picks > 0 {
			exp.Status = "measured"
			exp.Share = float64(exp.Exploring) / float64(exp.Picks)
		}
		reg := r.Regret[tier]
		if reg.Scoreable > 0 {
			reg.Status = "measured"
			reg.Reason = ""
			reg.MeanGap /= float64(reg.Scoreable)
			reg.MeanGapBound /= float64(reg.Scoreable)
		} else if reg.PairedRows > 0 {
			reg.Reason = "no paired scoreable rows"
		}
		// Latency reads only the paired offline benchmark samples.
		lat := r.Latency[tier]
		sizes := []string{}
		for sz := range in.Benchmarks {
			sizes = append(sizes, sz)
		}
		slices.Sort(sizes)
		for _, sz := range sizes {
			with, wok := in.Benchmarks[sz][tier][modeWithShadow]
			without, nok := in.Benchmarks[sz][tier][modeNoShadow]
			if !wok || !nok || len(with) == 0 || len(without) == 0 {
				lat.Sizes[sz] = weekLatencySize{Status: "unavailable", Reason: "no paired samples supplied for this tier"}
				continue
			}
			if len(with) != len(without) {
				// Paired means one run per side per round: unequal counts
				// would compare two different p95s and label the result with
				// the smaller sample count.
				lat.Sizes[sz] = weekLatencySize{Status: "unavailable", Reason: "unpaired sample counts: the modes ran a different number of runs", Samples: min(len(with), len(without))}
				continue
			}
			w, validWith := with.durations()
			n, validWithout := without.durations()
			if !validWith || !validWithout {
				lat.Sizes[sz] = weekLatencySize{Status: "unavailable", Reason: "invalid timing sample: expected finite nonnegative milliseconds in both modes"}
				continue
			}
			pw, pn := nearestRankP95(w), nearestRankP95(n)
			lat.Sizes[sz] = weekLatencySize{Status: "measured", P95WithShadow: pw, P95WithoutShadow: pn, WithMinus: pw - pn, Samples: len(with)}
		}
		if len(sizes) == 0 {
			lat.Sizes["none"] = weekLatencySize{Status: "unavailable", Reason: "no timing samples supplied; that is missing input, not a zero cost"}
		}
	}
	return roundWeek(r)
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func perMinute(dollars, minutes float64) float64 {
	if minutes <= 0 {
		return 0
	}
	return dollars / minutes
}

// nearestRankP95 is the nearest-rank 95th percentile: the ceil(0.95 n)-th
// smallest sample. A difference of unrelated quantiles is never it.
func nearestRankP95(samples []float64) float64 {
	s := slices.Clone(samples)
	slices.Sort(s)
	i := int(math.Ceil(0.95 * float64(len(s))))
	if i < 1 {
		i = 1
	}
	return s[i-1]
}

// roundWeek keeps the golden file stable under float noise.
func roundWeek(r *weekReport) *weekReport {
	f := func(x float64) float64 { return math.Round(x*1e6) / 1e6 }
	walk := func(b *weekCostBlock) {
		b.CallDollars, b.TimeDollars, b.Dollars, b.Minutes, b.ExpectedPasses, b.DollarsPerPass, b.DollarsPerMinute =
			f(b.CallDollars), f(b.TimeDollars), f(b.Dollars), f(b.Minutes), f(b.ExpectedPasses), f(b.DollarsPerPass), f(b.DollarsPerMinute)
	}
	for _, tier := range Tiers {
		pass := r.Pass[tier]
		for _, s := range []*weekSideStat{&pass.RealAllSettled, &pass.RealPaired, &pass.ShadowPaired, &pass.StrongReal, &pass.StrongShadow} {
			s.Passes, s.Weight, s.Rate = f(s.Passes), f(s.Weight), f(s.Rate)
		}
		cost := r.Cost[tier]
		for _, pr := range []*weekCostPair{&cost.Base, &cost.ColdBoth, &cost.ColdReal, &cost.ColdShadow} {
			walk(&pr.Real)
			walk(&pr.Shadow)
		}
		cost.Observed.Dollars, cost.Observed.Minutes, cost.Observed.Passes, cost.Observed.DollarsPerPass =
			f(cost.Observed.Dollars), f(cost.Observed.Minutes), f(cost.Observed.Passes), f(cost.Observed.DollarsPerPass)
		lat := r.Latency[tier]
		for sz, s := range lat.Sizes {
			s.P95WithShadow, s.P95WithoutShadow, s.WithMinus = f(s.P95WithShadow), f(s.P95WithoutShadow), f(s.WithMinus)
			lat.Sizes[sz] = s
		}
		r.Explore[tier].Share = f(r.Explore[tier].Share)
		r.Regret[tier].MeanGap = f(r.Regret[tier].MeanGap)
		r.Regret[tier].MeanGapBound = f(r.Regret[tier].MeanGapBound)
	}
	return r
}

// --- fixtures ---

func loadShadowWeekFixture(t *testing.T) ([]Row, weekInputs, Config) {
	t.Helper()
	var rows []Row
	b, err := os.ReadFile(filepath.Join("testdata", "shadow_week_ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r Row
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("fixture row %q: %v", line, err)
		}
		rows = append(rows, r)
	}
	in := weekInputs{Acquisition: "supplied"}
	if b, err := os.ReadFile(filepath.Join("testdata", "shadow_week_inputs.json")); err == nil {
		if err := json.Unmarshal(b, &in); err != nil {
			t.Fatal(err)
		}
	}
	var c Config
	if b, err := os.ReadFile(filepath.Join("testdata", "shadow_week_config.json")); err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			t.Fatal(err)
		}
	}
	return rows, in, c
}

// TestShadowWeekReportGolden pins the whole report on the synthetic fixture:
// cohort counts, all five measures, and their unavailable states. Regenerate
// with CCMORPH_SHADOW_WEEK_UPDATE=1 go test ./router -run TestShadowWeekReportGolden.
func TestShadowWeekReportGolden(t *testing.T) {
	rows, in, _ := loadShadowWeekFixture(t)
	got, err := json.MarshalIndent(shadowWeekReport(rows, in), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "shadow_week_report.json")
	if os.Getenv("CCMORPH_SHADOW_WEEK_UPDATE") == "1" {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Skip("golden rewritten")
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got) {
		t.Errorf("the week report moved from the checked-in golden:\n%s", diffLines(string(want), string(got)))
	}
}

func diffLines(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	var out []string
	for i := 0; i < len(al) || i < len(bl); i++ {
		x, y := "", ""
		if i < len(al) {
			x = al[i]
		}
		if i < len(bl) {
			y = bl[i]
		}
		if x != y {
			out = append(out, "golden:"+x, "got:  "+y)
		}
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return strings.Join(out, "\n")
}

// TestShadowWeekEmptyLedgerReportsEveryTier: a report with no routes still
// answers for small, mid and top, each as unavailable — never as a zero
// pass rate or a zero cost read as free.
func TestShadowWeekEmptyLedgerReportsEveryTier(t *testing.T) {
	r := shadowWeekReport(nil, weekInputs{Acquisition: "supplied"})
	for _, tier := range Tiers {
		if _, ok := r.TierCounts[tier]; !ok {
			t.Fatalf("tier %s missing from the report", tier)
		}
		if r.Cost[tier].Base.Real.Status != "unavailable" || r.Regret[tier].Status != "unavailable" {
			t.Fatalf("tier %s: empty input read as a measurement: %+v %+v", tier, r.Cost[tier].Base.Real, r.Regret[tier])
		}
		if r.Explore[tier].Status != "no shadow picks" {
			t.Fatalf("tier %s: empty exploration: %+v", tier, r.Explore[tier])
		}
		if l := r.Latency[tier].Sizes["none"]; l.Status != "unavailable" {
			t.Fatalf("tier %s: missing timing read as zero latency", tier)
		}
	}
}

// TestShadowWeekOptInRealPaths runs the report against an owner-supplied
// export: CCMORPH_SHADOW_WEEK_LEDGER, _CONFIG and _INPUTS name copies of the
// ledger, the sanitized effective router config and the option/benchmark
// metadata. It prints the report; the branch gate never needs it (CI skips).
// weekConfigTimeValue reads time_value from the sanitized router config. The
// configured time value is what money must be measured at: both the cost per
// pass and the regret estimator take it, and a supplied config's value
// outranks the inputs file and the $0.05 default.
func weekConfigTimeValue(path string) (float64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var c struct {
		TimeValue *float64 `json:"time_value"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return 0, fmt.Errorf("the sanitized config beside the ledger is not readable JSON: %v", err)
	}
	if c.TimeValue == nil {
		return 0, nil
	}
	if *c.TimeValue <= 0 || math.IsNaN(*c.TimeValue) || math.IsInf(*c.TimeValue, 0) {
		return 0, fmt.Errorf("the config's time_value must be a positive dollars-per-minute, got %v", *c.TimeValue)
	}
	return *c.TimeValue, nil
}

// loadShadowWeekSnapshot builds the week report from supplied copies, and it
// classifies acquisition from what actually arrived: an unreadable ledger or
// inputs file is an error, an empty ledger or an inputs file without option
// metadata is missing acquisition, and silently dropping malformed ledger
// lines makes the snapshot partial. A claimed "supplied" never survives that
// evidence — incomplete data cannot favour the shadow.
func loadShadowWeekSnapshot(ledgerPath, confPath, inputsPath string) (*weekReport, error) {
	lb, err := os.ReadFile(ledgerPath)
	if err != nil {
		return nil, fmt.Errorf("ledger: %v", err)
	}
	var rows []weekLedgerRow
	malformed := 0
	for _, line := range strings.Split(string(lb), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		r, ok := decodeWeekRow([]byte(line))
		if !ok {
			malformed++
			continue
		}
		rows = append(rows, r)
	}
	ib, err := os.ReadFile(inputsPath)
	if err != nil {
		return nil, fmt.Errorf("inputs: %v", err)
	}
	in := weekInputs{}
	if err := json.Unmarshal(ib, &in); err != nil {
		return nil, fmt.Errorf("inputs: %v", err)
	}
	tv, err := weekConfigTimeValue(confPath)
	if err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	if tv > 0 {
		in.TimeValue = tv // the configured time value, never the fallback, when the config states one
	}
	const rankMissing, rankPartial, rankSupplied = 0, 1, 2
	rank := func(a string) int {
		switch a {
		case "supplied":
			return rankSupplied
		case "partial":
			return rankPartial
		default:
			return rankMissing
		}
	}
	claimed := rankSupplied
	if in.Acquisition != "" {
		claimed = rank(in.Acquisition)
	}
	got := rankSupplied
	if len(rows) == 0 || len(in.Options) == 0 {
		got = rankMissing // no rows or no priced option metadata: nothing of the week arrived
	} else if malformed > 0 {
		got = rankPartial // lines the export could not state are dropped, not forgiven
	}
	if got < claimed {
		in.Acquisition = []string{"missing", "partial", "supplied"}[got]
	} else {
		in.Acquisition = []string{"missing", "partial", "supplied"}[claimed]
	}
	return reportWeekRows(rows, in), nil
}

func TestShadowWeekOptInRealPaths(t *testing.T) {
	led, conf, inputs := os.Getenv("CCMORPH_SHADOW_WEEK_LEDGER"), os.Getenv("CCMORPH_SHADOW_WEEK_CONFIG"), os.Getenv("CCMORPH_SHADOW_WEEK_INPUTS")
	if led == "" || conf == "" || inputs == "" {
		t.Skip("set CCMORPH_SHADOW_WEEK_LEDGER, _CONFIG and _INPUTS to supplied copies to run the week report")
	}
	rep, err := loadShadowWeekSnapshot(led, conf, inputs)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	t.Log("\n" + string(out))
	decision, notes := weekVerdict(rep)
	t.Logf("decision: %s %v", decision, notes) // the rule applied to the supplied snapshot
}
