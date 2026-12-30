package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/cli/store"
)

func extraLauncher(t *testing.T) *launcher {
	t.Helper()
	l, home := testLauncher(t), t.TempDir()
	for k, v := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "CCMORPH_STATE_DIR": l.dir, "CCMORPH_LIB_DIR": filepath.Join(l.dir, "lib"), "CCMORPH_CONTEXT_LOCKED": "", "CCMORPH_PROFILE_LOCK_HELD": "", "TMPDIR": t.TempDir(), "PATH": t.TempDir()} {
		t.Setenv(k, v)
	}
	t.Cleanup(func() {
		for _, n := range l.runtimeEnv().profiles.confNames() {
			store.ReleaseLive(l.profileDirs, n)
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
		t.Fatalf("read %s = %q (%v), want %q", path, got, err, want)
	}
}

func extraAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should not exist (%v)", path, err)
	}
}

func TestAddSubExtraAccount(t *testing.T) {
	const email = "tester@example.invalid"
	for _, tc := range []struct {
		name, logout, login, status, msg string
		rc                               int
	}{
		{"missing-cli", "", "", "", "Install Claude Code", 1}, {"logout-fails", "exit 9", ":", ":", "logout failed", 1},
		{"login-fails", ":", "exit 9", ":", "login failed", 1}, {"status-fails", ":", ":", "exit 9", "could not read authentication status", 1},
		{"missing-email", ":", ":", "printf '{}'", "nothing was saved", 1}, {"signed-in", ":", ":", `printf '%s' '{"email": "` + email + `"}'`, "Default profile: demo", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			for k, v := range map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(l.dir, "inherited"), "CLAUDE_SECURESTORAGE_CONFIG_DIR": filepath.Join(l.dir, "secure"), "ANTHROPIC_BASE_URL": "ignored", "TEST_EXPECT_CONFIG": filepath.Join(l.profileDirs, "demo")} {
				t.Setenv(k, v)
			}
			l.env.backend = []string{"ANTHROPIC_BASE_URL"}
			if tc.logout != "" {
				extraWrite(t, filepath.Join(os.Getenv("PATH"), "claude"), "#!/bin/sh\n[ \"$1\" = auth ] && [ \"$CLAUDE_CONFIG_DIR\" = \"$TEST_EXPECT_CONFIG\" ] && [ -z \"${CLAUDE_SECURESTORAGE_CONFIG_DIR+x}${ANTHROPIC_BASE_URL+x}\" ] || exit 97\ncase \"$2\" in logout) "+tc.logout+" ;; login) "+tc.login+" ;; status) "+tc.status+" ;; *) exit 98 ;; esac\n", 0o700)
			}
			pipeAddAnswers(t, "1")
			if out, errOut, rc := capturePrepareOutput(t, func() int { return l.adder().add([]string{"demo"}) }); rc != tc.rc || !strings.Contains(out+errOut, tc.msg) {
				t.Fatalf("add=%d out=%q err=%q", rc, out, errOut)
			}
			if tc.rc == 0 {
				extraFile(t, l.conf("demo"), "type=sub\nemail="+email+"\n")
				extraFile(t, filepath.Join(l.dir, "active"), "demo\n")
			} else {
				for _, p := range []string{l.conf("demo"), filepath.Join(l.profileDirs, "demo"), filepath.Join(l.dir, "active")} {
					extraAbsent(t, p)
				}
			}
		})
	}
}

