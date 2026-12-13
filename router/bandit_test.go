package router

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func banditRows(t *testing.T, rows ...Row) []banditRow {
	t.Helper()
	var out []banditRow
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var br banditRow
		if err := json.Unmarshal(b, &br); err != nil {
			t.Fatal(err)
		}
		out = append(out, br)
	}
	return out
}

func TestReliabilityAndQualityEvidenceSeparation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		row      Row
		relPass  bool
		relOK    bool
		qualPass bool
		qualW    float64
		qualOK   bool
	}{
		{"accepted beats wrong verdict", Row{"outcome": "completed", "verdict": "wrong", "accepted": true}, true, true, true, 1.0, true},
		{"decider pass", Row{"outcome": "completed", "verdict": "pass"}, true, true, true, 0.5, true},
		{"decider wrong", Row{"outcome": "quality_fail", "verdict": "wrong"}, true, true, false, 0.5, true},
		{"format verdict is NOT quality evidence", Row{"outcome": "completed", "verdict": "format"}, true, true, false, 0, false},
		{"unjudged completed counts reliability only", Row{"outcome": "completed"}, true, true, false, 0, false},
		{"legacy quality bool", Row{"outcome": "completed", "quality": false}, true, true, false, 0.5, true},
		{"hard timeout fails reliability only", Row{"outcome": "error", "failure": "timeout"}, false, true, false, 0, false},
		{"quota refusal counts nothing", Row{"outcome": "error", "failure": "quota", "accepted": false}, false, false, false, 0, false},
		{"auth refusal counts nothing", Row{"outcome": "auth"}, false, false, false, 0, false},
		{"cancelled counts nothing", Row{"outcome": "error", "failure": "aborted"}, false, false, false, 0, false},
		{"unsettled counts nothing", Row{"outcome": nil}, false, false, false, 0, false},
	} {
		br := banditRows(t, tc.row)[0]
		rp, rok := br.reliabilityEvidence()
		qp, qw, qok := br.qualityEvidence()
		if rp != tc.relPass || rok != tc.relOK {
			t.Errorf("%s: reliability = (%v, %v), want (%v, %v)", tc.name, rp, rok, tc.relPass, tc.relOK)
		}
		if qp != tc.qualPass || qw != tc.qualW || qok != tc.qualOK {
			t.Errorf("%s: quality = (%v, %v, %v), want (%v, %v, %v)", tc.name, qp, qw, qok, tc.qualPass, tc.qualW, tc.qualOK)
		}
	}
}

func TestRefusedOrCancelledRoutesAreNotTimedAndMinutesAreKindTierNotPerModel(t *testing.T) {
	rows := []Row{
		{"profile": "gw", "model": "slow-opus", "kind": "code", "tier": "mid", "ts": 0.0, "finished": 600.0, "outcome": "completed"},
		{"profile": "gw", "model": "fast-sonnet", "kind": "code", "tier": "mid", "ts": 0.0, "finished": 120.0, "outcome": "completed"},
	}
	for range 20 {
		rows = append(rows, Row{"profile": "gw", "model": "fast-sonnet", "kind": "code", "tier": "mid", "ts": 0.0, "finished": 1.0, "outcome": "error", "failure": "aborted"})
	}
	s := loadBanditStats(banditRows(t, rows...))
	// Both models share the same (kind, tier) mean — per-model wait time does not distort scoring.
	task := Task{Kind: "code", Tier: "mid"}
	opts := []Option{
		{Profile: "gw", Model: "slow-opus", Class: "free", Rank: 1},
		{Profile: "gw", Model: "fast-sonnet", Class: "free", Rank: 1},
	}
	scoreOptions(Config{}, opts, task, s)
	if opts[0].WaitMin != opts[1].WaitMin {
		t.Fatalf("per-model durations leaked into WaitMin: opus=%.2f sonnet=%.2f", opts[0].WaitMin, opts[1].WaitMin)
	}
	if opts[0].WaitMin < 5.5 {
		t.Fatalf("cancelled routes poisoned taskMinutes: got %.2f min", opts[0].WaitMin)
	}
}

