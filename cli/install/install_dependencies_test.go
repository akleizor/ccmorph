package install

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/ops"
)

func dependencyBin(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(base, "stub.log")
	t.Setenv("PATH", bin)
	t.Setenv("CCMORPH_TEST_STUB_LOG", logPath)
	return bin, logPath
}

func dependencyStubRan(logPath string) bool {
	_, err := os.Lstat(logPath)
	return err == nil
}

func newDependencyRun(stdin string, interactive *bool, stdout, stderr *bytes.Buffer) *installRun {
	return &installRun{
		stdin:               strings.NewReader(stdin),
		stdout:              stdout,
		stderr:              stderr,
		interactiveOverride: interactive,
	}
}

func TestInstallDependenciesMissingClaude(t *testing.T) {
	bin, logPath := dependencyBin(t)
	writeInstallStub(t, filepath.Join(bin, "brew"))
	var out, errOut bytes.Buffer
	r := newDependencyRun("y\n", installBool(true), &out, &errOut)
	if code := r.checkDependencies(); code != 1 {
		t.Fatalf("checkDependencies = %d, want 1", code)
	}
	want := "Missing required dependencies:\n" +
		"  - claude (Claude Code CLI)\n" +
		ops.ClaudeMissing + "\n" +
		"Install those first, then re-run.\n"
	if out.String() != want {
		t.Errorf("stdout = %q, want exact %q", out.String(), want)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q, want empty", errOut.String())
	}
	for _, forbidden := range []string{"npm", "curl", "apt-get", "brew install", "Install now?"} {
		if strings.Contains(out.String(), forbidden) {
			t.Errorf("missing-claude output contains %q:\n%s", forbidden, out.String())
		}
	}
	if dependencyStubRan(logPath) {
		t.Fatal("a package manager ran while claude was missing")
	}
}

func TestInstallDependenciesNonInteractiveOffers(t *testing.T) {
	t.Run("both non-tty buffers decline every offer", func(t *testing.T) {
		f := newInstallFixture(t)
		logPath := filepath.Join(f.base, "stub log")
		t.Setenv("CCMORPH_TEST_STUB_LOG", logPath)
		for _, name := range []string{"cliproxyapi", "fzf"} {
			if err := os.Remove(filepath.Join(f.helperBin, name)); err != nil {
				t.Fatal(err)
			}
		}
		writeInstallStub(t, filepath.Join(f.helperBin, "brew"))
		var out, errOut bytes.Buffer
		code := Main(f.args(), "0.0.0-test", strings.NewReader("y\n"), &out, &errOut)
		if code != 0 {
			t.Fatalf("InstallMain = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		for _, want := range []string{
			"  non-interactive — skipped. Run yourself: brew install cliproxyapi\n",
			"  non-interactive — skipped. Run yourself: brew install fzf\n",
			"Installed infrastructure to " + f.config + " and the ccmorph command to " + f.bin + "\n",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("stdout missing %q:\n%s", want, out.String())
			}
		}
		if dependencyStubRan(logPath) {
			t.Fatal("non-interactive offer executed brew")
		}
	})

	t.Run("either stream non-tty refuses interaction", func(t *testing.T) {
		stdin := strings.NewReader("y\n")
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		for _, tc := range []struct {
			name             string
			stdinTTY, errTTY bool
			wantInteractive  bool
		}{
			{"both ttys", true, true, true},
			{"stdin is not a tty", false, true, false},
			{"stderr is not a tty", true, false, false},
			{"neither is a tty", false, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := &installRun{
					stdin:  stdin,
					stdout: stdout,
					stderr: stderr,
					terminalCheck: func(v any) bool {
						if v == stdin {
							return tc.stdinTTY
						}
						if v == stderr {
							return tc.errTTY
						}
						return false
					},
				}
				if got := r.interactive(); got != tc.wantInteractive {
					t.Fatalf("interactive = %v, want %v", got, tc.wantInteractive)
				}
				if tc.stdinTTY && tc.errTTY {
					return
				}
				bin, logPath := dependencyBin(t)
				stub := filepath.Join(bin, "apt-get")
				writeInstallStub(t, stub)
				var offerOut, offerErr bytes.Buffer
				offerRun := &installRun{
					stdin:  stdin,
					stdout: &offerOut,
					stderr: stderr,
					terminalCheck: func(v any) bool {
						if v == stdin {
							return tc.stdinTTY
						}
						if v == stderr {
							return tc.errTTY
						}
						return false
					},
				}
				argv := []string{stub, "install", "-y", "fzf"}
				offerRun.stdin = strings.NewReader("y\n")
				if offerRun.offer(argv) {
					t.Fatal("offer succeeded despite a non-tty stream")
				}
				want := "  non-interactive — skipped. Run yourself: " + strings.Join(argv, " ") + "\n"
				if offerOut.String() != want {
					t.Errorf("offer stdout = %q, want %q", offerOut.String(), want)
				}
				if dependencyStubRan(logPath) {
					t.Fatal("non-interactive offer executed command")
				}
				_ = offerErr
			})
		}
	})

	t.Run("default production check rejects plain buffers", func(t *testing.T) {
		if installIsTerminal(&bytes.Buffer{}) {
			t.Fatal("installIsTerminal(bytes.Buffer) = true, want false")
		}
		if installIsTerminal(strings.NewReader("")) {
			t.Fatal("installIsTerminal(strings.Reader) = true, want false")
		}
		if installIsTerminal(nil) {
			t.Fatal("installIsTerminal(nil) = true, want false")
		}
		r := &installRun{stdin: &bytes.Buffer{}, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
		if r.interactive() {
			t.Fatal("both non-Fd buffers reported interactive")
		}
	})
}

