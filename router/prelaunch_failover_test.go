package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
)

func TestPrelaunchCcmorphErrorFailsOverAndBacksOffProvider(t *testing.T) {
	for _, tc := range []struct {
		name      string
		errLine   string
		exitCode  int
		wantCause FailureCause
	}{
		{
			name:      "adapter_not_ready",
			errLine:   "ccmorph: adapter for 'deadgw' did not become ready",
			exitCode:  1,
			wantCause: CauseError,
		},
		{
			name:      "gateway_probe_timeout_rc75",
			errLine:   "ccmorph: cannot reach 'deadgw' (https://deadgw.example): Operation timed out",
			exitCode:  75,
			wantCause: CauseTimeout,
		},
		{
			name:      "adapter_startup_timeout",
			errLine:   "ccmorph: 'deadgw': adapter timed out after 10s; session not started.",
			exitCode:  1,
			wantCause: CauseTimeout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hookEnv(t, true)
			writeProfileConf := func(name, model string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name+".conf"),
					[]byte("type=apikey\nbase_url=https://"+name+".example\nmodel="+model+"\napi_key=test-key\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeProfileConf("deadgw", "m-dead")
			writeProfileConf("goodgw", "m-good")
			if err := writeJSON(ConfigPath(), Config{
				Enabled: true,
				Order:   []string{"m-dead", "m-good"},
				Profiles: map[string]ProfileConfig{
					"deadgw": {Class: "free"},
					"goodgw": {Class: "free"},
				},
				Labels: map[string]Label{
					"m-dead": {Family: "glm", Tier: "mid", Source: "config"},
					"m-good": {Family: "gemini", Tier: "mid", Source: "config"},
				},
			}); err != nil {
				t.Fatal(err)
			}
			fakeWorker(t, fmt.Sprintf(`if [ "$2" = "deadgw" ]; then
  echo %q >&2
  exit %d
fi
echo '{"type":"assistant","message":{"model":"'$4'","stop_reason":"end_turn","content":[{"type":"text","text":"recovered-on-'$2'"}]}}'
echo '{"type":"result","is_error":false,"result":"recovered-on-'$2'","usage":{"input_tokens":10,"output_tokens":5}}'`, tc.errLine, tc.exitCode))

			var out, errOut bytes.Buffer
			if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--no-decider", "check route"},
				strings.NewReader(""), &out, &errOut); code != 0 {
				t.Fatalf("dispatch failed: exit %d err %q", code, errOut.String())
			}
			if out.String() != "recovered-on-goodgw" {
				t.Fatalf("out = %q, want recovered-on-goodgw", out.String())
			}
			if !isAvailabilityBlocked("deadgw", nowSec()) {
				t.Fatalf("expected deadgw provider to be backed off after %s", tc.name)
			}
			rows := readRows(ledgerPath())
			if len(rows) < 2 {
				t.Fatalf("expected 2 ledger attempts, got %d", len(rows))
			}
			if got := rows[0]["exec_phase"]; got != string(PhaseNotStarted) {
				t.Fatalf("attempt 1 exec_phase = %v, want %q", got, PhaseNotStarted)
			}
			if got := rows[0]["failure_scope"]; got != string(ScopeProvider) {
				t.Fatalf("attempt 1 failure_scope = %v, want %q", got, ScopeProvider)
			}
			if got := rows[0]["failure_cause"]; got != string(tc.wantCause) {
				t.Fatalf("attempt 1 failure_cause = %v, want %q", got, tc.wantCause)
			}
		})
	}
}

func TestLauncherSignedOutErrorClassifiesAsProviderAuthAndFailsOver(t *testing.T) {
	w := workerRun{
		status:  1,
		errText: "ccmorph: sub1: not signed in — sign in again: ccmorph login sub1\n",
	}
	cf := classifyWorkerFailure(Config{}, w, false)
	if cf.Cause != CauseAuth || cf.Scope != ScopeProvider || cf.Phase != PhaseNotStarted || !cf.Failover || cf.LegacyKind != "auth" {
		t.Fatalf("unexpected classification: %+v", cf)
	}
}

func TestStartedWorkerWithCcmorphStderrNeverFailsOver(t *testing.T) {
	w := workerRun{
		status:       1,
		streamParsed: true,
		realTurns:    1,
		toolRan:      true,
		out:          "partial",
		errText:      "ccmorph: warning after tool ran\n",
	}
	cf := classifyWorkerFailure(Config{}, w, false)
	if cf.Phase != PhaseStarted || cf.Failover {
		t.Fatalf("started worker must not fail over: %+v", cf)
	}
	// Dispatch-deadline timeout (124) and stream-parsed timeout stay model-scoped and never fail over.
	for _, tc := range []struct {
		name string
		w    workerRun
	}{
		{"deadline_124", workerRun{status: 124, errText: "ccmorph: connecting to 'gw' (up to 10s)\n"}},
		{"stream_timeout", workerRun{status: 1, streamParsed: true, isError: true, answer: "Request timed out", errText: "ccmorph: connecting to 'gw'\n"}},
	} {
		cf := classifyWorkerFailure(Config{}, tc.w, false)
		if cf.Cause != CauseTimeout || cf.Scope != ScopeModel || cf.Failover {
			t.Fatalf("%s must stay model-scoped without failover: %+v", tc.name, cf)
		}
	}
}

