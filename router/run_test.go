package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeWorker puts a ccmorph on PATH that runs body, so Dispatch's worker meets
// a predictable process without launching a model.
func fakeWorker(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ccmorph"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestDispatchLeavesGradingToCallerAndTakesAcceptance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected decider call") }))
	defer srv.Close()
	hookEnv(t, true)
	fakeWorker(t, "printf '%s' 'a decent answer'")
	if err := writeJSON(ConfigPath(), Config{Enabled: true, Decider: &Decider{URL: srv.URL}}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	args := []string{"dispatch", "--id", "job-7", "--domain", "code", "--tier", "mid", "fix the bug"}
	if code := Main(args, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("dispatch exit %d: %s", code, errOut.String())
	}
	if got := out.String(); got != "a decent answer" {
		t.Fatalf("the worker's answer changed: %q", got)
	}
	rows := readRows(ledgerPath())
	if len(rows) != 1 {
		t.Fatalf("ledger rows: %v", rows)
	}
	row := rows[0]
	if row["outcome"] != "completed" || row["verdict"] != nil || row["quality"] != nil || row["finished"] == nil || row["exit_code"] != 0.0 {
		t.Fatalf("settled row: %v", row)
	}
	out.Reset()
	if code := Main([]string{"report", "accept", "job-7", "pass", "--by", "merged"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("accept exit %d: %s", code, errOut.String())
	}
	row = readRows(ledgerPath())[0]
	if row["accepted"] != true || row["accepted_by"] != "merged" {
		t.Fatalf("acceptance not recorded: %v", row)
	}
}

// accept settles the newest attempt the caller's id names and leaves the
// older one alone; a second accept replaces the first whole, source included;
// a hook's tool id that equals a caller id never reaches the dispatch row; an
// id the ledger never saw, or a write that fails, is refused, not confirmed.
func TestAcceptSettlesTheNewestAttemptAndNeverClaimsAWriteItLost(t *testing.T) {
	hookEnv(t, true)
	ledgerAppend(Row{"id": "delegate-1", "caller_id": "job-7", "outcome": "error"})
	ledgerAppend(Row{"id": "delegate-2", "caller_id": "job-7", "outcome": "completed"})
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := Main(append([]string{"report", "accept"}, args...), strings.NewReader(""), &out, &errOut)
		return code, errOut.String()
	}
	if code, err := run("job-7", "pass", "--by", "tests"); code != 0 {
		t.Fatalf("accept exit %d: %s", code, err)
	}
	if code, err := run("job-7", "fail"); code != 0 {
		t.Fatalf("second accept exit %d: %s", code, err)
	}
	rows := readRows(ledgerPath())
	if _, touched := rows[0]["accepted"]; touched {
		t.Fatalf("the older attempt took the acceptance: %v", rows[0])
	}
	if rows[1]["accepted"] != false || rows[1]["accepted_by"] != nil {
		t.Fatalf("the newest attempt keeps the old verdict or its source: %v", rows[1])
	}
	if found, err := ledgerUpdate("job-7", Row{"verdict": "wrong"}); found || err != nil {
		t.Fatalf("a hook id equal to a caller id touched the dispatch row: found=%v err=%v", found, err)
	}
	if code, _ := run("nope", "pass"); code != 1 {
		t.Fatalf("an unknown id was accepted: %d", code)
	}
	if code, _ := run("job-7", "maybe"); code != 2 {
		t.Fatalf("a verdict other than pass or fail was taken: %d", code)
	}
	if err := os.Chmod(routerDir(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
	if code, err := run("job-7", "pass"); code != 1 || !strings.Contains(err, "could not record") {
		t.Fatalf("a failed write was confirmed: exit %d, %q", code, err)
	}
}

// A first route that dies on quota is retried; when the retry answers, the
// caller still sees the backoff note that tells it the route moved.
func TestDispatchCarriesTheBackoffNoteOfARetriedRoute(t *testing.T) {
	hookEnv(t, true)
	fakeWorker(t, `HERE=${0%/*}
if [ -f "$HERE/ran" ]; then printf '%s' 'a decent answer'; exit 0; fi
: > "$HERE/ran"; printf 'API Error: 429 quota exceeded' ; exit 1`)
	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("dispatch exit %d: %s", code, errOut.String())
	}
	if out.String() != "a decent answer" || !strings.Contains(errOut.String(), "retry the same brief at the same tier") {
		t.Fatalf("the caller never learns the route backed off: out %q err %q", out.String(), errOut.String())
	}
}

// A service dispatches through the router like a person: its claude flags reach
// the worker in order, its task tag stays its own, an outer CCMORPH_DEADLINE
// reaches the worker, and --timeout is refused as an unknown flag.
func TestDispatchPassesClaudeFlagsTaskTagAndDeadline(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" > `+dir+`/argv; echo "task=$CCMORPH_TASK deadline=$CCMORPH_DEADLINE"`)
	t.Setenv("CCMORPH_TASK", "log-triage")
	t.Setenv("CCMORPH_DEADLINE", fmt.Sprintf("%d", time.Now().Add(60*time.Second).Unix()))
	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief",
		"--", "--tools", "Read", "--max-turns", "1"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if !strings.Contains(string(argv), "--tools\nRead\n--max-turns\n1\n-p\nbrief\n") {
		t.Fatalf("claude flags did not reach the worker before -p: %q", argv)
	}
	if !strings.Contains(out.String(), "task=log-triage deadline=1") {
		t.Fatalf("the worker lost the caller's tag or its deadline: %q", out.String())
	}
	for _, bad := range []string{"--model", "--effort=high", "-p"} {
		if Main([]string{"dispatch", "x", "--", bad, "y"}, strings.NewReader(""), io.Discard, io.Discard) != 2 {
			t.Errorf("%s after -- is the dispatch's own and must be refused", bad)
		}
	}
	if Main([]string{"dispatch", "--timeout", "300", "x"}, strings.NewReader(""), io.Discard, io.Discard) != 2 {
		t.Errorf("--timeout must be refused on dispatch CLI")
	}
}

func TestDispatchUnboundedByDefault(t *testing.T) {
	hookEnv(t, true)
	t.Setenv("CCMORPH_DEADLINE", "")
	c, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if c.Timeout != 0 {
		t.Fatalf("default Timeout = %v, want 0 (unbounded)", c.Timeout)
	}
	fakeWorker(t, `echo "deadline=${CCMORPH_DEADLINE:-unset}"`)
	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if got := strings.TrimSpace(out.String()); got != "deadline=unset" {
		t.Fatalf("unbounded dispatch invented a deadline: %q", got)
	}
}

func TestDispatchTimeoutKillsTheWorkerAndNeverRetries(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `echo run >> `+dir+`/runs; exec sleep 30`)
	t.Setenv("CCMORPH_DEADLINE", fmt.Sprintf("%d", time.Now().Add(2*time.Second).Unix()))
	start := time.Now()
	var errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), io.Discard, &errOut)
	if code != 124 || time.Since(start) > 5*time.Second || !strings.Contains(errOut.String(), "timeout (exit 124)") {
		t.Fatalf("exit %d after %s: %q", code, time.Since(start), errOut.String())
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Fatalf("a timed-out run was run again: %q", runs)
	}
	t.Setenv("CCMORPH_DEADLINE", "not-a-timestamp")
	errOut.Reset()
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), io.Discard, &errOut); code != 1 || !strings.Contains(errOut.String(), "CCMORPH_DEADLINE") {
		t.Fatalf("invalid CCMORPH_DEADLINE: exit %d %q", code, errOut.String())
	}
}

