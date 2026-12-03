package router

// Per-rule guards for the week report. Each test pins one promise of the
// measurement on a small in-code ledger, so a report that drifts fails here
// with the rule's name, not only in the golden file.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func weekRow(id string, ts float64, kind, tier, profile, model string, extra Row) Row {
	r := Row{"id": id, "ts": ts, "kind": kind, "tier": tier, "profile": profile, "model": model, "outcome": "completed"}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func suppliedMeta() weekInputs {
	free := map[string]weekMeta{}
	for _, m := range []string{"cheap", "good", "bad", "src", "pick", "never", "ghost", "quiet", "free1", "under5", "at5", "later", "dear2"} {
		free["gw/"+m] = weekMeta{Class: "free", KnownPrice: true}
	}
	free["gw/priced"] = weekMeta{Class: "api", Price: new(10.0), KnownPrice: true}
	free["gw/dear"] = weekMeta{Class: "api", Price: new(40.0), KnownPrice: true}
	free["gw/nopric"] = weekMeta{Class: "api", KnownPrice: false}
	free["gw/sub"] = weekMeta{Class: "subscription", KnownPrice: true}
	return weekInputs{Acquisition: "supplied", Options: free}
}

// historyOf earns an arm weight and time before the week.
func historyOf(model string, pass bool, units float64, w float64, tsBase float64) []Row {
	var rows []Row
	for earned := 0.0; earned < units; earned += w {
		r := weekRow("native-h-"+model, tsBase+earned*10, "code", "mid", "gw", model, Row{"finished": tsBase + earned*10 + 600})
		if w == 1 {
			r["accepted"] = pass
			r["accepted_at"] = tsBase + earned*10 + 610
		} else {
			if pass {
				r["verdict"] = "pass"
			} else {
				r["outcome"] = "quality_fail"
				r["verdict"] = "wrong"
			}
		}
		rows = append(rows, r)
	}
	return rows
}

// A disagreeing shadow is never credited with the real row's result: its side
// carries only the evidence its own model earned, and an arm with none is
// shown as missing, not as a pass or a zero.
func TestShadowWeekNeverCreditsTheShadowWithTheRealResult(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("bad", false, 4, 1, W-90000),
		// the shadow model "never" has no evidence anywhere: no side, no zero
		weekRow("native-p1", W+100, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 110, "finished": W + 200,
			"shadow": map[string]any{"profile": "gw", "model": "never"}}),
		weekRow("native-p2", W+200, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 210, "finished": W + 300,
			"shadow": map[string]any{"profile": "gw", "model": "bad"}}))
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.Pass["mid"]
	if mid.Missing.ShadowNoEvidence != 1 {
		t.Errorf("the unseen shadow arm read as a measurement: %+v", mid.Missing)
	}
	// p2 is the only paired row: the real pass of 1.0 against bad's earned
	// zero-of-four evidence — an estimate of zero, not the real row's pass.
	if mid.PairedRows != 1 {
		t.Fatalf("paired rows %d, want 1", mid.PairedRows)
	}
	if mid.ShadowPaired.Passes != 0 || mid.ShadowPaired.Weight != 1 || mid.RealPaired.Passes != 1 {
		t.Errorf("paired sides wrong: real %+v shadow %+v", mid.RealPaired, mid.ShadowPaired)
	}
}

// Evidence only counts from when it was usable: a verdict settles at its
// finish time; the acceptance replaces it at accepted_at; a pick at exactly
// the replacement time never sees it (ties train nothing).
func TestShadowWeekEvidenceIsUsableOnlyFromItsTime(t *testing.T) {
	W := shadowWeekStart
	// one row: decider pass at t=W+900 (usable then), acceptance FAIL at t=W+1300.
	rows := []Row{weekRow("native-src", W+100, "code", "mid", "gw", "src", Row{
		"verdict": "pass", "finished": W + 900, "accepted": false, "accepted_at": W + 1300})}
	for _, q := range []struct {
		id string
		ts float64
		p  float64
	}{{"early", W + 1000, 1}, {"tie", W + 1300, 1}, {"late", W + 1301, 0}} {
		at := append(slices.Clone(rows), weekRow("native-"+q.id, q.ts, "code", "mid", "gw", "pick", Row{
			"accepted": true, "accepted_at": q.ts + 10, "finished": q.ts + 20,
			"shadow": map[string]any{"profile": "gw", "model": "src"}}))
		r := shadowWeekReport(at, suppliedMeta())
		mid := r.Pass["mid"]
		if mid.Missing.ShadowNoEvidence != 0 {
			t.Fatalf("%s: src had no usable history at its ts: %+v", q.id, mid.Missing)
		}
		if got := mid.ShadowPaired.Passes; math.Abs(got-q.p) > 1e-9 {
			t.Errorf("%s: src estimate %.4f, want %.4f", q.id, got, q.p)
		}
	}
}

