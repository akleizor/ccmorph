package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/cli/store"
)

func extraLauncher(t *testing.T) *launcher {
	t.Helper()
	l := testLauncher(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CCMORPH_STATE_DIR", l.dir)
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(l.dir, "lib"))
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "")
	t.Setenv("CCMORPH_PROFILE_LOCK_HELD", "")
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Cleanup(func() {
		if l.env.liveProfile != "" {
			store.ReleaseLive(l.profileDirs, l.env.liveProfile)
		}
	})
	return l
}

func extraWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func extraFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("read %s = %q, %v; want %q", path, got, err, want)
	}
}

func extraAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should not exist; stat error = %v", path, err)
	}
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
			pipeAddAnswers(t)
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
		{"eof", "", nil, false, 0, uiInputEnded},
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
	pipeAddAnswers(t, "2")
	theme := uiTheme{}
	rows := []string{"one\tFirst", "two\tSecond"}
	if id, rc, handled := theme.numberedKeys("Choose", rows, "labels", false); id != "" || rc != 0 || handled {
		t.Fatalf("raw picker accepted a pipe: %q, %d, %t", id, rc, handled)
	}
	out := captureStderr(t, func() {
		if id, rc := theme.numbered("Choose", rows, "labels"); id != "two" || rc != 0 {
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
			pipeAddAnswers(t, tc.answers...)
			var id string
			var rc int
			out := captureStderr(t, func() { id, rc = (uiTheme{}).numbered("Choose", tc.rows, "labels") })
			if id != tc.id || rc != tc.rc || !strings.Contains(out, tc.message) {
				t.Fatalf("numbered = %q, %d; output %q", id, rc, out)
			}
		})
	}
}

func TestAddSubExtraAccount(t *testing.T) {
	const email = "tester@example.invalid"
	for _, tc := range []struct {
		name, logout, login, status, message string
		rc                                   int
	}{
		{"missing-cli", "", "", "", "Install Claude Code", 1},
		{"logout-fails", "exit 9", ":", ":", "logout failed", 1},
		{"login-fails", ":", "exit 9", ":", "login failed", 1},
		{"status-fails", ":", ":", "exit 9", "could not read authentication status", 1},
		{"missing-email", ":", ":", "printf '{}'", "nothing was saved", 1},
		{"signed-in", ":", ":", `printf '%s' '{"email": "` + email + `"}'`, "Default profile: demo", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(l.dir, "inherited"))
			t.Setenv("CLAUDE_SECURESTORAGE_CONFIG_DIR", filepath.Join(l.dir, "secure"))
			t.Setenv("ANTHROPIC_BASE_URL", "ignored-by-account-sign-in")
			t.Setenv("TEST_EXPECT_CONFIG", filepath.Join(l.profileDirs, "demo"))
			l.env.backend = []string{"ANTHROPIC_BASE_URL"}
			if tc.logout != "" {
				extraWrite(t, filepath.Join(os.Getenv("PATH"), "claude"), `#!/bin/sh
[ "$1" = auth ] && [ "$CLAUDE_CONFIG_DIR" = "$TEST_EXPECT_CONFIG" ] &&
[ -z "${CLAUDE_SECURESTORAGE_CONFIG_DIR+x}${ANTHROPIC_BASE_URL+x}" ] || exit 97
case "$2" in
logout) `+tc.logout+` ;;
login) `+tc.login+` ;;
status) `+tc.status+` ;;
*) exit 98 ;;
esac
`, 0o700)
			}
			pipeAddAnswers(t, "1")
			stdout, stderr, rc := capturePrepareOutput(t, func() int { return l.adder().add([]string{"demo"}) })
			if rc != tc.rc || !strings.Contains(stdout+stderr, tc.message) {
				t.Fatalf("add = %d; stdout %q, stderr %q", rc, stdout, stderr)
			}
			if tc.rc == 0 {
				extraFile(t, l.conf("demo"), "type=sub\nemail="+email+"\n")
				extraFile(t, filepath.Join(l.dir, "active"), "demo\n")
			} else {
				extraAbsent(t, l.conf("demo"))
				extraAbsent(t, filepath.Join(l.profileDirs, "demo"))
				extraAbsent(t, filepath.Join(l.dir, "active"))
			}
		})
	}
}

