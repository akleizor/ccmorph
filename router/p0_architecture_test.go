package router

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/quota"
)

func TestAuthErrorFromQuotaDropsProfileBeforeLaunch(t *testing.T) {
	now := 1_700_000_000.0
	fresh401 := quota.Entry{
		Profile: "gw",
		GatewayProbeError: &quota.GatewayProbeError{
			Status: 401,
			Reason: "invalid api key",
		},
	}
	if got := profileAuthError(fresh401); !strings.Contains(got, "invalid api key") {
		t.Fatalf("fresh 401 auth error = %q, want invalid api key", got)
	}
	stale401 := fresh401
	stale401.Stale = true
	if got := profileAuthError(stale401); got != "" {
		t.Fatalf("stale 401 should not block: got %q", got)
	}
	signedOut := quota.Entry{Profile: "sub", Error: "not signed in"}
	if got := profileAuthError(signedOut); got != "not signed in" {
		t.Fatalf("signed out auth error = %q, want not signed in", got)
	}

	profiles := []Profile{
		{Name: "bad", Class: "api", Enabled: true, AuthError: "auth failed: invalid api key", Models: []string{"m1"}},
		{Name: "good", Class: "api", Enabled: true, Models: []string{"m2"}},
	}
	labels := func(_, m string) (Label, bool) {
		return Label{Family: "claude", Tier: "mid", Source: "config"}, true
	}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "mid"}, profiles, labels, map[string][]string{"code": {"claude"}}, now, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].Profile != "good" {
		t.Fatalf("opts = %+v, want only good", opts)
	}
	if !strings.Contains(strings.Join(dropped, "\n"), "bad: auth failed: invalid api key") {
		t.Fatalf("dropped = %v, want bad auth error", dropped)
	}
}

func TestFreshGatewayProbeErrorAndDepletedBalanceDropProfileBeforeLaunch(t *testing.T) {
	now := 1_700_000_000.0
	no := false
	yes := true
	cases := []struct {
		name    string
		entry   quota.Entry
		fresh   bool
		wantSub string
	}{
		{
			name: "fresh-502-gateway-error",
			entry: quota.Entry{
				Profile:           "gw502",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 502, Reason: "gateway answered 502"},
			},
			fresh:   true,
			wantSub: "gateway error: gateway answered 502",
		},
		{
			name: "stale-502-fails-open",
			entry: quota.Entry{
				Profile:           "gw502",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 502, Reason: "gateway answered 502"},
			},
			fresh:   false,
			wantSub: "",
		},
		{
			name: "fresh-unreachable-gateway",
			entry: quota.Entry{
				Profile: "gwdown",
				Checked: &no,
			},
			fresh:   true,
			wantSub: "gateway unreachable",
		},
		{
			name: "fresh-402-payment-required",
			entry: quota.Entry{
				Profile:           "gw402",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 402, Reason: "payment required"},
			},
			fresh:   true,
			wantSub: "gateway error: payment required",
		},
		{
			name: "stale-402-fails-open",
			entry: quota.Entry{
				Profile:           "gw402",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 402, Reason: "payment required"},
			},
			fresh:   false,
			wantSub: "",
		},
		{
			name: "fresh-429-balance-probe-error",
			entry: quota.Entry{
				Profile:           "gw429",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 429, Reason: "insufficient balance"},
			},
			fresh:   true,
			wantSub: "gateway error: insufficient balance",
		},
		{
			name: "fresh-401-handled-by-auth-error-not-probe-error",
			entry: quota.Entry{
				Profile:           "gw401",
				Checked:           &no,
				GatewayProbeError: &quota.GatewayProbeError{Status: 401, Reason: "sign-in refused"},
			},
			fresh:   true,
			wantSub: "",
		},
		{
			name: "fresh-depleted-balance",
			entry: quota.Entry{
				Profile: "ds",
				Checked: &yes,
				Balance: "¥0.00",
			},
			fresh:   true,
			wantSub: "account balance depleted (¥0.00)",
		},
		{
			name: "fresh-funded-balance-allowed",
			entry: quota.Entry{
				Profile: "ds",
				Checked: &yes,
				Balance: "¥40.75",
			},
			fresh:   true,
			wantSub: "",
		},
		{
			name: "stale-entry-flag-fails-open",
			entry: quota.Entry{
				Profile: "ds",
				Stale:   true,
				Balance: "$0.00",
			},
			fresh:   true,
			wantSub: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := profileProbeError(tc.entry, tc.fresh)
			if tc.wantSub == "" && got != "" {
				t.Fatalf("got %q, want empty", got)
			}
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Fatalf("got %q, want substring %q", got, tc.wantSub)
			}
		})
	}

	profiles := []Profile{
		{Name: "empty", Class: "budget", Enabled: true, ProbeError: "account balance depleted ($0.00)", Models: []string{"m1"}},
		{Name: "down", Class: "budget", Enabled: true, ProbeError: "gateway unreachable", Models: []string{"m1"}},
		{Name: "good", Class: "budget", Enabled: true, Models: []string{"m2"}},
	}
	labels := func(_, m string) (Label, bool) {
		return Label{Family: "claude", Tier: "mid", Source: "config"}, true
	}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "mid"}, profiles, labels, map[string][]string{"code": {"claude"}}, now, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].Profile != "good" {
		t.Fatalf("opts = %+v, want only good", opts)
	}
	joined := strings.Join(dropped, "\n")
	if !strings.Contains(joined, "empty: account balance depleted ($0.00)") || !strings.Contains(joined, "down: gateway unreachable") {
		t.Fatalf("dropped = %v, want empty and down probe errors", dropped)
	}
}