func TestAddSubExtraSetEmailAndProvider(t *testing.T) {
	const prefix, email = "# retain this comment\ntype=sub\nmodel=example\n", "new@example.invalid"
	for _, tc := range []struct{ name, suf string }{{"replace", "email=old@example.invalid\n"}, {"append", ""}} {
		t.Run("email-"+tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, l.conf("demo"), prefix+tc.suf, 0o600)
			if err := l.adder().setEmail("demo", email); err != nil {
				t.Fatal(err)
			}
			extraFile(t, l.conf("demo"), prefix+"email="+email+"\n")
		})
	}
	for _, tc := range []struct {
		name, action, msg string
		rc                int
	}{{"no-cred", ":", "no credential appeared", 1}, {"cred-ok", `printf '{}' > "$TEST_AUTH/cred.json"`, "Set a default model", 0}} {
		t.Run("provider-"+tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			auth := filepath.Join(l.dir, "auth", "demo")
			t.Setenv("TEST_AUTH", auth)
			extraWrite(t, filepath.Join(os.Getenv("PATH"), "cliproxyapi"), "#!/bin/sh\n[ \"$1\" = -codex-login ] && [ \"$2\" = -config ] && [ -f \"$3\" ] || exit 97\n"+tc.action+"\n", 0o700)
			if out, errOut, rc := capturePrepareOutput(t, func() int { return l.adder().addProvider("demo", "codex") }); rc != tc.rc || !strings.Contains(out+errOut, tc.msg) {
				t.Fatalf("addProvider=%d out=%q err=%q", rc, out, errOut)
			}
			if tc.rc != 0 {
				extraAbsent(t, auth)
				extraAbsent(t, l.conf("demo"))
				return
			}
			extraFile(t, l.conf("demo"), "type=provider\nprovider=codex\n")
			if info, err := os.Stat(filepath.Join(auth, "cred.json")); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("cred err=%v mode=%o", err, info.Mode().Perm())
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
		{"no-name", nil, "", "", "usage:"}, {"unknown-flag", []string{"--unknown"}, "", "", "invalid profile name '--unknown'"},
		{"bad-name", []string{"bad/name"}, "", "", "invalid profile name 'bad/name'"}, {"existing-sub", []string{"demo"}, "type=sub\nemail=tester@example.invalid\n", "", "ccmorph login demo"},
		{"existing-api-key", []string{"demo"}, "type=apikey\napi_key=example\n", "", "ccmorph config demo"}, {"existing-invalid", []string{"demo"}, "type=invalid\n", "", "already exists. To change it"},
		{"token-shape", []string{"demo"}, "", "2\nnot-a-token\n", "not a Claude token's shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			if tc.conf != "" {
				extraWrite(t, l.conf("demo"), tc.conf, 0o600)
			}
			pipeAddAnswers(t, tc.answer)
			if out, errOut, rc := capturePrepareOutput(t, func() int { return l.adder().add(tc.args) }); rc != 1 || !strings.Contains(errOut, tc.message) {
				t.Fatalf("add=%d out=%q err=%q", rc, out, errOut)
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

func TestRmMvExtraRefusalsAndRename(t *testing.T) {
	for _, tc := range []struct {
		name, verb string
		args       []string
		msg        string
	}{
		{"rm-missing", "rm", []string{"--", "missing"}, "no profile 'missing'"}, {"rm-leftover", "rm", []string{"--", "leftover"}, "nothing removed"},
		{"mv-missing", "mv", []string{"--", "missing", "new"}, "no profile 'missing'"}, {"mv-bad-target", "mv", []string{"--", "old", "bad/name"}, "invalid profile name 'bad/name'"},
		{"mv-case-only", "mv", []string{"old", "OLD"}, "cannot change only the case"}, {"mv-leftover", "mv", []string{"old", "leftover"}, "profile directory 'leftover' already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := extraLauncher(t)
			active, leftover := filepath.Join(l.dir, "active"), filepath.Join(l.profileDirs, "leftover", "marker")
			extraWrite(t, l.conf("old"), "type=sub\n", 0o600)
			extraWrite(t, active, "old\n", 0o600)
			extraWrite(t, leftover, "keep", 0o600)
			pipeAddAnswers(t, "n")
			verb := l.verbs().mv
			if tc.verb == "rm" {
				verb = l.verbs().rm
			}
			var rc int
			if out := captureStderr(t, func() { rc = verb(tc.args) }); rc != 1 || !strings.Contains(out, tc.msg) {
				t.Fatalf("%s=%d err=%q", tc.verb, rc, out)
			}
			extraFile(t, active, "old\n")
			extraFile(t, l.conf("old"), "type=sub\n")
			extraFile(t, leftover, "keep")
		})
	}
	t.Run("rename-active", func(t *testing.T) {
		l, conf := extraLauncher(t), "type=sub\nemail=tester@example.invalid\n"
		active := filepath.Join(l.dir, "active")
		for p, b := range map[string]string{active: "old\n", l.conf("old"): conf, filepath.Join(l.profileDirs, "old", "marker"): "p", filepath.Join(l.dir, "auth", "old", "marker"): "a"} {
			extraWrite(t, p, b, 0o600)
		}
		if out, errOut, rc := capturePrepareOutput(t, func() int { return l.verbs().mv([]string{"--", "old", "new"}) }); rc != 0 || !strings.Contains(out, "old → new") || errOut != "" {
			t.Fatalf("mv=%d out=%q err=%q", rc, out, errOut)
		}
		for p, want := range map[string]string{active: "new\n", l.conf("new"): conf, filepath.Join(l.profileDirs, "new", "marker"): "p", filepath.Join(l.dir, "auth", "new", "marker"): "a"} {
			extraFile(t, p, want)
		}
		for _, p := range []string{l.conf("old"), filepath.Join(l.profileDirs, "old"), filepath.Join(l.dir, "auth", "old")} {
			extraAbsent(t, p)
		}
	})
}

func TestProfileVerbExtraSession(t *testing.T) {
	for _, tc := range []struct {
		name, profile, stdout, stderr string
		args                          []string
		rc                            int
	}{
		{"explicit", "named", "named\n", "", nil, 0}, {"legacy-dir", "", "legacy\n", "", nil, 0},
		{"invalid", "bad/name", "", "not inside a ccmorph session", nil, 1}, {"usage", "named", "", "usage: ccmorph profile", []string{"extra"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, filepath.Join(l.profileDirs, "legacy", "marker"), "", 0o600)
			t.Setenv("CCMORPH_PROFILE", tc.profile)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(l.profileDirs, "legacy"))
			if out, errOut, rc := capturePrepareOutput(t, func() int { return l.verbs().profileVerb(tc.args) }); rc != tc.rc || out != tc.stdout || strings.TrimSpace(strings.TrimPrefix(errOut, "ccmorph: ")) != tc.stderr {
				t.Fatalf("profile=%d out=%q err=%q", rc, out, errOut)
			}
		})
	}
}
