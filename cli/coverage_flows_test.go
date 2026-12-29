package cli

import (
	"bytes"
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
		t.Run(tc.name, func(t *testing.T) { checkFlowCase(t, act, tc) })
	}
}

func checkFlowCase(t *testing.T, act func([]string) int, tc flowCase) {
	t.Helper()
	out, stderr, code := capturePrepareOutput(t, func() int { return act(tc.args) })
	if code != tc.code || !strings.Contains(out, tc.out) || !strings.Contains(stderr, tc.stderr) {
		t.Fatalf("%q => (%d, %q, %q), want (%d, contains %q, contains %q)", tc.args, code, out, stderr, tc.code, tc.out, tc.stderr)
	}
}

func TestCoverageFlowsLaunchDriver(t *testing.T) {
	l := extraLauncher(t)
	for k, v := range map[string]string{
		"_CCMORPH_DIR": l.dir, "_CCMORPH_PROFILE_DIRS": l.profileDirs,
		"_CCMORPH_LIB_DIR": filepath.Join(l.dir, "lib"), "_CCMORPH_LIBEXEC_DIR": filepath.Join(l.dir, "libexec"),
		"_CCMORPH_LAUNCH_PROFILE": "", "_CCMORPH_INTERACTIVE": "", "_CCMORPH_NATIVE_ARGS": "", "_CCMORPH_LOG": "",
		"CCMORPH_TASK_TAG": "", "CCMORPH_EDGE_ROUTE_ENV": "",
	} {
		t.Setenv(k, v)
	}
	for _, key := range []string{budget.RemainingBudgetEnv, budget.MaxAttemptBudgetEnv, budget.MeteredBudgetEnv, budget.MeteredReserveEnv} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	checkFlowCases(t, Main, []flowCase{
		{"stage missing operand", []string{"--profile-ok"}, 2, "", "usage: ccmorph-core launch --profile-ok <profile>"},
		{"stage invalid project", []string{"--project", "one", "p"}, 2, "", ""},
		{"stage absent transcript", []string{"--carry-session", "not-recorded", t.TempDir()}, 1, "", ""},
		{"missing launch helper", []string{"missing"}, 127, "", "libexec/ccmorph-core: no such file or directory"},
	})
	t.Run("incomplete budget", func(t *testing.T) {
		t.Setenv("CCMORPH_REMAINING_BUDGET_MICRO_USD", "100")
		checkFlowCases(t, Main, []flowCase{{"refuse before stage", []string{"--profile-ok"}, 1, "", "CCMORPH_MAX_ATTEMPT_MICRO_USD"}})
	})
	t.Run("metered cannot run stages", func(t *testing.T) {
		act := func(args []string) int { return l.controller().runLaunchMain(args, &budget.TicketBudget{Reserve: 1}) }
		checkFlowCases(t, act, []flowCase{{"stage bypass refused", []string{"--profile-ok", "p"}, 1, "", "metered launch requires a full session"}})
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
		{"background", []string{"--background"}, 1, "", "run in the foreground"},
		{"missing settings", []string{"--settings"}, 1, "", "without a value"},
		{"invalid settings", []string{"--settings=not-json"}, 1, "", "metered session refused --settings"},
		{"separate settings", []string{"--settings", `{}`, "--", "--bg"}, 0, "", ""},
		{"inline settings", []string{`--settings={}`}, 0, "", ""},
	})
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", filepath.Join(t.TempDir(), "edge"))
	checkFlowCases(t, act, []flowCase{{"inside edge", nil, 1, "", "outside a Remote Control edge"}})
}