func TestInstallDependenciesInteractiveAnswers(t *testing.T) {
	dir := t.TempDir()
	argvLog := filepath.Join(dir, "argv.log")
	t.Setenv("CCMORPH_TEST_ARGV_LOG", argvLog)
	script := filepath.Join(dir, "cmd with space")
	writeInstallFile(t, script, `#!/bin/sh
{
  printf '%s\n' "$#"
  for arg in "$@"; do printf '<%s>\n' "$arg"; done
} > "$CCMORPH_TEST_ARGV_LOG"
`, 0o755)
	argv := []string{script, "one two", "three"}
	joined := strings.Join(argv, " ")

	for _, answer := range []string{"y\n", "Y\n", "yes\n", "YES\n", "YeS\n", " y\n", "\tyes \t\n", "  Y  \n"} {
		t.Run("accept "+strings.TrimSuffix(answer, "\n"), func(t *testing.T) {
			_ = os.Remove(argvLog)
			var out, errOut bytes.Buffer
			r := newDependencyRun(answer, installBool(true), &out, &errOut)
			if !r.offer(argv) {
				t.Fatalf("offer(%q) = false, want accepted", answer)
			}
			if want := "Install now? " + joined + " [y/N] "; out.String() != want {
				t.Errorf("stdout = %q, want %q", out.String(), want)
			}
			if got, want := readInstallFile(t, argvLog), "2\n<one two>\n<three>\n"; got != want {
				t.Errorf("received argv = %q, want %q", got, want)
			}
		})
	}

	for _, answer := range []string{"", "\n", "   \n", "n\n", "N\n", "no\n", "maybe\n", "y n\n"} {
		t.Run("decline "+strings.ReplaceAll(answer, "\n", "\\n"), func(t *testing.T) {
			_ = os.Remove(argvLog)
			var out, errOut bytes.Buffer
			r := newDependencyRun(answer, installBool(true), &out, &errOut)
			if r.offer(argv) {
				t.Fatalf("offer(%q) = true, want declined", answer)
			}
			want := "Install now? " + joined + " [y/N] " +
				"  skipped. Run yourself when ready: " + joined + "\n"
			if out.String() != want {
				t.Errorf("stdout = %q, want %q", out.String(), want)
			}
			if _, err := os.Lstat(argvLog); !os.IsNotExist(err) {
				t.Errorf("declined offer ran the command (err=%v)", err)
			}
		})
	}

	t.Run("declined offers are non-fatal in dependency check", func(t *testing.T) {
		bin, logPath := dependencyBin(t)
		writeInstallStub(t, filepath.Join(bin, "claude"))
		writeInstallStub(t, filepath.Join(bin, "brew"))
		var out, errOut bytes.Buffer
		r := newDependencyRun("n\nno\n", installBool(true), &out, &errOut)
		if code := r.checkDependencies(); code != 0 {
			t.Fatalf("checkDependencies = %d, want 0", code)
		}
		for _, want := range []string{
			"  skipped. Run yourself when ready: brew install cliproxyapi\n",
			"  skipped. Run yourself when ready: brew install fzf\n",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("stdout missing %q:\n%s", want, out.String())
			}
		}
		if dependencyStubRan(logPath) {
			t.Fatal("declined offers executed brew")
		}
	})
}

