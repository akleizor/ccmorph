package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/quota"
)

const (
	msProfile = "ms"
	msModelA  = "deepseek-ai/DeepSeek-V4.1-Flash-1214"
	msModelB  = "Qwen/Qwen4-35B-A3B"
)

func writeMSProvider(t *testing.T, root string) {
	t.Helper()
	conf := "env.ANTHROPIC_DEFAULT_SONNET_MODEL=" + msModelA + "\n" +
		"env.ANTHROPIC_DEFAULT_OPUS_MODEL=" + msModelB + "\n"
	if err := os.WriteFile(filepath.Join(root, msProfile+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
}

func midOptions(t *testing.T) []Option {
	t.Helper()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := Profiles(c, false, true, nil)
	labels := func(_, model string) (Label, bool) {
		l := HeuristicLabel(model)
		l.Tier = "mid"
		l.Source = "config"
		return l, true
	}
	opts, _, err := Options(Task{Domain: "code", Tier: "mid", Source: "given"}, ps, labels, nil, nowSec(), Pin{})
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

func optionsOn(opts []Option, profile string) []Option {
	var out []Option
	for _, o := range opts {
		if o.Profile == profile {
			out = append(out, o)
		}
	}
	return out
}

func hasOption(opts []Option, profile, model string) bool {
	for _, o := range optionsOn(opts, profile) {
		if o.Model == model {
			return true
		}
	}
	return false
}

func settleToolResponse(t *testing.T, id, text string) string {
	t.Helper()
	ledgerAppend(Row{"id": "route-" + id, "tool_use_id": id, "profile": msProfile, "model": msModelA,
		"brief": "fix the bug in parse()", "domain": "code", "tier": "mid", "outcome": nil})
	event := fmt.Sprintf(`{"tool_name":"Agent","tool_use_id":%q,"tool_response":{"content":[{"type":"text","text":%q}],"is_error":true}}`, id, text)
	var out bytes.Buffer
	PostToolUse(strings.NewReader(event), &out)
	var msg struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &msg) != nil || msg.HookSpecificOutput.AdditionalContext == "" {
		t.Fatalf("the settle said nothing: %q", out.String())
	}
	settled := false
	for _, r := range readRows(ledgerPath()) {
		if r.matches(id) {
			settled = r["outcome"] == "quota"
		}
	}
	if !settled {
		t.Fatalf("the refusal did not settle as quota: %v", readRows(ledgerPath()))
	}
	return msg.HookSpecificOutput.AdditionalContext
}

// A 429 insufficient-balance on one model of a multi-model gateway marks the
// whole provider out of quota, so its sibling is not routable at the same tier
// and another provider still is.
func TestInsufficientBalance429MarksTheWholeProviderOutOfQuota(t *testing.T) {
	for _, text := range []string{
		"API Error: Request rejected (429) - insufficient balance",
		"API Error: 429 insufficient_balance",
		"API Error: 429 Insufficient Balance; please top up your account",
	} {
		t.Run(text, func(t *testing.T) {
			root := hookEnv(t, true)
			writeMSProvider(t, root)
			if err := os.WriteFile(filepath.Join(root, "other.conf"),
				[]byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gemini-4-carbon\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if !hasOption(midOptions(t), msProfile, msModelB) {
				t.Fatalf("setup: ms sibling model is not routable before the refusal")
			}
			hint := settleToolResponse(t, "tu1", text)
			if unavailableUntil(msProfile) <= nowSec() {
				t.Fatalf("429 insufficient-balance left the ms provider available: %q", hint)
			}
			if still := optionsOn(midOptions(t), msProfile); len(still) > 0 {
				t.Fatalf("the zero-balance provider is still routable for the same-tier retry: %v (hint %q)", still, hint)
			}
			if !hasOption(midOptions(t), "other", "gemini-4-carbon") {
				t.Fatalf("a refusal on ms paused another provider: %v", midOptions(t))
			}
			if !strings.Contains(hint, "on the next profile") {
				t.Fatalf("hint does not point the retry at another profile: %q", hint)
			}
		})
	}
}

// Dispatch retries a pre-tool account refusal once; a zero-balance gateway
// must fail over to another profile instead of retrying its sibling model.
func TestDispatchFailsOverFromAZeroBalanceProvider(t *testing.T) {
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
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.9})
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
if [ "$2" = "`+msProfile+`" ]; then printf 'API Error: Request rejected (429) - insufficient balance'; exit 1; fi
printf 'delegated-answer'`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("dispatch did not fail over off the zero-balance provider: exit %d err %q", code, errOut.String())
	}
	if out.String() != "delegated-answer" {
		t.Fatalf("answer changed: %q", out.String())
	}
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != msProfile+" "+msModelA {
		t.Fatalf("first attempt should be the ms provider: %q", data)
	}
	if strings.HasPrefix(lines[1], msProfile+" ") {
		t.Fatalf("the retry burned the zero-balance provider's sibling model: %q", data)
	}
	rows := readRows(ledgerPath())
	if len(rows) != 2 || rows[0]["tier"] != "mid" || rows[1]["tier"] != "mid" {
		t.Fatalf("a same-tier profile retry should keep the mid tier: %v", rows)
	}
	if !strings.Contains(errOut.String(), "on the next profile") {
		t.Fatalf("dispatch did not report the failover: %q", errOut.String())
	}
}

// writeTierFailoverEnv is the cited zero-balance layout: ms only serves the
// mid-tier model and is the only mid entry in only, while other serves the
// small-tier model and is the only small entry, so a retry cannot stay at mid.
func writeTierFailoverEnv(t *testing.T) string {
	t.Helper()
	root := hookEnv(t, true)
	for _, name := range []string{"here", "there"} {
		if err := os.Remove(filepath.Join(root, name+".conf")); err != nil {
			t.Fatal(err)
		}
	}
	for name, model := range map[string]string{msProfile: msModelA, "other": "gemini-4-carbon"} {
		conf := "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=" + model + "\n"
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled: true,
		Only: map[string][]string{
			"mid":   {msModelA},
			"small": {"gemini-4-carbon"},
		},
		Labels: map[string]Label{
			msModelA:          {Family: "deepseek", Tier: "mid"},
			"gemini-4-carbon": {Family: "gemini", Tier: "small"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return root
}

// retryTiers tries the nearest capability first (lower on a tie), keeps
// flat domains out of tier failover, and honors a tier cap on unexplicit routes.
func TestRetryTiersOrdersCandidatesAndHonorsTierCap(t *testing.T) {
	for _, tc := range []struct {
		name     string
		task     Task
		explicit bool
		caps     map[string]string
		want     string
	}{
		{"mid tries lower before upper", Task{Domain: "code", Tier: "mid"}, true, nil, "small,top"},
		{"top tries mid before small", Task{Domain: "code", Tier: "top"}, true, nil, "mid,small"},
		{"small tries mid before top", Task{Domain: "code", Tier: "small"}, true, nil, "mid,top"},
		{"flat domain has no tier failover", Task{Domain: "writing", Tier: "mid"}, true, nil, ""},
		{"tier cap folds an upper candidate into the tried tier", Task{Domain: "code", Tier: "mid"}, false, map[string]string{"code": "mid"}, "small"},
		{"tier cap leaves no other tier", Task{Domain: "code", Tier: "small"}, false, map[string]string{"code": "small"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(retryTiers(tc.task, tc.explicit, tc.caps), ","); got != tc.want {
				t.Fatalf("retryTiers = %q, want %q", got, tc.want)
			}
		})
	}
}

// A zero-balance provider whose tier has no eligible profile left fails over
// to another tier for the same domain, honoring that tier's only list instead
// of leaving the one retry with an empty tier.
func TestDispatchFailsOverToAnotherTierWhenTheTierHasNoPick(t *testing.T) {
	writeTierFailoverEnv(t)
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
if [ "$2" = "`+msProfile+`" ]; then printf 'API Error: Request rejected (429) - insufficient balance'; exit 1; fi
printf 'delegated-answer'`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("dispatch did not fail over to another tier: exit %d err %q", code, errOut.String())
	}
	if out.String() != "delegated-answer" {
		t.Fatalf("answer changed: %q", out.String())
	}
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != msProfile+" "+msModelA || lines[1] != "other gemini-4-carbon" {
		t.Fatalf("retry should leave the exhausted mid tier for small's model: %q", data)
	}
	if strings.Contains(errOut.String(), "at the same tier") || !strings.Contains(errOut.String(), "another tier") {
		t.Fatalf("hint still directs a same-tier retry instead of a failover: %q", errOut.String())
	}
	rows := readRows(ledgerPath())
	if len(rows) != 2 {
		t.Fatalf("ledger rows: %v", rows)
	}
	if rows[0]["tier"] != "mid" || rows[0]["profile"] != msProfile || rows[0]["outcome"] != "error" || rows[0]["failure"] != "quota" ||
		rows[1]["tier"] != "small" || rows[1]["profile"] != "other" || rows[1]["outcome"] != "completed" {
		t.Fatalf("ledger did not record the tier failover: %v", rows)
	}
}