func TestStaleQuotaDoesNotRejectExplicitPin(t *testing.T) {
	root := hookEnv(t, true)
	now := int64(nowSec())
	used := 0.2
	reset := now + 3600
	readAt := now - 7200
	staleCache := map[string]quota.Entry{
		"agy": {
			Profile: "agy",
			Kind:    "subscription",
			Stale:   true,
			Windows: []quota.Window{
				{ID: "7d", Label: "7d Gemini", Used: &used, ResetsAt: &reset, Models: []string{"gemini-4-hydrogen-high"}},
			},
			ReadAt: &readAt,
		},
	}
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), staleCache); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "agy.conf"),
		[]byte("type=provider\nprovider=antigravity\nmodel=gemini-4-hydrogen-high\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if live := enumeratedProviderModels("agy"); live != nil {
		t.Fatalf("stale quota reading should not enumerate models: got %v", live)
	}
	if _, _, err := checkExplicitPin(Config{}, "agy", "gemini-4-neon"); err != nil {
		t.Fatalf("stale quota reading unexpectedly rejected explicit pin: %v", err)
	}
}

func TestEffortUnsupportedIsScopedToEffortAndNotClearedByOtherEffort(t *testing.T) {
	root := hookEnv(t, true)
	writeMSProvider(t, root)
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Order:    []string{msModelA, msModelB},
		Profiles: map[string]ProfileConfig{msProfile: {Class: "free"}},
		Labels: map[string]Label{
			msModelA: {Family: "glm", Tier: "mid", Source: "config"},
			msModelB: {Family: "gemini", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	// msModelA rejects medium with [1210] (synthetic turn + 0 tokens), but accepts low!
	fakeWorker(t, `echo "$2 $4 $7" >> "`+runs+`"
if [ "$4" = "`+msModelA+`" ] && [ "$7" = "medium" ]; then
  echo '{"type":"assistant","message":{"model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"API Error: 400 {\"error\":{\"code\":\"1210\",\"message\":\"This model always engages in thinking and cannot be disabled; please use low, high, or max.\"}}"}]},"error":"invalid_request"}'
  echo '{"type":"result","is_error":true,"result":"API Error: 400 {\"error\":{\"code\":\"1210\",\"message\":\"This model always engages in thinking and cannot be disabled; please use low, high, or max.\"}}","usage":{"input_tokens":0,"output_tokens":0}}'
  exit 1
fi
echo '{"type":"assistant","message":{"model":"'$4'","stop_reason":"end_turn","content":[{"type":"text","text":"ok-'$4'-'$7'"}]}}'
echo '{"type":"result","is_error":false,"result":"ok-'$4'-'$7'","usage":{"input_tokens":12,"output_tokens":4}}'`)

	// 1. Medium dispatch fails over from msModelA -> msModelB.
	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "writing", "--no-decider", "draft a note"},
		strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("medium dispatch failed: exit %d err %q", code, errOut.String())
	}
	if out.String() != "ok-"+msModelB+"-medium" {
		t.Fatalf("medium answer = %q, want ok-%s-medium", out.String(), msModelB)
	}
	// Capability block is strictly on medium; low is still eligible!
	now := nowSec()
	if capabilityUnsupportedReason(msProfile, msModelA, "medium", now) == "" {
		t.Fatalf("expected capability mismatch for %s/%s@medium", msProfile, msModelA)
	}
	if capabilityUnsupportedReason(msProfile, msModelA, "low", now) != "" {
		t.Fatalf("low effort should remain eligible on %s/%s", msProfile, msModelA)
	}
	if isAvailabilityBlocked(msProfile+"/"+msModelA, now) {
		t.Fatalf("effort mismatch should not write a model-wide availability cooldown")
	}

	// 2. Low dispatch picks msModelA directly and succeeds — and MUST NOT clear @medium!
	out.Reset()
	errOut.Reset()
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--effort", "low", "--no-decider", "quick check"},
		strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("low dispatch failed: exit %d err %q", code, errOut.String())
	}
	if out.String() != "ok-"+msModelA+"-low" {
		t.Fatalf("low answer = %q, want ok-%s-low", out.String(), msModelA)
	}
	if capabilityUnsupportedReason(msProfile, msModelA, "medium", nowSec()) == "" {
		t.Fatalf("completing at @low must never clear @medium capability mismatch")
	}
}

