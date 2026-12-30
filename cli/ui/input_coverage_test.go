package ui

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
)

func pipeAnswers(t *testing.T, answers ...string) func() {
	t.Helper()
	in, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(strings.Join(append(answers, ""), "\n")); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	oldIn, oldTTY := os.Stdin, isTTY
	os.Stdin, isTTY = in, func(int) bool { return false }
	return func() { os.Stdin, isTTY = oldIn, oldTTY; in.Close() }
}

func captureVerb(t *testing.T, args, answers []string) (int, string, string) {
	t.Helper()
	defer pipeAnswers(t, answers...)()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stdout
	os.Stdout = w
	var code int
	stderr := captureStderr(t, func() { code = Verb(args, nil) })
	os.Stdout = old
	w.Close()
	stdout, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(stdout), stderr
}

func TestUIExtraKeyMenuAndStatus(t *testing.T) {
	rows := parseMenuRows([]string{"alpha\tFirst", "jet\tSecond", "omega\tLast"}, "labels")
	for _, tc := range []struct {
		name, input, wantID, rendered string
		numbered                      bool
		wantRC                        int
	}{
		{"native-navigation", "\x1b[F\x1b[A\x1b[H\x1b[B\r", "jet", "First", false, 0},
		{"native-interrupt", "\x03", "", "First", false, 130},
		{"numbered-interrupt", "\x03", "", "Select", true, 1},
		{"numbered-name-starting-with-j", "jet\r", "jet", "Second", true, 0},
		{"numbered-edit-to-empty", "jkx\x15\r", "alpha", "Select", true, 0},
		{"numbered-cancel", "Q", "", "Select", true, 1},
		{"native-escape", "\x1b", "", "First", false, 1},
	} {
		done := pipeAnswers(t)
		theme, m := uiTheme{footer: "Help for choices"}, menuState{rows: rows, numbered: tc.numbered}
		if tc.numbered {
			m.sel = -1
		}
		var picked menuRow
		var rc int
		out := captureStderr(t, func() {
			picked, rc, _, _ = theme.runKeyMenu("Choose", &m, &keys{in: strings.NewReader(tc.input)}, nil, nil, false)
		})
		done()
		if picked.id != tc.wantID || rc != tc.wantRC || !strings.Contains(out, tc.rendered) || !strings.Contains(out, theme.footer) {
			t.Errorf("%s: picker = %q, %d; output %q", tc.name, picked.id, rc, out)
		}
	}
	for _, tc := range []struct {
		name, input string
		sig         os.Signal
		key, rc     int
	}{
		{"resize", "", syscall.SIGWINCH, keyResize, 0},
		{"hangup", "", syscall.SIGHUP, 0, 129},
		{"terminate", "", syscall.SIGTERM, 0, 143},
		{"eof", "", nil, 0, InputEnded},
		{"unknown-sequence", "\x1b[Z", nil, keyUnknown, 0},
		{"partial-sequence", "\x1b[", nil, 27, 0},
	} {
		stop, winch := make(chan os.Signal, 1), make(chan os.Signal, 1)
		if tc.sig == syscall.SIGWINCH {
			winch <- tc.sig
		} else if tc.sig != nil {
			stop <- tc.sig
		}
		if key, rc := (&keys{in: strings.NewReader(tc.input)}).menuKey(stop, winch); key != tc.key || rc != tc.rc {
			t.Errorf("%s: decoded = %d, %d; want %d, %d", tc.name, key, rc, tc.key, tc.rc)
		}
	}
}

