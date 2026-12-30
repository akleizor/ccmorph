package ui

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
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
	oldIn := os.Stdin
	os.Stdin = in
	return func() { os.Stdin = oldIn; in.Close() }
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

// Queue keys on a real PTY before entering the command. Raw setup does not
// flush its queue, so the test does not need sleeps or concurrent stdin writes.
func withPTY(t *testing.T, keys string, run func() (string, int)) (string, int, string) {
	t.Helper()
	master, slave, err := openTestPTY()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	beforeIn, beforeErr := os.Stdin, os.Stderr
	defer func() { os.Stdin, os.Stderr = beforeIn, beforeErr }()
	os.Stdin, os.Stderr = slave, slave
	restore, err := rawTTY(slave)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	size := struct{ rows, cols, x, y uint16 }{8, 80, 0, 0}
	if err := ptyIoctl(int(slave.Fd()), syscall.TIOCSWINSZ, unsafe.Pointer(&size)); err != nil {
		t.Fatal(err)
	}
	if _, err := master.WriteString(keys); err != nil {
		t.Fatal(err)
	}
	out := make(chan string, 1)
	go func() { text, _ := io.ReadAll(master); out <- string(text) }()
	value, rc := run()
	restore()
	slave.Close()
	return value, rc, <-out
}

func TestPickerKeysAndViewport(t *testing.T) {
	const rows = "a\tAlpha\tfirst choice\nb\tBeta\tcatalogue\nc\tJet\tother\nd\tDelta\ne\tEcho\nf\tFoxtrot\ng\tGolf\nh\tHotel"
	for _, tc := range []struct {
		name, mode, keys, id, visible string
		rc                            int
	}{
		{"arrows", "native", "\x1b[F\x1b[A\x1b[H\x1b[B\r", "b", "↑", 0},
		{"vim", "native", "jjk\r", "b", "Beta", 0},
		{"escape", "native", "\x1b", "", "Cancelled", 1},
		{"interrupt", "native", "\x03", "", "Cancelled", 1},
		{"quit", "numbered", "q", "", "Cancelled", 1},
		{"type named row", "numbered", "jet\r", "c", "Jet", 0},
		{"retry after invalid key", "numbered", "99\r2\r", "b", numberMiss, 0},
		{"filter then number", "numbered", "ta\r2\r", "d", "Select [1-2]", 0},
		{"unrecognized key", "native", "\x1b[Z\r", "a", "Alpha", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm")
			got, rc, out := withPTY(t, tc.keys, func() (string, int) { return Select(tc.mode, "Choose", rows, "", nil, "More help") })
			if got != tc.id || rc != tc.rc || !strings.Contains(out, tc.visible) || !strings.Contains(out, "More help") {
				t.Errorf("Select = %q, %d; output %q", got, rc, out)
			}
		})
	}
}

func TestInputTerminalEditingAndDisplayedAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, keys, want, screen, absent string
		hidden, mask                     bool
		rc                               int
	}{
		{"editing", "old\x15good bad\x17texté\x7f!\r", "good text!", "good text!", "", false, false, 0},
		{"hidden", "private\r", "private", "Value:", "private", true, false, 0},
		{"transformed", "private\r", "private", "masked", "private", false, true, 0},
		{"cancel", "partial\x1b", "", "Cancelled", "", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm")
			var show func(string) string
			if tc.mask {
				show = func(string) string { return "masked" }
			}
			got, rc, out := withPTY(t, tc.keys, func() (string, int) { return InputShown("Value: ", tc.hidden, show) })
			if got != tc.want || rc != tc.rc || !strings.Contains(out, tc.screen) || tc.absent != "" && strings.Contains(out, tc.absent) {
				t.Errorf("InputShown = %q, %d; output %q", got, rc, out)
			}
		})
	}
}

func TestSearchUsesFZFOnlyWithTerminal(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TERM", "xterm")
	for _, tc := range []struct {
		name, fixture, want, msg string
		rc                       int
	}{
		{"selected", "printf 'b\\tBeta\\n'", "b", "Choose", 0},
		{"cancelled", "exit 130", "", "Cancelled", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(bin, "fzf"), []byte("#!/bin/sh\n"+tc.fixture+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			got, rc, out := withPTY(t, "", func() (string, int) { return Select("search", "Choose", "a\tAlpha\nb\tBeta", "labels", nil) })
			if got != tc.want || rc != tc.rc || !strings.Contains(out, tc.msg) {
				t.Errorf("Select = %q, %d; output %q", got, rc, out)
			}
		})
	}
}

func TestSearchChildSIGHUPReportsInputEnded(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TERM", "xterm")
	if err := os.WriteFile(filepath.Join(bin, "fzf"), []byte("#!/bin/sh\nkill -HUP $$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, rc, out := withPTY(t, "", func() (string, int) { return Select("search", "Choose", "a\tAlpha\nb\tBeta", "labels", nil) })
	if got != "" || rc != InputEnded || !strings.Contains(out, "Cancelled") {
		t.Errorf("Select on child SIGHUP = %q, %d (want rc=%d); output %q", got, rc, InputEnded, out)
	}
}

func TestNonTerminalRefusalUsesBareIDs(t *testing.T) {
	defer pipeAnswers(t)()
	out := captureStderr(t, func() {
		got, rc := Select("native", "Choose", "a\tAlpha\n@custom\tInternal\nb\tBeta", "all", nil)
		if got != "" || rc != 2 {
			t.Errorf("Select = %q, %d", got, rc)
		}
	})
	if want := "a\nb\nccmorph: selection needs a terminal; pass the value directly\n"; out != want {
		t.Errorf("stderr = %q, want %q", out, want)
	}
}

func TestConfirmDownReplacesTypedAnswer(t *testing.T) {
	t.Setenv("TERM", "xterm")
	_, rc, out := withPTY(t, "n\x1b[B\r", func() (string, int) { return "", Confirm("Continue?") })
	if rc != 0 || !strings.Contains(out, "\b \by") {
		t.Errorf("Confirm after n+Down = %d; output %q", rc, out)
	}
}
