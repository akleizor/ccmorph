package router

// The step-3 decision rule and the verdict it produced on 2026-12-03.
//
//	switch — every tier clears every gate and at least one strictly improves.
//	remove — any other result, including missing or partial acquisition.
//
// The gate set, per tier, all required: paired coverage ≥ 50% of the tier's
// execution rows with a recorded shadow; ≥ 20 paired evidence-weight units
// with ≥ 5 strong real units and ≥ 5 strong peer (shadow) units; no weighted
// pass-rate drop and none under strong-only evidence; cost per passed task
// non-increasing under the adverse cold bound (real warm, shadow cold);
// nonpositive mean regret under that same bound; and p95 no more than 25 ms
// behind the no-shadow run on every fixture size, staying under the 16 s
// hook budget. A supplied snapshot missing a measurement is a failed gate —
// unproven is not favoured.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	weekVerdictSwitch = "switch"
	weekVerdictRemove = "remove"
)

const (
	weekMinCoverage     = 0.50
	weekMinPairedWeight = 20.0
	weekMinStrong       = 5.0
	weekLatencyMarginMS = 25.0
	weekHookBudgetMS    = 16000.0
	weekVerdictEps      = 1e-9
)

// weekTierGates returns the tier's failed gates and whether it strictly
// improved (better pass rate, cheaper bound cost per pass, or negative bound
// regret — equality is a hold, not an improvement).
func weekTierGates(r *weekReport, tier string) (fails []string, strict bool) {
	counts, pass, cost, reg, lat := r.TierCounts[tier], r.Pass[tier], r.Cost[tier], r.Regret[tier], r.Latency[tier]
	if counts == nil || pass == nil || cost == nil || reg == nil || lat == nil {
		return []string{tier + ": no report for this tier"}, false
	}
	if counts.WithShadow == 0 {
		return []string{tier + ": no recorded shadow picks in the window"}, false
	}
	if cov := float64(pass.PairedRows) / float64(counts.WithShadow); cov < weekMinCoverage-1e-12 {
		fails = append(fails, fmt.Sprintf("%s: paired coverage %.3f is below %.2f of the %d execution rows with a shadow", tier, cov, weekMinCoverage, counts.WithShadow))
	}
	if pass.ShadowPaired.Weight < weekMinPairedWeight-1e-12 {
		fails = append(fails, fmt.Sprintf("%s: paired weight units %.3f are below %.0f", tier, pass.ShadowPaired.Weight, weekMinPairedWeight))
	}
	if pass.StrongReal.Weight < weekMinStrong-1e-12 {
		fails = append(fails, fmt.Sprintf("%s: strong real units %.3f are below %.0f", tier, pass.StrongReal.Weight, weekMinStrong))
	}
	if pass.StrongShadow.Weight < weekMinStrong-1e-12 {
		fails = append(fails, fmt.Sprintf("%s: strong peer units %.3f are below %.0f", tier, pass.StrongShadow.Weight, weekMinStrong))
	}
	if pass.ShadowPaired.Rate < pass.RealPaired.Rate-weekVerdictEps {
		fails = append(fails, fmt.Sprintf("%s: weighted pass rate dropped %.6f -> %.6f", tier, pass.RealPaired.Rate, pass.ShadowPaired.Rate))
	}
	if pass.StrongShadow.Rate < pass.StrongReal.Rate-weekVerdictEps {
		fails = append(fails, fmt.Sprintf("%s: strong-only pass rate dropped %.6f -> %.6f", tier, pass.StrongReal.Rate, pass.StrongShadow.Rate))
	}
	bound := cost.ColdShadow // the adverse bound: the real arm warm, the shadow arm cold
	for _, side := range []struct {
		name string
		blk  weekCostBlock
	}{{"real", bound.Real}, {"shadow", bound.Shadow}} {
		if side.blk.Status != "measured" {
			fails = append(fails, tier+": cost per pass is not measured under the cold bound ("+side.name+": "+side.blk.Reason+")")
		}
	}
	if bound.Real.Status == "measured" && bound.Shadow.Status == "measured" {
		if bound.Shadow.DollarsPerPass > bound.Real.DollarsPerPass+weekVerdictEps {
			fails = append(fails, fmt.Sprintf("%s: cost per passed task rose under the bound %.6f -> %.6f", tier, bound.Real.DollarsPerPass, bound.Shadow.DollarsPerPass))
		}
	}
	if reg.Status != "measured" {
		fails = append(fails, tier+": regret is not measured ("+reg.Reason+")")
	} else if reg.MeanGapBound > weekVerdictEps {
		fails = append(fails, fmt.Sprintf("%s: mean regret under the bound is positive (%.6f)", tier, reg.MeanGapBound))
	}
	if len(lat.Sizes) == 0 {
		fails = append(fails, tier+": no paired latency sizes")
	}
	sizes := mapsKeys(lat.Sizes)
	slices.Sort(sizes)
	for _, sz := range sizes {
		s := lat.Sizes[sz]
		if s.Status != "measured" {
			fails = append(fails, tier+": latency is not measured on the "+sz+" fixture ("+s.Reason+")")
			continue
		}
		if s.WithMinus > weekLatencyMarginMS+weekVerdictEps {
			fails = append(fails, fmt.Sprintf("%s/%s: p95 is %.3f ms behind the no-shadow run, over the %.0f ms margin", tier, sz, s.WithMinus, weekLatencyMarginMS))
		}
		if s.P95WithShadow >= weekHookBudgetMS {
			fails = append(fails, fmt.Sprintf("%s/%s: p95 %.0f ms reaches the %.0f ms hook budget", tier, sz, s.P95WithShadow, weekHookBudgetMS))
		}
	}
	// A strict improvement must pay on both axes: better pass rate or cheaper
	// cost per passed task, and negative regret under the bound. A rate tick
	// paid for by positive (or even exactly zero) mean regret is not proof.
	betterPass := pass.ShadowPaired.Rate > pass.RealPaired.Rate+weekVerdictEps
	betterCost := bound.Real.Status == "measured" && bound.Shadow.Status == "measured" &&
		bound.Shadow.DollarsPerPass < bound.Real.DollarsPerPass-weekVerdictEps
	betterRegret := reg.Status == "measured" && reg.MeanGapBound < -weekVerdictEps
	strict = (betterPass || betterCost) && betterRegret
	return fails, strict
}