func TestInstallDependenciesOfferFailureIsNonFatal(t *testing.T) {
	dir := t.TempDir()
	failLog := filepath.Join(dir, "fail.log")
	t.Setenv("CCMORPH_TEST_FAIL_LOG", failLog)
	script := filepath.Join(dir, "failing installer")
	writeInstallFile(t, script, "#!/bin/sh\nprintf 'called\\n' >> \"$CCMORPH_TEST_FAIL_LOG\"\nexit 7\n", 0o755)
	argv := []string{script, "arg with space", "x"}
	joined := strings.Join(argv, " ")

	var out, errOut bytes.Buffer
	r := newDependencyRun("y\n", installBool(true), &out, &errOut)
	if r.offer(argv) {
		t.Fatal("failing offer returned true")
	}
	want := "Install now? " + joined + " [y/N] " +
		"  '" + joined + "' failed — install it by hand, then re-run this installer.\n"
	if out.String() != want {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if got := readInstallFile(t, failLog); got != "called\n" {
		t.Errorf("command calls = %q, want one call, no retry", got)
	}

	t.Run("install succeeds after failed offers without retry", func(t *testing.T) {
		f := newInstallFixture(t)
		logPath := filepath.Join(f.base, "brew fail log")
		t.Setenv("CCMORPH_TEST_BREW_LOG", logPath)
		for _, name := range []string{"cliproxyapi", "fzf"} {
			if err := os.Remove(filepath.Join(f.helperBin, name)); err != nil {
				t.Fatal(err)
			}
		}
		writeInstallFile(t, filepath.Join(f.helperBin, "brew"),
			"#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CCMORPH_TEST_BREW_LOG\"\nexit 7\n", 0o755)
		var installOut, installErr bytes.Buffer
		code := installMainWith(f.args(), "0.0.0-test", strings.NewReader("y\ny\n"), &installOut, &installErr, installBool(true))
		if code != 0 {
			t.Fatalf("installMainWith = %d, want 0\nstdout:\n%s\nstderr:\n%s",
				code, installOut.String(), installErr.String())
		}
		for _, want := range []string{
			"  'brew install cliproxyapi' failed — install it by hand, then re-run this installer.\n",
			"  'brew install fzf' failed — install it by hand, then re-run this installer.\n",
			"Installed infrastructure to " + f.config,
		} {
			if !strings.Contains(installOut.String(), want) {
				t.Errorf("stdout missing %q:\n%s", want, installOut.String())
			}
		}
		if got := readInstallFile(t, logPath); got != "install cliproxyapi\ninstall fzf\n" {
			t.Errorf("brew calls = %q, want one per offered dependency with no retry", got)
		}
	})
}

func TestInstallDependenciesCliproxyapiNotesAndOffers(t *testing.T) {
	notes := "note: cliproxyapi not found.\n" +
		"  It is optional — needed only for browser or device-code sign-in\n" +
		"  through a provider bridge. API-key gateways work without it.\n"

	t.Run("brew offers brew install cliproxyapi", func(t *testing.T) {
		bin, logPath := dependencyBin(t)
		for _, tool := range []string{"claude", "fzf", "brew"} {
			writeInstallStub(t, filepath.Join(bin, tool))
		}
		var out, errOut bytes.Buffer
		r := newDependencyRun("", installBool(false), &out, &errOut)
		if code := r.checkDependencies(); code != 0 {
			t.Fatalf("checkDependencies = %d, want 0", code)
		}
		if got := adapter.ClipInstallStep(); got != "brew install cliproxyapi" {
			t.Fatalf("adapter.ClipInstallStep() = %q", got)
		}
		want := notes + "  non-interactive — skipped. Run yourself: brew install cliproxyapi\n"
		if out.String() != want {
			t.Errorf("stdout = %q, want %q", out.String(), want)
		}
		if strings.Contains(out.String(), "sudo") {
			t.Errorf("brew offer contains sudo:\n%s", out.String())
		}
		if dependencyStubRan(logPath) {
			t.Fatal("non-interactive cliproxyapi offer executed brew")
		}
	})

	t.Run("no brew prints project page and offers no manager command", func(t *testing.T) {
		bin, logPath := dependencyBin(t)
		for _, tool := range []string{"claude", "fzf", "apt-get", "dnf", "apk", "pacman", "zypper"} {
			writeInstallStub(t, filepath.Join(bin, tool))
		}
		var out, errOut bytes.Buffer
		r := newDependencyRun("", installBool(false), &out, &errOut)
		if code := r.checkDependencies(); code != 0 {
			t.Fatalf("checkDependencies = %d, want 0", code)
		}
		step := adapter.ClipInstallStep()
		if step != "brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)" {
			t.Fatalf("adapter.ClipInstallStep() = %q", step)
		}
		want := notes + "  No brew on PATH — " + step + "\n"
		if out.String() != want {
			t.Errorf("stdout = %q, want %q", out.String(), want)
		}
		for _, forbidden := range []string{"sudo apt-get", "sudo dnf", "sudo apk", "sudo pacman", "sudo zypper", "non-interactive"} {
			if strings.Contains(out.String(), forbidden) {
				t.Errorf("no-brew cliproxyapi output offered %q:\n%s", forbidden, out.String())
			}
		}
		if dependencyStubRan(logPath) {
			t.Fatal("package manager ran for cliproxyapi without brew")
		}
	})
}

func TestInstallDependenciesFzfPackageManagerOffers(t *testing.T) {
	notes := "note: fzf not found — interactive pickers will use numbered menus.\n" +
		"  Install fzf for searchable lists; explicit command-line values also work.\n"
	cases := []struct {
		manager string
		want    string
	}{
		{"brew", "brew install fzf"},
		{"apt-get", "sudo apt-get install -y fzf"},
		{"dnf", "sudo dnf install -y fzf"},
		{"apk", "sudo apk add fzf"},
		{"pacman", "sudo pacman -S fzf"},
		{"zypper", "sudo zypper install -y fzf"},
	}
	for _, tc := range cases {
		t.Run(tc.manager, func(t *testing.T) {
			bin, logPath := dependencyBin(t)
			for _, tool := range []string{"claude", "cliproxyapi", tc.manager} {
				writeInstallStub(t, filepath.Join(bin, tool))
			}
			var out, errOut bytes.Buffer
			r := newDependencyRun("", installBool(false), &out, &errOut)
			if code := r.checkDependencies(); code != 0 {
				t.Fatalf("checkDependencies = %d, want 0", code)
			}
			if got := ops.FzfInstallStep(); got != tc.want {
				t.Fatalf("ops.FzfInstallStep() = %q, want %q", got, tc.want)
			}
			want := notes + "  non-interactive — skipped. Run yourself: " + tc.want + "\n"
			if out.String() != want {
				t.Errorf("stdout = %q, want %q", out.String(), want)
			}
			if dependencyStubRan(logPath) {
				t.Fatalf("non-interactive fzf offer executed %s", tc.manager)
			}
		})
	}

	t.Run("no package manager suppresses URL", func(t *testing.T) {
		bin, logPath := dependencyBin(t)
		for _, tool := range []string{"claude", "cliproxyapi"} {
			writeInstallStub(t, filepath.Join(bin, tool))
		}
		var out, errOut bytes.Buffer
		r := newDependencyRun("", installBool(false), &out, &errOut)
		if code := r.checkDependencies(); code != 0 {
			t.Fatalf("checkDependencies = %d, want 0", code)
		}
		if got := ops.FzfInstallStep(); got != "https://github.com/junegunn/fzf" {
			t.Fatalf("ops.FzfInstallStep() = %q, want project page", got)
		}
		if out.String() != notes {
			t.Errorf("stdout = %q, want only the two fzf notes %q", out.String(), notes)
		}
		for _, forbidden := range []string{"Run yourself", "github.com/junegunn/fzf", "sudo ", "brew install"} {
			if strings.Contains(out.String(), forbidden) {
				t.Errorf("no-manager output contains %q:\n%s", forbidden, out.String())
			}
		}
		if dependencyStubRan(logPath) {
			t.Fatal("a command ran with no package manager")
		}
	})

	t.Run("package command filter", func(t *testing.T) {
		if got := installPackageCommand("https://github.com/junegunn/fzf"); got != nil {
			t.Errorf("https URL step = %#v, want nil", got)
		}
		if got := installPackageCommand("http://example.test/x"); got != nil {
			t.Errorf("http URL step = %#v, want nil", got)
		}
		if got := installPackageCommand(""); got != nil {
			t.Errorf("empty step = %#v, want nil", got)
		}
		if got, want := installPackageCommand("sudo apt-get install -y fzf"), []string{"sudo", "apt-get", "install", "-y", "fzf"}; !reflect.DeepEqual(got, want) {
			t.Errorf("package step = %#v, want %#v", got, want)
		}
		if got, want := installPackageCommand("brew install cliproxyapi"), []string{"brew", "install", "cliproxyapi"}; !reflect.DeepEqual(got, want) {
			t.Errorf("brew step = %#v, want %#v", got, want)
		}
	})
}

func TestInstallDependenciesPresentToolsAreSilent(t *testing.T) {
	bin, logPath := dependencyBin(t)
	for _, tool := range []string{"claude", "cliproxyapi", "fzf", "brew", "apt-get"} {
		writeInstallStub(t, filepath.Join(bin, tool))
	}
	var out, errOut bytes.Buffer
	r := newDependencyRun("y\n", installBool(true), &out, &errOut)
	if code := r.checkDependencies(); code != 0 {
		t.Fatalf("checkDependencies = %d, want 0", code)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty when all dependencies are present", out.String())
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q, want empty", errOut.String())
	}
	if dependencyStubRan(logPath) {
		t.Fatal("a command ran when all dependencies were present")
	}
}