func TestCoverageFlowsRelayConversation(t *testing.T) {
	l := extraLauncher(t)
	id := "f7d0ffa2-3b28-4a37-95bd-b3bfc47ef16f"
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
		{"unknown private verb", []string{"_not_a_verb"}, 2, "", "usage: ccmorph-core cli <verb>"},
		{"serve rejects unknown option", []string{"serve", "--not-an-option"}, 2, "", "flag provided but not defined: -not-an-option"},
		{"addon directories", []string{"_plugin_dirs"}, 0, "\n", ""},
		{"bad inspect", []string{"inspect", "missing"}, 1, "", "missing"},
		{"unknown use", []string{"use", "missing"}, 1, "", "missing"},
		{"bad remove", []string{"rm", "missing"}, 1, "", "missing"},
		{"bad rename", []string{"mv", "missing", "new"}, 1, "", "missing"},
		{"bad profile subcommand", []string{"profile", "not-a-command"}, 2, "", ""},
		{"no saved key to approve", []string{"login", "broken"}, 1, "", "has no api_key"},
		{"no Claude for subscription login", []string{"login", "acct"}, 1, "", "then run: ccmorph login acct"},
		{"approve saved key", []string{"login", "key"}, 0, "will use the API key", ""},
		{"headless model picker", []string{"_menu", "acct"}, 1, "", "Use: ccmorph set acct model <model>"},
		{"headless effort picker", []string{"set", "acct", "effort"}, 1, "", "Use: ccmorph set acct effort <effort>"},
		{"headless default model", []string{"set", "acct", "model"}, 1, "", "selection needs a terminal"},
		{"headless setting menu", []string{"get", "acct"}, 1, "", "selection needs a terminal"},
		{"get absent effort", []string{"get", "acct", "effort"}, 0, "", "no effort saved"},
		{"read direct subscription endpoint", []string{"get", "acct", "base_url"}, 0, "", "connects to the provider directly"},
		{"leading JSON flag", []string{"get", "--json", "acct"}, 0, `"profile":"acct"`, ""},
		{"reject old setting name", []string{"get", "acct", "reasoning"}, 2, "", "called effort, not reasoning"},
		{"sessions rejects an option", []string{"sessions", "--nope"}, 2, "", "unknown option '--nope'"},
		{"reload requires a target", []string{"reload", "--if-idle", "--json"}, 2, "", "usage:"},
		{"invalid task", []string{"quota", "spend", "--task", "--bad"}, 2, "", "usage:"},
		{"empty task spend", []string{"quota", "spend", "--task", "fixture"}, 0, "0\n", ""},
		{"empty task spend JSON", []string{"quota", "spend", "--task", "fixture", "--json"}, 0, `"spend_usd":0`, ""},
	})
	t.Run("save and read subscription model", func(t *testing.T) {
		checkFlowCase(t, l.verbs().verb, flowCase{args: []string{"set", "acct", "model", "sonnet"}, out: "sonnet\n"})
		checkFlowCase(t, l.verbs().verb, flowCase{args: []string{"get", "acct", "model"}, out: "sonnet\n"})
	})
	t.Run("clear saved budget", func(t *testing.T) {
		checkFlowCase(t, l.verbs().verb, flowCase{args: []string{"set", "acct", "monthly_budget_usd", "5"}, out: "5\n"})
		checkFlowCase(t, l.verbs().verb, flowCase{args: []string{"set", "acct", "monthly_budget_usd", "off"}})
		checkFlowCase(t, l.verbs().verb, flowCase{args: []string{"get", "acct", "monthly_budget_usd"}, stderr: "spend is uncapped"})
	})
}

func TestCoverageFlowsDoctorDispatch(t *testing.T) {
	l := extraLauncher(t)
	verbsExtraWrite(t, l.conf("broken"), "type=apikey\nbase_url=invalid\n")
	checkFlowCases(t, l.doctor().doctorVerb, []flowCase{
		{"unknown profile verbose", []string{"--verbose", "absent"}, 1, "FAIL", ""},
		{"extra option", []string{"one", "two"}, 2, "", "two"},
		{"missing check model", []string{"check", "one", "--json"}, 2, "", "usage:"},
		{"missing check profile", []string{"check", "absent", "m"}, 2, "", "absent"},
		{"missing check credential", []string{"check", "broken", "m"}, 2, "", "has no api_key"},
	})
}

func TestCoverageFlowsLocalPicker(t *testing.T) {
	l := extraLauncher(t)
	t.Setenv("TERM", "dumb")
	getUI := l.verbs().uiVerb
	for _, tc := range []struct {
		name, input string
		flowCase
	}{
		{"input", "typed", flowCase{args: []string{"input", "Value: "}, out: "typed\n", stderr: "Value:"}},
		{"confirm", "y", flowCase{args: []string{"confirm", "Continue?"}, stderr: "Continue?"}},
		{"numbered", "2", flowCase{args: []string{"numbered", "Choose", "a\tb\nc\td"}, out: "c\n", stderr: "Choose"}},
		{"list", "", flowCase{args: []string{"list", "Choose", "a\tb\nc\td"}, stderr: "Choose"}},
		{"rows", "", flowCase{args: []string{"rows", "effort", "p"}, out: "high"}},
		{"pick", "", flowCase{args: []string{"pick", "effort", "p"}, code: 1, stderr: "selection needs a terminal"}},
		{"default", "", flowCase{args: []string{"default", "effort", "p", "high"}, out: "high\n", stderr: "Default effort [high]"}},
		{"select", "", flowCase{args: []string{"select", "search", "Pick", "a\tb"}, code: 2, stderr: "selection needs a terminal"}},
		{"unknown", "", flowCase{args: []string{"unknown"}, code: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipeAddAnswers(t, tc.input)
			checkFlowCase(t, getUI, tc.flowCase)
		})
	}
}

func TestCoverageFlowsSessionJSON(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        SessionDetails
	}{
		{"metadata", `{"session_id":"s","relay_pid":0,"claude_pid":0,"profile":"","outdated":false,"can_reload":false,"private":false,"name":"<Title>","status":"active","status_updated_at":42,"claude_version":"2"}`, SessionDetails{Name: "<Title>", Status: "active", StatusUpdatedAt: 42, ClaudeVersion: "2"}},
		{"no metadata", `{"session_id":"s","relay_pid":0,"claude_pid":0,"profile":"","outdated":false,"can_reload":false,"private":false}`, SessionDetails{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var session LiveSession
			if err := json.Unmarshal([]byte(tc.input), &session); err != nil || session.SessionID != "s" || session.Details != tc.want {
				t.Fatalf("decode %q = %+v (%v)", tc.input, session, err)
			}
			var got bytes.Buffer
			enc := json.NewEncoder(&got)
			enc.SetEscapeHTML(false) // `ccmorph sessions --json` leaves text unescaped.
			if err := enc.Encode(session); err != nil || strings.TrimSuffix(got.String(), "\n") != tc.input {
				t.Fatalf("encode = %s (%v), want flat JSON %s", got.String(), err, tc.input)
			}
		})
	}
}