// The window is half-open and pre-window rows train only: they never appear
// in a cohort, and a row at or after the end appears nowhere.
func TestShadowWeekWindowIsHalfOpenAndHistoryIsOnlyHistory(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{
		weekRow("native-pre", W-10, "code", "mid", "gw", "src", Row{"finished": W - 10 + 60, "accepted": true, "accepted_at": W - 10 + 70}),
		weekRow("native-first", W, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W + 10, "finished": W + 20}),
		weekRow("native-end", shadowWeekEnd, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": shadowWeekEnd + 10, "finished": shadowWeekEnd + 20}),
	}
	r := shadowWeekReport(rows, suppliedMeta())
	if r.PreWeekHistoryRows != 1 || r.TierCounts["mid"].WindowRows != 1 {
		t.Errorf("window rows %+v history %d", r.TierCounts["mid"], r.PreWeekHistoryRows)
	}
}

// Dry-run reservations run nothing: not their cohort, not their estimates,
// and never the evidence of runs that never happened.
func TestShadowWeekDryRunReservationsTeachNothing(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{
		// A settled dry-run row that would poison its arm with 3 strong fails.
		weekRow("route-poison", W+50, "code", "mid", "gw", "src", Row{"finished": W + 150, "accepted": false, "accepted_at": W + 160}),
		weekRow("route-inwindow", W+100, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W + 110, "finished": W + 120}),
		weekRow("native-pick", W+200, "code", "mid", "gw", "pick", Row{
			"accepted": true, "accepted_at": W + 210, "finished": W + 220,
			"shadow": map[string]any{"profile": "gw", "model": "src"}}),
	}
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.TierCounts["mid"]
	if mid.DryRun != 2 || mid.Execution != 1 {
		t.Errorf("dry-run rows entered the execution cohort: %+v", mid)
	}
	if r.Pass["mid"].Missing.ShadowNoEvidence != 1 {
		t.Errorf("the dry-run's fake outcome trained the arm: %+v", r.Pass["mid"].Missing)
	}
}

// Edge and proxy rows record a pick, not proof of the serving model: they are
// shown as attribution and join no paired measure.
func TestShadowWeekEdgeAndProxyAreAttributionOnly(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("src", true, 6, 1, W-90000),
		weekRow("native-e1", W+100, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W + 110, "edge": "claude"}),
		weekRow("native-p1", W+200, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W + 210, "proxy": "agent"}),
		weekRow("native-real", W+300, "code", "mid", "gw", "src", Row{
			"accepted": true, "accepted_at": W + 310, "finished": W + 320,
			"shadow": map[string]any{"profile": "gw", "model": "src"}}))
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.TierCounts["mid"]
	if mid.EdgeProxy != 2 || mid.Execution != 1 {
		t.Errorf("edge/proxy rows: %+v", mid)
	}
	if r.Pass["mid"].RealAllSettled.Rows != 1 || r.Pass["mid"].PairedRows != 1 {
		t.Errorf("edge/proxy rows joined the rates: %+v", r.Pass["mid"])
	}
	if r.Pass["mid"].Missing.EdgeProxy != 2 {
		t.Errorf("attribution not shown separately: %+v", r.Pass["mid"].Missing)
	}
}

// Production evidence order: acceptance outranks the decider (even a wrong
// acceptance after a pass verdict), a model's own timeout is a strong fail,
// a format problem, a refusal and an unsettled row count nothing — each in
// its own bucket.
func TestShadowWeekUsesProductionEvidenceOrderAndWeights(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{
		weekRow("native-a", W+100, "code", "mid", "gw", "m", Row{"verdict": "wrong", "accepted": true, "accepted_at": W + 110}),
		weekRow("native-b", W+200, "code", "mid", "gw", "m", Row{"outcome": "error", "failure": "timeout", "finished": W + 210}),
		weekRow("native-c", W+300, "code", "mid", "gw", "m", Row{"verdict": "format"}),
		weekRow("native-d", W+400, "code", "mid", "gw", "m", Row{"outcome": "error", "failure": "quota"}),
		weekRow("native-e", W+500, "code", "mid", "gw", "m", Row{"outcome": "error", "failure": "aborted"}),
		weekRow("native-f", W+600, "code", "mid", "gw", "m", Row{"outcome": nil}),
		weekRow("native-g", W+700, "code", "mid", "gw", "m", Row{"quality": true}),
	}
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.Pass["mid"]
	if mid.RealAllSettled.Rows != 3 || mid.RealAllSettled.Weight != 2.5 || mid.RealAllSettled.Passes != 1.5 {
		t.Errorf("settled weights: %+v", mid.RealAllSettled) // a: pass w1, b: fail w1, g: pass w0.5
	}
	if mid.Missing.Format != 1 || mid.Missing.Refused != 2 || mid.Missing.Unsettled != 1 {
		t.Errorf("excluded rows mixed buckets: %+v", mid.Missing)
	}
	if mid.StrongReal.Rows != 0 || mid.StrongShadow.Rows != 0 {
		t.Errorf("strong-only rates are a paired comparison: rows with no shadow can earn neither side: %+v / %+v", mid.StrongReal, mid.StrongShadow)
	}
}

