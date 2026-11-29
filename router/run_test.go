package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Session ids shaped exactly as Claude Code names them.
const (
	sessA = "2f4dd9f8-1e5a-4c3b-9a7d-6b0c8d2e4f10"
	sessB = "7b1c0d9e-2a3f-4c5d-9e6b-0f1a9d8c7b6a"
)

// The stream-json events a worker's proof is built of.
func evInit(sess string) string {
	return `{"type":"system","subtype":"init","session_id":"` + sess + `"}`
}

func evUse(id, sess string) string {
	return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id +
		`","name":"Bash","input":{}}]},"session_id":"` + sess + `"}`
}

func evGot(id, sess string) string {
	return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id +
		`","is_error":false,"content":"done"}]},"session_id":"` + sess + `"}`
}

func evFailed(id, sess string) string {
	return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id +
		`","is_error":true,"content":"boom"}]},"session_id":"` + sess + `"}`
}

func evResult(text string, isErr bool, sess string) string {
	flag := "false"
	if isErr {
		flag = "true"
	}
	return `{"type":"result","subtype":"success","is_error":` + flag +
		`,"result":"` + text + `","session_id":"` + sess + `"}`
}

// acted500 is the observed drop: one completed tool action, then Claude Code's
// gateway 500 on the named session (GH-1073).
func acted500(sess string) []string {
	return []string{evInit(sess), evUse("toolu_a", sess), evGot("toolu_a", sess),
		evResult("API Error: 500 upstream gateway closed the stream", true, sess)}
}

// shStream prints the stream-json lines from a here-document in a fake worker.
func shStream(lines ...string) string {
	return "cat <<'JSON'\n" + strings.Join(lines, "\n") + "\nJSON\n"
}

// twoModeWorker puts a fake ccmorph on PATH that logs every call it receives
// (argv and the worker's task, worker marker, deadline and cwd) and runs the
// fresh or the resume body per mode; each body must end in its own exit.
func twoModeWorker(t *testing.T, fresh, resume string) string {
	t.Helper()
	dir := t.TempDir()
	fakeWorker(t, `LOG=`+dir+`/log
resume=
for a in "$@"; do [ "$a" = --resume ] && resume=1; done
{ printf 'call'; for a in "$@"; do printf ' [%s]' "$a"; done; echo
  printf 'env task=[%s] worker=[%s] deadline=[%s] pwd=[%s]\n' "$CCMORPH_TASK" "$CCMORPH_ROUTER_WORKER" "$CCMORPH_DEADLINE" "$PWD"; } >> "$LOG"
if [ -n "$resume" ]; then
`+resume+`
fi
`+fresh+`
`)
	return filepath.Join(dir, "log")
}

// logCalls splits a twoModeWorker log into its per-call pairs of lines.
func logCalls(t *testing.T, path string) [][2]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines)%2 != 0 {
		t.Fatalf("worker log lost its env line: %q", raw)
	}
	var calls [][2]string
	for i := 0; i < len(lines); i += 2 {
		if !strings.HasPrefix(lines[i], "call ") || !strings.HasPrefix(lines[i+1], "env ") {
			t.Fatalf("worker log malformed: %q", raw)
		}
		calls = append(calls, [2]string{lines[i], lines[i+1]})
	}
	return calls
}

// fakeWorker puts a ccmorph on PATH that runs body, so Delegate's worker meets
// a predictable process without launching a model.
func fakeWorker(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ccmorph"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeGrader answers every decider question with the same verdict.
func fakeGrader(t *testing.T, verdict string) *Decider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		fmt.Fprintf(w, `{"answers":{"verdict":{"choice":%q}}}`, verdict)
	}))
	t.Cleanup(srv.Close)
	return &Decider{URL: srv.URL}
}