func TestWorkedScoringCases(t *testing.T) {
	now := 10_000.0
	task := Task{Kind: "code", Tier: "mid"}

	t.Run("fresh window costs lambda=0 and beats free in 1c tie band via runway", func(t *testing.T) {
		p := Profile{Name: "codex", Class: "subscription", Windows: []Window{
			{Name: "7d", Used: 0.0, ResetsAt: now + 7*86400, Length: 7 * 86400},
		}}
		r, lam, win, unknown := quotaPrice(p, now, "gpt")
		if unknown || r != 1.0 || lam != 0 || win != "7d" {
			t.Fatalf("fresh window = (R=%.2f lam=%.2f win=%q unknown=%v), want (1.0, 0, 7d, false)", r, lam, win, unknown)
		}
		opts := []Option{
			{Profile: "llmgate", Model: "claude-sonnet-5", Class: "free", Family: "claude", Rank: 1, Lambda: 0, Runway: 0, Price: 6},
			{Profile: "codex", Model: "claude-sonnet-5", Class: "subscription", Family: "claude", Rank: 1, Lambda: lam, Runway: r, RunwayWindow: win, Price: 6},
		}
		scoreOptions(Config{}, opts, task, loadBanditStats(nil))
		ranked := Choose(opts, nil)
		if ranked[0].Profile != "codex" || ranked[0].TieReason != "tie → runway" {
			t.Fatalf("expected fresh subscription to win tie via runway, got %+v", ranked)
		}
	})

	t.Run("near expiry with quota left has large runway and lambda=0", func(t *testing.T) {
		p := Profile{Name: "expiring", Class: "subscription", Windows: []Window{
			{Name: "7d", Used: 0.50, ResetsAt: now + 0.10*7*86400, Length: 7 * 86400},
		}}
		r, lam, _, unknown := quotaPrice(p, now, "m")
		if unknown || lam != 0 || r < 4.9 {
			t.Fatalf("near expiry = (R=%.2f lam=%.2f unknown=%v), want R~5.0 lam=0", r, lam, unknown)
		}
	})

	t.Run("overburn window pays shadow price lambda=1-R and loses to free", func(t *testing.T) {
		p := Profile{Name: "hot", Class: "subscription", Windows: []Window{
			{Name: "7d", Used: 0.85, ResetsAt: now + 0.90*7*86400, Length: 7 * 86400},
		}}
		r, lam, win, unknown := quotaPrice(p, now, "m")
		if unknown || r > 0.2 || lam < 0.8 {
			t.Fatalf("overburn = (R=%.2f lam=%.3f unknown=%v), want R<0.2 lam>0.8", r, lam, unknown)
		}
		opts := []Option{
			{Profile: "hot", Model: "claude-sonnet-5", Class: "subscription", Rank: 1, Lambda: lam, Runway: r, RunwayWindow: win, Price: 10},
			{Profile: "llmgate", Model: "claude-sonnet-5", Class: "free", Rank: 1, Lambda: 0, Runway: 0, Price: 10},
		}
		scoreOptions(Config{}, opts, task, loadBanditStats(nil))
		ranked := Choose(opts, nil)
		if ranked[0].Profile != "llmgate" {
			t.Fatalf("free must beat overburned subscription: %+v", ranked)
		}
		if ranked[1].ExpectedCost-ranked[0].ExpectedCost <= tieBandUSD {
			t.Fatalf("overburn cost gap too small: %+v", ranked)
		}
	})

	t.Run("tie to runway spreads work across subscriptions ahead of free", func(t *testing.T) {
		opts := []Option{
			{Profile: "llmgate", Model: "m", Class: "free", Rank: 1, Lambda: 0, Runway: 0},
			{Profile: "codex", Model: "m", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.22, RunwayWindow: "7d"},
			{Profile: "agy", Pool: "agy:gemini", Model: "m", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.85, RunwayWindow: "7d"},
			{Profile: "unread", Model: "m", Class: "subscription", Rank: 1, Lambda: 0, Runway: 0, QuotaUnknown: true},
		}
		scoreOptions(Config{}, opts, task, loadBanditStats(nil))
		ranked := Choose(opts, nil)
		want := []string{"agy:gemini", "codex", "llmgate", "unread"}
		for i, w := range want {
			if ranked[i].RouterProfile() != w {
				t.Fatalf("position %d = %s, want %s (full: %+v)", i, ranked[i].RouterProfile(), w, ranked)
			}
		}
	})

	t.Run("new route starts at parity with clean incumbent and gateway outage stays isolated", func(t *testing.T) {
		var rows []Row
		// Incumbent llmgate/m has 10 clean completions; broken/m fails 5 times.
		for range 10 {
			rows = append(rows, Row{"profile": "llmgate", "model": "m", "kind": "code", "tier": "mid", "outcome": "completed"})
		}
		for range 5 {
			rows = append(rows, Row{"profile": "broken", "model": "m", "kind": "code", "tier": "mid", "outcome": "error", "failure": "timeout"})
		}
		s := loadBanditStats(banditRows(t, rows...))
		opts := []Option{
			{Profile: "llmgate", Model: "m", Class: "free", Rank: 1, Lambda: 0, Runway: 0},
			{Profile: "broken", Model: "m", Class: "subscription", Rank: 1, Lambda: 0, Runway: 2.0},
			{Profile: "freshsub", Model: "m", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.5},
		}
		scoreOptions(Config{}, opts, task, s)
		ranked := Choose(opts, nil)
		// freshsub starts at r=1.0 parity with clean llmgate and wins via runway; broken is demoted last.
		if ranked[0].Profile != "freshsub" || ranked[0].TieReason != "tie → runway" {
			t.Fatalf("untested healthy subscription must not be starved by another route's failures: %+v", ranked)
		}
		if ranked[len(ranked)-1].Profile != "broken" {
			t.Fatalf("broken route must rank last: %+v", ranked)
		}
		if opts[2].Reliability != 1.0 {
			t.Fatalf("freshsub reliability = %.3f, want 1.000 (outage bled in)", opts[2].Reliability)
		}
		if opts[1].Reliability >= 0.5 {
			t.Fatalf("broken route was not demoted: %.3f", opts[1].Reliability)
		}
	})

	t.Run("effort-suffixed model IDs share quality history with base model", func(t *testing.T) {
		topWriting := Task{Kind: "writing", Tier: "top"}
		var rows []Row
		// Base model gemini-4-neon earns strong accepted quality on llmgate; agy serves gemini-4-neon-xhigh.
		for range 6 {
			rows = append(rows, Row{
				"profile": "llmgate", "model": "gemini-4-neon", "kind": "writing", "tier": "top",
				"outcome": "completed", "accepted": true, "ts": 1000.0, "finished": 1900.0,
			})
		}
		s := loadBanditStats(banditRows(t, rows...))
		opts := []Option{
			{Profile: "llmgate", Model: "gemini-4-neon", Class: "free", Rank: 1, Lambda: 0, Runway: 0},
			{Profile: "agy", Pool: "agy:gemini", Model: "gemini-4-neon-xhigh", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.04, RunwayWindow: "7d"},
			{Profile: "agy", Pool: "agy:claude", Model: "claude-opus-5-5-high[1m]", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.00, RunwayWindow: "7d"},
		}
		scoreOptions(Config{}, opts, topWriting, s)
		if opts[0].Quality != opts[1].Quality {
			t.Fatalf("effort-suffixed model did not share quality with base model: base=%.3f suffixed=%.3f", opts[0].Quality, opts[1].Quality)
		}
		if opts[1].Quality <= opts[2].Quality {
			t.Fatalf("unrelated model wrongly shared quality: gemini=%.3f claude=%.3f", opts[1].Quality, opts[2].Quality)
		}
		ranked := Choose(opts, nil)
		if ranked[0].RouterProfile() != "agy:gemini" || ranked[0].TieReason != "tie → runway" {
			t.Fatalf("expiring agy:gemini should win tie over free llmgate once quality is shared: %+v", ranked)
		}
	})

	t.Run("proportional tie band spreads multi-dollar tasks to behind-pace subscriptions without letting overburn beat free", func(t *testing.T) {
		longTask := Task{Kind: "writing", Tier: "top"}
		// 20-minute task → waitCost = $1.00, ExpectedCost ≈ $1.30.
		// One decider pass (weight 0.5) on m-free gives q = 3.5/4.5 = 0.778 vs prior 0.750 on m-sub:
		// gap is ~3.7% (~$0.047 on a $1.29 task), outside fixed $0.01 yet inside the 5% tie band.
		rows := []Row{
			{"profile": "llmgate", "model": "m-free", "kind": "writing", "tier": "top", "outcome": "completed", "verdict": "pass", "ts": 1000.0, "finished": 2200.0},
			{"profile": "sub", "model": "m-sub", "kind": "writing", "tier": "top", "outcome": "completed", "ts": 1000.0, "finished": 2200.0},
		}
		s := loadBanditStats(banditRows(t, rows...))
		opts := []Option{
			{Profile: "llmgate", Model: "m-free", Class: "free", Rank: 1, Lambda: 0, Runway: 0, Price: 10},
			{Profile: "sub", Model: "m-sub", Class: "subscription", Rank: 1, Lambda: 0, Runway: 1.05, RunwayWindow: "7d", Price: 10},
			{Profile: "rank2", Model: "m-rank2", Class: "subscription", Rank: 2, Lambda: 0, Runway: 2.0, RunwayWindow: "7d", Price: 10},
		}
		scoreOptions(Config{}, opts, longTask, s)
		ranked := Choose(opts, nil)
		if ranked[0].Profile != "sub" || ranked[0].TieReason != "tie → runway" {
			t.Fatalf("behind-pace sub within 5%% tie band should beat free on multi-dollar task: %+v", ranked)
		}
		if ranked[len(ranked)-1].Profile != "rank2" {
			t.Fatalf("rank-2 option (12.5%%+ gap) must stay outside 5%% tie band: %+v", ranked)
		}
		// Mildly overburned subscription (R=0.95, λ=0.05) falls within 5% of free in dollars,
		// yet must NEVER outrank free via runway because R < 1 means ahead of pace.
		overburnOpts := []Option{
			{Profile: "llmgate", Model: "m-same", Class: "free", Rank: 1, Lambda: 0, Runway: 0, Price: 10},
			{Profile: "mildhot", Model: "m-same", Class: "subscription", Rank: 1, Lambda: 0.05, Runway: 0.95, RunwayWindow: "7d", Price: 10},
		}
		scoreOptions(Config{}, overburnOpts, longTask, s)
		rankedHot := Choose(overburnOpts, nil)
		if rankedHot[0].Profile != "llmgate" {
			t.Fatalf("overburned subscription (R<1) must never beat free gateway in tie band: %+v", rankedHot)
		}
	})

	t.Run("family rank prior differentiates rank 1, rank 2, and rank 3+", func(t *testing.T) {
		s := loadBanditStats(nil)
		opts := []Option{
			{Profile: "gw", Model: "m3", Class: "free", Rank: 3},
			{Profile: "gw", Model: "m2", Class: "free", Rank: 2},
			{Profile: "gw", Model: "m1", Class: "free", Rank: 1},
		}
		scoreOptions(Config{}, opts, task, s)
		ranked := Choose(opts, nil)
		if ranked[0].Model != "m1" || ranked[1].Model != "m2" || ranked[2].Model != "m3" {
			t.Fatalf("family prior order wrong: %+v", ranked)
		}
		if math.Abs(ranked[0].Quality-0.75) > 0.01 || math.Abs(ranked[1].Quality-0.667) > 0.01 || math.Abs(ranked[2].Quality-0.50) > 0.01 {
			t.Fatalf("unexpected prior qualities: %+v", ranked)
		}
	})

	t.Run("cold cache write is never double counted", func(t *testing.T) {
		rows := []Row{{
			"profile": "api", "model": "m", "kind": "code", "tier": "mid",
			"outcome": "completed", "in_tok": 20000, "out_tok": 10000, "cache_read": 0, "cache_write": 40000,
		}}
		s := loadBanditStats(banditRows(t, rows...))
		// Warm route pays only base tokens (shrunk toward all-rows mean 30k); cold adds cache_write*1.25 once.
		warm := Option{Profile: "api", Model: "m", Class: "api", Rank: 1, Lambda: 1, Price: 10, Cold: false}
		cold := Option{Profile: "api", Model: "m", Class: "api", Rank: 1, Lambda: 1, Price: 10, Cold: true}
		opts := []Option{warm, cold}
		scoreOptions(Config{}, opts, task, s)
		wantWarmCash := 30000.0 * 10 / 1e6                       // $0.30 (cache_write excluded)
		wantColdCash := (30000.0 + 40000.0*coldWrite) * 10 / 1e6 // $0.80 (cache_write added once)
		if math.Abs(opts[0].CashCost-wantWarmCash) > 1e-4 {
			t.Fatalf("warm CashCost = %.6f, want %.6f (cache_write leaked into base tokens)", opts[0].CashCost, wantWarmCash)
		}
		if math.Abs(opts[1].CashCost-wantColdCash) > 1e-4 {
			t.Fatalf("cold CashCost = %.6f, want %.6f", opts[1].CashCost, wantColdCash)
		}
	})

	t.Run("ceiling prior penalizes out-of-band tiers and monotone pooling promotes or demotes from real verdicts", func(t *testing.T) {
		midTask := Task{Kind: "code", Tier: "mid"}
		topTask := Task{Kind: "code", Tier: "top"}
		smallTask := Task{Kind: "code", Tier: "small"}

		// Day 0: ceiling=small gets Beta(1, 2)=0.333 at mid and Beta(1, 3)=0.250 at top (no family-rank lift),
		// while ceiling=mid gets familyPrior(1)=0.750 at mid and small.
		empty := loadBanditStats(nil)
		oSmall := []Option{{Profile: "gw", Model: "deepseek-v4.1-flash", Class: "free", Rank: 1, Ceiling: "small"}}
		scoreOptions(Config{}, oSmall, midTask, empty)
		if math.Abs(oSmall[0].Quality-1.0/3.0) > 0.01 {
			t.Fatalf("gap=1 prior = %.3f, want 0.333", oSmall[0].Quality)
		}
		scoreOptions(Config{}, oSmall, topTask, empty)
		if math.Abs(oSmall[0].Quality-0.25) > 0.01 {
			t.Fatalf("gap=2 prior = %.3f, want 0.250", oSmall[0].Quality)
		}

		// Four accepted mid passes promote ceiling=small from 0.333 to 5/7 ≈ 0.714 at mid,
		// AND monotone pooling flows those passes downward to lift small as well.
		var rows []Row
		for range 4 {
			rows = append(rows, Row{"profile": "gw", "model": "deepseek-v4.1-flash", "kind": "code", "tier": "mid", "outcome": "completed", "accepted": true})
		}
		// One accepted fail at small flows upward to demote mid and top for bad-model.
		rows = append(rows, Row{"profile": "gw", "model": "bad-model", "kind": "code", "tier": "small", "outcome": "completed", "accepted": false})
		s := loadBanditStats(banditRows(t, rows...))

		scoreOptions(Config{}, oSmall, midTask, s)
		if math.Abs(oSmall[0].Quality-5.0/7.0) > 0.01 {
			t.Fatalf("4 accepted mid passes = %.3f, want ~0.714", oSmall[0].Quality)
		}
		scoreOptions(Config{}, oSmall, smallTask, s)
		if oSmall[0].Quality <= 0.85 { // Beta(3,1) + 4 passes = 7/8 = 0.875
			t.Fatalf("mid passes must pool downward to small: got %.3f", oSmall[0].Quality)
		}
		oBad := []Option{{Profile: "gw", Model: "bad-model", Class: "free", Rank: 1, Ceiling: "top"}}
		scoreOptions(Config{}, oBad, topTask, s)
		if math.Abs(oBad[0].Quality-3.0/5.0) > 0.01 { // Beta(3,1) + 1 fail from small = 3/5 = 0.600
			t.Fatalf("small fail must pool upward to top: got %.3f, want 0.600", oBad[0].Quality)
		}
	})
}