// Exploration: the pre-pick earned weight of that exact arm (priors excluded,
// unseen arms included) decides, just-under-5 explores and exactly-5 does
// not, and missing shadows are coverage, never a smaller share.
func TestShadowWeekExplorationUsesPrePickEarnedWeight(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{}
	rows = append(rows, historyOf("under5", true, 4.5, 0.5, W-90000)...)             // 9 half units: exploring
	rows = append(rows, historyOf("at5", true, 5, 1, W-80000)...)                    // 5 strong units: not
	rows = append(rows, weekRow("native-x", W+100, "code", "mid", "gw", "pick", Row{ // unseen arm
		"accepted": true, "accepted_at": W + 110, "shadow": map[string]any{"profile": "gw", "model": "never"}}))
	rows = append(rows, weekRow("native-y", W+200, "code", "mid", "gw", "pick", Row{
		"accepted": true, "accepted_at": W + 210, "shadow": map[string]any{"profile": "gw", "model": "under5"}}))
	rows = append(rows, weekRow("native-z", W+300, "code", "mid", "gw", "pick", Row{
		"accepted": true, "accepted_at": W + 310, "shadow": map[string]any{"profile": "gw", "model": "at5"}}))
	rows = append(rows, weekRow("native-n", W+400, "code", "mid", "gw", "pick", Row{"accepted": true, "accepted_at": W + 410}))
	e := shadowWeekReport(rows, suppliedMeta()).Explore["mid"]
	if e.Picks != 3 || e.Exploring != 2 || math.Abs(e.Share-2.0/3) > 1e-6 || e.MissingShadow != 1 {
		t.Errorf("exploration: %+v", e)
	}
	// evidence earned only after the pick never makes an exploring pick mature
	rows2 := append(historyOf("later", true, 6, 1, W+1000), rows...)
	e2 := shadowWeekReport(rows2, suppliedMeta()).Explore["mid"]
	if e2.Exploring != 2 {
		t.Errorf("post-pick evidence matured an exploring arm: %+v", e2)
	}
}

// Unpriced paid work is never free and untimed work is never instant: a route
// whose price or timing history is unknown leaves the estimate unavailable —
// a known free pick may measure $0/pass, an unknown one may not measure $0.
func TestShadowWeekNeverReportsUnpricedOrUntimedAsFree(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("free1", true, 6, 1, W-90000), historyOf("sub", true, 6, 1, W-70000)...)
	rows = append(rows,
		weekRow("native-u", W+100, "code", "mid", "gw", "free1", Row{ // shadow: paid, no price known
			"accepted": true, "accepted_at": W + 110, "finished": W + 120,
			"shadow": map[string]any{"profile": "gw", "model": "nopric"}}),
		weekRow("native-f", W+200, "code", "mid", "gw", "free1", Row{ // both sides free and timed
			"accepted": true, "accepted_at": W + 210, "finished": W + 220,
			"shadow": map[string]any{"profile": "gw", "model": "sub"}}))
	in := suppliedMeta()
	in.Options["gw/nopric"] = weekMeta{Class: "api", KnownPrice: false}
	r := shadowWeekReport(rows, in)
	mid := r.Cost["mid"]
	if mid.Unavailable.UnknownPrice != 1 || mid.Unavailable.UnknownClass != 0 {
		t.Errorf("unpriced row scored anyway: %+v", mid.Unavailable)
	}
	if mid.Base.Real.Status != "measured" || mid.Base.Real.CallDollars != 0 || mid.Base.Real.DollarsPerPass == 0 {
		t.Errorf("known-free pair should measure zero call money but real time cost: %+v", mid.Base.Real)
	}
	// A kind/tier with no timed history at all makes minutes unknown.
	rowsU := append(historyOf("quiet", true, 6, 1, W-90000),
		weekRow("native-q", W+100, "code", "top", "gw", "quiet", Row{
			"accepted": true, "accepted_at": W + 110,
			"shadow": map[string]any{"profile": "gw", "model": "quiet"}})) // the top bucket has no timed history
	rU := shadowWeekReport(rowsU, suppliedMeta())
	if rU.Cost["top"].Base.Real.Status != "unavailable" || rU.Cost["top"].Unavailable.UntimedArms == 0 {
		t.Errorf("untimed work measured as instant: %+v %+v", rU.Cost["top"].Base.Real, rU.Cost["top"].Unavailable)
	}
}