// Tier failover respects a caller's pin: a named profile or model is never
// swapped for another tier's model when the named route is out of balance.
func TestDispatchTierFailoverRespectsPins(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"named profile", []string{"--profile", msProfile}},
		{"named model", []string{"--model", msModelA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTierFailoverEnv(t)
			runs := filepath.Join(t.TempDir(), "runs")
			fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
if [ "$2" = "`+msProfile+`" ]; then printf 'API Error: Request rejected (429) - insufficient balance'; exit 1; fi
printf 'delegated-answer'`)
			args := append([]string{"dispatch", "--domain", "code", "--tier", "mid"}, tc.args...)
			args = append(args, "fix the bug")
			var out, errOut bytes.Buffer
			if code := Main(args, strings.NewReader(""), &out, &errOut); code == 0 {
				t.Fatalf("a pinned route escaped its pin to another tier: out %q err %q", out.String(), errOut.String())
			}
			data, err := os.ReadFile(runs)
			if err != nil {
				t.Fatal(err)
			}
			if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 1 || lines[0] != msProfile+" "+msModelA {
				t.Fatalf("the pinned route should not be swapped on retry: %q", data)
			}
			if !strings.Contains(errOut.String(), "no next available profile") {
				t.Fatalf("dispatch did not explain that no pinned route was left: %q", errOut.String())
			}
		})
	}
}

// Gateway refusal without balance evidence keeps its existing narrow pause:
// only the refused model cools down, never the whole gateway, for quota or auth.
func TestGatewayQuotaWithoutBalanceEvidenceCoolsOnlyTheModel(t *testing.T) {
	for _, tc := range []struct {
		name, text, hard string
	}{
		{"plain 429", "API Error: 429 rate limit exceeded", "quota"},
		{"gateway auth", "API Error: 403 forbidden", "auth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hookEnv(t, true)
			conf := "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gpt-6-terra\n" +
				"env.ANTHROPIC_DEFAULT_SONNET_MODEL=gemini-4-carbon\n"
			if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			ledgerAppend(Row{"id": "gw-route", "tool_use_id": "tu-gw", "profile": "gw", "model": "gpt-6-terra",
				"brief": "fix the bug in parse()", "domain": "code", "tier": "mid", "outcome": nil})
			event := fmt.Sprintf(`{"tool_name":"Agent","tool_use_id":"tu-gw","tool_response":{"content":[{"type":"text","text":%q}],"is_error":true}}`, tc.text)
			var out bytes.Buffer
			PostToolUse(strings.NewReader(event), &out)
			settled := false
			for _, r := range readRows(ledgerPath()) {
				if r.matches("tu-gw") {
					settled = r["outcome"] == tc.hard
				}
			}
			if !settled {
				t.Fatalf("%s did not settle as %s: %v", tc.text, tc.hard, readRows(ledgerPath()))
			}
			if unavailableUntil("gw") != 0 {
				t.Fatalf("%s paused the whole gateway, not just the refused model", tc.name)
			}
			if unavailableUntil("gw/gpt-6-terra") <= nowSec() {
				t.Fatalf("%s did not cool down the refused model", tc.name)
			}
			if !hasOption(midOptions(t), "gw", "gemini-4-carbon") {
				t.Fatalf("%s left the gateway's sibling model unroutable: %v", tc.name, midOptions(t))
			}
		})
	}
}

// Consecutive failed probes escalate 15m -> 1h -> 4h -> 24h (capped), concurrent
// failures inside one active window share the same step, maintenance keeps
// recent streaks alive for the next hourly probe, and a completed route resets
// the streak back to 15m.
func TestBackoffEscalatesAcrossConsecutiveFailuresAndClearsOnCompletion(t *testing.T) {
	hookEnv(t, true)
	key := msProfile + "/" + msModelA
	t0 := nowSec()

	want := []float64{15 * 60, 60 * 60, 4 * 3600, 24 * 3600, 24 * 3600}
	cur := t0
	for i, dur := range want {
		until := markBackoffWithMin(key, cur, "quota", 0)
		if got := until - cur; got != dur {
			t.Fatalf("streak %d: backoff = %.0fs, want %.0fs", i+1, got, dur)
		}
		// A concurrent failure inside the active cooldown must not escalate the streak.
		same := markBackoffWithMin(key, cur+30, "quota", 0)
		if rec := readUnavailable(key); rec.Streak != i+1 || same != cur+30+dur {
			t.Fatalf("streak %d concurrent failure escalated: rec=%+v until=%.0f want %.0f", i+1, rec, same, cur+30+dur)
		}
		// Advance just past expiry so the next call models a failed re-probe.
		cur = same + 1
	}

	// Maintenance keeps an expired streak within backoffStreakRetention so an
	// hourly caller still escalates on its next probe, and prunes past 24h.
	freshNow := nowSec()
	_ = writeJSON(unavailablePath("keep-streak"), unavailableRecord{
		Key: "keep-streak", Until: freshNow - 600, Streak: 2, Reason: "error",
	})
	_ = writeJSON(unavailablePath("stale-streak"), unavailableRecord{
		Key: "stale-streak", Until: freshNow - backoffStreakRetention - 60, Streak: 2, Reason: "error",
	})
	maintainRouterState()
	if rec := readUnavailable("keep-streak"); rec.Streak != 2 {
		t.Fatalf("maintenance dropped a recent streak record: %+v", rec)
	}
	if _, err := os.Stat(unavailablePath("stale-streak")); !os.IsNotExist(err) {
		t.Fatalf("maintenance left a >24h expired streak record: %v", err)
	}

	// A completed route clears both profile and model streaks so the next
	// failure starts back at 15m.
	markBackoffWithMin(msProfile, freshNow, "quota", 0)
	markBackoffWithMin(key, freshNow, "quota", 0)
	ledgerAppend(Row{"id": "ok-1", "profile": msProfile, "model": msModelA, "domain": "code", "tier": "mid", "outcome": nil})
	completeWithUsage(Config{}, "ok-1", "answer", "", turnUsage{In: 10, Out: 5})
	if unavailableUntil(msProfile) != 0 || unavailableUntil(key) != 0 {
		t.Fatalf("completion left backoff active: profile=%v model=%v", unavailableUntil(msProfile), unavailableUntil(key))
	}
	afterClear := markBackoffWithMin(key, freshNow+10, "quota", 0)
	if got := afterClear - (freshNow + 10); got != modelBackoff {
		t.Fatalf("after completion reset, first failure backed off %.0fs, want %.0fs", got, float64(modelBackoff))
	}
}

// A bare 429 without balance wording cools only the first model, but a second
// sibling model hitting 429 while the first is still cooling down proves the
// provider account is quota-limited, backing off the whole provider so the
// third attempt fails over to another profile and succeeds.
func TestSiblingQuotaRefusalEscalatesToWholeProviderBackoff(t *testing.T) {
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
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.9})
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
if [ "$2" = "`+msProfile+`" ]; then printf 'API Error: Request rejected (429) · {"error":null}'; exit 1; fi
printf 'delegated-answer'`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("dispatch did not fail over after sibling bare 429s: exit %d err %q", code, errOut.String())
	}
	if out.String() != "delegated-answer" {
		t.Fatalf("answer = %q, want delegated-answer", out.String())
	}
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || lines[0] != msProfile+" "+msModelA || lines[1] != msProfile+" "+msModelB {
		t.Fatalf("expected ms/A -> ms/B -> other profile, got: %q", data)
	}
	if strings.HasPrefix(lines[2], msProfile+" ") {
		t.Fatalf("third attempt stayed on exhausted provider ms: %q", data)
	}
	if unavailableUntil(msProfile) <= nowSec() {
		t.Fatalf("two sibling bare 429s did not pause the whole ms provider")
	}
}