func TestUIExtraNumberedAndPipe(t *testing.T) {
	done := pipeAnswers(t, "2")
	p, pipeRows := numberedPicker{}, []string{"one\tFirst", "two\tSecond"}
	if id, rc, handled := p.numberedKeys("Choose", pipeRows, "labels", false); id != "" || rc != 0 || handled {
		t.Fatalf("raw picker accepted a pipe: %q, %d, %t", id, rc, handled)
	}
	out := captureStderr(t, func() {
		if id, rc := p.numbered("Choose", pipeRows, "labels"); id != "two" || rc != 0 {
			t.Errorf("fallback = %q, %d; want two, 0", id, rc)
		}
	})
	done()
	if !strings.Contains(out, "Second") || strings.Contains(out, "\x1b[") {
		t.Fatalf("pipe render = %q; want labels without cursor codes", out)
	}
	rows := []string{"blue\tOcean", "gray\tSlate dark", "green\tForest", "silver\tSlate light"}
	for _, tc := range []struct {
		name, id, msg string
		rows, ans     []string
		rc            int
	}{
		{"empty-list", "", "no available choices", nil, nil, 1},
		{"filter-then-number", "silver", "Select [1-2]", rows, []string{"SLATE", "2"}, 0},
		{"invalid-then-name", "blue", numberMiss, rows, []string{"99", "oCEan"}, 0},
		{"cancel", "", "Cancelled", rows, []string{"Q"}, 1},
		{"eof-after-invalid", "", numberMiss, rows, []string{"99"}, 1},
	} {
		done := pipeAnswers(t, tc.ans...)
		var id string
		var rc int
		out := captureStderr(t, func() { id, rc = (numberedPicker{}).numbered("Choose", tc.rows, "labels") })
		done()
		if id != tc.id || rc != tc.rc || !strings.Contains(out, tc.msg) {
			t.Errorf("%s: numbered = %q, %d; output %q", tc.name, id, rc, out)
		}
	}
}

func TestVerbRoutesTerminalOperations(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		args, answers        []string
		code                 int
	}{
		{"numbered", "b\n", "Beta", []string{"numbered", "Pick", "a\tAlpha\nb\tBeta"}, []string{"2"}, 0},
		{"list", "", "Alpha", []string{"list", "Pick", "a\tAlpha", "labels"}, nil, 0},
		{"input", " demo \n", "Name:", []string{"input", "Name: "}, []string{" demo "}, 0},
		{"confirm yes", "", "[y/N]", []string{"confirm", "Continue?"}, []string{"YES"}, 0},
		{"confirm defaults no", "", "[y/N]", []string{"confirm", "Continue?"}, []string{""}, 1},
		{"confirm closed", "", "[y/N]", []string{"confirm", "Continue?"}, nil, 2},
		{"select invalid ID", "", "invalid choice ID", []string{"select", "native", "Pick", "b\x01\tBeta"}, nil, 2},
		{"select invalid mode", "", "unknown UI mode", []string{"select", "bad", "Pick", "a\tAlpha"}, nil, 2},
		{"unknown operation", "", "", []string{"not-an-operation"}, nil, 2},
	} {
		if code, stdout, stderr := captureVerb(t, tc.args, tc.answers); code != tc.code || stdout != tc.stdout || !strings.Contains(stderr, tc.stderr) {
			t.Errorf("%s: Verb(%v) = %d, stdout %q, stderr %q; want %d, %q, containing %q", tc.name, tc.args, code, stdout, stderr, tc.code, tc.stdout, tc.stderr)
		}
	}
}

func TestUnsavedDisplayWords(t *testing.T) {
	for _, tc := range []struct {
		slot, value, want string
		ask               bool
	}{
		{"model", "", "ccmorph asks which model at each launch", true},
		{"model", "", "Claude Code picks the model", false},
		{"effort", "", "Claude Code's own default", false},
		{"model", "alias", "alias", true},
	} {
		if got := ValueOrUnsaved(tc.value, tc.slot, tc.ask); got != tc.want {
			t.Errorf("summary for %v = %q", tc, got)
		}
		if tc.value == "" {
			if got := UnsavedLabel(tc.slot, tc.ask); got != "none — "+tc.want {
				t.Errorf("picker label for %v = %q", tc, got)
			}
		}
	}
}