// A model that answered with a failure is not run again: only the account's
// refusal moves the work. The worker's own words reach the caller.
func TestDispatchRetriesOnlyAnAccountRefusalAndKeepsTheWorkersWords(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `echo run >> `+dir+`/runs; echo '{"is_error":true,"session_id":"s1"}'; exit 1`)
	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, io.Discard); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Fatalf("a model's own failure was paid for twice: %q", runs)
	}
	if out.String() != `{"is_error":true,"session_id":"s1"}`+"\n" {
		t.Fatalf("a failed worker's stdout must reach the caller unchanged: %q", out.String())
	}
}

// A quota refusal after the worker ran a tool is not retried: the second run
// would repeat what the first already did (#759).
func TestDispatchNeverRetriesAWorkerThatRanATool(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `echo run >> `+dir+`/runs
echo '{"type":"assistant","message":{"content":[{"type":"tool_use"}]}}'
echo '{"type":"result","is_error":true,"result":"quota exceeded"}'; exit 1`)
	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, io.Discard); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Fatalf("a worker that acted was run again: %q", runs)
	}
	if out.String() != "quota exceeded" {
		t.Fatalf("the caller gets the result text as plain -p prints it: %q", out.String())
	}
}

// A decider that never answers cannot hold a dispatch past its deadline (#759).
func TestDispatchDeadlineBoundsRouting(t *testing.T) {
	hookEnv(t, true)
	fakeWorker(t, `echo ran`)
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	t.Cleanup(func() { close(block); srv.Close() })
	if err := writeJSON(ConfigPath(), Config{Enabled: true, Timeout: 0.3, Decider: &Decider{URL: srv.URL}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var out bytes.Buffer
	code := Main([]string{"dispatch", "fix the bug"}, strings.NewReader(""), &out, io.Discard)
	if code != 124 || time.Since(start) > 3*time.Second || out.String() != "" {
		t.Fatalf("exit %d after %s, out %q", code, time.Since(start), out.String())
	}
}

func TestDispatchRefusesASecondSeparatorAndAPrintBundle(t *testing.T) {
	for _, bad := range []string{"--", "-cp", "-pc"} {
		if Main([]string{"dispatch", "x", "--", "--tools", "Read", bad}, strings.NewReader(""), io.Discard, io.Discard) != 2 {
			t.Errorf("%q after -- must be refused", bad)
		}
	}
}

func TestDispatchIsolatesMCPByDefault(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" > `+dir+`/argv; echo ok`)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := Main(append([]string{"dispatch", "--domain", "code", "--tier", "small"}, args...), strings.NewReader(""), &out, &errOut); code != 0 {
			t.Fatalf("dispatch %v exit %d: %s", args, code, errOut.String())
		}
		b, err := os.ReadFile(filepath.Join(dir, "argv"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Default dispatch passes --strict-mcp-config once so headless workers skip global MCP servers.
	if got := run("brief"); strings.Count(got, "--strict-mcp-config\n") != 1 {
		t.Fatalf("default dispatch missing --strict-mcp-config: %q", got)
	}
	// Passing --mcp-config after -- keeps --strict-mcp-config so only the caller's config loads.
	if got := run("brief", "--", "--mcp-config", "only.json"); strings.Count(got, "--strict-mcp-config\n") != 1 || !strings.Contains(got, "--mcp-config\nonly.json\n") {
		t.Fatalf("custom --mcp-config argv unexpected: %q", got)
	}
	// Caller already passing --strict-mcp-config does not duplicate the flag.
	if got := run("brief", "--", "--strict-mcp-config"); strings.Count(got, "--strict-mcp-config\n") != 1 {
		t.Fatalf("duplicate --strict-mcp-config: %q", got)
	}
}

func TestDispatchStreamsProgressToStderrWithoutPollutingStdout(t *testing.T) {
	hookEnv(t, true)
	gate := filepath.Join(t.TempDir(), "release")
	fakeWorker(t, `cat <<'EOF'
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read"},{"type":"tool_use","name":"Grep"},{"type":"tool_use","name":"Read"}]}}
EOF
while [ ! -f "`+gate+`" ]; do sleep 0.01; done
cat <<'EOF'
{"type":"assistant","message":{"content":[{"type":"thinking"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"verified answer"}]}}
{"type":"result","result":"verified answer"}
EOF`)

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code := Main([]string{"dispatch", "--domain", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, pw)
		_ = pw.Close()
		done <- code
	}()

	var lines []string
	released := false
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		line := sc.Text()
		lines = append(lines, line)
		if !released && strings.Contains(line, "turn 1: Read, Grep") {
			// Proves turn 1 reached stderr while the worker is still blocked on the gate.
			if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			released = true
		}
	}
	if code := <-done; code != 0 {
		t.Fatalf("dispatch exit %d, stderr:\n%s", code, strings.Join(lines, "\n"))
	}
	if !released {
		t.Fatalf("never observed live turn 1 progress before worker exit; stderr:\n%s", strings.Join(lines, "\n"))
	}
	if out.String() != "verified answer" {
		t.Fatalf("stdout polluted: got %q, want %q", out.String(), "verified answer")
	}
	gotErr := strings.Join(lines, "\n")
	for _, want := range []string{"started ", "turn 1: Read, Grep", "turn 2: thinking", "turn 3: text (15 chars)", "done (3 turns)"} {
		if !strings.Contains(gotErr, want) {
			t.Errorf("stderr missing %q:\n%s", want, gotErr)
		}
	}
}

func TestDispatchDefaultsCacheTTLTo5mAndRespectsCallerSettings(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" > `+dir+`/argv; echo ok`)

	run := func(args ...string) []string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := Main(append([]string{"dispatch", "--domain", "code", "--tier", "small"}, args...), strings.NewReader(""), &out, &errOut); code != 0 {
			t.Fatalf("dispatch %v exit %d: %s", args, code, errOut.String())
		}
		b, err := os.ReadFile(filepath.Join(dir, "argv"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}

	settingsVal := func(argv []string) string {
		t.Helper()
		count, val := 0, ""
		for i := 0; i < len(argv); i++ {
			if argv[i] == "--settings" && i+1 < len(argv) {
				count++
				val = argv[i+1]
				i++
			} else if after, ok := strings.CutPrefix(argv[i], "--settings="); ok {
				count++
				val = after
			}
		}
		if count != 1 {
			t.Fatalf("want exactly 1 --settings flag, got %d in %v", count, argv)
		}
		return val
	}

	parseJSON := func(raw string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("settings not JSON (%q): %v", raw, err)
		}
		return m
	}

	// 1. Default dispatch passes 5m for both main and subagent prompt cache TTLs.
	got := parseJSON(settingsVal(run("brief")))
	env := got["env"].(map[string]any)
	if env[promptCacheTTLEnv] != "5m" || env[subagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("default settings env = %v, want 5m/5m", env)
	}

	// 2. Caller inline --settings without TTL keys keeps its keys and receives 5m defaults.
	got = parseJSON(settingsVal(run("brief", "--", "--settings", `{"disableAllHooks":true}`)))
	env = got["env"].(map[string]any)
	if got["disableAllHooks"] != true || env[promptCacheTTLEnv] != "5m" || env[subagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("merged inline settings = %v", got)
	}

	// 3. Explicit caller TTL in --settings=VALUE is preserved; missing key still gets 5m.
	got = parseJSON(settingsVal(run("brief", "--", `--settings={"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"1h"}}`)))
	env = got["env"].(map[string]any)
	if env[promptCacheTTLEnv] != "1h" || env[subagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("explicit caller TTL overwritten: %v", env)
	}

	// 4. Caller --settings file that already specifies both TTLs stays untouched as a file path.
	completeFile := filepath.Join(dir, "complete.json")
	if err := os.WriteFile(completeFile, []byte(`{"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m","CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL":"5m"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if gotVal := settingsVal(run("brief", "--", "--settings", completeFile)); gotVal != completeFile {
		t.Fatalf("complete settings file rewritten to %q, want %q", gotVal, completeFile)
	}

	// 5. Caller --settings file (including relative path under --cwd) missing TTL keys is merged with 5m defaults.
	if err := os.WriteFile(filepath.Join(dir, "partial.json"), []byte(`{"disableAllHooks":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = parseJSON(settingsVal(run("--cwd", dir, "brief", "--", "--settings", "partial.json")))
	env = got["env"].(map[string]any)
	if got["disableAllHooks"] != true || env[promptCacheTTLEnv] != "5m" || env[subagentPromptCacheTTLEnv] != "5m" {
		t.Fatalf("merged relative file settings = %v", got)
	}
}

func TestRetiredMCPSubcommandIsRefused(t *testing.T) {
	var errOut bytes.Buffer
	if code := Main([]string{"mcp"}, strings.NewReader(""), io.Discard, &errOut); code != 2 {
		t.Fatalf("ccmorph router mcp exit = %d, want 2 (err=%q)", code, errOut.String())
	}
}

func TestFlatDomainExplicitRequest(t *testing.T) {
	oneProfile(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("explicit flat domain must not call classifier") }))
	defer srv.Close()
	c := Config{Decider: &Decider{URL: srv.URL}}
	r := Request{Prompt: "write a note", Domain: "writing", Profile: "here", Model: "model"}
	d, err := Decide(c, r)
	if err != nil || d.Task.Domain != "writing" || d.Task.Tier != "" || d.Task.Source != "given" || d.Pick == nil || d.Pick.Effort != "medium" {
		t.Fatalf("decision=%+v err=%v", d, err)
	}
	r.Tier = "mid"
	want := `domain "writing" is not tiered; omit --tier`
	if _, err := Decide(c, r); err == nil || err.Error() != want {
		t.Fatalf("Decide error=%v", err)
	}
	if got := Dispatch(context.Background(), r, ""); got.Err != want {
		t.Fatalf("Dispatch error=%q", got.Err)
	}
	for _, dry := range []bool{false, true} {
		args := []string{"dispatch", "--domain", "writing", "--tier", "mid", "--profile", "here", "--model", "model", "write a note"}
		if dry {
			args = append(args, "--dry-run")
		}
		var out, errOut bytes.Buffer
		if code := Main(args, strings.NewReader(""), &out, &errOut); code != 2 || !strings.Contains(errOut.String(), want) {
			t.Fatalf("dry=%v exit=%d stderr=%q", dry, code, errOut.String())
		}
	}
	flatDecider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"answers":{"domain":{"choice":"writing"},"tier":{"choice":"mid"}}}`))
	}))
	defer flatDecider.Close()
	d2, err := Decide(Config{Decider: &Decider{URL: flatDecider.URL}}, Request{Prompt: "write a note", Tier: "mid"})
	if err != nil || d2.Task.Domain != "writing" || d2.Task.Tier != "" || d2.Pick == nil {
		t.Fatalf("classified flat domain with --tier: decision=%+v err=%v", d2, err)
	}
}

func TestDispatchTaskAdmissionAndResume(t *testing.T) {
	const receipt = `{"task":"build","complete":true,"timestamp":"2025-01-01T00:00:00Z","usage":{"cost":1}}`
	old := retryAfter
	t.Cleanup(func() { retryAfter = old })
	retryAfter = func(time.Duration) <-chan time.Time { return time.After(0) }
	for _, tc := range []struct {
		name, body      string
		status          int
		out, diagnostic string
		launches        int
	}{
		{"resume after tool", `if [ -f "$state/started" ]; then
 case "$*" in *"--resume session-1 -p Continue"*) echo "$CCMORPH_TASK:$CCMORPH_BUDGET_REMAINING_USD"; exit 0;; *) exit 3;; esac
 fi
 touch "$state/started"
 echo '{"type":"assistant","session_id":"session-1","message":{"content":[{"type":"tool_use"}]}}'
 echo '{"type":"result","is_error":true,"result":"API Error: 503"}'`, 0, "build:1\n", "", 2},
		{"no replay after tool", `echo '{"type":"assistant","message":{"content":[{"type":"tool_use"}]}}'
 echo '{"type":"result","is_error":true,"result":"API Error: 503"}'`, ExitTransient, "API Error: 503", "transient", 1},
		{"refusal", `echo '{"type":"result","stop_reason":"refusal","result":"declined"}'`, ExitRefusal, "declined", "refusal", 1},
		{"provider refusal", `echo '{"type":"result","is_error":true,"error":{"code":"content_policy_violation"},"result":"declined"}'`, ExitRefusal, "declined", "refusal", 1},
		{"bounded rate limit", `echo 'API Error: 429'; exit 1`, ExitTransient, "API Error: 429\n", "transient", 2},
		{"recheck budget", `echo '` + receipt + `' > "$state/second.json"
 echo 'ECONNRESET' >&2; exit 1`, ExitBudgetExceeded, "", "budget_exceeded", 1},
		{"local ticket budget refusal", `echo '{"type":"result","is_error":true,"result":"API Error: 402 ccmorph refused this request locally: the ticket'\''s remaining budget (0 micro-USD) cannot cover this launch'\''s guaranteed maximum charge of one attempt. Nothing was sent to the provider."}'; exit 1`, ExitBudgetExceeded, "API Error: 402 ccmorph refused this request locally: the ticket's remaining budget (0 micro-USD) cannot cover this launch's guaranteed maximum charge of one attempt. Nothing was sent to the provider.", "budget_exceeded", 1},
		{"successful prose", `echo 'explain 503 and content_filter'`, 0, "explain 503 and content_filter\n", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatchEnv(t)
			t.Setenv("CCMORPH_TASK", "")
			t.Setenv("CCMORPH_BUDGET_USD", "1")
			dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ccmorph", "usage")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "first.json"), []byte(strings.Replace(receipt, `"cost":1`, `"cost":1,"input_tokens":3`, 1)), 0600); err != nil {
				t.Fatal(err)
			}
			fakeWorker(t, `state="$XDG_STATE_HOME/ccmorph/usage"
 echo run >> "$state/runs"
 `+tc.body)
			var out, diag bytes.Buffer
			args := []string{"dispatch", "--no-decider", "--id", "build", "--budget", "2", "--resume-on-transient", "--max-retries", "1", "brief"}
			code := Main(args, nil, &out, &diag)
			runs, _ := os.ReadFile(filepath.Join(dir, "runs"))
			if code != tc.status || out.String() != tc.out || !strings.Contains(diag.String(), tc.diagnostic) || strings.Count(string(runs), "run") != tc.launches {
				t.Fatalf("exit %d runs %q out %q stderr %q", code, runs, out.String(), diag.String())
			}
		})
	}
}