func mapsKeys[V any](m map[string]V) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// weekVerdict applies the decision rule to a report.
func weekVerdict(r *weekReport) (string, []string) {
	if r.Acquisition != "supplied" {
		return weekVerdictRemove, []string{"acquisition is " + r.Acquisition + ": no complete week shows the shadow winning, so it is not favoured"}
	}
	var fails []string
	strict := 0
	for _, tier := range Tiers {
		f, s := weekTierGates(r, tier)
		fails = append(fails, f...)
		if s {
			strict++
		}
	}
	switch {
	case len(fails) == 0 && strict > 0:
		return weekVerdictSwitch, nil
	case len(fails) == 0:
		return weekVerdictRemove, []string{"no tier strictly improved"}
	default:
		return weekVerdictRemove, fails
	}
}

func weekIssue910Disposition(decision string) string {
	if decision == weekVerdictSwitch {
		return "close"
	}
	return "leave_open"
}

// favourableWeek is a complete supplied snapshot that clears every gate with
// a strict improvement on every tier; the scenario table breaks one gate at a
// time and expects each break to change the decision.
func favourableWeek() *weekReport {
	r := emptyWeekReport("supplied")
	for _, tier := range Tiers {
		r.TierCounts[tier] = &weekTierCounts{WindowRows: 40, Execution: 38, WithShadow: 36, Agreement: 2}
		r.Pass[tier] = &weekTierPass{PairedRows: 34,
			RealPaired:   weekSideStat{Rows: 34, Passes: 24, Weight: 34, Rate: 24.0 / 34},
			ShadowPaired: weekSideStat{Rows: 34, Passes: 24.5, Weight: 34, Rate: 24.5 / 34},
			StrongReal:   weekSideStat{Rows: 8, Passes: 5.5, Weight: 8, Rate: 5.5 / 8},
			StrongShadow: weekSideStat{Rows: 8, Passes: 5.6, Weight: 8, Rate: 5.6 / 8}}
		r.Cost[tier] = &weekTierCost{PairedRows: 34, ColdShadow: weekCostPair{
			Real:   weekCostBlock{Status: "measured", DollarsPerPass: 1.20},
			Shadow: weekCostBlock{Status: "measured", DollarsPerPass: 1.10}}}
		r.Regret[tier] = &weekTierRegret{Status: "measured", PairedRows: 34, Scoreable: 34, MeanGap: -0.05, MeanGapBound: -0.05}
		r.Latency[tier] = &weekTierLatency{Sizes: map[string]weekLatencySize{
			"regular": {Status: "measured", P95WithShadow: 20.1, P95WithoutShadow: 5.1, WithMinus: 15.0, Samples: 60},
			"scaled":  {Status: "measured", P95WithShadow: 39.0, P95WithoutShadow: 19.0, WithMinus: 20.0, Samples: 60}}}
	}
	return r
}

