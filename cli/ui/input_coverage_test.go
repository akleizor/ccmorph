package ui

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
)

func pipeAnswers(t *testing.T, answers ...string) {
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
	t.Cleanup(func() { os.Stdin, isTTY = oldIn, oldTTY; in.Close() })
}

func TestUIExtraKeyMenu(t *testing.T) {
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
		t.Run(tc.name, func(t *testing.T) {
			pipeAnswers(t)
			theme := uiTheme{footer: "Help for choices"}
			m := menuState{rows: rows, numbered: tc.numbered}
			if tc.numbered {
				m.sel = -1
			}
			var picked menuRow
			var rc int
			out := captureStderr(t, func() {
				picked, rc, _, _ = theme.runKeyMenu("Choose", &m, &keys{in: strings.NewReader(tc.input)}, nil, nil, false)
			})
			if picked.id != tc.wantID || rc != tc.wantRC || !strings.Contains(out, tc.rendered) || !strings.Contains(out, "Help for choices") {
				t.Fatalf("picker = %q, %d; output %q", picked.id, rc, out)
			}
		})
	}
}

func TestUIExtraKeyStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		sig     os.Signal
		resize  bool
		key, rc int
	}{
		{"resize", "", nil, true, keyResize, 0},
		{"hangup", "", syscall.SIGHUP, false, 0, 129},
		{"terminate", "", syscall.SIGTERM, false, 0, 143},
		{"eof", "", nil, false, 0, InputEnded},
		{"unknown-sequence", "\x1b[Z", nil, false, keyUnknown, 0},
		{"partial-sequence", "\x1b[", nil, false, 27, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop, winch := make(chan os.Signal, 1), make(chan os.Signal, 1)
			if tc.sig != nil {
				stop <- tc.sig
			}
			if tc.resize {
				winch <- syscall.SIGWINCH
			}
			k := keys{in: strings.NewReader(tc.input)}
			if key, rc := k.menuKey(stop, winch); key != tc.key || rc != tc.rc {
				t.Fatalf("decoded = %d, %d; want %d, %d", key, rc, tc.key, tc.rc)
			}
		})
	}
}

func TestUIExtraPickKeysOnPipe(t *testing.T) {
	pipeAnswers(t, "2")
	theme := uiTheme{}
	rows := []string{"one\tFirst", "two\tSecond"}
	if id, rc, handled := (numberedPicker{theme: theme}).numberedKeys("Choose", rows, "labels", false); id != "" || rc != 0 || handled {
		t.Fatalf("raw picker accepted a pipe: %q, %d, %t", id, rc, handled)
	}
	out := captureStderr(t, func() {
		if id, rc := (numberedPicker{theme: theme}).numbered("Choose", rows, "labels"); id != "two" || rc != 0 {
			t.Errorf("fallback = %q, %d; want two, 0", id, rc)
		}
	})
	if !strings.Contains(out, "Second") || strings.Contains(out, "\x1b[") {
		t.Fatalf("pipe render = %q; want labels without cursor codes", out)
	}
}

func TestNumberedExtraAnswers(t *testing.T) {
	rows := []string{"blue\tOcean", "gray\tSlate dark", "green\tForest", "silver\tSlate light"}
	for _, tc := range []struct {
		name        string
		rows        []string
		answers     []string
		id, message string
		rc          int
	}{
		{"empty-list", nil, nil, "", "no available choices", 1},
		{"filter-then-number", rows, []string{"SLATE", "2"}, "silver", "Select [1-2]", 0},
		{"invalid-then-name", rows, []string{"99", "oCEan"}, "blue", numberMiss, 0},
		{"cancel", rows, []string{"Q"}, "", "Cancelled", 1},
		{"eof-after-invalid", rows, []string{"99"}, "", numberMiss, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipeAnswers(t, tc.answers...)
			var id string
			var rc int
			out := captureStderr(t, func() { id, rc = (numberedPicker{}).numbered("Choose", tc.rows, "labels") })
			if id != tc.id || rc != tc.rc || !strings.Contains(out, tc.message) {
				t.Fatalf("numbered = %q, %d; output %q", id, rc, out)
			}
		})
	}
}

func TestVerbRoutesTerminalOperations(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args, answers  []string
		code           int
		stdout, stderr string
	}{
		{"numbered", []string{"numbered", "Pick", "a\tAlpha\nb\tBeta"}, []string{"2"}, 0, "b\n", "Beta"},
		{"list", []string{"list", "Pick", "a\tAlpha", "labels"}, nil, 0, "", "Alpha"},
		{"input", []string{"input", "Name: "}, []string{" demo "}, 0, " demo \n", "Name:"},
		{"confirm yes", []string{"confirm", "Continue?"}, []string{"YES"}, 0, "", "[y/N]"},
		{"confirm defaults no", []string{"confirm", "Continue?"}, []string{""}, 1, "", "[y/N]"},
		{"confirm closed", []string{"confirm", "Continue?"}, nil, 2, "", "[y/N]"},
		{"select invalid ID", []string{"select", "native", "Pick", "b\x01\tBeta"}, nil, 2, "", "invalid choice ID"},
		{"select invalid mode", []string{"select", "bad", "Pick", "a\tAlpha"}, nil, 2, "", "unknown UI mode"},
		{"unknown operation", []string{"not-an-operation"}, nil, 2, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipeAnswers(t, tc.answers...)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			old := os.Stdout
			os.Stdout = w
			t.Cleanup(func() { os.Stdout = old })
			var code int
			stderr := captureStderr(t, func() { code = Verb(tc.args, nil) })
			w.Close()
			stdout, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if code != tc.code || string(stdout) != tc.stdout || !strings.Contains(stderr, tc.stderr) {
				t.Fatalf("Verb(%v) = %d, stdout %q, stderr %q; want %d, %q, containing %q", tc.args, code, stdout, stderr, tc.code, tc.stdout, tc.stderr)
			}
		})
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