func TestCapabilityInvalidatedWhenProfileConfChanges(t *testing.T) {
	root := hookEnv(t, true)
	writeMSProvider(t, root)
	now := nowSec()
	markCapabilityUnsupported(msProfile, msModelA, "medium", "effort medium unsupported", now)
	if capabilityUnsupportedReason(msProfile, msModelA, "medium", now) == "" {
		t.Fatalf("expected active capability mismatch")
	}
	confPath := filepath.Join(root, msProfile+".conf")
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(confPath, future, future); err != nil {
		t.Fatal(err)
	}
	if got := capabilityUnsupportedReason(msProfile, msModelA, "medium", now+1); got != "" {
		t.Fatalf("expected conf mtime change to invalidate capability record, got %q", got)
	}
}

func TestStaleCompletionDoesNotClearNewerOutage(t *testing.T) {
	hookEnv(t, true)
	markBackoffWithMin("gw/m1", 200, "quota", 0)
	// Worker started at t=100 (before the outage at t=200) completes: must NOT clear.
	clearUnavailableAfter("gw/m1", 100)
	if !isAvailabilityBlocked("gw/m1", 210) {
		t.Fatalf("stale worker completion erased a newer outage")
	}
	// Worker started at t=205 (after the outage at t=200) completes: MUST clear.
	clearUnavailableAfter("gw/m1", 205)
	if isAvailabilityBlocked("gw/m1", 210) {
		t.Fatalf("fresh worker completion did not clear outage")
	}
}

func TestProbeLeasePreventsThunderingHerdAfterCooldownExpiry(t *testing.T) {
	hookEnv(t, true)
	t0 := 1_700_000_000.0
	until := markBackoffWithMin("gw/m1", t0, "error", 0)
	// Immediately after cooldown expires, first probe claims a short lease.
	probeAt := until + 1
	if isAvailabilityBlocked("gw/m1", probeAt) {
		t.Fatalf("route should be open for the first probe at %v", probeAt)
	}
	claimProbeLeaseKeys([]string{"gw/m1"}, probeAt)
	// Concurrent second caller sees the lease and avoids thundering herd.
	if !isAvailabilityBlocked("gw/m1", probeAt+1) {
		t.Fatalf("expected active probe lease to block concurrent callers")
	}
	// Once lease expires, route opens again.
	if isAvailabilityBlocked("gw/m1", probeAt+probeLeaseSec+1) {
		t.Fatalf("probe lease did not expire")
	}
}