// Cost per passed task folds the time value in and answers the cold question
// from every assumed direction, since the ledger records no warm/cold state.
func TestShadowWeekCostFoldsTimeValueAndColdBounds(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("dear", true, 6, 1, W-90000), historyOf("priced", true, 6, 1, W-80000)...)
	rows = append(rows, weekRow("native-c", W+100, "code", "mid", "gw", "dear", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 720,
		"shadow": map[string]any{"profile": "gw", "model": "priced"}}))
	base := shadowWeekReport(rows, suppliedMeta()).Cost["mid"]
	if base.TimeValue != TimeValue || base.Base.Shadow.CallDollars == 0 {
		t.Fatalf("priced pick reported no call money: %+v", base.Base.Shadow)
	}
	if base.Base.Shadow.Dollars <= base.Base.Shadow.CallDollars {
		t.Errorf("time value missing from the shadow dollars: %+v", base.Base.Shadow)
	}
	if base.Base.Real.DollarsPerPass <= base.Base.Shadow.DollarsPerPass {
		t.Errorf("the dearer real pick cost no more per pass: %+v", base.Base)
	}
	cold := shadowWeekReport(rows, func() weekInputs { i := suppliedMeta(); i.TimeValue = 0.2; return i }()).Cost["mid"]
	if cold.Base.Shadow.TimeDollars <= base.Base.Shadow.TimeDollars*3 {
		t.Errorf("time_value did not steer the estimate: %v vs %v", cold.Base.Shadow.TimeDollars, base.Base.Shadow.TimeDollars)
	}
	// cold surcharges only paid picks, both-sides and each bound alone:
	if base.ColdBoth.Real.CallDollars <= base.Base.Real.CallDollars ||
		base.ColdBoth.Shadow.CallDollars <= base.Base.Shadow.CallDollars {
		t.Errorf("both-cold did not surcharge both paid sides: %+v", base.ColdBoth)
	}
	if base.ColdShadow.Shadow.CallDollars <= base.Base.Shadow.CallDollars ||
		base.ColdShadow.Real.CallDollars != base.Base.Real.CallDollars {
		t.Errorf("shadow-only bound surcharged the wrong side: %+v", base.ColdShadow)
	}
	if base.ColdReal.Real.CallDollars <= base.Base.Real.CallDollars ||
		base.ColdReal.Shadow.CallDollars != base.Base.Shadow.CallDollars {
		t.Errorf("real-only bound surcharged the wrong side: %+v", base.ColdReal)
	}
	// A failed attempt still spends its money and minutes on the observed line.
	rows2 := append(rows, weekRow("native-fail", W+800, "code", "mid", "gw", "priced", Row{
		"accepted": false, "accepted_at": W + 810, "finished": W + 1400}))
	r2 := shadowWeekReport(rows2, suppliedMeta()).Cost["mid"]
	if r2.Observed.Dollars <= base.Observed.Dollars || r2.Observed.Passes != base.Observed.Passes {
		t.Errorf("the failed attempt spent nothing: %+v", r2.Observed)
	}
}

