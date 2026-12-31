package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

func writeInstallStub(t *testing.T, path, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho 'ccmorph " + version + "'\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeClaudeStub(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func doctorEnvironmentState(t *testing.T) (state, profiles string, l *launcher) {
	t.Helper()
	state = t.TempDir()
	profiles = filepath.Join(t.TempDir(), "profiles")
	if err := os.WriteFile(filepath.Join(state, "active"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l = &launcher{dir: state, profileDirs: profiles, version: Version}
	return state, profiles, l
}

func TestDoctorPassesCleanSingleInstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HOMEBREW_PREFIX", "")
	t.Setenv("SHELL", "")
	bin := t.TempDir()
	writeInstallStub(t, filepath.Join(bin, "ccmorph"), "0.6.80")
	writeClaudeStub(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	_, _, l := doctorEnvironmentState(t)

	out, rc := doctorOutput(t, l, "")
	if rc != 0 {
		t.Fatalf("clean single install must pass, rc=%d:\n%s", rc, out)
	}
	if strings.Contains(out, "WARN PATH:") || strings.Contains(out, "shadowing") || strings.Contains(out, "rm -- ") {
		t.Fatalf("clean single install must not warn about install paths:\n%s", out)
	}
	if !strings.Contains(out, "OK PATH: ccmorph is on PATH ("+bin+")") {
		t.Fatalf("clean single install must keep the PATH row:\n%s", out)
	}
}

func TestDoctorWarnsOnShadowedStaleBinaryAgainstNewerHomebrew(t *testing.T) {
	for _, tc := range []struct {
		name       string
		brewOnPath bool
	}{
		{"homebrew and stale standalone both on PATH", true},
		{"homebrew binary off PATH", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SHELL", "")
			prefix := t.TempDir()
			t.Setenv("HOMEBREW_PREFIX", prefix)
			home := os.Getenv("HOME")
			legacy := filepath.Join(home, ".local", "bin", "ccmorph")
			brew := filepath.Join(prefix, "bin", "ccmorph")
			writeInstallStub(t, legacy, "0.6.55")
			writeInstallStub(t, brew, "0.6.80")
			claudeDir := t.TempDir()
			writeClaudeStub(t, claudeDir)
			pathEntries := []string{filepath.Dir(legacy), claudeDir}
			if tc.brewOnPath {
				pathEntries = append(pathEntries, filepath.Dir(brew))
			}
			pathEntries = append(pathEntries, "/usr/bin", "/bin")
			t.Setenv("PATH", strings.Join(pathEntries, ":"))
			_, _, l := doctorEnvironmentState(t)

			out, rc := doctorOutput(t, l, "")
			if rc != 0 {
				t.Fatalf("a stale shadowing binary is a warning, not a failed verdict, rc=%d:\n%s", rc, out)
			}
			for _, want := range []string{
				"WARN PATH:",
				legacy,
				brew,
				"0.6.55",
				"0.6.80",
				"rm -- " + paths.ShellQuote(legacy),
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("doctor did not report %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "FAIL PATH:") {
				t.Fatalf("the install-path notice must not be a failure:\n%s", out)
			}
		})
	}

	t.Run("profile report", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("SHELL", "")
		prefix := t.TempDir()
		t.Setenv("HOMEBREW_PREFIX", prefix)
		home := os.Getenv("HOME")
		legacy := filepath.Join(home, ".local", "bin", "ccmorph")
		brew := filepath.Join(prefix, "bin", "ccmorph")
		writeInstallStub(t, legacy, "0.6.55")
		writeInstallStub(t, brew, "0.6.80")
		claudeDir := t.TempDir()
		writeClaudeStub(t, claudeDir)
		t.Setenv("PATH", strings.Join([]string{filepath.Dir(legacy), claudeDir, filepath.Dir(brew), "/usr/bin", "/bin"}, ":"))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"data":[{"id":"m1","supported_endpoints":["/v1/messages"]}]}`)
		}))
		t.Cleanup(srv.Close)
		state := t.TempDir()
		conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=k\nmodel=m1\n"
		if err := os.WriteFile(filepath.Join(state, "demo.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles"), version: Version}
		out, rc := doctorOutput(t, l, "demo")
		if rc != 0 {
			t.Fatalf("profile doctor must keep its verdict for a stale shadowing binary, rc=%d:\n%s", rc, out)
		}
		for _, want := range []string{
			"WARN PATH:",
			legacy,
			brew,
			"rm -- " + paths.ShellQuote(legacy),
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("profile doctor did not report %q:\n%s", want, out)
			}
		}
	})

	t.Run("no default refusal", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("SHELL", "")
		prefix := t.TempDir()
		t.Setenv("HOMEBREW_PREFIX", prefix)
		home := os.Getenv("HOME")
		legacy := filepath.Join(home, ".local", "bin", "ccmorph")
		brew := filepath.Join(prefix, "bin", "ccmorph")
		writeInstallStub(t, legacy, "0.6.55")
		writeInstallStub(t, brew, "0.6.80")
		claudeDir := t.TempDir()
		writeClaudeStub(t, claudeDir)
		t.Setenv("PATH", strings.Join([]string{filepath.Dir(legacy), claudeDir, filepath.Dir(brew), "/usr/bin", "/bin"}, ":"))
		state := t.TempDir()
		if err := os.WriteFile(filepath.Join(state, "demo.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles"), version: Version}
		out, rc := doctorOutput(t, l, "")
		if rc != 1 {
			t.Fatalf("no-default refusal must keep exit 1, got %d:\n%s", rc, out)
		}
		for _, want := range []string{
			"FAIL profile: no profile selected",
			"WARN PATH:",
			legacy,
			brew,
			"rm -- " + paths.ShellQuote(legacy),
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("no-default refusal did not report %q:\n%s", want, out)
			}
		}
	})
}

func TestDoctorWarnsOnMultipleCcmorphBinariesOnPath(t *testing.T) {
	for _, tc := range []struct {
		name         string
		firstVersion string
		lastVersion  string
		remove       string
	}{
		{"older copy shadows newer copy", "0.6.55", "0.6.80", "first"},
		{"equal versions still report the duplicate", "0.6.80", "0.6.80", "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SHELL", "")
			t.Setenv("HOMEBREW_PREFIX", "")
			claudeDir := t.TempDir()
			writeClaudeStub(t, claudeDir)
			firstDir, secondDir := t.TempDir(), t.TempDir()
			first := filepath.Join(firstDir, "ccmorph")
			second := filepath.Join(secondDir, "ccmorph")
			writeInstallStub(t, first, tc.firstVersion)
			writeInstallStub(t, second, tc.lastVersion)
			t.Setenv("PATH", strings.Join([]string{firstDir, secondDir, claudeDir, "/usr/bin", "/bin"}, ":"))
			_, _, l := doctorEnvironmentState(t)

			out, rc := doctorOutput(t, l, "")
			if rc != 0 {
				t.Fatalf("multiple ccmorph binaries are a warning, not a failed verdict, rc=%d:\n%s", rc, out)
			}
			remove := first
			if tc.remove == "second" {
				remove = second
			}
			for _, want := range []string{
				"WARN PATH:",
				first,
				second,
				tc.firstVersion,
				tc.lastVersion,
				"rm -- " + paths.ShellQuote(remove),
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("doctor did not report %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestRunWarnsOnShadowedStaleBinaryWithoutBlockingLaunch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", "0")
	prefix := t.TempDir()
	t.Setenv("HOMEBREW_PREFIX", prefix)
	home := os.Getenv("HOME")
	legacy := filepath.Join(home, ".local", "bin", "ccmorph")
	brew := filepath.Join(prefix, "bin", "ccmorph")
	writeInstallStub(t, legacy, "0.6.55")
	writeInstallStub(t, brew, "0.6.80")
	t.Setenv("PATH", strings.Join([]string{filepath.Dir(legacy), filepath.Dir(brew), "/usr/bin", "/bin"}, ":"))

	state, profiles := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(profiles, "gw2337"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "gw2337.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(libexec, "calls.log")
	script := "#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> " + paths.ShellSingleQuote(log) + "\n" +
		fakeDaemonExec(t, state) +
		"if [ \"$1\" = --internal ] && [ \"$2\" = adapter ]; then\n" +
		"  echo \"ccmorph: 'gw2337': adapter exited before readiness; session not started.\" >&2\n" +
		"  exit 1\nfi\nexit 0\n"
	if err := os.WriteFile(coreBin(libexec), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	_, rc := l.controller().launch("gw2337", false, false, []string{"--help"})
	w.Close()
	os.Stderr = saved
	outB, _ := io.ReadAll(r)
	out := string(outB)

	if rc != 0 {
		t.Fatalf("the install mismatch must not block launch, rc=%d:\n%s", rc, out)
	}
	for _, want := range []string{
		"ccmorph: warning:",
		legacy,
		brew,
		"0.6.55",
		"0.6.80",
		"rm -- " + paths.ShellQuote(legacy),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("launch did not warn about %q:\n%s", want, out)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "--\n--help\n.") {
		t.Fatalf("launch did not continue past the warning to pass arguments:\n%s", calls)
	}
}

func TestCcmorphInstallWarnings(t *testing.T) {
	t.Run("clean single install does not ask its version", func(t *testing.T) {
		t.Setenv("HOMEBREW_PREFIX", "")
		bin := t.TempDir()
		marker := filepath.Join(t.TempDir(), "ran")
		stub := filepath.Join(bin, "ccmorph")
		body := "#!/bin/sh\necho ran > " + paths.ShellSingleQuote(marker) + "\necho 'ccmorph 0.6.80'\n"
		if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		if got := ccmorphInstallWarnings(); len(got) != 0 {
			t.Fatalf("clean single install warned: %q", got)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("clean single install ran the binary --version, stat err=%v", err)
		}
	})

	t.Run("same executable through symlinked PATH dirs is one install", func(t *testing.T) {
		t.Setenv("HOMEBREW_PREFIX", "")
		firstDir, secondDir := t.TempDir(), t.TempDir()
		writeInstallStub(t, filepath.Join(firstDir, "ccmorph"), "0.6.80")
		if err := os.Symlink(filepath.Join(firstDir, "ccmorph"), filepath.Join(secondDir, "ccmorph")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", firstDir+":"+secondDir)
		if got := ccmorphInstallWarnings(); len(got) != 0 {
			t.Fatalf("one executable through two PATH entries warned: %q", got)
		}
	})

	t.Run("multiple PATH copies warn and name the duplicate to remove", func(t *testing.T) {
		t.Setenv("HOMEBREW_PREFIX", "")
		firstDir, secondDir := t.TempDir(), t.TempDir()
		first, second := filepath.Join(firstDir, "ccmorph"), filepath.Join(secondDir, "ccmorph")
		writeInstallStub(t, first, "0.6.80")
		writeInstallStub(t, second, "0.6.80")
		t.Setenv("PATH", firstDir+":"+secondDir)
		got := ccmorphInstallWarnings()
		if len(got) != 1 {
			t.Fatalf("want one multiple-path warning, got %q", got)
		}
		for _, want := range []string{first, second, "rm -- " + paths.ShellQuote(second)} {
			if !strings.Contains(got[0], want) {
				t.Fatalf("warning did not name %q: %s", want, got[0])
			}
		}
	})

	t.Run("cleanup command quotes a path with spaces", func(t *testing.T) {
		t.Setenv("HOMEBREW_PREFIX", "")
		firstDir := filepath.Join(t.TempDir(), "with space")
		secondDir := t.TempDir()
		first, second := filepath.Join(firstDir, "ccmorph"), filepath.Join(secondDir, "ccmorph")
		writeInstallStub(t, first, "0.6.55")
		writeInstallStub(t, second, "0.6.80")
		t.Setenv("PATH", firstDir+":"+secondDir)
		got := ccmorphInstallWarnings()
		if len(got) != 1 {
			t.Fatalf("want one stale warning, got %q", got)
		}
		want := "rm -- " + paths.ShellQuote(first)
		if !strings.Contains(got[0], want) {
			t.Fatalf("cleanup command did not quote the shadowing path: want %q in %s", want, got[0])
		}
	})

	t.Run("homebrew without ccmorph on PATH does not warn", func(t *testing.T) {
		prefix := t.TempDir()
		writeInstallStub(t, filepath.Join(prefix, "bin", "ccmorph"), "0.6.80")
		t.Setenv("HOMEBREW_PREFIX", prefix)
		t.Setenv("PATH", t.TempDir())
		if got := ccmorphInstallWarnings(); len(got) != 0 {
			t.Fatalf("no ccmorph on PATH must not warn: %q", got)
		}
	})

	t.Run("an older Homebrew copy does not make a newer active copy stale", func(t *testing.T) {
		prefix := t.TempDir()
		writeInstallStub(t, filepath.Join(prefix, "bin", "ccmorph"), "0.6.55")
		t.Setenv("HOMEBREW_PREFIX", prefix)
		bin := t.TempDir()
		writeInstallStub(t, filepath.Join(bin, "ccmorph"), "0.6.80")
		t.Setenv("PATH", bin)
		if got := ccmorphInstallWarnings(); len(got) != 0 {
			t.Fatalf("older Homebrew copy warned: %q", got)
		}
	})
}

func TestInstallVersionNewer(t *testing.T) {
	for _, tc := range []struct {
		candidate, baseline string
		want                bool
	}{
		{"0.6.80", "0.6.55", true},
		{"0.6.55", "0.6.80", false},
		{"0.6.80", "0.6.80", false},
		{"1.0.0", "0.9.9", true},
		{"v0.7.0", "0.6.99", true},
		{"0.6.80-rc1", "0.6.55", true},
		{"", "0.6.55", false},
		{"0.6.80", "", false},
		{"not-a-version", "0.6.55", false},
	} {
		if got := installVersionNewer(tc.candidate, tc.baseline); got != tc.want {
			t.Errorf("installVersionNewer(%q, %q) = %v, want %v", tc.candidate, tc.baseline, got, tc.want)
		}
	}
}

func TestInstallMismatchWarnsOncePerLaunch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prefix := t.TempDir()
	t.Setenv("HOMEBREW_PREFIX", prefix)
	home := os.Getenv("HOME")
	legacy := filepath.Join(home, ".local", "bin", "ccmorph")
	brew := filepath.Join(prefix, "bin", "ccmorph")
	writeInstallStub(t, legacy, "0.6.55")
	writeInstallStub(t, brew, "0.6.80")
	t.Setenv("PATH", filepath.Dir(legacy)+":"+filepath.Dir(brew))
	env := &runtimeEnv{}
	_, stderr, _ := capturePrepareOutput(t, func() int {
		env.noteInstallMismatch()
		env.noteInstallMismatch()
		return 0
	})
	if got := strings.Count(stderr, "ccmorph: warning:"); got != 1 {
		t.Fatalf("one launch must warn once, got %d warnings:\n%s", got, stderr)
	}
}