func TestBackoffCauseSwitchResetsStreak(t *testing.T) {
	hookEnv(t, true)
	t0 := 1_700_000_000.0
	u1 := markBackoffWithMin("gw/m1", t0, "timeout", 0)
	u2 := markBackoffWithMin("gw/m1", u1+10, "timeout", 0)
	if rec := readUnavailable("gw/m1"); rec.Streak != 2 {
		t.Fatalf("timeout streak = %d, want 2", rec.Streak)
	}
	// Switching to a different failure cause starts a fresh streak (15m, not 4h).
	u3 := markBackoffWithMin("gw/m1", u2+10, "quota", 0)
	rec := readUnavailable("gw/m1")
	if rec.Streak != 1 || rec.Reason != "quota" {
		t.Fatalf("cause switch rec = %+v, want streak=1 reason=quota", rec)
	}
	if u3 != u2+10+backoffSteps[0] {
		t.Fatalf("u3 = %v, want %v (15m)", u3, u2+10+backoffSteps[0])
	}
}

func TestDynamicWindowDurations(t *testing.T) {
	now := 1_700_000_000.0
	used := 0.25
	r1 := int64(now + 1800)
	r2 := int64(now + 86400)
	r3 := int64(now + 14*86400)
	r4 := int64(now + 3600)
	e := quota.Entry{
		Profile: "custom",
		Windows: []quota.Window{
			{ID: "30m", Used: &used, ResetsAt: &r1},
			{ID: "24h", Used: &used, ResetsAt: &r2},
			{ID: "14d_pro", Used: &used, ResetsAt: &r3},
			{ID: "burst", DurationSeconds: 3600, Used: &used, ResetsAt: &r4},
		},
	}
	got := windows(e, now)
	if len(got) != 4 {
		t.Fatalf("windows len = %d, want 4: %+v", len(got), got)
	}
	wantLen := []float64{1800, 86400, 14 * 86400, 3600}
	for i, w := range got {
		if w.Length != wantLen[i] {
			t.Fatalf("window[%d] (%s) length = %v, want %v", i, w.Name, w.Length, wantLen[i])
		}
	}
	if len(got[2].Models) != 1 || got[2].Models[0] != "pro" {
		t.Fatalf("14d_pro models = %v, want [pro]", got[2].Models)
	}
}

