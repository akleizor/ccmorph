package util

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runRCVerb runs one `util <verb>` word and returns its stdout, stderr and status.
func runRCVerb(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	code := Main(args, strings.NewReader(""), &out, &errw)
	return out.String(), errw.String(), code
}

// confRoot points the conf reader at a temp root and writes one profile there.
func confRoot(t *testing.T, name, text string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	if name != "" {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestRCConfAnswersOnlyTheFieldsItIsAsked(t *testing.T) {
	confRoot(t, "demo", "type=apikey\nmodel=a-model\nbase_url=http://gw.invalid\n")

	out, errOut, code := runRCVerb(t, "rc-conf", "demo", "type", "model")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if out != "type=apikey\nmodel=a-model\n" {
		t.Fatalf("answered %q", out)
	}
	if strings.Contains(out, "base_url") {
		t.Fatalf("a field nobody asked for reached stdout: %q", out)
	}
}

func TestRCConfPrintsAFieldTheConfDoesNotCarryAsEmpty(t *testing.T) {
	confRoot(t, "demo", "type=apikey\n")

	out, errOut, code := runRCVerb(t, "rc-conf", "demo", "model")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if out != "model=\n" {
		t.Fatalf("a missing field answered %q, want an empty value", out)
	}
}

// A conf the launch refuses is no field at all, so the add-on cannot count a
// profile the launch would not run. The old Python reader took the first
// `key=` line and answered as if the file were fine.
func TestRCConfRefusesAConfTheLaunchRefuses(t *testing.T) {
	for _, tc := range []struct{ name, text, why string }{
		{"carriage return", "type=apikey\r\nmodel=a-model\n", "a CR"},
		{"no equals", "type=apikey\nnot a key value line\n", "a line without '='"},
		{"duplicate key", "type=apikey\ntype=sub\n", "a duplicate key"},
		{"whitespace key", "ty pe=apikey\n", "a whitespace key"},
		{"unknown key", "type=apikey\nnot_a_key=x\n", "a key the launch does not know"},
		{"no type", "model=a-model\n", "a conf with no type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confRoot(t, "demo", tc.text)

			out, errOut, code := runRCVerb(t, "rc-conf", "demo", "type")
			if code != 1 {
				t.Fatalf("%s exited %d, want 1", tc.why, code)
			}
			if out != "" {
				t.Fatalf("a refused conf still answered %q", out)
			}
			if errOut == "" {
				t.Fatalf("a refused conf named no reason")
			}
		})
	}
}

// The field is a secret wherever it is read from, so asking for one is a
// wrong call, not an empty answer: a value that left the core could reach a
// log, a `ps` row or a supervisor's stderr.
func TestRCConfNeverPrintsASecret(t *testing.T) {
	confRoot(t, "demo", "type=apikey\napi_key=SHOULD-NOT-APPEAR\n")

	for _, field := range []string{"api_key", "token"} {
		out, errOut, code := runRCVerb(t, "rc-conf", "demo", field)
		if code != 2 {
			t.Fatalf("%s exited %d, want 2 (a wrong call)", field, code)
		}
		if out != "" {
			t.Fatalf("%s answered %q", field, out)
		}
		if strings.Contains(out+errOut, "SHOULD-NOT-APPEAR") {
			t.Fatalf("a secret's value left the core: stdout %q stderr %q", out, errOut)
		}
	}

	// Asking for every other field at once must not carry one out either.
	out, _, code := runRCVerb(t, "rc-conf", "demo", "type")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(out, "SHOULD-NOT-APPEAR") {
		t.Fatalf("a secret rode along with another field: %q", out)
	}
}

func TestRCConfRefusesAWrongCall(t *testing.T) {
	confRoot(t, "demo", "type=apikey\n")

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no profile", []string{"rc-conf"}},
		{"no field", []string{"rc-conf", "demo"}},
		{"an empty field", []string{"rc-conf", "demo", ""}},
		{"a field carrying '='", []string{"rc-conf", "demo", "type=apikey"}},
		{"a field carrying a newline", []string{"rc-conf", "demo", "type\nmodel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut, code := runRCVerb(t, tc.args...)
			if code != 2 {
				t.Fatalf("exited %d, want 2", code)
			}
			if out != "" {
				t.Fatalf("a wrong call still answered %q", out)
			}
			if errOut == "" {
				t.Fatalf("a wrong call named no reason")
			}
		})
	}
}

// A conf is read, never written: the verb only looks at the file.
func TestRCConfLeavesTheConfAsItFoundIt(t *testing.T) {
	root := confRoot(t, "demo", "type=apikey\n")
	conf := filepath.Join(root, "demo.conf")
	if err := os.Chmod(conf, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, errOut, code := runRCVerb(t, "rc-conf", "demo", "type"); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}

	info, err := os.Stat(conf)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("the read changed the conf's mode to %v", info.Mode().Perm())
	}
}

func TestRCProbeTellsTheThreeAnswersApart(t *testing.T) {
	t.Parallel()
	out, errOut, code := runRCVerb(t, "rc-probe", strconv.Itoa(os.Getpid()))
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if out != "alive\n" {
		t.Fatalf("this process answered %q, want alive", out)
	}

	// A pid no process can hold is gone, whatever the OS would say.
	for _, pid := range []string{"0", "-1"} {
		out, _, code := runRCVerb(t, "rc-probe", pid)
		if code != 0 || out != "gone\n" {
			t.Fatalf("pid %s answered %q (exit %d), want gone", pid, out, code)
		}
	}
}

// A probe is always an answer on a numeric pid: "unknown" is one of the three,
// not a failure, so a caller never reads an exit status as a liveness verdict.
func TestRCProbeAlwaysAnswersANumericPid(t *testing.T) {
	t.Parallel()
	for _, pid := range []string{"1", "2147483647", "999999"} {
		out, errOut, code := runRCVerb(t, "rc-probe", pid)
		if code != 0 {
			t.Fatalf("pid %s exited %d, stderr %q", pid, code, errOut)
		}
		switch out {
		case "alive\n", "gone\n", "unknown\n":
		default:
			t.Fatalf("pid %s answered %q, want one of the three words", pid, out)
		}
	}
}

func TestRCProbeRefusesAWrongCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no pid", []string{"rc-probe"}},
		{"two pids", []string{"rc-probe", "1", "2"}},
		{"not a number", []string{"rc-probe", "nine"}},
		{"an empty pid", []string{"rc-probe", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut, code := runRCVerb(t, tc.args...)
			if code != 2 {
				t.Fatalf("exited %d, want 2", code)
			}
			if out != "" {
				t.Fatalf("a wrong call still answered %q", out)
			}
			if errOut == "" {
				t.Fatalf("a wrong call named no reason")
			}
		})
	}
}