func TestLedgerMaintenanceStripsBriefPrunesOldAndCleansOrphans(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())

	now := nowSec()
	oldTS := now - 60*86400 // > 8 weeks
	recentTS := now - 3600
	ledgerAppend(Row{"id": "old-1", "ts": oldTS, "profile": "gw", "model": "m", "outcome": "completed", "brief": "ancient"})
	ledgerAppend(Row{"id": "settled-1", "ts": recentTS, "profile": "gw", "model": "m", "outcome": "completed", "brief": "legacy large brief"})
	ledgerAppend(Row{"id": "open-1", "ts": recentTS, "profile": "gw", "model": "m", "outcome": nil, "brief": "still open"})

	// Settling a row via ledgerUpdate strips its brief immediately.
	ledgerUpdate("open-1", Row{"outcome": "completed", "finished": now})
	for _, r := range readRows(ledgerPath()) {
		if r["id"] == "open-1" {
			if _, has := r["brief"]; has {
				t.Fatalf("settling a row must strip brief: %+v", r)
			}
		}
	}

	// Orphan temp file (>10m old) and expired backoff file are removed; active backoff stays.
	orphan := filepath.Join(routerDir(), ".ledger-orphan")
	if err := os.WriteFile(orphan, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(orphan, oldTime, oldTime)
	markUnavailable("expired-prof", now-60)
	markUnavailable("active-prof", now+3600)

	maintainRouterState()

	rows := readRows(ledgerPath())
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows after pruning >8w row, got %d: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r["id"] == "old-1" {
			t.Fatalf("old row was not pruned: %+v", r)
		}
		if _, has := r["brief"]; has {
			t.Fatalf("settled row still holds brief after maintenance: %+v", r)
		}
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan temp file was not removed: %v", err)
	}
	if _, err := os.Stat(unavailablePath("expired-prof")); !os.IsNotExist(err) {
		t.Fatalf("expired backoff file was not removed: %v", err)
	}
	if unavailableUntil("active-prof") <= now {
		t.Fatal("active backoff file was wrongly removed")
	}
}