func TestStreamParsedErrorWithProgressStderrStaysModelScoped(t *testing.T) {
	w := workerRun{
		status:       1,
		streamParsed: true,
		isError:      true,
		answer:       "API Error: 500 internal error",
		errText:      "ccmorph: connecting to 'gw' (up to 10s, Ctrl-C to cancel)\n",
	}
	cf := classifyWorkerFailure(Config{}, w, false)
	if cf.Cause != CauseError || cf.Scope != ScopeModel || !cf.Failover {
		t.Fatalf("pre-start 500 with launcher progress stderr must stay model-scoped and fail over: %+v", cf)
	}
	// Non-transient pre-start 400 stays non-failover and model-scoped.
	w400 := workerRun{
		status:       1,
		streamParsed: true,
		isError:      true,
		answer:       "API Error: 400 invalid parameter",
		errText:      "ccmorph: connecting to 'gw' (up to 10s, Ctrl-C to cancel)\n",
	}
	if cf400 := classifyWorkerFailure(Config{}, w400, false); cf400.Scope != ScopeModel || cf400.Failover {
		t.Fatalf("non-transient 400 must not fail over: %+v", cf400)
	}
	// Once inference started (tokens/turn), a 503 must never fail over.
	wStarted := workerRun{
		status:       1,
		streamParsed: true,
		isError:      true,
		realTurns:    1,
		answer:       "API Error: 503 Service Unavailable",
	}
	if cfStarted := classifyWorkerFailure(Config{}, wStarted, false); cfStarted.Phase != PhaseStarted || cfStarted.Failover {
		t.Fatalf("started worker 503 must not fail over: %+v", cfStarted)
	}
}