func TestDispatchJSONResume(t *testing.T) {
	const schema = `{"type": "object"}`
	const success = `{"type":"result", "session_id":"reported","structured_output":{"ok":true},"result":"","is_error":false,"total_cost_usd":0.0100}`
	const failure = `{"type":"result","is_error":true,"result":"API Error: 503"}`
	const tool = `{"type":"assistant","message":{"content":[{"type":"tool_use"}]}}` + "\n"
	const refusal = `{"type":"result","stop_reason":"refusal","result":"declined"}`
	const resume = "--resume reported -p Continue"
	old := retryAfter
	t.Cleanup(func() { retryAfter = old })
	retryAfter = func(time.Duration) <-chan time.Time { return time.After(0) }
	for _, tc := range []struct {
		name, flags, first, retry, out string
		status                         int
	}{
		{"replay brief", "--output-format json", failure, "-p brief", success, 0},
		{"resume after tool", "--output-format=json", tool + `{"type":"result","session_id":"reported","is_error":true,"result":"503"}`, resume, success, 0},
		{"replay session id before tool", "--output-format json --session-id initial", failure, "--session-id initial -p brief", success, 0},
		{"swap session id", "--output-format json --session-id initial", tool + failure, "--resume initial -p Continue", success, 0},
		{"keep resume", "--output-format json --resume initial", tool + failure, "--resume initial -p Continue", success, 0},
		{"resume-pre-tool-keeps-brief", "--output-format json --resume initial", failure, "--resume initial -p brief", success, 0},
		{"short-r-pre-tool-keeps-brief", "--output-format=json -r initial", failure, "-r initial -p brief", success, 0},
		{"echoed-session-keeps-brief", "--output-format json --resume initial", `{"type":"result","session_id":"initial","is_error":true,"result":"API Error: 503"}`, "--resume initial -p brief", success, 0},
		{"session-id-echo-keeps-flag-and-brief", "--output-format json --session-id initial", `{"type":"result","session_id":"initial","is_error":true,"result":"API Error: 503"}`, "--session-id initial -p brief", success, 0},
		{"reported-pre-tool-resumes-new", "--output-format json --resume initial", `{"type":"result","session_id":"reported","is_error":true,"result":"API Error: 503"}`, "--resume reported -p Continue", success, 0},
		{"prefer reported", "--output-format=json -r initial", `{"type":"system","session_id":"reported"}` + "\n" + tool + failure, resume, success, 0},
		{"refusal", "--output-format json", refusal, "", refusal, ExitRefusal},
		{"budget", "--output-format=json", failure, "", "", ExitBudgetExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatchEnv(t)
			t.Setenv("CCMORPH_TASK", "")
			t.Setenv("FIRST", tc.first)
			t.Setenv("SUCCESS", success)
			fakeWorker(t, `state="$XDG_STATE_HOME"
 printf '%s\n' "$*" >> "$state/runs"
 if [ -f "$state/started" ]; then
   printf '%s\n' "$SUCCESS"
 else
   touch "$state/started"
   mkdir -p "$state/ccmorph/usage"
   echo '{"task":"build","complete":true,"timestamp":"2025-01-01T00:00:00Z","usage":{"cost":1}}' > "$state/ccmorph/usage/first.json"
   printf '%s\n' "$FIRST"
 fi`)
			budget := "2"
			if tc.status == ExitBudgetExceeded {
				budget = "1"
			}
			args := []string{"dispatch", "--no-decider", "--id", "build", "--budget", budget, "--resume-on-transient", "brief", "--", "--json-schema", schema}
			var out, diag bytes.Buffer
			code := Main(append(args, strings.Fields(tc.flags)...), nil, &out, &diag)
			want := tc.out
			if want != "" {
				want += "\n"
			}
			if code != tc.status || out.String() != want {
				t.Fatalf("exit %d out %q stderr %q", code, out.String(), diag.String())
			}
			data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "runs"))
			if err != nil {
				t.Fatal(err)
			}
			runs := strings.Split(strings.TrimSpace(string(data)), "\n")
			_, initial, _ := strings.Cut(tc.flags, "json")
			wantArgs := []string{strings.TrimSpace(initial + " -p brief")}
			if tc.retry != "" {
				wantArgs = append(wantArgs, tc.retry)
			}
			if len(runs) != len(wantArgs) {
				t.Fatalf("unexpected launches: %q", runs)
			}
			for i, run := range runs {
				if strings.Count(run, "--output-format") != 1 || !strings.Contains(run, "--output-format stream-json --verbose") ||
					!strings.Contains(run, "--json-schema "+schema+" "+wantArgs[i]) || strings.Count(run, "--resume ")+strings.Count(run, "--session-id ")+strings.Count(run, " -r ") > 1 {
					t.Errorf("unexpected worker args: %s", run)
				}
			}
		})
	}
}