// A zero-token pre-inference HTTP 400 (unsupported model/provider or rejected
// effort) cools the broken model and fails over to the next candidate.
func TestDispatchFailsOverOnPreInferenceHTTP400Rejection(t *testing.T) {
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
if [ "$4" = "`+msModelA+`" ]; then
  echo '{"type":"result","is_error":true,"result":"API Error: 400 Model id : `+msModelA+` , has no provider supported","usage":{"input_tokens":0,"output_tokens":0}}'
  exit 1
fi
echo '{"type":"result","is_error":false,"result":"fallback-ok","usage":{"input_tokens":10,"output_tokens":5}}'`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("dispatch did not fail over on zero-token HTTP 400: exit %d err %q", code, errOut.String())
	}
	if out.String() != "fallback-ok" {
		t.Fatalf("answer = %q, want fallback-ok", out.String())
	}
	data, _ := os.ReadFile(runs)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != msProfile+" "+msModelA || lines[1] != msProfile+" "+msModelB {
		t.Fatalf("expected failover from %s to %s, got: %q", msModelA, msModelB, data)
	}
	if capabilityUnsupportedReason(msProfile, msModelA, "", nowSec()) == "" {
		t.Fatalf("400-rejected unserved model was not recorded in capability store")
	}
}

// An HTTP 400 after tokens were already consumed is not retried: inference
// already ran and paid for tokens.
func TestDispatchDoesNotRetryHTTP400AfterTokensRan(t *testing.T) {
	hookEnv(t, true)
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo run >> "`+runs+`"
echo '{"type":"result","is_error":true,"result":"API Error: 400 bad request","usage":{"input_tokens":50,"output_tokens":10}}'
exit 1`)

	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"},
		strings.NewReader(""), &out, io.Discard); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	data, _ := os.ReadFile(runs)
	if strings.Count(string(data), "run") != 1 {
		t.Fatalf("400 after token consumption ran more than once: %q", data)
	}
}