// Regret runs one estimator on both picks, so the sampled p/cost the row
// logged cannot leak into either side; agreement is exactly zero; signs are
// counted; and a route with nothing to compare (no evidence at all for the
// shadow arm) is unscoreable, never a zero gap.
func TestShadowWeekRegretIsTheSameEstimatorBothSides(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("good", true, 8, 1, W-90000), historyOf("dear", true, 2, 1, W-80000)...)
	mk := func(p, c float64) []Row {
		return append(slices.Clone(rows), weekRow("native-r", W+100, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 110, "finished": W + 720,
			"shadow": map[string]any{"profile": "gw", "model": "dear", "p": p, "cost": c}}))
	}
	plain := shadowWeekReport(mk(0.01, 0.001), suppliedMeta()).Regret["mid"]
	// real=good(free, p1, minutes m) vs shadow=dear: the gap is positive.
	if plain.Status != "measured" || plain.Positive != 1 || plain.Negative != 0 || plain.MeanGap <= 0 {
		t.Fatalf("paid shadow over free real did not read as a positive gap: %+v", plain)
	}
	flipped := append(slices.Clone(rows), weekRow("native-r", W+100, "code", "mid", "gw", "dear", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 720,
		"shadow": map[string]any{"profile": "gw", "model": "good"}}))
	neg := shadowWeekReport(flipped, suppliedMeta()).Regret["mid"]
	if neg.Negative != 1 || neg.MeanGap >= 0 {
		t.Fatalf("free shadow over paid real did not read as a negative gap: %+v", neg)
	}
	agree := append(slices.Clone(rows), weekRow("native-r", W+100, "code", "mid", "gw", "good", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 720,
		"shadow": map[string]any{"profile": "gw", "model": "good"}}))
	z := shadowWeekReport(agree, suppliedMeta()).Regret["mid"]
	if z.Zero != 1 || z.MeanGap != 0 {
		t.Fatalf("the same pick was not exactly zero: %+v", z)
	}
	// no evidence for the shadow arm: unscoreable, not zero.
	none := append(slices.Clone(rows), weekRow("native-r", W+100, "code", "mid", "gw", "good", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 720,
		"shadow": map[string]any{"profile": "gw", "model": "ghost"}}))
	nr := shadowWeekReport(none, suppliedMeta()).Regret["mid"]
	if nr.Scoreable != 0 || nr.Zero != 0 || nr.Unscoreable.NoPassEvidence != 1 {
		t.Fatalf("an arm with no evidence scored a gap: %+v", nr)
	}
	// the logged sampled p/cost changes nothing: both reports must agree.
	other := shadowWeekReport(mk(0.999, 99.9), suppliedMeta()).Regret["mid"]
	if other.MeanGap != plain.MeanGap {
		t.Errorf("the logged shadow p/cost leaked: %v vs %v", other.MeanGap, plain.MeanGap)
	}
	// and arms earn evidence for their own kind and tier only:
	cross := append(historyOf("good", true, 8, 1, W-90000), weekRow("native-t", W+100, "code", "top", "gw", "good", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 720,
		"shadow": map[string]any{"profile": "gw", "model": "good"}}))
	ct := shadowWeekReport(cross, suppliedMeta())
	if ct.Regret["top"].Scoreable != 0 || ct.Pass["top"].Missing.ShadowNoEvidence != 1 {
		t.Errorf("mid-tier evidence leaked into the top arm: %+v %+v", ct.Regret["top"], ct.Pass["top"].Missing)
	}
}

// Nearest-rank p95 on a known sample — the report must not average unrelated
// quantiles.
func TestShadowWeekP95IsNearestRank(t *testing.T) {
	oneTo100 := make([]float64, 100)
	for i := range oneTo100 {
		oneTo100[i] = float64(i + 1)
	}
	if got := nearestRankP95(oneTo100); got != 95 {
		t.Errorf("p95 of 1..100 = %v, want 95", got)
	}
	if got := nearestRankP95([]float64{5, 1, 4, 2, 3}); got != 5 {
		t.Errorf("p95 of 1..5 = %v, want 5 (nearest rank ceil(.95*5)=5)", got)
	}
	if got := nearestRankP95([]float64{7}); got != 7 {
		t.Errorf("p95 of one sample = %v", got)
	}
}

// The report never rewrites what it was given: old nested shadow rows stay
// readable and byte-stable.
func TestShadowWeekReadsOldShadowRowsWithoutRewritingThem(t *testing.T) {
	rows, in, _ := loadShadowWeekFixture(t)
	before := make([]string, len(rows))
	for i, r := range rows {
		b, _ := json.Marshal(r)
		before[i] = string(b)
	}
	shadowWeekReport(rows, in)
	for i, r := range rows {
		b, _ := json.Marshal(r)
		if string(b) != before[i] {
			t.Fatalf("the report rewrote row %d: %s -> %s", i, before[i], b)
		}
	}
}

// An outcome trains nothing at a time the export cannot establish: a verdict
// without a valid settle time, and an acceptance without a valid accepted_at,
// place no event — the next pick may not be "trained" by a result whose
// availability is unproven, and no duration is invented either.
func TestShadowWeekEvidenceTrainsOnlyAtAKnownTime(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{
		weekRow("native-l1", W-50000, "code", "mid", "gw", "src", Row{"accepted": true}),    // no accepted_at: unproven time
		weekRow("native-l2", W-40000, "code", "mid", "gw", "quiet", Row{"verdict": "pass"}), // no finish: unproven time
		weekRow("native-p1", W+100, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 110, "finished": W + 200,
			"shadow": map[string]any{"profile": "gw", "model": "src"}}),
		weekRow("native-p2", W+200, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 210, "finished": W + 300,
			"shadow": map[string]any{"profile": "gw", "model": "quiet"}}),
	}
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.Pass["mid"]
	if mid.Missing.ShadowNoEvidence != 2 {
		t.Errorf("an outcome with no provable time trained the next pick: %+v", mid.Missing)
	}
	// A settled verdict is still usable: "bad" earns pre-week evidence at its
	// finish times and the same pick's shadow arm now measures.
	rows = append(rows, historyOf("bad", false, 2, 1, W-90000)...)
	rows = append(rows, weekRow("native-p3", W+400, "code", "mid", "gw", "good", Row{
		"accepted": true, "accepted_at": W + 410, "finished": W + 500,
		"shadow": map[string]any{"profile": "gw", "model": "bad"}}))
	r = shadowWeekReport(rows, suppliedMeta())
	if mid2 := r.Pass["mid"]; mid2.PairedRows != 1 {
		t.Errorf("a settled shadow arm stopped measuring: %+v", mid2)
	}
}