func TestAddSubExtraSetEmail(t *testing.T) {
	const prefix = "# retain this comment\ntype=sub\nmodel=example\n"
	const email = "new@example.invalid"
	for _, tc := range []struct{ name, suffix string }{
		{"replace", "email=old@example.invalid\n"},
		{"append", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, l.conf("demo"), prefix+tc.suffix, 0o600)
			if err := l.adder().setEmail("demo", email); err != nil {
				t.Fatal(err)
			}
			extraFile(t, l.conf("demo"), prefix+"email="+email+"\n")
		})
	}
}

func TestAddSubExtraProvider(t *testing.T) {
	for _, tc := range []struct {
		name, action, message string
		rc                    int
	}{
		{"no-credential", ":", "no credential appeared", 1},
		{"credential-created", `printf '{}' > "$TEST_AUTH/cred.json"`, "Set a default model", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			auth := filepath.Join(l.dir, "auth", "demo")
			t.Setenv("TEST_AUTH", auth)
			extraWrite(t, filepath.Join(os.Getenv("PATH"), "cliproxyapi"), `#!/bin/sh
[ "$1" = -codex-login ] && [ "$2" = -config ] && [ -f "$3" ] || exit 97
`+tc.action+"\n", 0o700)
			out, errOut, rc := capturePrepareOutput(t, func() int { return l.adder().addProvider("demo", "codex") })
			if rc != tc.rc || !strings.Contains(out+errOut, tc.message) {
				t.Fatalf("add provider = %d; stdout %q, stderr %q", rc, out, errOut)
			}
			if tc.rc != 0 {
				extraAbsent(t, auth)
				extraAbsent(t, l.conf("demo"))
				return
			}
			extraFile(t, l.conf("demo"), "type=provider\nprovider=codex\n")
			info, err := os.Stat(filepath.Join(auth, "cred.json"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("credential mode = %o; want 600", info.Mode().Perm())
			}
		})
	}
}

func TestAddExtraRefusals(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		args                  []string
		conf, answer, message string
	}{
		{"no-name", nil, "", "", "usage:"},
		{"unknown-flag", []string{"--unknown"}, "", "", "invalid profile name '--unknown'"},
		{"bad-name", []string{"bad/name"}, "", "", "invalid profile name 'bad/name'"},
		{"existing-sub", []string{"demo"}, "type=sub\nemail=tester@example.invalid\n", "", "ccmorph login demo"},
		{"existing-api-key", []string{"demo"}, "type=apikey\napi_key=example\n", "", "ccmorph config demo"},
		{"existing-invalid", []string{"demo"}, "type=invalid\n", "", "already exists. To change it"},
		{"token-shape", []string{"demo"}, "", "2\nnot-a-token\n", "not a Claude token's shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			if tc.conf != "" {
				extraWrite(t, l.conf("demo"), tc.conf, 0o600)
			}
			pipeAddAnswers(t, tc.answer)
			out, errOut, rc := capturePrepareOutput(t, func() int { return l.adder().add(tc.args) })
			if rc != 1 || !strings.Contains(errOut, tc.message) {
				t.Fatalf("add = %d; stdout %q, stderr %q", rc, out, errOut)
			}
			if tc.conf == "" {
				extraAbsent(t, l.conf("demo"))
			} else {
				extraFile(t, l.conf("demo"), tc.conf)
			}
			extraAbsent(t, filepath.Join(l.dir, "active"))
		})
	}
}

func TestRmMvExtraRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, verb string
		args       []string
		message    string
	}{
		{"rm-missing", "rm", []string{"--", "missing"}, "no profile 'missing'"},
		{"rm-leftover-declined", "rm", []string{"--", "leftover"}, "nothing removed"},
		{"mv-missing", "mv", []string{"--", "missing", "new"}, "no profile 'missing'"},
		{"mv-invalid-target", "mv", []string{"--", "old", "bad/name"}, "invalid profile name 'bad/name'"},
		{"mv-case-only", "mv", []string{"old", "OLD"}, "cannot change only the case"},
		{"mv-existing-private-state", "mv", []string{"old", "leftover"}, "profile directory 'leftover' already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			extraWrite(t, l.conf("old"), "type=sub\n", 0o600)
			active := filepath.Join(l.dir, "active")
			extraWrite(t, active, "old\n", 0o600)
			leftover := filepath.Join(l.profileDirs, "leftover", "marker")
			extraWrite(t, leftover, "keep", 0o600)
			pipeAddAnswers(t, "n")
			verb := l.verbs().mv
			if tc.verb == "rm" {
				verb = l.verbs().rm
			}
			var rc int
			out := captureStderr(t, func() { rc = verb(tc.args) })
			if rc != 1 || !strings.Contains(out, tc.message) {
				t.Fatalf("%s = %d; stderr %q", tc.verb, rc, out)
			}
			extraFile(t, active, "old\n")
			extraFile(t, l.conf("old"), "type=sub\n")
			extraFile(t, leftover, "keep")
		})
	}
}

