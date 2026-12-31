package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

func TestMain(m *testing.M) {
	// Re-executed race binaries need not sleep before exiting.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
	// The architecture checks invoke Go; keep the toolchain's HOME-relative
	// answers — module and build caches, proxy, flags, config — outside the
	// scratch home. A fresh HOME would otherwise resolve an empty GOCACHE and
	// cold-rebuild every dependency for each cross-platform guard scan (105 s
	// on CI, seconds with the restored cache); cli's TestMain pins the same
	// keys for the same reason.
	goEnvKeys := []string{"GOMODCACHE", "GOCACHE", "GOPATH", "GOPROXY", "GOFLAGS", "GOENV"}
	out, err := exec.Command("go", append([]string{"env"}, goEnvKeys...)...).Output()
	if err != nil {
		panic(err)
	}
	values := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(values) != len(goEnvKeys) {
		panic(fmt.Sprintf("go env: expected %d answers, got %d", len(goEnvKeys), len(values)))
	}
	for i, key := range goEnvKeys {
		os.Setenv(key, strings.TrimSuffix(values[i], "\r"))
	}
	home, err := os.MkdirTemp("", "ccmorph-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	rc := m.Run()
	os.RemoveAll(home)
	os.Exit(rc)
}

func isolateCoreEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("CCMORPH_DOCTOR_READONLY", "1")
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(t.TempDir(), "lib"))
	for _, key := range []string{"DIR", "LIB_DIR", "LIBEXEC_DIR", "PROFILE_DIRS", "CONTEXT_POLICY", "LOG", "NOTICE", "VERSION", "LAUNCHER_PID"} {
		t.Setenv("_CCMORPH_"+key, "")
	}
}

func TestDispatchMain(t *testing.T) {
	isolateCoreEnvironment(t)
	for _, tc := range []struct {
		name     string
		argv     []string
		wantArgs []string
		code     int
		errw     string
	}{
		{name: "public cli", argv: []string{"/bin/ccmorph", "--version"}, wantArgs: []string{"--version"}, code: 11},
		{name: "public cli no args", argv: []string{"/bin/ccmorph"}, wantArgs: nil, code: 11},
		{name: "empty argv", argv: nil, wantArgs: nil, code: 11},
		{name: "alternate argv0 public cli", argv: []string{"ccmorph-test", "--version"}, wantArgs: []string{"--version"}, code: 11},
		{name: "rc link", argv: []string{"/bin/ccmorph-rc", "rc-arg"}, wantArgs: []string{"rc-arg"}, code: 12},
		{name: "hosts link", argv: []string{"/bin/ccmorph-rc-hosts", "hosts-arg"}, wantArgs: []string{"hosts-arg"}, code: 13},
		{name: "internal subcommand", argv: []string{"/bin/ccmorph", "--internal", "z", "z-arg"}, wantArgs: []string{"z-arg"}, code: 14},
		{name: "internal no verb", argv: []string{"/bin/ccmorph", "--internal"}, code: 2, errw: "usage: ccmorph --internal rc|rc-hosts|z ...\n"},
		{name: "internal unknown", argv: []string{"/bin/ccmorph", "--internal", "oops"}, code: 2, errw: "ccmorph --internal: unknown command \"oops\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errw bytes.Buffer
			check := func(code int) func([]string) int {
				return func(args []string) int {
					if !slices.Equal(args, tc.wantArgs) {
						t.Errorf("handler args = %q, want %q", args, tc.wantArgs)
					}
					return code
				}
			}
			cmds := map[string]func([]string) int{
				"rc": check(12), "rc-hosts": check(13), "z": check(14),
			}
			entry := func(args []string, w io.Writer) int {
				if w != &errw {
					t.Error("public cli did not pass the error writer to entry")
				}
				return check(11)(args)
			}
			if got := dispatchMain(tc.argv, &errw, cmds, entry); got != tc.code || errw.String() != tc.errw {
				t.Errorf("dispatchMain(%q) = (%d, %q), want (%d, %q)", tc.argv, got, &errw, tc.code, tc.errw)
			}
		})
	}
}