func TestShadowWeekDecisionRuleScenarios(t *testing.T) {
	setTier := func(r *weekReport, f func(*weekReport, string)) {
		for _, tier := range Tiers {
			f(r, tier)
		}
	}
	for _, sc := range []struct {
		name string
		mut  func(r *weekReport)
		want string // weekVerdictSwitch or weekVerdictRemove
	}{
		{"every gate passes and a tier strictly improves", nil, weekVerdictSwitch},
		{"weighted pass rate drops", func(r *weekReport) {
			r.Pass["mid"].ShadowPaired.Rate = r.Pass["mid"].RealPaired.Rate - 0.1
		}, weekVerdictRemove},
		{"strong-only pass rate drops", func(r *weekReport) {
			r.Pass["mid"].StrongShadow.Rate = r.Pass["mid"].StrongReal.Rate - 0.1
		}, weekVerdictRemove},
		{"paired weight under 20 units", func(r *weekReport) {
			r.Pass["mid"].ShadowPaired.Weight = 19.9
		}, weekVerdictRemove},
		{"strong units under 5", func(r *weekReport) {
			r.Pass["mid"].StrongReal.Weight = 4.9
		}, weekVerdictRemove},
		{"strong peer units under 5", func(r *weekReport) {
			r.Pass["mid"].StrongShadow.Weight = 4.9
		}, weekVerdictRemove},
		{"paired coverage under half", func(r *weekReport) {
			r.Pass["mid"].PairedRows = 17 // 17/36
		}, weekVerdictRemove},
		{"cost per pass rises under the bound", func(r *weekReport) {
			r.Cost["mid"].ColdShadow.Shadow.DollarsPerPass = 1.30
		}, weekVerdictRemove},
		{"mean regret positive under the bound", func(r *weekReport) {
			r.Regret["mid"].MeanGapBound = 0.01
		}, weekVerdictRemove},
		{"latency past the 25 ms margin", func(r *weekReport) {
			s := r.Latency["mid"].Sizes["regular"]
			s.WithMinus = 26.0
			r.Latency["mid"].Sizes["regular"] = s
		}, weekVerdictRemove},
		{"latency reaches the hook budget", func(r *weekReport) {
			s := r.Latency["top"].Sizes["scaled"]
			s.P95WithShadow = 16000.0
			r.Latency["top"].Sizes["scaled"] = s
		}, weekVerdictRemove},
		{"a missing measurement on a supplied snapshot fails its tier", func(r *weekReport) {
			r.Cost["mid"].ColdShadow.Shadow = unavailableBlock("no paired scoreable rows")
			r.Regret["mid"] = &weekTierRegret{Status: "unavailable", Reason: "no paired scoreable rows"}
		}, weekVerdictRemove},
		{"a tier with no shadow picks cannot pass", func(r *weekReport) {
			r.TierCounts["small"] = &weekTierCounts{WindowRows: 3, Execution: 3}
		}, weekVerdictRemove},
		{"pass-rate gain with zero regret is not a strict improvement", func(r *weekReport) {
			setTier(r, func(r *weekReport, tier string) { r.Regret[tier].MeanGapBound = 0 })
		}, weekVerdictRemove},
		{"no tier strictly improved", func(r *weekReport) {
			setTier(r, func(r *weekReport, tier string) {
				p := r.Pass[tier]
				p.ShadowPaired.Rate, p.StrongShadow.Rate = p.RealPaired.Rate, p.StrongReal.Rate
				r.Cost[tier].ColdShadow.Shadow.DollarsPerPass = r.Cost[tier].ColdShadow.Real.DollarsPerPass
				r.Regret[tier].MeanGap, r.Regret[tier].MeanGapBound = 0, 0
			})
		}, weekVerdictRemove},
		{"gates hold exactly at every bound: not a switch without improvement", func(r *weekReport) {
			setTier(r, func(r *weekReport, tier string) {
				p := r.Pass[tier]
				p.PairedRows = 18 // 18/36 = 0.50 exactly
				p.ShadowPaired.Weight, p.StrongReal.Weight, p.StrongShadow.Weight = 20, 5, 5
				p.ShadowPaired.Rate, p.StrongShadow.Rate = p.RealPaired.Rate, p.StrongReal.Rate
				r.Cost[tier].ColdShadow.Shadow.DollarsPerPass = r.Cost[tier].ColdShadow.Real.DollarsPerPass
				r.Regret[tier].MeanGap, r.Regret[tier].MeanGapBound = 0, 0
				s := r.Latency[tier].Sizes["regular"]
				s.WithMinus = weekLatencyMarginMS // exactly the margin passes
				r.Latency[tier].Sizes["regular"] = s
			})
		}, weekVerdictRemove},
	} {
		t.Run(sc.name, func(t *testing.T) {
			r := favourableWeek()
			if sc.mut != nil {
				sc.mut(r)
			}
			got, notes := weekVerdict(r)
			if got != sc.want {
				t.Fatalf("decision %s, want %s: %v", got, sc.want, notes)
			}
			if sc.want == weekVerdictRemove && len(notes) == 0 {
				t.Error("a remove must say why")
			}
			if sc.want == weekVerdictSwitch && len(notes) != 0 {
				t.Errorf("a switch takes no notes: %v", notes)
			}
		})
	}
	for _, acq := range []string{"missing", "partial"} {
		r := favourableWeek()
		r.Acquisition = acq
		got, notes := weekVerdict(r)
		if got != weekVerdictRemove || len(notes) == 0 {
			t.Errorf("acquisition %s: got %s %v, want remove with a reason", acq, got, notes)
		}
	}
}

