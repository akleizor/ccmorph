package router

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRouteStateUnifiedCooldownAndCapability(t *testing.T) {
	hookEnv(t, true)
	now := 1_700_000_000.0

	// Active cooldown on model key sets unified CooldownUntil and blocks.
	until := markBackoffWithMin("gw/m1", now, "error", 0)
	st := readRouteState("gw", "m1", "", now+1)
	if st.CooldownUntil != until || st.Streak != 1 || st.Reason != "error" || !st.blocked(now+1) {
		t.Fatalf("unexpected active cooldown state: %+v (want until=%v)", st, until)
	}
	if st.blocked(until) {
		t.Fatalf("cooldown must expire at CooldownUntil=%v: %+v", until, st)
	}

	// Half-open probe lease extends unified CooldownUntil without changing Until.
	probeAt := until + 5
	if !claimProbeLeaseKeys([]string{"gw/m1"}, probeAt) {
		t.Fatal("expected probe lease claim to succeed after cooldown expiry")
	}
	leased := readRouteState("gw", "m1", "", probeAt+1)
	wantLease := probeAt + probeLeaseSec
	if leased.CooldownUntil != wantLease || leased.ProbeLeaseUntil != wantLease || !leased.blocked(probeAt+1) {
		t.Fatalf("probe lease did not unify into CooldownUntil: %+v (want %v)", leased, wantLease)
	}
	if leased.blocked(wantLease) {
		t.Fatalf("probe lease must expire at %v: %+v", wantLease, leased)
	}

	// Effort-scoped capability block isolates medium from low.
	markCapabilityUnsupported("gw", "m2", "medium", "effort medium unsupported", now)
	med := readRouteState("gw", "m2", "medium", now)
	low := readRouteState("gw", "m2", "low", now)
	if med.CapabilityReason != "effort medium unsupported" || !med.blocked(now) {
		t.Fatalf("expected medium capability block, got %+v", med)
	}
	if low.CapabilityReason != "" || low.blocked(now) {
		t.Fatalf("low effort must stay unblocked, got %+v", low)
	}

	// Eligibility gate preserves exact drop reasons.
	p := Profile{Name: "gw", Enabled: true}
	if got := checkRouteEligibility(p, "m2", "medium", now); got != "effort medium unsupported" {
		t.Fatalf("medium drop reason = %q, want effort medium unsupported", got)
	}
	if got := checkRouteEligibility(p, "m1", "", now+1); got != "cooling down" {
		t.Fatalf("model cooldown drop reason = %q, want cooling down", got)
	}
	markBackoffWithMin("gw/m2@high", now, "error", 0)
	if got := checkRouteEligibility(p, "m2", "high", now+1); got != "cooling down at effort high" {
		t.Fatalf("effort cooldown drop reason = %q, want cooling down at effort high", got)
	}
	if got := checkRouteEligibility(p, "m2", "low", now+1); got != "" {
		t.Fatalf("expected m2/low eligible, got %q", got)
	}
}

func TestUnavailableRecordPreservesDiskSchema(t *testing.T) {
	hookEnv(t, true)
	now := 1_700_000_000.0
	var writeErr error
	if !withLock(func() {
		writeErr = writeUnavailable(unavailableRecord{
			Key:             "gw/m1",
			Until:           now + 900,
			Streak:          2,
			Reason:          quotaBackoffReason,
			UpdatedAt:       now,
			ProbeLeaseUntil: now + 120,
		})
	}) || writeErr != nil {
		t.Fatalf("writeUnavailable failed: %v", writeErr)
	}
	raw, err := os.ReadFile(unavailablePath("gw/m1"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"key", "until", "streak", "reason", "updated_at", "probe_lease_until", "rev"} {
		if _, ok := fields[k]; !ok {
			t.Fatalf("missing disk JSON key %q in %s", k, string(raw))
		}
	}
}

func TestRollingStatsUsesExistingBanditStats(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()
	if err := ledgerAppend(Row{
		"id": "r1", "ts": now - 10, "finished": now - 4,
		"profile": "gw", "model": "m1", "domain": "code", "tier": "mid",
		"outcome": "completed", "in_tok": 1000.0, "out_tok": 200.0,
	}); err != nil {
		t.Fatal(err)
	}
	stats := banditStatsFor(ledgerPath())
	if stats.allDur.n != 1 || stats.allTokens.n != 1 {
		t.Fatalf("expected banditStatsFor to aggregate ledger row, got dur.n=%v tokens.n=%v", stats.allDur.n, stats.allTokens.n)
	}
}

func TestClassifyOutcomeCoversScopeAndFailoverMatrix(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		legacy   string
		phase    ExecPhase
		cause    FailureCause
		scope    FailureScope
		failover bool
		kind     string
	}{
		{"empty legacy", "ok", "", PhaseNotStarted, CauseNone, ScopeNone, false, ""},
		{"local ticket refusal", "ccmorph refused this request locally (402)", "quota", PhaseNotStarted, CauseBudgetExceeded, ScopeNone, false, "budget_exceeded"},
		{"balance 402", "HTTP 402 insufficient balance", "error", PhaseNotStarted, CauseBalance, ScopeProvider, true, "quota"},
		{"quota started no failover", "429 rate limit", "quota", PhaseStarted, CauseQuota, ScopeModel, false, "quota"},
		{"auth 401 provider scope", "API error: 401 unauthorized", "auth", PhaseNotStarted, CauseAuth, ScopeProvider, true, "auth"},
		{"auth 403 model scope", "API error: 403 forbidden", "auth", PhaseNotStarted, CauseAuth, ScopeModel, true, "auth"},
		{"effort unsupported", "API error: 400 invalid reasoning_effort", "error", PhaseNotStarted, CauseEffortUnsupported, ScopeModelEffort, true, "error"},
		{"model unsupported", "model 'foo' is not served by gw", "error", PhaseNotStarted, CauseModelUnsupported, ScopeModel, true, "error"},
		{"request invalid", "API error: 400 prompt is too long", "error", PhaseNotStarted, CauseRequestInvalid, ScopeNone, false, "error"},
		{"launcher auth", "not signed in; run ccmorph login", "error", PhaseNotStarted, CauseAuth, ScopeProvider, true, "auth"},
		{"timeout", "timed out", "timeout", PhaseUnknown, CauseTimeout, ScopeModel, false, "timeout"},
		{"empty", "", "empty", PhaseUnknown, CauseEmpty, ScopeModel, false, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyOutcome(tc.text, tc.legacy, tc.phase)
			if got.Cause != tc.cause || got.Scope != tc.scope || got.Failover != tc.failover || got.LegacyKind != tc.kind {
				t.Fatalf("got %+v, want cause=%v scope=%v failover=%v kind=%q", got, tc.cause, tc.scope, tc.failover, tc.kind)
			}
		})
	}
}