func TestDispatchMainRecoversNoHome(t *testing.T) {
	var errw bytes.Buffer
	noHome := fmt.Errorf("profile root: %w", paths.ErrNoHome)
	entry := func([]string, io.Writer) int { panic(noHome) }
	if got := dispatchMain([]string{"ccmorph"}, &errw, nil, entry); got != 1 || errw.String() != noHome.Error()+"\n" {
		t.Errorf("dispatch after missing home = (%d, %q), want (1, %q)", got, &errw, noHome.Error()+"\n")
	}
}

func TestDispatchMainRepanicsUnexpectedValues(t *testing.T) {
	for _, value := range []any{"unexpected", errors.New("unrelated error")} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			defer func() {
				if got := recover(); got != value {
					t.Errorf("recovered %v, want original panic %v", got, value)
				}
			}()
			entry := func([]string, io.Writer) int { panic(value) }
			dispatchMain([]string{"ccmorph"}, io.Discard, nil, entry)
		})
	}
}

func TestBridgeIdentityAndLookup(t *testing.T) {
	isolateCoreEnvironment(t)
	t.Setenv("PATH", t.TempDir())
	if got, _, _ := strings.Cut(bridge.BinaryIdentity(filepath.Join(t.TempDir(), "not-a-binary"), cli.Version), "|"); got != cli.Version {
		t.Errorf("bridge identity version = %q, want %q", got, cli.Version)
	}
	driver := bridge.BridgeDriverFor("cliproxyapi")
	_, refusal := driver.LookupBinary()
	if want := "cliproxyapi not found — install it: " + adapter.ClipInstallStep(); refusal != want {
		t.Errorf("bridge lookup refusal = %q, want %q", refusal, want)
	}
	_, refusal = driver.CheckPrereqWith(t.TempDir(), "test", func() string { return "install sentinel" })
	if want := "cliproxyapi not found — install it: install sentinel"; refusal != want {
		t.Errorf("bridge prereq refusal = %q, want %q", refusal, want)
	}
}

func TestUtilVerbs(t *testing.T) {
	isolateCoreEnvironment(t)
	for _, tc := range []struct{ name, errw string }{
		{"", "usage: ccmorph --internal util <verb> ...\n"},
		{"route-hold", "usage: ccmorph --internal util route-hold <users-file> [--exit-on-stdin-eof [--subagent]]\n"},
		{"bridge-start", ""},
		{"claude-session", ""},
		{"rc-proc-started", "usage: ccmorph --internal util rc-proc-started <pid>\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errw bytes.Buffer
			var args []string
			if tc.name != "" {
				args = []string{tc.name}
			}
			if got := utilMain(args, nil, io.Discard, &errw); got != 2 || errw.String() != tc.errw {
				t.Errorf("%s with missing arguments = (%d, %q), want (2, %q)", tc.name, got, &errw, tc.errw)
			}
		})
	}
}

func TestMainCommandsReturnExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		arg  string
		code int
	}{
		{"translator", "--help", 0}, {"adapter", "--help", 0}, {"daemon", "--help", 2},
		{"rc", "--help", 0}, {"rc-hosts", "--help", 0}, {"edge-proxy", "--help", 2},
		{"tether", "--help", 2}, {"settings-compose", "--bogus", 2}, {"launch", "--bogus", 1},
		{"ccmorph", "--version", 1}, {"cli", "", 2}, {"util", "unknown-test-verb", 2},
		{"usage-row", "--bogus", 2}, {"usage-compact", "--bogus", 2},
		{"shim", "--help", 1}, {"quota", "--bogus", 2}, {"usage-export", "--help", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCoreEnvironment(t)
			t.Setenv("CCMORPH_QUIRKS", "off")
			// Invalid ticket stops launch before starting a session or any child.
			t.Setenv("CCMORPH_REMAINING_BUDGET_MICRO_USD", "invalid")
			var args []string
			if tc.arg != "" {
				args = []string{tc.arg}
			}
			argv := slices.Clone(os.Args)
			if got := commands[tc.name](args); got != tc.code {
				t.Errorf("%s %q exited %d, want %d", tc.name, args, got, tc.code)
			}
			if !slices.Equal(os.Args, argv) {
				t.Errorf("os.Args = %q after command, want %q", os.Args, argv)
			}
		})
	}
}