func TestPrestartUpstream503FailsOverAndBacksOffModelOnly(t *testing.T) {
	root := hookEnv(t, true)
	for _, tc := range []struct{ name, model string }{{"gw1", "m-503"}, {"gw2", "m-ok"}} {
		if err := os.WriteFile(filepath.Join(root, tc.name+".conf"),
			[]byte("type=apikey\nbase_url=https://"+tc.name+".example\nmodel="+tc.model+"\napi_key=test-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled: true,
		Order:   []string{"m-503", "m-ok"},
		Profiles: map[string]ProfileConfig{
			"gw1": {Class: "free"},
			"gw2": {Class: "free"},
		},
		Labels: map[string]Label{
			"m-503": {Family: "glm", Tier: "mid", Source: "config"},
			"m-ok":  {Family: "gemini", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	fakeWorker(t, `if [ "$2" = "gw1" ]; then
  echo '{"type":"result","is_error":true,"result":"API Error: 503 Service Unavailable","usage":{"input_tokens":0,"output_tokens":0}}'
  exit 1
fi
echo '{"type":"assistant","message":{"model":"'$4'","stop_reason":"end_turn","content":[{"type":"text","text":"recovered-after-503"}]}}'
echo '{"type":"result","is_error":false,"result":"recovered-after-503","usage":{"input_tokens":10,"output_tokens":5}}'`)

	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--no-decider", "check route"},
		strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("dispatch failed: exit %d err %q", code, errOut.String())
	}
	if out.String() != "recovered-after-503" {
		t.Fatalf("out = %q, want recovered-after-503", out.String())
	}
	if !isAvailabilityBlocked("gw1/m-503", nowSec()) {
		t.Fatalf("expected gw1/m-503 to be backed off")
	}
	if isAvailabilityBlocked("gw1", nowSec()) {
		t.Fatalf("503 on one model must not back off whole provider gw1")
	}
}

func TestPreToolUseInheritModelRoutesAndPinnedRecordsPinSource(t *testing.T) {
	hookEnv(t, true)

	// 1. model: "inherit" is not a pin — router routes it normally.
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-inherit","tool_input":{"prompt":"write code","model":"inherit","subagent_type":"general-purpose"}}`), &out)
	if out.Len() == 0 {
		t.Fatalf("expected model: inherit to be routed, got empty PreToolUse output")
	}
	var resp struct {
		HookSpecificOutput struct {
			UpdatedInput map[string]any `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode PreToolUse output: %v (%q)", err, out.String())
	}
	if got, _ := resp.HookSpecificOutput.UpdatedInput["model"].(string); got == "" || strings.EqualFold(got, "inherit") {
		t.Fatalf("updatedInput.model = %q, want a routed native alias", got)
	}

	// 2. Explicit model pin and fork record pin_source while keeping reason="pinned".
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-model","tool_input":{"prompt":"review","model":"opus","subagent_type":"general-purpose"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("explicit model pin must stay unrouted, got %q", out.String())
	}
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-fork","tool_input":{"prompt":"branch","subagent_type":"fork"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("fork must stay unrouted, got %q", out.String())
	}

	outcomes := readRows(filepath.Join(routerDir(), "outcomes.jsonl"))
	byID := map[string]Row{}
	for _, r := range outcomes {
		if id, ok := r["tool_use_id"].(string); ok {
			byID[id] = r
		}
	}
	if got := byID["tu-model"]; got["reason"] != "pinned" || got["pin_source"] != "input" || got["model"] != "opus" {
		t.Fatalf("tu-model outcome = %+v, want reason=pinned pin_source=input model=opus", got)
	}
	if got := byID["tu-fork"]; got["reason"] != "pinned" || got["pin_source"] != "fork" || got["subagent_type"] != "fork" {
		t.Fatalf("tu-fork outcome = %+v, want reason=pinned pin_source=fork subagent_type=fork", got)
	}
}

func TestSplitPoolProviderFaultBacksOffBaseProfile(t *testing.T) {
	setupAgyProfile(t)
	now := nowSec()
	reserveJob := func(id, pool, model string) {
		t.Helper()
		ledgerAppend(Row{
			"id": id, "ts": now, "profile": "agy", "pool": pool, "model": model,
			"domain": "code", "tier": "mid", "effort": "high",
		})
	}

	// 1. Provider-scoped pre-launch error on agy:gemini pauses base profile "agy"
	//    so sibling pool agy:claude is not immediately retried on the same broken provider.
	reserveJob("job-prelaunch", "agy:gemini", "gemini-4-hydrogen")
	completeClassified(Config{}, "job-prelaunch", "ccmorph: bridge failed", ClassifiedFailure{
		Cause: CauseError, Scope: ScopeProvider, Phase: PhaseNotStarted, Failover: true, LegacyKind: "error",
	}, turnUsage{}, now)
	if !isAvailabilityBlocked("agy", now) {
		t.Fatalf("expected base profile 'agy' to be backed off after provider-scoped pre-launch error")
	}
	if isAvailabilityBlocked("agy:gemini", now) {
		t.Fatalf("expected backoff on base 'agy', not pool-only 'agy:gemini'")
	}

	// 2. Completing a later job on agy:claude clears the base "agy" backoff.
	after := now + 10
	reserveJob("job-recover", "agy:claude", "claude-sonnet-5-5")
	completeClassified(Config{}, "job-recover", "ok", ClassifiedFailure{}, turnUsage{}, after)
	if isAvailabilityBlocked("agy", after) {
		t.Fatalf("expected successful run on sibling pool to clear base 'agy' backoff")
	}

	// 3. Subscription CauseAuth on agy:gemini pauses base profile "agy" (shared login).
	reserveJob("job-auth", "agy:gemini", "gemini-4-hydrogen")
	completeClassified(Config{}, "job-auth", "401 unauthorized", ClassifiedFailure{
		Cause: CauseAuth, Scope: ScopeProvider, Phase: PhaseNotStarted, Failover: true, LegacyKind: "auth",
	}, turnUsage{}, after)
	if !isAvailabilityBlocked("agy", after) {
		t.Fatalf("expected base profile 'agy' to be backed off after CauseAuth on split pool")
	}

	// 4. CauseBalance on a split-pool gateway pauses base profile "agy".
	_ = os.Remove(unavailablePath("agy"))
	reserveJob("job-bal", "agy:gemini", "gemini-4-hydrogen")
	completeClassified(Config{Profiles: map[string]ProfileConfig{"agy": {Class: "free"}}}, "job-bal", "insufficient balance", ClassifiedFailure{
		Cause: CauseBalance, Scope: ScopeProvider, Phase: PhaseNotStarted, Failover: true, LegacyKind: "quota",
	}, turnUsage{}, after)
	if !isAvailabilityBlocked("agy", after) {
		t.Fatalf("expected base profile 'agy' to be backed off after CauseBalance on split pool")
	}

	// 5. Status parent row for split-pool profile reflects base-profile unavailability.
	if err := savePoolRegistry(map[string]PoolRecord{
		"agy:claude": {Conf: "agy", Slug: "claude", Models: []string{"claude-sonnet-5-5"}},
		"agy:gemini": {Conf: "agy", Slug: "gemini", Models: []string{"gemini-4-hydrogen"}},
	}); err != nil {
		t.Fatal(err)
	}
	var stOut bytes.Buffer
	statusWith(&stOut, &stOut, false)
	if !strings.Contains(stOut.String(), "(2 pools) unavailable") {
		t.Fatalf("status parent row missing unavailable mark:\n%s", stOut.String())
	}
}

func TestUpstreamBalance402And403FailoverAndProviderBackoff(t *testing.T) {
	c := Config{}
	cases := []struct {
		name      string
		answer    string
		wantCause FailureCause
		wantScope FailureScope
		wantFO    bool
	}{
		{
			name:      "http-402-payment-required",
			answer:    "API Error: 402 Payment Required",
			wantCause: CauseBalance, wantScope: ScopeProvider, wantFO: true,
		},
		{
			name:      "http-402-insufficient-balance",
			answer:    "API Error: 402 Insufficient balance: top up your account",
			wantCause: CauseBalance, wantScope: ScopeProvider, wantFO: true,
		},
		{
			name:      "http-403-insufficient-credits",
			answer:    "API Error: 403 insufficient credits on account",
			wantCause: CauseBalance, wantScope: ScopeProvider, wantFO: true,
		},
		{
			name:      "local-ticket-402-does-not-poison-provider",
			answer:    "API Error: 402 ccmorph refused this request locally: the ticket's remaining budget cannot cover one attempt. Nothing was sent to the provider.",
			wantCause: CauseBudgetExceeded, wantScope: ScopeNone, wantFO: false,
		},
		{
			name:      "bare-402-in-error-not-balance",
			answer:    "failed at line 402 in parser",
			wantCause: CauseError, wantScope: ScopeModel, wantFO: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := workerRun{status: 1, isError: true, streamParsed: true, answer: tc.answer}
			cf := classifyWorkerFailure(c, w, true)
			if cf.Cause != tc.wantCause || cf.Scope != tc.wantScope || cf.Failover != tc.wantFO {
				t.Fatalf("got %+v, want cause=%q scope=%q failover=%v", cf, tc.wantCause, tc.wantScope, tc.wantFO)
			}
		})
	}

	// End-to-end dispatch fails over on upstream 402 and backs off the whole provider.
	root := hookEnv(t, true)
	for name, model := range map[string]string{"emptygw": "m-empty", "goodgw": "m-good"} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"),
			[]byte("type=apikey\nbase_url=https://"+name+".example\nmodel="+model+"\napi_key=test-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled: true,
		Order:   []string{"m-empty", "m-good"},
		Profiles: map[string]ProfileConfig{
			"emptygw": {Class: "free"},
			"goodgw":  {Class: "free"},
		},
		Labels: map[string]Label{
			"m-empty": {Family: "glm", Tier: "mid", Source: "config"},
			"m-good":  {Family: "gemini", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	fakeWorker(t, `if [ "$2" = "emptygw" ]; then
  echo '{"type":"result","is_error":true,"result":"API Error: 402 Insufficient balance: top up your account","usage":{"input_tokens":0,"output_tokens":0}}'
  exit 1
fi
echo '{"type":"assistant","message":{"model":"'$4'","stop_reason":"end_turn","content":[{"type":"text","text":"paid-ok"}]}}'
echo '{"type":"result","is_error":false,"result":"paid-ok","usage":{"input_tokens":10,"output_tokens":5}}'`)

	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--no-decider", "check 402"},
		strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("dispatch failed: exit %d err %q", code, errOut.String())
	}
	if out.String() != "paid-ok" {
		t.Fatalf("out = %q, want paid-ok", out.String())
	}
	if !isAvailabilityBlocked("emptygw", nowSec()) {
		t.Fatalf("expected provider-wide backoff on 'emptygw' after HTTP 402")
	}
}

func TestHooksDoNotBackOffOnEmptyNonErrorCompletion(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()
	reserve := func(id string) {
		t.Helper()
		ledgerAppend(Row{"id": id, "ts": now, "profile": "here", "model": "claude-sonnet-5-5", "domain": "code", "tier": "mid", "effort": "high"})
	}

	// 1. PostToolUse with empty content and non-error completion must succeed cleanly.
	reserve("tu-empty-ok")
	var out bytes.Buffer
	PostToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-empty-ok","tool_response":{"status":"completed","content":""}}`), &out)
	if isAvailabilityBlocked("here/claude-sonnet-5-5", now) {
		t.Fatalf("PostToolUse empty non-error completion must not back off healthy model")
	}

	// 2. SubagentStop with empty last_assistant_message and no error must succeed cleanly.
	reserve("ag-empty-ok")
	out.Reset()
	SubagentStop(strings.NewReader(`{"agent_type":"worker","agent_id":"ag-empty-ok","last_assistant_message":""}`), &out)
	if isAvailabilityBlocked("here/claude-sonnet-5-5", now) {
		t.Fatalf("SubagentStop empty non-error completion must not back off healthy model")
	}

	// 3. Explicit error with empty content still settles as empty failure and backs off.
	reserve("tu-empty-err")
	out.Reset()
	PostToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-empty-err","tool_response":{"is_error":true,"content":""}}`), &out)
	if !isAvailabilityBlocked("here/claude-sonnet-5-5", now) {
		t.Fatalf("PostToolUse is_error=true with empty content should still back off model")
	}
}

func TestSignaledWorkerDecodesUnixExitStatus(t *testing.T) {
	root := hookEnv(t, true)
	if err := os.WriteFile(filepath.Join(root, "killgw.conf"),
		[]byte("type=apikey\nbase_url=https://killgw.example\nmodel=m-kill\napi_key=test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Order:    []string{"m-kill"},
		Profiles: map[string]ProfileConfig{"killgw": {Class: "free"}},
		Labels:   map[string]Label{"m-kill": {Family: "glm", Tier: "mid", Source: "config"}},
	}); err != nil {
		t.Fatal(err)
	}
	fakeWorker(t, `kill -9 $$`)

	o := Dispatch(context.Background(), Request{
		Prompt: "oom test", Domain: "code", Tier: "mid",
		NoDecider: true, MaxRetries: 0,
	}, "")
	if o.Status != 137 {
		t.Fatalf("Status = %d, want 137 (128+SIGKILL)", o.Status)
	}
	rows := readRows(ledgerPath())
	if len(rows) != 1 || rows[0]["failure"] != "timeout" || rows[0]["failure_cause"] != string(CauseTimeout) || rows[0]["exit_code"] != float64(137) {
		t.Fatalf("ledger row = %+v, want failure=timeout failure_cause=timeout exit_code=137", rows)
	}
}

func TestSuccessClearsSplitPoolBackoffOnEmptyPoolRow(t *testing.T) {
	setupAgyProfile(t)
	if err := savePoolRegistry(map[string]PoolRecord{
		"agy:claude": {Conf: "agy", Slug: "claude", Models: []string{"claude-sonnet-5-5"}},
		"agy:gemini": {Conf: "agy", Slug: "gemini", Models: []string{"gemini-4-hydrogen"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := nowSec()
	markBackoffWithMin("agy:gemini", now-10, quotaBackoffReason, 0)
	markBackoffWithMin("agy:gemini/gemini-4-hydrogen", now-10, "error", 0)
	if !isAvailabilityBlocked("agy:gemini", now) || !isAvailabilityBlocked("agy:gemini/gemini-4-hydrogen", now) {
		t.Fatal("precondition: split pool should be blocked before success")
	}
	// Legacy/cold row with no pool field completes successfully -> must clear resolved pool keys.
	ledgerAppend(Row{
		"id": "job-legacy-ok", "ts": now, "profile": "agy", "model": "gemini-4-hydrogen",
		"domain": "code", "tier": "mid", "effort": "high",
	})
	completeClassified(Config{}, "job-legacy-ok", "ok", ClassifiedFailure{}, turnUsage{}, now)
	if isAvailabilityBlocked("agy:gemini", now) || isAvailabilityBlocked("agy:gemini/gemini-4-hydrogen", now) {
		t.Fatalf("expected successful empty-pool row to clear agy:gemini and agy:gemini/gemini-4-hydrogen backoffs")
	}
}

func TestNonAvailabilityOutcomesReleaseProbeLease(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()
	cases := []struct {
		name string
		row  Row
		cf   ClassifiedFailure
	}{
		{
			name: "request_invalid",
			row:  Row{"id": "job-400", "ts": now, "profile": "here", "model": "claude-sonnet-5-5", "domain": "code", "tier": "mid", "effort": "high"},
			cf:   ClassifiedFailure{Cause: CauseRequestInvalid, Scope: ScopeNone, Phase: PhaseNotStarted, LegacyKind: "error"},
		},
		{
			name: "effort_unsupported",
			row:  Row{"id": "job-eff", "ts": now, "profile": "here", "model": "claude-sonnet-5-5", "domain": "code", "tier": "mid", "effort": "medium"},
			cf:   ClassifiedFailure{Cause: CauseEffortUnsupported, Scope: ScopeModelEffort, Phase: PhaseNotStarted, LegacyKind: "error"},
		},
		{
			name: "proxy_quota_refusal",
			row:  Row{"id": "job-proxy", "ts": now, "profile": "here", "model": "claude-sonnet-5-5", "domain": "code", "tier": "mid", "effort": "high", "proxy": true},
			cf:   ClassifiedFailure{Cause: CauseQuota, Scope: ScopeModel, Phase: PhaseNotStarted, LegacyKind: "quota"},
		},
		{
			name: "budget_exceeded",
			row:  Row{"id": "job-budget", "ts": now, "profile": "here", "model": "claude-sonnet-5-5", "domain": "code", "tier": "mid", "effort": "high"},
			cf:   ClassifiedFailure{Cause: CauseBudgetExceeded, Scope: ScopeNone, Phase: PhaseNotStarted, LegacyKind: "budget_exceeded"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "here/claude-sonnet-5-5"
			// Seed an expired backoff record (Streak=1, Until in the past) and claim a probe lease.
			if err := writeUnavailable(unavailableRecord{
				Key: key, Until: now - 5, UpdatedAt: now - 60, Streak: 1, Reason: "error",
			}); err != nil {
				t.Fatal(err)
			}
			claimProbeLeaseKeys([]string{key}, now)
			if !isAvailabilityBlocked(key, now) {
				t.Fatal("precondition: probe lease should block key")
			}
			ledgerAppend(tc.row)
			completeClassified(Config{}, tc.row["id"].(string), "failed", tc.cf, turnUsage{}, now)
			if isAvailabilityBlocked(key, now) {
				t.Fatalf("%s must release probe lease instead of leaving route blocked for 120s", tc.name)
			}
		})
	}
}

func seedHalfOpenProbe(t *testing.T, key string, now float64) {
	t.Helper()
	if err := writeUnavailable(unavailableRecord{
		Key: key, Until: now - 5, UpdatedAt: now - 60, Streak: 1, Reason: "error",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestClaimProbeLeasesAtomicAcrossKeys(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()

	// Two half-open keys for one route: first caller claims both atomically,
	// second caller sees the lease and returns false.
	seedHalfOpenProbe(t, "gw", now)
	seedHalfOpenProbe(t, "gw/m1", now)
	if !claimProbeLeases("gw", "gw", "m1", now) {
		t.Fatal("first caller should win half-open probe leases")
	}
	if !isAvailabilityBlocked("gw", now) || !isAvailabilityBlocked("gw/m1", now) {
		t.Fatal("both provider and model keys must be leased after claimProbeLeases")
	}
	if claimProbeLeases("gw", "gw", "m1", now) {
		t.Fatal("second caller must fail while probe lease is active")
	}
	// Owner-scoped release: a non-owner timestamp must never clear the winner's lease.
	releaseProbeLeases("gw", "gw", "m1", now+1)
	if !isAvailabilityBlocked("gw", now) || !isAvailabilityBlocked("gw/m1", now) {
		t.Fatal("non-owner releaseProbeLeases must leave active probe leases intact")
	}
	releaseProbeLeases("gw", "gw", "m1", now)
	if isAvailabilityBlocked("gw", now) || isAvailabilityBlocked("gw/m1", now) {
		t.Fatal("owner releaseProbeLeases must clear both probe leases")
	}

	// Atomicity: when the model key is already leased, claiming (p2, p2/m2)
	// must return false without partially mutating p2's lease.
	seedHalfOpenProbe(t, "p2", now)
	if err := writeUnavailable(unavailableRecord{
		Key: "p2/m2", Until: now - 5, UpdatedAt: now - 60, Streak: 1, Reason: "error", ProbeLeaseUntil: now + 60,
	}); err != nil {
		t.Fatal(err)
	}
	if claimProbeLeases("p2", "p2", "m2", now) {
		t.Fatal("claimProbeLeases must fail when any key is already leased")
	}
	if got := readUnavailable("p2").ProbeLeaseUntil; got != 0 {
		t.Fatalf("failed multi-key claim must not partially lease p2 (ProbeLeaseUntil=%v)", got)
	}
}

func TestPreToolUseClaimsSingleProbeLeasePreventingParallelBurst(t *testing.T) {
	hookEnv(t, true)
	t.Setenv(agentproxy.DirEnv, t.TempDir())
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})

	seedHalfOpenProbe(t, "there/sonnet", nowSec())

	call := func(id string) string {
		var out bytes.Buffer
		payload := fmt.Sprintf(`{"session_id":"s1","tool_name":"Agent","tool_use_id":%q,"tool_input":{"prompt":"Fix the bug in parse()","description":"fix"}}`, id)
		PreToolUse(strings.NewReader(payload), &out)
		return out.String()
	}

	// First subagent gets the half-open route and claims its single-probe lease.
	first := call("tu-probe-1")
	if !strings.Contains(first, "→ there · sonnet") {
		t.Fatalf("first subagent should probe expired half-open route there/sonnet: %s", first)
	}
	if !isAvailabilityBlocked("there/sonnet", nowSec()) {
		t.Fatal("PreToolUse must claim probe lease on there/sonnet")
	}

	// Second parallel subagent must see the active probe lease on there/sonnet
	// and route to another healthy candidate instead of thundering-herding it.
	second := call("tu-probe-2")
	if strings.Contains(second, "→ there · sonnet") || !strings.Contains(second, "router: code/mid → ") {
		t.Fatalf("second parallel subagent must skip leased there/sonnet for a healthy candidate: %s", second)
	}

	// Once the probe succeeds via PostToolUse, the blocker clears and routing resumes on there.
	var postOut bytes.Buffer
	PostToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-probe-1","tool_response":{"status":"completed","content":"fixed"}}`), &postOut)
	if isAvailabilityBlocked("there/sonnet", nowSec()) {
		t.Fatal("successful PostToolUse must clear there/sonnet availability blocker")
	}
	third := call("tu-probe-3")
	if !strings.Contains(third, "→ there · sonnet") {
		t.Fatalf("third subagent should resume recovered there/sonnet: %s", third)
	}
}

func TestFailedHalfOpenProbeRearmsParentBackoff(t *testing.T) {
	hookEnv(t, true)
	now := nowSec()

	// Parent profile is in half-open balance cooldown (streak=2, expired).
	// A probe claims the parent lease, runs model-a, and fails with a generic
	// model-scoped error. Both model-a AND the parent profile must back off so
	// sibling models do not immediately re-probe the broken profile.
	if err := writeUnavailable(unavailableRecord{
		Key: "ms", Until: now - 5, UpdatedAt: now - 60, Streak: 2, Reason: balanceBackoffReason,
	}); err != nil {
		t.Fatal(err)
	}
	if !claimProbeLeases("ms", "ms", "model-a", now) {
		t.Fatal("probe must claim expired parent balance lease")
	}
	ledgerAppend(Row{"id": "job-probe-fail", "profile": "ms", "model": "model-a", "ts": now})
	completeClassified(Config{}, "job-probe-fail", "exit 1", ClassifiedFailure{
		Cause: CauseError, Scope: ScopeModel, Phase: PhaseUnknown, LegacyKind: "error",
	}, turnUsage{}, now)

	if !isAvailabilityBlocked("ms/model-a", now) {
		t.Fatal("model-a must be backed off after model-scoped failure")
	}
	parent := readUnavailable("ms")
	if parent.Until <= now || parent.Streak != 3 || parent.Reason != balanceBackoffReason || parent.ProbeLeaseUntil != 0 {
		t.Fatalf("parent half-open backoff must escalate on failed probe (got %+v)", parent)
	}

	// Non-availability failures (request invalid, capability mismatch) must only
	// release the probe lease without escalating the parent's cooldown.
	if err := writeUnavailable(unavailableRecord{
		Key: "p-req", Until: now - 5, UpdatedAt: now - 60, Streak: 2, Reason: balanceBackoffReason,
	}); err != nil {
		t.Fatal(err)
	}
	if !claimProbeLeases("p-req", "p-req", "model-x", now) {
		t.Fatal("probe must claim p-req lease")
	}
	ledgerAppend(Row{"id": "job-req-invalid", "profile": "p-req", "model": "model-x", "ts": now})
	completeClassified(Config{}, "job-req-invalid", "400 context length exceeded", ClassifiedFailure{
		Cause: CauseRequestInvalid, Scope: ScopeNone, Phase: PhaseNotStarted, LegacyKind: "error",
	}, turnUsage{}, now)
	pReq := readUnavailable("p-req")
	if pReq.Until > now || pReq.Streak != 2 || pReq.ProbeLeaseUntil != 0 {
		t.Fatalf("request-invalid failure must release lease without re-arming parent (got %+v)", pReq)
	}

	// A failure whose startedAt does not own the active probe lease must never
	// touch or re-arm another prober's live lease.
	if err := writeUnavailable(unavailableRecord{
		Key: "p-other", Until: now - 5, UpdatedAt: now - 60, Streak: 2, Reason: balanceBackoffReason,
	}); err != nil {
		t.Fatal(err)
	}
	ownerAt := now + 10
	if !claimProbeLeases("p-other", "p-other", "model-y", ownerAt) {
		t.Fatal("owner must claim p-other lease")
	}
	ledgerAppend(Row{"id": "job-non-owner", "profile": "p-other", "model": "model-y", "ts": now})
	completeClassified(Config{}, "job-non-owner", "exit 1", ClassifiedFailure{
		Cause: CauseError, Scope: ScopeModel, Phase: PhaseUnknown, LegacyKind: "error",
	}, turnUsage{}, now)
	pOther := readUnavailable("p-other")
	if pOther.Streak != 2 || pOther.ProbeLeaseUntil != ownerAt+probeLeaseSec {
		t.Fatalf("non-owner failure must leave owner's live probe lease intact (got %+v)", pOther)
	}
}

func TestDispatchSkipsRouteWhenConcurrentProbeClaimsLease(t *testing.T) {
	root := hookEnv(t, true)
	writeProfileConf := func(name, model string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name+".conf"),
			[]byte("type=apikey\nbase_url=https://"+name+".example\nmodel="+model+"\napi_key=test-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeProfileConf("halfopen", "m-half")
	writeProfileConf("healthy", "m-good")
	cfg := Config{
		Enabled: true,
		Order:   []string{"m-half", "m-good"},
		Profiles: map[string]ProfileConfig{
			"halfopen": {Class: "free"},
			"healthy":  {Class: "free"},
		},
		Labels: map[string]Label{
			"m-half": {Family: "glm", Tier: "mid", Source: "config"},
			"m-good": {Family: "gemini", Tier: "mid", Source: "config"},
		},
	}
	if err := writeJSON(ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	now := nowSec()
	if err := writeUnavailable(unavailableRecord{
		Key: "halfopen", Until: now - 5, UpdatedAt: now - 60, Streak: 2, Reason: balanceBackoffReason,
	}); err != nil {
		t.Fatal(err)
	}

	fakeWorker(t, `if [ "$2" = "halfopen" ]; then
  echo "should not have launched leased halfopen" >&2
  exit 99
fi
echo '{"type":"assistant","message":{"model":"'$4'","stop_reason":"end_turn","content":[{"type":"text","text":"ok-'$2'"}]}}'
echo '{"type":"result","is_error":false,"result":"ok-'$2'","usage":{"input_tokens":10,"output_tokens":5}}'`)

	raced := false
	out := Dispatch(context.Background(), Request{
		Prompt:    "check route",
		Domain:    "code",
		Tier:      "mid",
		NoDecider: true,
		Keep: func(o Option) bool {
			// Simulate a concurrent worker winning halfopen's single-probe lease
			// after Options() checked availability but before Dispatch claims it.
			if !raced && o.Profile == "halfopen" {
				raced = true
				claimProbeLeases("halfopen", "halfopen", o.Model, nowSec())
			}
			return true
		},
	}, ".")
	if out.Status != 0 || out.Out != "ok-healthy" {
		t.Fatalf("expected clean fallback to healthy profile, got status=%d out=%q err=%q", out.Status, out.Out, out.Err)
	}
	if !raced {
		t.Fatal("expected halfopen route to be shortlisted before losing lease race")
	}
	for _, row := range readRows(ledgerPath()) {
		if fmt.Sprint(row["profile"]) == "halfopen" {
			t.Fatalf("Dispatch must not reserve or spawn on already-leased halfopen route: %v", row)
		}
	}
}

func TestPinnedPairDoesNotRetrySameRouteOnAuthOrQuotaRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errText  string
		wantFail string
	}{
		{"auth refusal", "ccmorph: sub is not signed in — run 'ccmorph login sub'", "auth"},
		{"quota refusal", "429 You have reached your usage limit", "quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hookEnv(t, true)
			if err := os.WriteFile(filepath.Join(root, "pinned.conf"),
				[]byte("type=apikey\nbase_url=https://pinned.example\nmodel=m-pin\napi_key=test-key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeJSON(ConfigPath(), Config{
				Enabled:  true,
				Profiles: map[string]ProfileConfig{"pinned": {Class: "subscription", Disabled: true}},
			}); err != nil {
				t.Fatal(err)
			}
			countFile := filepath.Join(t.TempDir(), "runs")
			fakeWorker(t, `echo 1 >> '`+countFile+`'
echo '`+tc.errText+`' >&2
exit 1`)

			out := Dispatch(context.Background(), Request{
				Prompt: "pin test", Domain: "code", Tier: "mid",
				Profile: "pinned", Model: "m-pin", NoDecider: true,
			}, "")
			if out.Status == 0 {
				t.Fatalf("expected non-zero status on %s", tc.name)
			}
			raw, err := os.ReadFile(countFile)
			if err != nil {
				t.Fatalf("read countFile: %v", err)
			}
			if runs := strings.Count(string(raw), "\n"); runs != 1 {
				t.Fatalf("pinned pair ran %d times on %s, want exactly 1", runs, tc.name)
			}
			rows := readRows(ledgerPath())
			if len(rows) != 1 || rows[0]["failure"] != tc.wantFail {
				t.Fatalf("ledger rows = %+v, want 1 row with failure=%q", rows, tc.wantFail)
			}
		})
	}
}