// The synthetic fixture is not a real week — and the rule says so on its own:
// the checked-in snapshot cannot clear the evidence-weight gate, so it judges
// remove. The real export never arrived, so the shipped verdict uses the
// missing-acquisition branch instead.
func TestShadowWeekDecisionOnTheSyntheticSnapshot(t *testing.T) {
	rows, in, _ := loadShadowWeekFixture(t)
	decision, notes := weekVerdict(shadowWeekReport(rows, in))
	if decision != weekVerdictRemove {
		t.Fatalf("the synthetic snapshot decided %s: %v", decision, notes)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "paired weight units") {
		t.Errorf("the fixture is thin on evidence weight; the rule should have caught that: %v", notes)
	}
}

func TestShadowWeekIssue910ClosesOnlyOnSwitch(t *testing.T) {
	winning := favourableWeek()
	missing := emptyWeekReport("missing")
	for _, tc := range []struct {
		report *weekReport
		want   string
	}{{winning, "close"}, {missing, "leave_open"}} {
		decision, _ := weekVerdict(tc.report)
		if got := weekIssue910Disposition(decision); got != tc.want {
			t.Errorf("%s: issue disposition = %q, want %q", decision, got, tc.want)
		}
	}
}

func TestShadowWeekVerdictFile(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "shadow_week_verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Acquisition string   `json:"acquisition"`
		Comparison  string   `json:"real_week_comparison"`
		Issue       int      `json:"issue"`
		Decision    string   `json:"decision"`
		Why         []string `json:"why"`
		Week        struct {
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"week"`
		Issue910 string `json:"issue_910_disposition"`
		Rule     struct {
			PairedCoverageMin  float64 `json:"paired_coverage_min"`
			PairedWeightMin    float64 `json:"paired_weight_min"`
			StrongUnitsMin     float64 `json:"strong_units_min"`
			StrongPeerUnitsMin float64 `json:"strong_peer_units_min"`
			LatencyMarginMS    float64 `json:"latency_margin_ms"`
			HookBudgetMS       float64 `json:"hook_budget_ms"`
		} `json:"decision_rule"`
		Run struct {
			Report       string `json:"report"`
			RealSnapshot string `json:"real_snapshot"`
		} `json:"run"`
		Synthetic struct {
			Decision string `json:"decision"`
			Note     string `json:"note"`
		} `json:"synthetic_fixture"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.Issue != 945 || v.Acquisition != "missing" || v.Comparison != "not_measured" || v.Decision != weekVerdictRemove {
		t.Fatalf("the checked-in verdict must record the missing-input fallback without claiming a real-week comparison: %+v", v)
	}
	if again, _ := weekVerdict(emptyWeekReport(v.Acquisition)); v.Decision != again {
		t.Errorf("the file records %q, the rule for %s acquisition says %q", v.Decision, v.Acquisition, again)
	}
	reasons := strings.Join(v.Why, "\n")
	for _, want := range []string{"2026-12-03", "no complete week export", "top tier", "0.446", "0.557"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("verdict reasons omit %q: %v", want, v.Why)
		}
	}
	if v.Issue910 != "leave_open" || v.Issue910 != weekIssue910Disposition(v.Decision) {
		t.Errorf("#910 disposition is %q; the switch never ran, it stays open", v.Issue910)
	}
	if want := time.Unix(int64(shadowWeekStart), 0).UTC().Format(time.RFC3339); v.Week.Start != want {
		t.Errorf("week start %q, want %q", v.Week.Start, want)
	}
	if want := time.Unix(int64(shadowWeekEnd), 0).UTC().Format(time.RFC3339); v.Week.End != want {
		t.Errorf("week end %q, want %q", v.Week.End, want)
	}
	for _, chk := range []struct {
		name string
		got  float64
		want float64
	}{
		{"paired coverage", v.Rule.PairedCoverageMin, weekMinCoverage},
		{"paired weight", v.Rule.PairedWeightMin, weekMinPairedWeight},
		{"strong units", v.Rule.StrongUnitsMin, weekMinStrong},
		{"strong peer units", v.Rule.StrongPeerUnitsMin, weekMinStrong},
		{"latency margin", v.Rule.LatencyMarginMS, weekLatencyMarginMS},
		{"hook budget", v.Rule.HookBudgetMS, weekHookBudgetMS},
	} {
		if math.Abs(chk.got-chk.want) > weekVerdictEps {
			t.Errorf("recorded %s bound %v, the rule uses %v", chk.name, chk.got, chk.want)
		}
	}
	for _, cmd := range []string{v.Run.Report, v.Run.RealSnapshot} {
		if !strings.Contains(cmd, "TestShadowWeek") {
			t.Errorf("a recorded command must name its test: %q", cmd)
		}
	}
	rows, in, _ := loadShadowWeekFixture(t)
	if again, _ := weekVerdict(shadowWeekReport(rows, in)); v.Synthetic.Decision != again {
		t.Errorf("the file records the synthetic fixture as %q, the rule now says %q", v.Synthetic.Decision, again)
	}
	if !strings.Contains(v.Synthetic.Note+" "+strings.Join(v.Why, " "), "synthetic") {
		t.Error("the verdict must say the synthetic fixture is not real-week evidence")
	}
}