func TestDispatchResumeConflicts(t *testing.T) {
	for _, flags := range []string{"--output-format stream-json", "--output-format=text", "--output-format", "--no-session-persistence", "--fork-session", "--continue", "-c", "--resume", "--session-id a -r b"} {
		t.Run(flags, func(t *testing.T) {
			// The policy reads task and budget from the launch env before it scans for
			// conflicts; pin them so a session that carries a budget reaches the refusal.
			t.Setenv("CCMORPH_TASK", "")
			t.Setenv("CCMORPH_BUDGET_USD", "")
			args := []string{"dispatch", "--resume-on-transient", "brief", "--"}
			var diag bytes.Buffer
			if code := Main(append(args, strings.Fields(flags)...), nil, io.Discard, &diag); code != 2 || !strings.Contains(diag.String(), "--resume-on-transient") {
				t.Fatalf("exit %d stderr %q", code, diag.String())
			}
		})
	}
}

func TestDispatchBudgetBlocksBeforeLaunch(t *testing.T) {
	dispatchEnv(t)
	t.Setenv("CCMORPH_TASK", "build")
	t.Setenv("CCMORPH_BUDGET_USD", "1")
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ccmorph", "usage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		data := fmt.Sprintf(`{"task":"build","response_id":"r%d","complete":true,"timestamp":"2025-01-01T00:00:00Z","usage":{"estimated_cost":0.1}}`, i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", i)), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var diag bytes.Buffer
	code := Main([]string{"dispatch", "--no-decider", "--id", "different", "brief"}, nil, io.Discard, &diag)
	if code != ExitBudgetExceeded || !strings.Contains(diag.String(), "budget_exceeded task=build spend_usd=1 budget_usd=1") || len(readRows(ledgerPath())) != 0 {
		t.Fatalf("exit %d: %s", code, diag.String())
	}
}

func TestDispatchReportsLedgerPersistenceFailures(t *testing.T) {
	t.Run("reserve", func(t *testing.T) {
		hookEnv(t, true)
		fakeWorker(t, "printf '%s' 'a decent answer'")
		if err := writeJSON(ConfigPath(), Config{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })

		o := Dispatch(context.Background(), Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir())
		if o.Status != 0 || o.Out != "a decent answer" {
			t.Fatalf("dispatch with an unwritable ledger = %+v, want the worker's answer and status 0", o)
		}
		if !strings.Contains(notice.String(), "could not record delegate-") {
			t.Fatalf("a failed ledger reserve was not reported on stderr: %q", notice.String())
		}
		if rows := readRows(ledgerPath()); len(rows) != 0 {
			t.Fatalf("a failed reserve still wrote %d ledger row(s): %v", len(rows), rows)
		}
	})

	t.Run("settle", func(t *testing.T) {
		hookEnv(t, true)
		fakeWorker(t, `chmod 500 "$XDG_STATE_HOME/ccmorph/router"
printf '%s' 'a decent answer'`)
		if err := writeJSON(ConfigPath(), Config{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })

		o := Dispatch(context.Background(), Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir())
		if o.Status != 0 || o.Out != "a decent answer" {
			t.Fatalf("dispatch whose settle could not write = %+v, want the worker's answer and status 0", o)
		}
		rows := readRows(ledgerPath())
		if len(rows) != 1 || rows[0]["outcome"] != nil {
			t.Fatalf("the settle should have failed without changing the row: %v", rows)
		}
		if !strings.Contains(notice.String(), "could not record delegate-") {
			t.Fatalf("a failed ledger settle was not reported on stderr: %q", notice.String())
		}
	})

	t.Run("preflight outcome", func(t *testing.T) {
		hookEnv(t, true)
		if err := writeJSON(ConfigPath(), Config{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })
		req := Request{Prompt: "fix the bug", Domain: "code", Tier: "mid", Profile: "nope", Model: "m"}

		o := Dispatch(context.Background(), req, t.TempDir())
		if o.Status != 1 {
			t.Fatalf("dispatch with an unknown pinned profile = %+v, want a preflight rejection", o)
		}
		if !strings.Contains(notice.String(), "could not record outcome for dispatch-") {
			t.Fatalf("a failed preflight outcome was not reported on stderr: %q", notice.String())
		}
		if err := os.Chmod(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		if o := Dispatch(context.Background(), req, t.TempDir()); o.Status != 1 || notice.Len() != 0 {
			t.Fatalf("writable preflight rejection = %+v, notice %q", o, notice.String())
		}
		if b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl")); err != nil || !strings.Contains(string(b), "preflight_rejected") {
			t.Fatalf("the preflight rejection was not recorded once writable: %q %v", b, err)
		}

		// A valid route with no eligible pick reaches the second preflight
		// outcome: a config Only list no profile model matches.
		if err := writeJSON(ConfigPath(), Config{Enabled: true, Only: map[string][]string{"mid": {"missing-model"}}}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(routerDir(), "outcomes.jsonl")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		o = Dispatch(context.Background(), Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir())
		if o.Status != 1 || !strings.Contains(notice.String(), "could not record outcome for dispatch-") {
			t.Fatalf("no-pick preflight = %+v, notice %q", o, notice.String())
		}
		if err := os.Chmod(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		if o = Dispatch(context.Background(), Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir()); o.Status != 1 || notice.Len() != 0 {
			t.Fatalf("writable no-pick preflight = %+v, notice %q", o, notice.String())
		}
		if b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl")); err != nil || strings.Count(string(b), "preflight_rejected") != 1 || !strings.Contains(string(b), "no next available profile") {
			t.Fatalf("the no-pick preflight rejection was not recorded once writable: %q %v", b, err)
		}
	})

	t.Run("aborted", func(t *testing.T) {
		hookEnv(t, true)
		fakeWorker(t, "printf '%s' 'not run'")
		if err := writeJSON(ConfigPath(), Config{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		// An existing lock and ledger let the reserve append land; only the
		// abort's ledgerUpdate has to create a temp file in the unwritable dir.
		if err := os.WriteFile(filepath.Join(routerDir(), "ledger.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ledgerPath(), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		o := Dispatch(ctx, Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir())
		if !o.Aborted || o.Status != 130 {
			t.Fatalf("canceled dispatch = %+v, want Aborted status 130", o)
		}
		if rows := readRows(ledgerPath()); len(rows) != 1 || rows[0]["outcome"] != nil {
			t.Fatalf("the reserve should have landed and the failed abort should have left it unsettled: %v", rows)
		}
		if !strings.Contains(notice.String(), "could not record delegate-") {
			t.Fatalf("a failed aborted-row update was not reported on stderr: %q", notice.String())
		}
	})

	t.Run("success is silent", func(t *testing.T) {
		hookEnv(t, true)
		fakeWorker(t, "printf '%s' 'a decent answer'")
		if err := writeJSON(ConfigPath(), Config{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		var notice bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })

		o := Dispatch(context.Background(), Request{Prompt: "fix the bug", Domain: "code", Tier: "mid"}, t.TempDir())
		if o.Status != 0 || o.Out != "a decent answer" {
			t.Fatalf("dispatch = %+v, want the worker's answer and status 0", o)
		}
		if notice.Len() != 0 {
			t.Fatalf("a successful dispatch reported a ledger failure: %q", notice.String())
		}
		rows := readRows(ledgerPath())
		if len(rows) != 1 || rows[0]["outcome"] != "completed" {
			t.Fatalf("the settled ledger row = %v, want one completed row", rows)
		}
	})
}