// Edge and proxy rows are attribution only — they also train nothing: a row
// that cannot prove which model served it must not make an arm look better
// evidenced (or less exploratory) for the picks that follow.
func TestShadowWeekEdgeAndProxyRowsTrainNothing(t *testing.T) {
	W := shadowWeekStart
	rows := []Row{
		weekRow("native-e1", W-90000, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W - 89800, "finished": W - 89700, "edge": "claude"}),
		weekRow("native-e2", W-80000, "code", "mid", "gw", "src", Row{"accepted": true, "accepted_at": W - 79800, "finished": W - 79700, "proxy": "agent"}),
		weekRow("native-p1", W+100, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 110, "finished": W + 200,
			"shadow": map[string]any{"profile": "gw", "model": "src"}}),
	}
	r := shadowWeekReport(rows, suppliedMeta())
	if mid := r.Pass["mid"]; mid.Missing.ShadowNoEvidence != 1 || mid.PairedRows != 0 {
		t.Errorf("attribution-only rows earned a shadow arm: %+v", mid)
	}
	if e := r.Explore["mid"]; e.Status == "measured" && e.Exploring == 0 {
		t.Error("the attribution-only pick matured past the exploration line")
	}
}

// The strong-only comparison is one route set on both sides: a strong row
// whose shadow arm lacks strong as-of history contributes to neither rate, so
// the rates cannot differ by coverage alone.
func TestShadowWeekStrongRatesShareOneRouteSet(t *testing.T) {
	W := shadowWeekStart
	rows := append(historyOf("good", true, 3, 1, W-90000), historyOf("later", true, 2, 0.5, W-80000)...)
	rows = append(rows,
		weekRow("native-s1", W+100, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 110, "finished": W + 200,
			"shadow": map[string]any{"profile": "gw", "model": "good"}}), // strong peer history
		weekRow("native-s2", W+200, "code", "mid", "gw", "good", Row{
			"accepted": true, "accepted_at": W + 210, "finished": W + 300,
			"shadow": map[string]any{"profile": "gw", "model": "later"}})) // half-weight history only
	r := shadowWeekReport(rows, suppliedMeta())
	mid := r.Pass["mid"]
	if mid.StrongReal.Rows != mid.StrongShadow.Rows || mid.StrongReal.Weight != mid.StrongShadow.Weight {
		t.Errorf("the strong-only rates compare different route sets: real %+v shadow %+v", mid.StrongReal, mid.StrongShadow)
	}
	if mid.StrongReal.Rows != 1 || mid.Missing.StrongShadowNoEvidence != 1 {
		t.Errorf("strong pairing misplaced rows: rows %d buckets %+v", mid.StrongReal.Rows, mid.Missing)
	}
}

// Paired p95 means one run per side: unequal sample counts are unpaired and
// never yield a measured pair labelled with the smaller count.
func TestShadowWeekP95RequiresEqualSampleCounts(t *testing.T) {
	in := suppliedMeta()
	ladder := func(n int) weekSamples {
		s := make(weekSamples, n)
		for i := range s {
			s[i] = new(float64(i))
		}
		return s
	}
	in.Benchmarks = map[string]map[string]map[string]weekSamples{
		"regular": {"mid": {modeWithShadow: ladder(20), modeNoShadow: ladder(20)}},
		"scaled":  {"mid": {modeWithShadow: ladder(20), modeNoShadow: ladder(19)}},
	}
	r := shadowWeekReport([]Row{}, in)
	lat := r.Latency["mid"].Sizes
	if lat["regular"].Status != "measured" || lat["regular"].Samples != 20 {
		t.Errorf("equal counts must measure: %+v", lat["regular"])
	}
	if lat["scaled"].Status == "measured" || !strings.Contains(lat["scaled"].Reason, "unpaired") {
		t.Errorf("unequal counts measured anyway: %+v", lat["scaled"])
	}
}

