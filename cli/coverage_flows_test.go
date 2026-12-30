package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/util/budget"
)

type flowCase struct {
	name        string
	args        []string
	code        int
	out, stderr string
}

func checkFlowCases(t *testing.T, act func([]string) int, cases []flowCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return act(tc.args) })
			if code != tc.code || !strings.Contains(out, tc.out) || !strings.Contains(stderr, tc.stderr) {
				t.Fatalf("%q => (%d, %q, %q), want (%d, %q, %q)", tc.args, code, out, stderr, tc.code, tc.out, tc.stderr)
			}
		})
	}
}

func TestCoverageFlowsLaunchDriver(t *testing.T) {
	l := extraLauncher(t)
	for k, v := range map[string]string{"_CCMORPH_DIR": l.dir, "_CCMORPH_PROFILE_DIRS": l.profileDirs, "_CCMORPH_LIB_DIR": filepath.Join(l.dir, "lib"), "_CCMORPH_LIBEXEC_DIR": filepath.Join(l.dir, "libexec"), "_CCMORPH_LAUNCH_PROFILE": "", "_CCMORPH_INTERACTIVE": "", "_CCMORPH_NATIVE_ARGS": "", "_CCMORPH_LOG": "", "CCMORPH_TASK_TAG": "", "CCMORPH_EDGE_ROUTE_ENV": ""} {
		t.Setenv(k, v)
	}
	for _, k := range []string{budget.RemainingBudgetEnv, budget.MaxAttemptBudgetEnv, budget.MeteredBudgetEnv, budget.MeteredReserveEnv} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	checkFlowCases(t, Main, []flowCase{{"missing launch helper", []string{"missing"}, 127, "", "libexec/ccmorph-core: no such file or directory"}})
	t.Run("incomplete budget", func(t *testing.T) {
		t.Setenv("CCMORPH_REMAINING_BUDGET_MICRO_USD", "100")
		checkFlowCases(t, Main, []flowCase{{"refuse before launch", []string{"missing"}, 1, "", "CCMORPH_MAX_ATTEMPT_MICRO_USD"}})
	})
}

func TestCoverageFlowsMeteredLaunchChecks(t *testing.T) {
	l := extraLauncher(t)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	l.adapter.ticket = &budget.TicketBudget{Reserve: 1}
	act := func(args []string) int {
		return (launchPlanner{session: l.runner()}).validateLaunchTicket(launchPlan{name: "p", opensSession: true, args: args})
	}
	checkFlowCases(t, act, []flowCase{
		{"background", []string{"--background"}, 1, "", "run in the foreground"}, {"missing settings", []string{"--settings"}, 1, "", "without a value"},
		{"invalid settings", []string{"--settings=not-json"}, 1, "", "metered session refused --settings"},
		{"separate settings", []string{"--settings", `{}`, "--", "--bg"}, 0, "", ""}, {"inline settings", []string{`--settings={}`}, 0, "", ""},
	})
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", filepath.Join(t.TempDir(), "edge"))
	checkFlowCases(t, act, []flowCase{{"inside edge", nil, 1, "", "outside a Remote Control edge"}})
}

func TestCoverageFlowsRelayConversation(t *testing.T) {
	l, id := extraLauncher(t), "f7d0ffa2-3b28-4a37-95bd-b3bfc47ef16f"
	for _, tc := range []struct {
		name, transcript string
		want             []string
		fresh            bool
	}{
		{"no transcript", "", []string{"--permission-mode", "default", "--model", "m", "--effort", "high"}, true},
		{"resume live mode", `{"type":"user","message":{"content":"hello"},"permissionMode":"plan","sessionId":"fixture","uuid":"message","timestamp":"2026-01-01T00:00:00Z"}` + "\n", []string{"--model", "m", "--effort", "high", "--resume", id}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tc.transcript != "" {
				verbsExtraWrite(t, filepath.Join(home, ".claude", "projects", "fixture", id+".jsonl"), tc.transcript)
			}
			next := (relayFlow{session: l.runner()}).relayConversation(&relayNext{args: []string{"--permission-mode", "default"}}, ops.Relay{Session: id, Model: "m", Effort: "high"}, map[string]string{"--permission-mode": "value"})
			if next.fresh != tc.fresh || !slices.Equal(next.args, tc.want) {
				t.Fatalf("relay = %+v, want args %q fresh=%t", next, tc.want, tc.fresh)
			}
		})
	}
}