func TestRequestInvalid400DoesNotFailoverOrPoisonModel(t *testing.T) {
	root := hookEnv(t, true)
	writeMSProvider(t, root)
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Order:    []string{msModelA, msModelB},
		Profiles: map[string]ProfileConfig{msProfile: {Class: "free"}},
		Labels: map[string]Label{
			msModelA: {Family: "deepseek", Tier: "mid", Source: "config"},
			msModelB: {Family: "qwen", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
echo '{"type":"result","is_error":true,"result":"API Error: 400 prompt is too long: 250000 tokens exceeds maximum context length","usage":{"input_tokens":0,"output_tokens":0}}'
exit 1`)

	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--no-decider", "huge prompt"},
		strings.NewReader(""), &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	data, _ := os.ReadFile(runs)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("context-limit 400 should not fail over; ran %d times: %q", len(lines), data)
	}
	now := nowSec()
	if isAvailabilityBlocked(msProfile+"/"+msModelA, now) || capabilityUnsupportedReason(msProfile, msModelA, "medium", now) != "" {
		t.Fatalf("context-limit 400 must not poison model health or capability")
	}
}

func TestResumeOnTransientDoesNotSwallowBalanceOrCapabilityErrors(t *testing.T) {
	c := Config{}
	bal := workerRun{
		status:       1,
		isError:      true,
		streamParsed: true,
		answer:       "API Error: 429 Insufficient balance. Please top up your account.",
	}
	if cf := classifyWorkerFailure(c, bal, true); cf.Cause != CauseBalance {
		t.Fatalf("balance with resume=true classified as %+v, want CauseBalance", cf)
	}
	eff := workerRun{
		status:       1,
		isError:      true,
		streamParsed: true,
		answer:       "API Error: 400 [1210] This model always engages in thinking and cannot be disabled; please use low, high, or max.",
	}
	if cf := classifyWorkerFailure(c, eff, true); cf.Cause != CauseEffortUnsupported {
		t.Fatalf("effort mismatch with resume=true classified as %+v, want CauseEffortUnsupported", cf)
	}
}

func TestReportGroupsFailoverAttemptsByDispatchIDAndCountsPreflight(t *testing.T) {
	root := hookEnv(t, true)
	writeMSProvider(t, root)
	if err := writeJSON(ConfigPath(), Config{
		Enabled: true,
		Order:   []string{msModelA, msModelB},
		Profiles: map[string]ProfileConfig{
			msProfile: {Class: "free"},
			"here":    {Disabled: true},
			"there":   {Disabled: true},
		},
		Labels: map[string]Label{
			msModelA: {Family: "deepseek", Tier: "mid", Source: "config"},
			msModelB: {Family: "qwen", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	fakeWorker(t, `if [ "$4" = "`+msModelA+`" ]; then
  echo '{"type":"result","is_error":true,"result":"API Error: 400 Model id : `+msModelA+` , has no provider supported","usage":{"input_tokens":0,"output_tokens":0}}'
  exit 1
fi
echo '{"type":"result","is_error":false,"result":"ok","usage":{"input_tokens":10,"output_tokens":5}}'`)

	// Dispatch 1: attempt 1 fails (400), attempt 2 succeeds -> 1 logical pass!
	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--no-decider", "work"},
		strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("dispatch exit = %d, want 0", code)
	}
	// Dispatch 2: preflight rejection (unknown profile) -> logged to outcomes.jsonl, NOT ledger.
	_ = Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--profile", "missing-prof", "--model", "m", "--no-decider", "work"},
		strings.NewReader(""), io.Discard, io.Discard)

	rows := readRows(ledgerPath())
	if len(rows) != 2 {
		t.Fatalf("ledger rows = %d, want 2 attempts", len(rows))
	}
	if rows[0]["dispatch_id"] == nil || rows[0]["dispatch_id"] != rows[1]["dispatch_id"] {
		t.Fatalf("failover attempts did not share dispatch_id: %v vs %v", rows[0]["dispatch_id"], rows[1]["dispatch_id"])
	}
	if a1, _ := rows[0]["attempt"].(float64); a1 != 1 {
		t.Fatalf("row 0 attempt = %v, want 1", rows[0]["attempt"])
	}
	if a2, _ := rows[1]["attempt"].(float64); a2 != 2 {
		t.Fatalf("row 1 attempt = %v, want 2", rows[1]["attempt"])
	}

	// Report must pass (0/1 logical dispatches failed, NOT 1/2 = 50% failed!).
	var rep bytes.Buffer
	code := Main([]string{"report"}, strings.NewReader(""), &rep, io.Discard)
	if code != 0 {
		t.Fatalf("report exit = %d, want 0:\n%s", code, rep.String())
	}
	wantSub := "dispatches: 1 finished (1 passed, 0 failed); attempts: 2 (1 failed); preflight rejected: 1"
	if !strings.Contains(rep.String(), wantSub) {
		t.Fatalf("report missing dispatch/attempt/preflight summary %q:\n%s", wantSub, rep.String())
	}

	// Verify outcomes.jsonl recorded preflight_rejected cleanly.
	b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var ev Row
	if err := json.Unmarshal(bytes.TrimSpace(b), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["event"] != "preflight_rejected" {
		t.Fatalf("outcomes event = %v, want preflight_rejected", ev["event"])
	}
}

func TestReportPrintsFailureCausesAndUnroutedPinSources(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()
	ledgerAppend(Row{"id": "d1", "dispatch_id": "disp-1", "ts": now, "profile": "here", "model": "m1", "outcome": "error", "failure": "quota", "failure_cause": "balance"})
	ledgerAppend(Row{"id": "d2", "dispatch_id": "disp-1", "ts": now, "profile": "there", "model": "m2", "outcome": "completed"})
	outcomeAppend(Row{"ts": now, "event": "unrouted", "reason": "pinned", "pin_source": "input", "model": "opus"})
	outcomeAppend(Row{"ts": now, "event": "unrouted", "reason": "pinned", "pin_source": "input", "model": "sonnet"})
	outcomeAppend(Row{"ts": now, "event": "unrouted", "reason": "pinned", "pin_source": "fork"})
	outcomeAppend(Row{"ts": now, "event": "unrouted", "reason": "no profile serves this agent's domain and tier"})

	var rep bytes.Buffer
	if code := Main([]string{"report"}, strings.NewReader(""), &rep, io.Discard); code != 0 {
		t.Fatalf("report exit = %d, want 0:\n%s", code, rep.String())
	}
	got := rep.String()
	for _, want := range []string{
		"failure causes: balance=1",
		"unrouted: 4 (pinned: 3 [input=2, fork=1]; other: 1)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("report missing %q:\n%s", want, got)
		}
	}
}