func TestRmMvExtraRenameActive(t *testing.T) {
	l := extraLauncher(t)
	const conf = "type=sub\nemail=tester@example.invalid\n"
	active := filepath.Join(l.dir, "active")
	extraWrite(t, active, "old\n", 0o600)
	extraWrite(t, l.conf("old"), conf, 0o600)
	extraWrite(t, filepath.Join(l.profileDirs, "old", "marker"), "profile state", 0o600)
	extraWrite(t, filepath.Join(l.dir, "auth", "old", "marker"), "auth state", 0o600)
	out, errOut, rc := capturePrepareOutput(t, func() int { return l.verbs().mv([]string{"--", "old", "new"}) })
	if rc != 0 || !strings.Contains(out, "old → new") || errOut != "" {
		t.Fatalf("mv = %d; stdout %q, stderr %q", rc, out, errOut)
	}
	extraFile(t, active, "new\n")
	extraFile(t, l.conf("new"), conf)
	extraFile(t, filepath.Join(l.profileDirs, "new", "marker"), "profile state")
	extraFile(t, filepath.Join(l.dir, "auth", "new", "marker"), "auth state")
	extraAbsent(t, l.conf("old"))
	extraAbsent(t, filepath.Join(l.profileDirs, "old"))
	extraAbsent(t, filepath.Join(l.dir, "auth", "old"))
}

func TestProfileVerbExtraSession(t *testing.T) {
	for _, tc := range []struct {
		name, profile, stdout, stderr string
		args                          []string
		rc                            int
	}{
		{"explicit", "named", "named\n", "", nil, 0},
		{"legacy-dir", "", "legacy\n", "", nil, 0},
		{"invalid", "bad/name", "", "not inside a ccmorph session", nil, 1},
		{"usage", "named", "", "usage: ccmorph profile", []string{"extra"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, filepath.Join(l.profileDirs, "legacy", "marker"), "", 0o600)
			t.Setenv("CCMORPH_PROFILE", tc.profile)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(l.profileDirs, "legacy"))
			out, errOut, rc := capturePrepareOutput(t, func() int { return l.verbs().profileVerb(tc.args) })
			if rc != tc.rc || out != tc.stdout || strings.TrimSpace(strings.TrimPrefix(errOut, "ccmorph: ")) != tc.stderr {
				t.Fatalf("profile = %d; stdout %q, stderr %q", rc, out, errOut)
			}
		})
	}
}

func TestPrepareExtraHook(t *testing.T) {
	for _, tc := range []struct {
		name, command, stderr string
		expired               bool
		rc                    int
	}{
		{"empty", "", "", false, 0},
		{"profile-env-and-output", `printf 'hook:%s:%s\n' "$CCMORPH_PROFILE" "$TEST_PREPARE_ENV"`, "hook:demo:inherited", false, 0},
		{"nonzero-exit", `: dont-print-hook-body; exit 7`, "failed: exit status 7", false, 1},
		{"deadline-expired", `printf 'must not run\n'`, "timed out after", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			pipeAddAnswers(t)
			t.Setenv("CCMORPH_PROFILE", "outer")
			t.Setenv("TEST_PREPARE_ENV", "inherited")
			if tc.expired {
				original := prepareContext
				t.Cleanup(func() { prepareContext = original })
				prepareContext = func(time.Duration) (context.Context, context.CancelCauseFunc) {
					ctx, cancel := context.WithCancelCause(context.Background())
					cancel(context.DeadlineExceeded)
					return ctx, cancel
				}
			}
			out, errOut, rc := capturePrepareOutput(t, func() int {
				if l.runner().prepare("demo", tc.command) {
					return 0
				}
				return 1
			})
			if rc != tc.rc || out != "" || !strings.Contains(errOut, tc.stderr) ||
				(tc.stderr == "" && errOut != "") || strings.Contains(errOut, "dont-print-hook-body") || strings.Contains(errOut, "must not run") {
				t.Fatalf("prepare = %d; stdout %q, stderr %q", rc, out, errOut)
			}
			if tc.expired && !strings.Contains(errOut, l.conf("demo")) {
				t.Fatalf("timeout omitted repair path: %q", errOut)
			}
		})
	}
}