// Delegate has no PostToolUse caller to carry complete()'s hint, so the
// dispatch answer itself must say the run failed quality; a passing answer
// stays byte-identical. A format problem is recorded apart from a wrong answer
// and is not escalated: the model did the work. The caller's --id names the
// run, and its later acceptance is recorded on that row.
func TestDispatchRecordsTheVerdictEscalatesOnlyAWrongAnswerAndTakesAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		escalates     bool
		quality       any
		flags         []string
	}{
		{"wrong", "wrong", true, false, nil},
		{"pass", "pass", false, true, nil},
		{"format", "format", false, nil, nil},
		{"no decider", "wrong", false, nil, []string{"--no-decider"}}, // the caller judges the outcome itself (harness-doctor)
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			fakeWorker(t, "printf '%s' 'a decent answer'")
			if err := writeJSON(ConfigPath(), Config{Enabled: true, Decider: fakeGrader(t, tc.verdict)}); err != nil {
				t.Fatal(err)
			}
			var out, errOut bytes.Buffer
			args := append(append([]string{"dispatch", "--id", "job-7"}, tc.flags...), "--kind", "code", "--tier", "mid", "fix the bug")
			if code := Main(args, strings.NewReader(""), &out, &errOut); code != 0 {
				t.Fatalf("dispatch exit %d: %s", code, errOut.String())
			}
			if got := out.String(); got != "a decent answer" {
				t.Fatalf("the worker's answer changed: %q", got)
			}
			if strings.Contains(errOut.String(), "Escalate once") != tc.escalates {
				t.Fatalf("escalation note on stderr is %q, want it only on a wrong answer", errOut.String())
			}
			rows := readRows(ledgerPath())
			if len(rows) != 1 {
				t.Fatalf("ledger rows: %v", rows)
			}
			row := rows[0]
			wantVerdict := any(tc.verdict)
			if tc.flags != nil {
				wantVerdict = nil
			}
			if row["verdict"] != wantVerdict || row["quality"] != tc.quality || row["finished"] == nil || row["exit_code"] != 0.0 {
				t.Fatalf("settled row %v, want verdict %v quality %v with finish time and exit", row, wantVerdict, tc.quality)
			}
			out.Reset()
			if code := Main([]string{"accept", "job-7", "pass", "--by", "merged"}, strings.NewReader(""), &out, &errOut); code != 0 {
				t.Fatalf("accept exit %d: %s", code, errOut.String())
			}
			row = readRows(ledgerPath())[0]
			if row["accepted"] != true || row["accepted_by"] != "merged" {
				t.Fatalf("acceptance not recorded: %v", row)
			}
		})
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
		code := Main(append([]string{"accept"}, args...), strings.NewReader(""), &out, &errOut)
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
	if ledgerUpdate("job-7", Row{"verdict": "wrong"}) {
		t.Fatal("a hook id equal to a caller id settled the dispatch row")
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
: > "$HERE/ran"; printf 'quota exceeded' ; exit 1`)
	var out, errOut bytes.Buffer
	if code := Main([]string{"dispatch", "--kind", "code", "--tier", "mid", "fix the bug"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("dispatch exit %d: %s", code, errOut.String())
	}
	if out.String() != "a decent answer" || !strings.Contains(errOut.String(), "retry the same brief at the same tier") {
		t.Fatalf("the caller never learns the route backed off: out %q err %q", out.String(), errOut.String())
	}
}

// A service dispatches through the router like a person: its claude flags reach
// the worker in order, its task tag stays its own, the worker learns its
// deadline, and --timeout kills the whole run, retry included.
func TestDispatchPassesClaudeFlagsTaskTagAndDeadline(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" > `+dir+`/argv; echo "task=$CCMORPH_TASK deadline=$CCMORPH_DEADLINE"`)
	t.Setenv("CCMORPH_TASK", "log-triage")
	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--kind", "code", "--tier", "small", "--timeout", "60", "brief",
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
	for _, bad := range []string{"0", "-1", "NaN", "Inf", "x"} {
		if Main([]string{"dispatch", "--timeout", bad, "x"}, strings.NewReader(""), io.Discard, io.Discard) != 2 {
			t.Errorf("--timeout %s must be refused", bad)
		}
	}
}

func TestDispatchTimeoutKillsTheWorkerAndNeverRetries(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `echo run >> `+dir+`/runs; exec sleep 30`)
	start := time.Now()
	var errOut bytes.Buffer
	code := Main([]string{"dispatch", "--kind", "code", "--tier", "small", "--timeout", "1", "brief"}, strings.NewReader(""), io.Discard, &errOut)
	if code != 124 || time.Since(start) > 5*time.Second || !strings.Contains(errOut.String(), "timeout (exit 124)") {
		t.Fatalf("exit %d after %s: %q", code, time.Since(start), errOut.String())
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Fatalf("a timed-out run was run again: %q", runs)
	}
}

// A model that answered with a failure is not run again: only the account's
// refusal moves the work. The worker's own words reach the caller.
func TestDispatchRetriesOnlyAnAccountRefusalAndKeepsTheWorkersWords(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	fakeWorker(t, `echo run >> `+dir+`/runs; echo '{"is_error":true,"session_id":"s1"}'; exit 1`)
	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--kind", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, io.Discard); code != 1 {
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
	if code := Main([]string{"dispatch", "--kind", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, io.Discard); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Fatalf("a worker that acted was run again: %q", runs)
	}
	if out.String() != "quota exceeded" {
		t.Fatalf("the caller gets the result text as plain -p prints it: %q", out.String())
	}
}

// Broken recovery metadata must not hide a readable tool call from dispatch.
func TestDispatchDoesNotReplayAfterToolUseWithMalformedMetadata(t *testing.T) {
	const malformed = `{"type":"assistant","session_id":42,"message":{"content":[{"type":"tool_use","id":"toolu_a"}]}}`
	for _, tool := range []struct {
		name, event string
		stderrQuota bool
	}{
		{"numeric session id", malformed, false},
		{"malformed tool block and sibling", `{"type":"assistant","message":{"content":[{"type":42},{"type":"tool_use","id":42}]}}`, false},
		{"only malformed stream event", malformed, true},
	} {
		t.Run(tool.name, func(t *testing.T) {
			hookEnv(t, true)
			quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.2})
			fresh := shStream(tool.event, evResult("quota exceeded", true, sessA))
			wantOut := "quota exceeded"
			if tool.stderrQuota {
				fresh = shStream(tool.event) + "echo 'quota exceeded' >&2\n"
				wantOut = ""
			}
			logPath := twoModeWorker(t, fresh+"exit 1", "exit 9")
			var out, errOut bytes.Buffer
			code := Main([]string{"dispatch", "--id", "job-9", "--kind", "code", "--tier", "small", "brief"},
				strings.NewReader(""), &out, &errOut)
			if got := len(logCalls(t, logPath)); got != 1 {
				t.Errorf("malformed metadata hid a tool call: %d launches, want 1", got)
			}
			if code != 1 || out.String() != wantOut || strings.Contains(errOut.String(), "retry the same brief") {
				t.Errorf("want the original refusal without replay advice: exit %d, out %q, err %q", code, out.String(), errOut.String())
			}
			if rows := readRows(ledgerPath()); len(rows) != 1 || rows[0]["failure"] != "quota" || rows[0]["caller_id"] != "job-9" {
				t.Errorf("want one quota failure on the original job: %v", rows)
			}
		})
	}
}