func TestShimRejectsInvalidQuirks(t *testing.T) {
	isolateCoreEnvironment(t)
	t.Setenv("CCMORPH_QUIRKS", "")
	t.Setenv("CCMORPH_AFFINITY_HEADER", "not a header")
	var errw bytes.Buffer
	if got := shimRun([]string{"0", "http://127.0.0.1"}, &errw); got != 1 || !strings.HasPrefix(errw.String(), "shim: CCMORPH_AFFINITY_HEADER must be a header name") {
		t.Errorf("invalid shim affinity header = (%d, %q), want exit 1 and header diagnostic", got, &errw)
	}
}

func TestRetiredRCVerbsAreRejected(t *testing.T) {
	isolateCoreEnvironment(t)
	for _, tc := range []struct {
		verb string
		args []string
		in   string
	}{
		{verb: "rc-conf", args: []string{"demo", "type"}},
		{verb: "rc-probe", args: []string{strconv.Itoa(os.Getpid())}},
		{verb: "rc-bridge-refusal", args: []string{"demo"}},
		{verb: "rc-edge-name", in: "gw"},
		{verb: "rc-safe-part", in: "gw"},
		{verb: "rc-start-tag", args: []string{"x"}},
		{verb: "rc-route-edge", args: []string{t.TempDir()}, in: "gw"},
		{verb: "rc-switch-edge", args: []string{t.TempDir()}},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			argv := append([]string{tc.verb}, tc.args...)
			if got := utilMain(argv, strings.NewReader(tc.in), io.Discard, io.Discard); got != 2 {
				t.Errorf("utilMain(%q) = %d, want 2 (retired verb)", argv, got)
			}
		})
	}
}

// SLIM-03: `util profile-read` and `util profile-env` left with the zsh launch
// that read them (SLIM-02). The words answer like any other unknown verb:
// usage on stderr, exit 2, stdout silent — even in a v0.4.3 launcher's
// 5-operand form (#137).
func TestLegacyProfileVerbsAnswerUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, verb := range []string{"profile-read", "profile-env"} {
		for _, args := range [][]string{
			{verb, dir, "gone", "0", "PL", "ML"},
			{verb, dir, "gone", "0"},
			{verb, dir, "gone"},
		} {
			var out, errw bytes.Buffer
			if got := utilMain(args, nil, &out, &errw); got != 2 {
				t.Errorf("%v = %d, want 2", args, got)
			}
			if !strings.HasPrefix(errw.String(), "usage: ccmorph --internal util") {
				t.Errorf("%v answered stderr %q, want the usage line", args, errw.String())
			}
			if out.Len() != 0 {
				t.Errorf("%v wrote %q to stdout, want nothing", args, out.String())
			}
		}
	}
}

// TestRetiredInstallerUtilVerbsAreRejected ensures the shell-era installer
// verbs removed in SLIM-13 stay off the `util` dispatch table now that the
// installer calls Go helpers in-process.
func TestRetiredInstallerUtilVerbsAreRejected(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"normalize-plugin-index", "compinit-runs", "fpath-bound"} {
		if got := utilMain([]string{verb}, nil, io.Discard, io.Discard); got != 2 {
			t.Errorf("utilMain(%q) = %d, want 2 (retired verb)", verb, got)
		}
	}
}