// The configured time value is the money measure: the sanitized config's
// time_value feeds both the cost and the regret estimator, a config without
// one falls back, and a malformed config or value is an error, not a shrug.
func TestShadowWeekConfigTimeValueMovesTheMoney(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"time_value": 0.25}`), 0o600)
	tv, err := weekConfigTimeValue(path)
	if err != nil || tv != 0.25 {
		t.Fatalf("configured time_value %v %v", tv, err)
	}
	os.WriteFile(path, []byte(`{}`), 0o600)
	if tv, err := weekConfigTimeValue(path); err != nil || tv != 0 {
		t.Fatalf("absent time_value %v %v", tv, err)
	}
	os.WriteFile(path, []byte(`{"time_value": -1}`), 0o600)
	if _, err := weekConfigTimeValue(path); err == nil {
		t.Fatal("a negative time_value passed")
	}
	os.WriteFile(path, []byte(`not json`), 0o600)
	if _, err := weekConfigTimeValue(path); err == nil {
		t.Fatal("an unreadable config passed")
	}
	// The report actually prices at it: a paid real side and a free shadow
	// side, both timed, cost exactly minutes x time_value more under 0.25.
	W := shadowWeekStart
	rows := append(historyOf("priced", true, 3, 1, W-90000), historyOf("cheap", true, 3, 1, W-80000)...)
	rows = append(rows, weekRow("native-t1", W+100, "code", "mid", "gw", "priced", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 400,
		"shadow": map[string]any{"profile": "gw", "model": "cheap"}}))
	dollars := func(value float64) float64 {
		in := suppliedMeta()
		in.TimeValue = value
		rep := shadowWeekReport(rows, in)
		return rep.Cost["mid"].Base.Shadow.Dollars // free money: all of it is time value
	}
	d1, d2 := dollars(0.05), dollars(0.25)
	if d2 <= d1 || math.Abs(d2/d1-5) > 1e-6 {
		t.Errorf("the time value did not move the cost: $%.6f at 0.05 vs $%.6f at 0.25", d1, d2)
	}
}

// Acquisition is classified from what arrived, through the runner itself: an
// empty ledger, an inputs file without option metadata, and dropped malformed
// lines reach the verdict as missing or partial — never a silent "supplied",
// and never a switch.
func TestShadowWeekSnapshotAcquisitionIsWhatArrived(t *testing.T) {
	W := shadowWeekStart
	good, _ := json.Marshal(weekRow("native-g1", W+100, "code", "mid", "gw", "good", Row{
		"accepted": true, "accepted_at": W + 110, "finished": W + 200}))
	meta, _ := json.Marshal(suppliedMeta())
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	conf := write("config.json", `{"time_value": 0.5}`)
	for _, sc := range []struct {
		name, ledger, inputs, want string
		wantErr                    bool
	}{
		{"complete snapshot", string(good) + "\n", string(meta), "supplied", false},
		{"empty ledger", "", string(meta), "missing", false},
		{"inputs without options", string(good) + "\n", `{"acquisition": "supplied"}`, "missing", false},
		{"malformed line dropped", string(good) + "\nnot json at all\n", string(meta), "partial", false},
		{"unreadable ledger", string(good) + "\n", string(meta), "", true},
	} {
		t.Run(sc.name, func(t *testing.T) {
			lp := write("ledger.jsonl", sc.ledger)
			ip := write("inputs.json", sc.inputs)
			if sc.wantErr {
				os.Remove(lp)
			}
			rep, err := loadShadowWeekSnapshot(lp, conf, ip)
			if sc.wantErr {
				if err == nil {
					t.Fatal("an unreadable ledger was forgiven")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if rep.Acquisition != sc.want {
				t.Fatalf("acquisition %q, want %q", rep.Acquisition, sc.want)
			}
			decision, notes := weekVerdict(rep)
			if sc.want == "supplied" {
				if tv := rep.Cost["mid"].TimeValue; tv != 0.5 {
					t.Fatalf("the runner priced at %.3f, not the config's 0.5 dollars per minute", tv)
				}
				if decision != "remove" { // thin evidence by gates, but a real decision
					t.Fatalf("decision %s %v, want the gates' remove", decision, notes)
				}
				return
			}
			if decision != weekVerdictRemove {
				t.Fatalf("incomplete acquisition (%s) decided %s %v, want remove", sc.want, decision, notes)
			}
		})
	}
}

func TestShadowWeekDamagedWinningSnapshotCannotSwitch(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var ledger strings.Builder
	add := func(row Row) {
		t.Helper()
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		ledger.Write(b)
		ledger.WriteByte('\n')
	}
	in := suppliedMeta()
	in.Benchmarks = map[string]map[string]map[string]weekSamples{"regular": {}}
	for _, tier := range Tiers {
		in.Benchmarks["regular"][tier] = map[string]weekSamples{modeWithShadow: {new(2.0)}, modeNoShadow: {new(1.0)}}
		for i := range 25 {
			ts := shadowWeekStart - 1000 + float64(i)
			for _, model := range []string{"priced", "cheap"} {
				add(weekRow("native-hist", ts, "code", tier, "gw", model, Row{"accepted": true, "accepted_at": ts + 20, "finished": ts + 10}))
			}
			ts += 1100
			add(weekRow("native-week", ts, "code", tier, "gw", "priced", Row{"accepted": true, "accepted_at": ts + 20,
				"finished": ts + 10, "shadow": Row{"profile": "gw", "model": "cheap"}}))
		}
	}
	meta, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	ip := write("inputs.json", meta)
	cp := write("config.json", []byte(`{}`))
	load := func(extra string) *weekReport {
		t.Helper()
		rep, err := loadShadowWeekSnapshot(write("ledger.jsonl", []byte(ledger.String()+extra)), cp, ip)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if decision, reasons := weekVerdict(load("")); decision != weekVerdictSwitch {
		t.Fatalf("control should switch: %s %v", decision, reasons)
	}
	for _, damage := range []struct{ field, value string }{
		{"model", `4`}, {"tier", `"unknown"`}, {"ts", `null`}, {"id", `null`},
		{"accepted_at", `"soon"`}, {"finished", `[]`}, {"shadow", `{"model":"cheap"}`},
		{"shadow", `{"profile":"gw","model":17}`},
	} {
		t.Run(damage.field+damage.value, func(t *testing.T) {
			row := Row{"id": "native-bad", "profile": "gw", "model": "priced", "ts": shadowWeekStart + 5, "kind": "code", "tier": "mid"}
			row[damage.field] = json.RawMessage(damage.value)
			b, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			rep := load(string(b) + "\n")
			if decision, notes := weekVerdict(rep); rep.Acquisition != "partial" || decision != weekVerdictRemove {
				t.Fatalf("damaged export: acquisition %s, decision %s %v", rep.Acquisition, decision, notes)
			}
		})
	}
}

func TestShadowWeekPaidPriceMustBeExplicitAndValid(t *testing.T) {
	w := shadowWeekStart
	rows := append(historyOf("priced", true, 6, 1, w-1000), historyOf("cheap", true, 6, 1, w-1000)...)
	rows = append(rows, weekRow("native-priced", w+100, "code", "mid", "gw", "priced", Row{
		"accepted": true, "accepted_at": w + 120, "finished": w + 110, "shadow": Row{"profile": "gw", "model": "cheap"},
	}))
	for _, tc := range []struct {
		field string
		valid bool
	}{
		{"", false}, {`,"price":null`, false}, {`,"price":-1`, false}, {`,"price":0`, true}, {`,"price":10`, true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			var m weekMeta
			if err := json.Unmarshal([]byte(`{"class":"api","known_price":true`+tc.field+`}`), &m); err != nil {
				t.Fatal(err)
			}
			in := suppliedMeta()
			in.Options["gw/priced"] = m
			r := shadowWeekReport(rows, in)
			c := r.Cost["mid"]
			if (c.PairedRows == 1) != tc.valid || (c.Observed.Attempts == 1) != tc.valid || (r.Regret["mid"].Scoreable == 1) != tc.valid {
				t.Fatalf("priced=%v: cost %+v, regret %+v", tc.valid, c, r.Regret["mid"])
			}
			if !tc.valid && c.Unavailable.UnknownPrice != 1 {
				t.Fatalf("missing price was not reported: %+v", c.Unavailable)
			}
		})
	}
}

func TestShadowWeekTimingRequiresValidDurationsInBothModes(t *testing.T) {
	for _, bad := range []string{`null`, `-1`} {
		for _, mode := range []string{modeWithShadow, modeNoShadow} {
			t.Run(mode+bad, func(t *testing.T) {
				var samples weekSamples
				if err := json.Unmarshal([]byte(`[0,`+bad+`,2]`), &samples); err != nil {
					t.Fatal(err)
				}
				in := suppliedMeta()
				valid := weekSamples{new(0.0), new(1.0), new(2.0)}
				modes := map[string]weekSamples{modeWithShadow: valid, modeNoShadow: valid}
				modes[mode] = samples
				in.Benchmarks = map[string]map[string]map[string]weekSamples{"regular": {"mid": modes}}
				lat := shadowWeekReport(nil, in).Latency["mid"].Sizes["regular"]
				if lat.Status != "unavailable" || !strings.Contains(lat.Reason, "invalid timing sample") {
					t.Fatalf("invalid pair measured: %+v", lat)
				}
				winning := favourableWeek()
				winning.Latency["mid"].Sizes["regular"] = lat
				if got, why := weekVerdict(winning); got != weekVerdictRemove {
					t.Fatalf("invalid timing allowed a switch: %s %v", got, why)
				}
			})
		}
	}
	for _, n := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, ok := (weekSamples{&n}).durations(); ok {
			t.Errorf("accepted non-finite timing %v", n)
		}
	}
}