func TestCoverageFlowsLocalCommands(t *testing.T) {
	l := extraLauncher(t)
	pipeAddAnswers(t)
	t.Setenv("TERM", "dumb")
	verbsExtraWrite(t, l.conf("acct"), "type=sub\nemail=fixture\x40example.test\n")
	verbsExtraWrite(t, l.conf("key"), "type=apikey\napi_key=fixture\n")
	verbsExtraWrite(t, l.conf("broken"), "type=apikey\nbase_url=invalid\n")
	checkFlowCases(t, l.verbs().verb, []flowCase{
		{"unknown private verb", []string{"_not_a_verb"}, 2, "", "usage: ccmorph-core cli <verb>"}, {"serve rejects unknown option", []string{"serve", "--not-an-option"}, 2, "", "flag provided but not defined: -not-an-option"},
		{"addon directories", []string{"_plugin_dirs"}, 0, "\n", ""}, {"bad inspect", []string{"inspect", "missing"}, 1, "", "missing"},
		{"unknown use", []string{"use", "missing"}, 1, "", "missing"},
		{"bad profile subcommand", []string{"profile", "not-a-command"}, 2, "", ""},
		{"no saved key to approve", []string{"login", "broken"}, 1, "", "has no api_key"}, {"no Claude for subscription login", []string{"login", "acct"}, 1, "", "then run: ccmorph login acct"},
		{"approve saved key", []string{"login", "key"}, 0, "will use the API key", ""}, {"headless model picker", []string{"_menu", "acct"}, 1, "", "Use: ccmorph set acct model <model>"},
		{"headless effort picker", []string{"set", "acct", "effort"}, 1, "", "Use: ccmorph set acct effort <effort>"}, {"headless default model", []string{"set", "acct", "model"}, 1, "", "selection needs a terminal"},
		{"headless setting menu", []string{"get", "acct"}, 1, "", "selection needs a terminal"}, {"get absent effort", []string{"get", "acct", "effort"}, 0, "", "no effort saved"},
		{"read direct subscription endpoint", []string{"get", "acct", "base_url"}, 0, "", "connects to the provider directly"}, {"leading JSON flag", []string{"get", "--json", "acct"}, 0, `"profile":"acct"`, ""},
		{"reject old setting name", []string{"get", "acct", "reasoning"}, 2, "", "called effort, not reasoning"}, {"sessions rejects an option", []string{"sessions", "--nope"}, 2, "", "unknown option '--nope'"},
		{"reload requires a target", []string{"reload", "--if-idle", "--json"}, 2, "", "usage:"}, {"invalid task", []string{"quota", "spend", "--task", "--bad"}, 2, "", "usage:"},
		{"empty task spend", []string{"quota", "spend", "--task", "fixture"}, 0, "0\n", ""}, {"empty task spend JSON", []string{"quota", "spend", "--task", "fixture", "--json"}, 0, `"spend_usd":0`, ""},
	})
}

func TestCoverageFlowsDoctorDispatch(t *testing.T) {
	l := extraLauncher(t)
	verbsExtraWrite(t, l.conf("broken"), "type=apikey\nbase_url=invalid\n")
	checkFlowCases(t, l.doctor().doctorVerb, []flowCase{
		{"unknown profile verbose", []string{"--verbose", "absent"}, 1, "FAIL", ""}, {"extra option", []string{"one", "two"}, 2, "", "two"},
		{"missing check model", []string{"check", "one", "--json"}, 2, "", "usage:"}, {"missing check profile", []string{"check", "absent", "m"}, 2, "", "absent"},
		{"missing check credential", []string{"check", "broken", "m"}, 2, "", "has no api_key"},
	})
}

func TestProfileAwarePickerVerb(t *testing.T) {
	l := extraLauncher(t)
	t.Setenv("TERM", "dumb")
	pipeAddAnswers(t, "")
	checkFlowCases(t, l.verbs().uiVerb, []flowCase{
		{"rows", []string{"rows", "effort", "p"}, 0, "high", ""},
		{"pick", []string{"pick", "effort", "p"}, 1, "", "selection needs a terminal"},
		{"default", []string{"default", "effort", "p", "high"}, 0, "high\n", "Default effort [high]"},
		{"delegate", []string{"unknown"}, 2, "", ""},
	})
}

func TestLiveSessionDecodesClaudeMetadata(t *testing.T) {
	var session LiveSession
	const input = `{"session_id":"s","name":"<Title>","status":"active","status_updated_at":42,"claude_version":"2"}`
	want := SessionDetails{Name: "<Title>", Status: "active", StatusUpdatedAt: 42, ClaudeVersion: "2"}
	if err := json.Unmarshal([]byte(input), &session); err != nil || session.SessionID != "s" || session.Details != want {
		t.Fatalf("decode = %+v (%v), want session s with %+v", session, err, want)
	}
}