// An explicit --profile/--model pin naming a model absent from a provider's
// enumerated quota window list is refused in Decide before any ledger row or
// worker spawn.
func TestDecideRefusesUnservedPinnedModelBeforeLedgering(t *testing.T) {
	root := hookEnv(t, true)
	if err := os.WriteFile(filepath.Join(root, "agy.conf"),
		[]byte("type=provider\nprovider=agy\nmodel=gemini-4-neon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := nowSec()
	used := 0.14
	resets := int64(at) + 86400
	snap := snapshot{
		ReadAt: at,
		Entries: []quota.Entry{{
			Profile: "agy",
			Kind:    "agy",
			Windows: []quota.Window{{
				ID:       "7d",
				Label:    "7d Gemini Models",
				Used:     &used,
				ResetsAt: &resets,
				Models:   []string{"gemini-4-hydrogen-high", "gemini-helium"},
			}},
		}},
	}
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snap); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo ran >> "`+runs+`"; echo ok`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--profile", "agy", "--model", "gemini-4-neon", "--no-decider", "fix it"},
		strings.NewReader(""), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "is not served by") {
		t.Fatalf("unserved pin should fail before launch: exit=%d err=%q", code, errOut.String())
	}
	if _, err := os.Stat(runs); !os.IsNotExist(err) {
		t.Fatalf("unserved pin still launched a worker")
	}
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("unserved pin polluted ledger: %v", rows)
	}

	// A served model on the same provider still dispatches normally.
	out.Reset()
	errOut.Reset()
	if code := Main([]string{"dispatch", "--domain", "code", "--profile", "agy", "--model", "gemini-4-hydrogen-high", "--no-decider", "fix it"},
		strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("served pin failed: exit=%d err=%q", code, errOut.String())
	}
}