// A decider that never answers cannot hold a dispatch past its deadline (#759).
func TestDispatchDeadlineBoundsRouting(t *testing.T) {
	hookEnv(t, true)
	fakeWorker(t, `echo ran`)
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	t.Cleanup(func() { close(block); srv.Close() })
	if err := writeJSON(ConfigPath(), Config{Enabled: true, Decider: &Decider{URL: srv.URL}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var out bytes.Buffer
	code := Main([]string{"dispatch", "--timeout", "0.3", "fix the bug"}, strings.NewReader(""), &out, io.Discard)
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

// parentReadStream is the stream view on e30fe32, before recovery metadata.
func parentReadStream(raw string) (answer string, toolRan, ok bool) {
	for _, line := range strings.Split(raw, "\n") {
		var ev struct {
			Type    string `json:"type"`
			Result  string `json:"result"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type == "" {
			continue
		}
		ok = true
		switch ev.Type {
		case "assistant":
			for _, b := range ev.Message.Content {
				toolRan = toolRan || b.Type == "tool_use"
			}
		case "result":
			answer = ev.Result
		}
	}
	return answer, toolRan, ok
}

func TestReadStreamKeepsTheParentView(t *testing.T) {
	action := evUse("toolu_a", sessA)
	got := evGot("toolu_a", sessA)
	failure := evResult("API Error: 500 gateway", true, sessA)
	for _, tc := range []struct {
		name, action, got, result string
	}{
		{"numeric result session", action, got, strings.Replace(failure, `"`+sessA+`"`, `42`, 1)},
		{"object result session", action, got, strings.Replace(failure, `"`+sessA+`"`, `{}`, 1)},
		{"numeric result subtype", action, got, strings.Replace(failure, `"success"`, `7`, 1)},
		{"numeric assistant session", strings.Replace(action, `"`+sessA+`"`, `42`, 1), got, failure},
		{"numeric tool id", strings.Replace(action, `"toolu_a"`, `42`, 1), got, failure},
		{"unreadable tool result flag", action, strings.Replace(got, `false`, `"no"`, 1), failure},
		{"object user session", action, strings.Replace(got, `"`+sessA+`"`, `{}`, 1), failure},
		{"unreadable result flag", action, got, strings.Replace(failure, `:true`, `:"true"`, 1)},
		{"unreadable result errors", action, got, strings.TrimSuffix(failure, `}`) + `,"errors":"boom"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Join([]string{evInit(sessA), tc.action, tc.got, tc.result}, "\n")
			answer, toolRan, ok := parentReadStream(raw)
			s := readStream(raw)
			if s.answer != answer || s.toolRan != toolRan || s.ok != ok || s.safe500 || !s.isError {
				t.Fatalf("stream %+v; want parent view answer=%q toolRan=%v ok=%v, with an error and no recovery", s, answer, toolRan, ok)
			}
		})
	}
}

// The one transient drop a same-session continuation may recover (GH-1073):
// the worker completed a tool action and Claude Code then ended on its
// gateway's API Error: 500. The proof needs one session id named by init and
// kept by every evidence event, and a successful tool_result for every
// tool_use id, matched by id and not by order. Tool tracking stays separate
// from the proof: a call whose metadata is broken still bars a fresh replay.
func TestReadStreamRecoveryEvidence(t *testing.T) {
	acted := evUse("toolu_a", sessA) + "\n" + evGot("toolu_a", sessA)
	drop := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	for _, tc := range []struct {
		name                  string
		raw                   string
		safe, toolRan         bool
		session, answer, errs string
	}{
		{"the observed drop",
			drop(evInit(sessA), acted,
				`{"type":"assistant","message":{"content":[]},"error":"server_error","session_id":"`+sessA+`"}`,
				evResult("API Error: 500 upstream gateway closed the stream", true, sessA)),
			true, true, sessA, "API Error: 500 upstream gateway closed the stream", ""},
		{"system non-init before init",
			drop(`{"type":"system","subtype":"status"}`, evInit(sessA), acted, evResult("API Error: 500 gateway", true, sessA)),
			true, true, sessA, "API Error: 500 gateway", ""},
		{"result before the action",
			drop(evInit(sessA), evResult("API Error: 500 gateway", true, sessA), acted),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"valid line after result",
			drop(evInit(sessA), acted, evResult("API Error: 500 gateway", true, sessA), `{"type":"system","subtype":"status"}`),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"malformed line after result",
			drop(evInit(sessA), acted, evResult("API Error: 500 gateway", true, sessA), `{"x`),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"success then 500",
			drop(evInit(sessA), acted, evResult("done", false, sessA), evResult("API Error: 500 gateway", true, sessA)),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"500 then success",
			drop(evInit(sessA), acted, evResult("API Error: 500 gateway", true, sessA), evResult("done", false, sessA)),
			false, true, sessA, "done", ""},
		{"second init",
			drop(evInit(sessA), acted, evInit(sessA), evResult("API Error: 500 gateway", true, sessA)),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"evidence before init",
			drop(acted, evInit(sessA), evResult("API Error: 500 gateway", true, sessA)),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"parallel results reversed",
			drop(evInit(sessA), evUse("toolu_a", sessA)+"\n"+evUse("toolu_b", sessA),
				evGot("toolu_b", sessA)+"\n"+evGot("toolu_a", sessA),
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			true, true, sessA, "API Error: 500 upstream gateway closed", ""},
		{"result never came",
			drop(evInit(sessA), evUse("toolu_a", sessA),
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, true, sessA, "API Error: 500 upstream gateway closed", ""},
		{"mismatched tool result id",
			drop(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_x", sessA),
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, true, sessA, "API Error: 500 upstream gateway closed", ""},
		{"duplicate tool result",
			drop(evInit(sessA), acted, evGot("toolu_a", sessA),
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, true, sessA, "API Error: 500 upstream gateway closed", ""},
		{"failed tool result",
			drop(evInit(sessA), evUse("toolu_a", sessA), evFailed("toolu_a", sessA),
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, true, sessA, "API Error: 500 upstream gateway closed", ""},
		{"no session id at all",
			drop(`{"type":"system","subtype":"init"}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_a"}]}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","is_error":false}]}}`,
				evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, true, "", "API Error: 500 upstream gateway closed", ""},
		{"not a canonical id",
			drop(evInit("s1"), evUse("toolu_a", "s1"), evGot("toolu_a", "s1"),
				evResult("API Error: 500 upstream gateway closed", true, "s1")),
			false, true, "", "API Error: 500 upstream gateway closed", ""},
		{"conflicting ids",
			drop(evInit(sessA), acted, evResult("API Error: 500 upstream gateway closed", true, sessB)),
			false, true, "", "API Error: 500 upstream gateway closed", ""},
		{"wrong-typed tool session cannot prove recovery",
			drop(evInit(sessA), `{"type":"assistant","session_id":42,"message":{"content":[{"type":"tool_use","id":"toolu_a"}]}}`,
				evGot("toolu_a", sessA), evResult("API Error: 500 gateway", true, sessA)),
			false, true, sessA, "API Error: 500 gateway", ""},
		{"a non-assistant tool_use block is not an observed call",
			drop(`{"type":"user","session_id":42,"message":{"content":[{"type":"tool_use"}]}}`),
			false, false, "", "", ""},
		{"an assistant text block is not an observed call",
			drop(`{"type":"assistant","session_id":42,"message":{"content":[{"type":"text","text":"tool_use"}]}}`),
			false, false, "", "", ""},
		{"invalid JSON is not an observed call",
			drop(`{"type":"assistant","message":{"content":[{"type":"tool_use"}]}`),
			false, false, "", "", ""},
		{"truncated acted stream",
			drop(evInit(sessA), acted, `{"type":"result","is_error":true,"resu`),
			false, true, sessA, "", ""},
		{"500 with no action",
			drop(evInit(sessA), evResult("API Error: 500 upstream gateway closed", true, sessA)),
			false, false, sessA, "API Error: 500 upstream gateway closed", ""},
		{"a success that mentions 500",
			drop(evInit(sessA), acted, evResult("deployed; note API Error: 500 was seen and retried natively", false, sessA)),
			false, true, sessA, "deployed; note API Error: 500 was seen and retried natively", ""},
		{"500 that is not a 500",
			drop(evInit(sessA), acted, evResult("API Error: 5002 upstream", true, sessA)),
			false, true, sessA, "API Error: 5002 upstream", ""},
		{"an error result with only errors strings",
			drop(evInit(sessA), acted,
				`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["upstream exploded"],"session_id":"`+sessA+`"}`),
			false, true, sessA, "", "upstream exploded"},
		{"not a stream", "plain text\n", false, false, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := readStream(tc.raw)
			if s.safe500 != tc.safe {
				t.Errorf("safe500 = %v, want %v", s.safe500, tc.safe)
			}
			if s.toolRan != tc.toolRan {
				t.Errorf("toolRan = %v, want %v", s.toolRan, tc.toolRan)
			}
			if s.session != tc.session {
				t.Errorf("session = %q, want %q", s.session, tc.session)
			}
			if tc.answer != "" && (s.answer != tc.answer || !s.hasResult) {
				t.Errorf("answer = %q hasResult = %v, want %q from a result", s.answer, s.hasResult, tc.answer)
			}
			if tc.errs != "" && s.errs != tc.errs {
				t.Errorf("errs = %q, want %q", s.errs, tc.errs)
			}
		})
	}
}

// The continuation is router-owned through and through (GH-1073): the same
// route, cwd, job identity and deadline as the fresh launch, but no brief of
// the caller, none of the caller's claude arguments, tools, MCP, slash
// commands and hooks off, stdin at EOF, and a context already dead never
// spawns it. The fresh mode still builds the argv it always built.
func TestResumeWorkerOwnsTheContinuationArgs(t *testing.T) {
	hookEnv(t, true)
	rec := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" >> `+rec+`/calls
pwd -P >> `+rec+`/calls
echo "task=$CCMORPH_TASK worker=$CCMORPH_ROUTER_WORKER deadline=$CCMORPH_DEADLINE" >> `+rec+`/calls
echo "stdin=[$(cat)]" >> `+rec+`/calls`)
	pick := &Option{Profile: "here", Model: "m1", Effort: "high"}
	deadline := time.Now().Add(time.Hour)
	recDir, err := filepath.EvalSymlinks(rec)
	if err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	defer expCancel()
	for _, dead := range []struct {
		name string
		ctx  context.Context
	}{{"cancelled", cancelled}, {"expired", expired}} {
		if w := runWorker(dead.ctx, pick, workerInput{resumeID: sessA}, rec, "delegate-1", deadline, nil); w.status == 0 {
			t.Errorf("%s context let the continuation run: %+v", dead.name, w)
		}
	}
	if _, err := os.ReadFile(filepath.Join(rec, "calls")); !os.IsNotExist(err) {
		t.Fatalf("a dead context spawned a worker: %v", err)
	}

	w := runWorker(context.Background(), pick, workerInput{resumeID: sessA}, rec, "delegate-1", deadline, []string{"--tools", "Read"})
	if w.status != 0 {
		t.Fatalf("continuation exit %d: %s", w.status, w.errText)
	}
	calls, err := os.ReadFile(filepath.Join(rec, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(calls), "\n"), "\n")
	want := append([]string{
		"run", "here", "--model", "m1", "--", "--effort", "high",
		"--output-format", "stream-json", "--verbose",
		"--resume", sessA,
		"--tools", "", // no tool may answer a continuation
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--settings", `{"disableAllHooks":true}`,
		"-p", continuationPrompt,
	}, recDir, "task=delegate-1 worker=1 deadline="+strconv.FormatInt(deadline.Unix(), 10), "stdin=[]")
	if !slices.Equal(got, want) {
		t.Fatalf("continuation argv, cwd, env and stdin\ngot:  %#v\nwant: %#v", got, want)
	}
}

// A fresh launch's argv is the bytes it always was: the mode must not disturb it.
func TestFreshWorkerStillBuildsItsOwnArgv(t *testing.T) {
	hookEnv(t, true)
	rec := t.TempDir()
	fakeWorker(t, `printf '%s\n' "$@" >> `+rec+`/calls`)
	pick := &Option{Profile: "here", Model: "m1", Effort: "high"}
	w := runWorker(context.Background(), pick, workerInput{prompt: "brief one\nline two"}, rec, "delegate-1",
		time.Now().Add(time.Hour), []string{"--tools", "Read"})
	if w.status != 0 {
		t.Fatalf("fresh worker exit %d: %s", w.status, w.errText)
	}
	calls, err := os.ReadFile(filepath.Join(rec, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"run", "here", "--model", "m1", "--", "--effort", "high",
		"--output-format", "stream-json", "--verbose", "--tools", "Read", "-p", "brief one", "line two",
	}, "\n") + "\n"
	if string(calls) != want {
		t.Fatalf("fresh argv changed:\ngot  %q\nwant %q", calls, want)
	}
}

// The verified post-tool 500 is answered once, on the same session, before
// anything settles (GH-1073): one ledger row that completes, the continuation's
// stdout as the caller's answer, the brief delivered exactly once, the same
// route, task tag and deadline on both workers, and no backoff for a drop that
// was recovered.
func TestDispatchResumeSettlement(t *testing.T) {
	hookEnv(t, true)
	t.Setenv("CCMORPH_TASK", "log-triage")
	logPath := twoModeWorker(t,
		shStream(acted500(sessA)...)+`exit 1`,
		shStream(evInit(sessA), evResult("the recovered answer", false, sessA))+`exit 0`)
	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--id", "job-7", "--kind", "code", "--tier", "mid", "fix the parser"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if out.String() != "the recovered answer" {
		t.Fatalf("the caller must get the recovered answer alone: %q", out.String())
	}
	calls := logCalls(t, logPath)
	if len(calls) != 2 {
		t.Fatalf("want the brief once and one continuation, got %q calls", calls)
	}
	if !strings.Contains(calls[0][0], " [-p] [fix the parser]") || strings.Contains(calls[0][0], " [--resume]") {
		t.Errorf("the fresh worker changed: %s", calls[0][0])
	}
	if !strings.Contains(calls[1][0], " [--resume] ["+sessA+"]") ||
		!strings.Contains(calls[1][0], "["+continuationPrompt+"]") ||
		strings.Contains(calls[1][0], "fix the parser") {
		t.Errorf("the continuation did not continue the same session without the brief: %s", calls[1][0])
	}
	if calls[0][1] != calls[1][1] || !strings.Contains(calls[1][1], "task=[log-triage]") ||
		!strings.Contains(calls[1][1], "worker=[1]") {
		t.Errorf("route identity or deadline changed:\n%s\n%s", calls[0][1], calls[1][1])
	}
	rows := readRows(ledgerPath())
	if len(rows) != 1 {
		t.Fatalf("the pair reserved or settled more than once: %v", rows)
	}
	row := rows[0]
	if row["caller_id"] != "job-7" || row["outcome"] != "completed" || row["exit_code"] != 0.0 || row["failure"] != nil {
		t.Fatalf("the row settled wrong: %v", row)
	}
	if _, err := os.Stat(filepath.Join(routerDir(), "unavailable")); !os.IsNotExist(err) {
		t.Errorf("a recovered drop backed the route off: %v", err)
	}
}

func TestDispatchWrongAnswerAfterToolUseDoesNotRecommendReplay(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%v", resumed), func(t *testing.T) {
			hookEnv(t, true)
			if err := writeJSON(ConfigPath(), Config{Enabled: true, Decider: fakeGrader(t, "wrong")}); err != nil {
				t.Fatal(err)
			}
			answer := evResult("a wrong answer", false, sessA)
			fresh := shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA), answer) + "exit 0"
			wantCalls := 1
			if resumed {
				fresh = shStream(acted500(sessA)...) + "exit 1"
				wantCalls = 2
			}
			logPath := twoModeWorker(t, fresh, shStream(evInit(sessA), answer)+"exit 0")
			var out, errOut bytes.Buffer
			code := Main([]string{"dispatch", "--id", "job-7", "--kind", "code", "--tier", "mid", "--profile", "here", "--model", "sonnet", "brief"},
				strings.NewReader(""), &out, &errOut)
			if code != 0 || out.String() != "a wrong answer" || len(logCalls(t, logPath)) != wantCalls {
				t.Fatalf("unexpected dispatch: exit %d, out %q, err %q", code, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), "quality fail") || strings.Contains(errOut.String(), "rerun the same") {
				t.Errorf("want a quality warning without replay advice: %q", errOut.String())
			}
			rows := readRows(ledgerPath())
			if len(rows) != 1 || rows[0]["outcome"] != "quality_fail" || rows[0]["verdict"] != "wrong" || rows[0]["quality"] != false {
				t.Fatalf("the quality verdict was not preserved: %v", rows)
			}
		})
	}
}

// The continuation inherits the original worker deadline, not a fresh one: a
// continuation that outlives the dispatch dies at the deadline with 124, the
// ledger's timeout, and never a third launch. The dropped attempt's own words
// stay in the report while the 500 stays out of the failure class.
func TestDispatchResumeUsesOriginalDeadline(t *testing.T) {
	hookEnv(t, true)
	logPath := twoModeWorker(t, shStream(acted500(sessA)...)+`exit 1`, `exec sleep 30`)
	start := time.Now()
	var errOut bytes.Buffer
	code := Main([]string{"dispatch", "--kind", "code", "--tier", "small", "--timeout", "1", "brief"},
		strings.NewReader(""), io.Discard, &errOut)
	if code != 124 || time.Since(start) > 10*time.Second {
		t.Fatalf("exit %d after %s: %q", code, time.Since(start), errOut.String())
	}
	calls := logCalls(t, logPath)
	if len(calls) != 2 || calls[0][1] != calls[1][1] {
		t.Fatalf("want one continuation at the same deadline, got %q", calls)
	}
	rows := readRows(ledgerPath())
	if len(rows) != 1 || rows[0]["failure"] != "timeout" || rows[0]["exit_code"] != 124.0 {
		t.Fatalf("the deadline did not settle the row: %v", rows)
	}
	if !strings.Contains(errOut.String(), "API Error: 500") {
		t.Errorf("the dropped attempt's words were lost: %q", errOut.String())
	}
}

// Cancelling while the continuation runs aborts the dispatch the way a cancel
// during any attempt does: the group dies, the row records the abort, exit 130.
func TestDispatchCancelDuringContinuation(t *testing.T) {
	hookEnv(t, true)
	dir := t.TempDir()
	logPath := twoModeWorker(t, shStream(acted500(sessA)...)+`exit 1`,
		`: > `+dir+`/ready; exec sleep 30`)
	ctx, cancel := context.WithCancel(context.Background())
	type result struct{ o Outcome }
	done := make(chan result, 1)
	go func() { done <- result{Dispatch(ctx, Request{Prompt: "brief", Kind: "code", Tier: "small"}, dir)} }()
	ready := filepath.Join(dir, "ready")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the continuation never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case r := <-done:
		if !r.o.Aborted || r.o.Status != 130 {
			t.Fatalf("cancel during continuation: %+v", r.o)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled continuation outlived its group kill")
	}
	rows := readRows(ledgerPath())
	if len(rows) != 1 || rows[0]["failure"] != "aborted" {
		t.Fatalf("the abort did not settle the row: %v", rows)
	}
	if got := len(logCalls(t, logPath)); got != 2 {
		t.Errorf("a cancelled continuation launched %d workers, want the pair only", got)
	}
}

func TestDispatchKeepsADefiniteFailureBehindAWrongTypedField(t *testing.T) {
	for _, tc := range []struct{ name, result, out, failure string }{
		{"wrong answer type with explicit error", `{"type":"result","result":42,"is_error":true,"errors":["permission denied"],"session_id":"` + sessA + `"}`, "", "error"},
		{"ordinary result text with auth error", `{"type":"result","is_error":true,"result":"all done","errors":["Unauthorized"],"session_id":"` + sessA + `"}`, "all done", "auth"},
		{"wrong message type with auth error", `{"type":"result","message":false,"result":"","errors":["Unauthorized"],"session_id":"` + sessA + `"}`, "", "auth"},
		{"unreadable answer with no error flag", `{"type":"result","result":[],"session_id":"` + sessA + `"}`, "", "error"},
		{"wrong session type", `{"type":"result","subtype":"success","is_error":true,"result":"API Error: 401 Unauthorized","session_id":42}`, "API Error: 401 Unauthorized", "auth"},
		{"wrong error flag type", `{"type":"result","is_error":"true","result":"all done","session_id":"` + sessA + `"}`, "all done", "error"},
		{"wrong errors type", `{"type":"result","errors":"boom","result":"all done","session_id":"` + sessA + `"}`, "all done", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			fresh := shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA), tc.result) +
				"echo 'Warning: using auth source from settings' >&2\nexit 0"
			path := twoModeWorker(t, fresh, "exit 9")
			var out, errOut bytes.Buffer
			code := Main([]string{"dispatch", "--id", "job-9", "--kind", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, &errOut)
			if got := len(logCalls(t, path)); got != 1 {
				t.Errorf("got %d launches, want one", got)
			}
			if code != 1 || out.String() != tc.out || strings.Contains(errOut.String(), "retry the same brief") {
				t.Errorf("want definite failure without replay advice: exit %d, out %q, err %q", code, out.String(), errOut.String())
			}
			if tc.name == "wrong answer type with explicit error" && !strings.Contains(errOut.String(), "permission denied") {
				t.Errorf("worker diagnostic was lost: %q", errOut.String())
			}
			if rows := readRows(ledgerPath()); len(rows) != 1 || rows[0]["caller_id"] != "job-9" || rows[0]["outcome"] != "error" || rows[0]["failure"] != tc.failure || rows[0]["exit_code"] != float64(code) {
				t.Errorf("want one %s failure on the original job: %v", tc.failure, rows)
			}
		})
	}
}

func TestDispatchDoesNotResumeA500WithCompetingStatus(t *testing.T) {
	for _, tc := range []struct{ name, flag, errors, processExit, failure string }{
		{"false flag with auth errors", `,"is_error":false`, `["Unauthorized"]`, "0", "auth"},
		{"missing flag with quota errors", "", `["quota exceeded"]`, "0", "quota"},
		{"true flag with other errors", `,"is_error":true`, `["permission denied"]`, "0", "error"},
		{"unreadable flag with auth errors", `,"is_error":"true"`, `["Unauthorized"]`, "0", "auth"},
		{"missing flag without errors", "", `[]`, "1", "error"},
		{"false flag without errors", `,"is_error":false`, `[]`, "1", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			result := `{"type":"result","result":"API Error: 500 gateway","session_id":"` + sessA + `"` + tc.flag + `,"errors":` + tc.errors + `}`
			fresh := shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA), result) + "exit " + tc.processExit
			resume := shStream(evInit(sessA), evResult("should not recover", false, sessA)) + "exit 0"
			log := twoModeWorker(t, fresh, resume)
			var out, errOut bytes.Buffer
			code := Main([]string{"dispatch", "--id", "job-9", "--kind", "code", "--tier", "small", "brief"}, strings.NewReader(""), &out, &errOut)
			if got := len(logCalls(t, log)); got != 1 {
				t.Errorf("competing status permitted recovery: %d launches, want one", got)
			}
			if code != 1 || out.String() != "API Error: 500 gateway" || strings.Contains(errOut.String(), "retry the same brief") {
				t.Errorf("want nonzero failure with the original result and no replay advice: exit %d, out %q, err %q", code, out.String(), errOut.String())
			}
			if rows := readRows(ledgerPath()); len(rows) != 1 || rows[0]["failure"] != tc.failure || rows[0]["exit_code"] != float64(code) {
				t.Errorf("want one %s failure with the caller's exit status: %v", tc.failure, rows)
			}
		})
	}
}

// Everything else stays a plain failure (GH-1073): proof too weak to promise a
// completed action, a caller who steers claude itself, failures that are not
// the verified transient, and continuations that answer nothing usable — none
// gets a replay of the brief, none recommends one, and each settles one row.
func TestDispatchDoesNotResumeUnsafeOrDefiniteFailures(t *testing.T) {
	acted := shStream(acted500(sessA)...)
	weak := map[string]string{
		"result before the action":  shStream(evInit(sessA), evResult("API Error: 500 gateway", true, sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA)),
		"result then trailing line": acted + shStream(`{"type":"system","subtype":"status"}`),
		"no session id": shStream(`{"type":"system","subtype":"init"}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_a"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","is_error":false}]}}`,
			evResult("API Error: 500 gateway", true, sessA)),
		"non-canonical id": shStream(evInit("s1"), evUse("toolu_a", "s1"), evGot("toolu_a", "s1"),
			evResult("API Error: 500 gateway", true, "s1")),
		"conflicting ids": shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
			evResult("API Error: 500 gateway", true, sessB)),
		"no tool ran":    shStream(evInit(sessA), evResult("API Error: 500 gateway", true, sessA)),
		"result missing": shStream(evInit(sessA), evUse("toolu_a", sessA), evResult("API Error: 500 gateway", true, sessA)),
		"result mismatch": shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_x", sessA),
			evResult("API Error: 500 gateway", true, sessA)),
		"result failed": shStream(evInit(sessA), evUse("toolu_a", sessA), evFailed("toolu_a", sessA), evResult("API Error: 500 gateway", true, sessA)),
		"truncated stream": shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
			`{"type":"result","is_error":true,"resu`),
	}
	for _, tc := range []struct {
		name     string
		fresh    string
		resume   string // empty: the fresh worker must be the only launch
		args     []string
		prompt   string
		launches int
		success  bool
		noAction bool // no observed tool action: a retry note may still guide the caller
		wantErr  []string
	}{
		// weak or absent proof, whatever else the stream says:
		{name: "result before the action", fresh: weak["result before the action"] + "exit 1"},
		{name: "result then trailing line", fresh: weak["result then trailing line"] + "exit 1"},
		{name: "no session id", fresh: weak["no session id"] + "exit 1"},
		{name: "non-canonical id", fresh: weak["non-canonical id"] + "exit 1"},
		{name: "conflicting ids", fresh: weak["conflicting ids"] + "exit 1"},
		{name: "no tool ran", fresh: weak["no tool ran"] + "exit 1", noAction: true},
		{name: "result missing", fresh: weak["result missing"] + "exit 1"},
		{name: "result mismatch", fresh: weak["result mismatch"] + "exit 1"},
		{name: "result failed", fresh: weak["result failed"] + "exit 1"},
		{name: "truncated stream", fresh: weak["truncated stream"] + "exit 1"},
		// definite failures:
		{name: "acted quota refusal", fresh: shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
			evResult("quota exceeded", true, sessA)) + "exit 1"},
		{name: "acted other terminal failure", fresh: shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
			evResult("the model refused the task", true, sessA)) + "exit 1"},
		{name: "bare stderr naming 500", noAction: true,
			fresh: `echo 'gateway hiccup 500' >&2; echo 'half a sentence'; exit 1`},
		{name: "structured error on exit zero", fresh: shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
			evResult("the model refused", true, sessA)) + "exit 0"},
		// a caller that steers claude keeps its own deal with it:
		{name: "caller claude flags", fresh: acted + "exit 1", args: []string{"--", "--tools", "Read"}},
		{name: "caller chose the output format", fresh: acted + "exit 1", args: []string{"--", "--output-format", "json"}},
		{name: "brief is the continuation", fresh: acted + "exit 1", prompt: continuationPrompt},
		// continuations that answer nothing usable stop at two launches:
		{name: "continuation second 500", fresh: acted + "exit 1", resume: acted + "exit 1", launches: 2},
		{name: "continuation lost the conversation", fresh: acted + "exit 1",
			resume: shStream(evInit(sessA), evResult("No conversation found with session ID: 2f4dd9f8", true, sessA)) + "exit 1", launches: 2},
		{name: "continuation other failure", fresh: acted + "exit 1",
			resume: `echo 'claude died oddly' >&2; exit 7`, launches: 2,
			wantErr: []string{"API Error: 500", "oddly"}},
		{name: "continuation zero without result", fresh: acted + "exit 1", resume: shStream(evInit(sessA)) + "exit 0", launches: 2},
		{name: "continuation zero with error flag", fresh: acted + "exit 1",
			resume: shStream(evInit(sessA), evResult("still down", true, sessA)) + "exit 0", launches: 2},
		{name: "continuation zero wrong session", fresh: acted + "exit 1",
			resume: shStream(evInit(sessB), evResult("done", false, sessB)) + "exit 0", launches: 2},
		{name: "continuation zero emitting a tool", fresh: acted + "exit 1",
			resume: shStream(evInit(sessA), evUse("toolu_c", sessA), evResult("done", false, sessA)) + "exit 0", launches: 2},
		// the success that merely mentions 500 stays itself:
		{name: "success mentioning 500", success: true,
			fresh: shStream(evInit(sessA), evUse("toolu_a", sessA), evGot("toolu_a", sessA),
				evResult("noted: API Error: 500 can happen", false, sessA)) + "exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			prompt := tc.prompt
			if prompt == "" {
				prompt = "brief"
			}
			resume := tc.resume
			if resume == "" {
				resume = `echo 'a second launch should not have happened' >&2; exit 9`
			}
			logPath := twoModeWorker(t, tc.fresh, resume)
			args := []string{"dispatch", "--id", "job-9", "--kind", "code", "--tier", "small", prompt}
			args = append(args, tc.args...) // claude flags belong after the brief and the --
			var out, errOut bytes.Buffer
			code := Main(args, strings.NewReader(""), &out, &errOut)
			want := 1
			if tc.launches > 0 {
				want = tc.launches
			}
			if got := len(logCalls(t, logPath)); got != want {
				t.Fatalf("%d launches, want %d", got, want)
			}
			rows := readRows(ledgerPath())
			if len(rows) != 1 {
				t.Fatalf("one row per dispatch: %v", rows)
			}
			if tc.success {
				if code != 0 || out.String() != "noted: API Error: 500 can happen" || rows[0]["outcome"] != "completed" {
					t.Fatalf("a plain success changed: exit %d out %q rows %v", code, out.String(), rows)
				}
				return
			}
			if code == 0 {
				t.Fatalf("a failure was taken as success: out %q", out.String())
			}
			if rows[0]["outcome"] != "error" || rows[0]["failure"] == nil || rows[0]["caller_id"] != "job-9" {
				t.Fatalf("the failed row: %v", rows[0])
			}
			if !tc.noAction && strings.Contains(errOut.String(), "retry the same brief") {
				t.Errorf("a failure after an action recommended replaying the brief: %q", errOut.String())
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("the report lost %q: %q", want, errOut.String())
				}
			}
		})
	}
}
