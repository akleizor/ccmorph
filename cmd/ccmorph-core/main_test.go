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
	"github.com/akleizor/ccmorph/util"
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
	// The architecture checks invoke Go; keep its module cache outside the scratch home.
	cache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		panic(err)
	}
	os.Setenv("GOMODCACHE", strings.TrimSpace(string(cache)))
	home, err := os.MkdirTemp("", "ccmorph-core-home-")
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

func TestInstallCommandRegistered(t *testing.T) {
	isolateCoreEnvironment(t)
	run := commands["install"]
	if run == nil {
		t.Fatal("commands map does not register install")
	}
	listed := strings.Split(strings.TrimSuffix(strings.TrimPrefix(usage(commands), "usage: ccmorph-core "), " ..."), "|")
	if !slices.Contains(listed, "install") {
		t.Fatalf("usage does not list install: %q", listed)
	}
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	previous := os.Stderr
	defer func() { os.Stderr = previous }()
	os.Stderr = stderr
	if got := run([]string{"--bogus"}); got != 2 {
		t.Errorf("install --bogus exited %d, want 2", got)
	}
	got, err := os.ReadFile(stderr.Name())
	if want := "ccmorph install: unknown argument \"--bogus\"\n"; err != nil || string(got) != want {
		t.Errorf("install stderr = %q, %v; want %q", got, err, want)
	}
}

func TestDispatchMain(t *testing.T) {
	isolateCoreEnvironment(t)
	for _, tc := range []struct {
		name         string
		argv         []string
		code         int
		stdout, errw string
	}{
		{name: "public link", argv: []string{"/bin/ccmorph", "--version"}, code: 11},
		{name: "rc link", argv: []string{"/bin/ccmorph-rc", "rc-arg"}, code: 12},
		{name: "hosts link", argv: []string{"/bin/ccmorph-rc-hosts", "hosts-arg"}, code: 13},
		{name: "subcommand", argv: []string{"core", "z", "z-arg"}, code: 14},
		{name: "no verb", argv: []string{"core"}, code: 2, errw: "usage: ccmorph-core rc|rc-hosts|z ...\n"},
		{name: "empty argv", code: 2, errw: "usage: ccmorph-core rc|rc-hosts|z ...\n"},
		{name: "unknown", argv: []string{"core", "oops"}, code: 2, errw: "ccmorph-core: unknown command \"oops\"\n"},
		{name: "version with extra arg", argv: []string{"core", "version", "extra"}, code: 2, errw: "ccmorph-core: unknown command \"version\"\n"},
		{name: "--version", argv: []string{"core", "--version"}, stdout: "ccmorph " + cli.Version + "\n"},
		{name: "-v", argv: []string{"core", "-v"}, stdout: "ccmorph " + cli.Version + "\n"},
		{name: "-V", argv: []string{"core", "-V"}, stdout: "ccmorph " + cli.Version + "\n"},
		{name: "version", argv: []string{"core", "version"}, stdout: "ccmorph " + cli.Version + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errw bytes.Buffer
			check := func(want string, code int) func([]string) int {
				return func(args []string) int {
					if !slices.Equal(args, []string{want}) {
						t.Errorf("handler args = %q, want [%q]", args, want)
					}
					return code
				}
			}
			cmds := map[string]func([]string) int{
				"rc": check("rc-arg", 12), "rc-hosts": check("hosts-arg", 13), "z": check("z-arg", 14),
			}
			entry := func(args []string, w io.Writer) int {
				if w != &errw {
					t.Error("public link did not pass the error writer to entry")
				}
				return check("--version", 11)(args)
			}
			if got := dispatchMain(tc.argv, &out, &errw, cmds, entry); got != tc.code || out.String() != tc.stdout || errw.String() != tc.errw {
				t.Errorf("dispatchMain(%q) = (%d, %q, %q), want (%d, %q, %q)", tc.argv, got, &out, &errw, tc.code, tc.stdout, tc.errw)
			}
		})
	}
}

func TestDispatchMainRecoversNoHome(t *testing.T) {
	var errw bytes.Buffer
	noHome := fmt.Errorf("profile root: %w", paths.ErrNoHome)
	entry := func([]string, io.Writer) int { panic(noHome) }
	if got := dispatchMain([]string{"ccmorph"}, io.Discard, &errw, nil, entry); got != 1 || errw.String() != noHome.Error()+"\n" {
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
			dispatchMain([]string{"ccmorph"}, io.Discard, io.Discard, nil, entry)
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

func TestExtraUtilVerbs(t *testing.T) {
	isolateCoreEnvironment(t)
	verbs := extraUtilVerbs()
	for _, tc := range []struct{ name, errw string }{
		{"bridge-start", ""},
		{"claude-session", ""},
		{"rc-proc-started", "usage: ccmorph-core util rc-proc-started <pid>\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errw bytes.Buffer
			if verbs[tc.name] == nil {
				t.Fatalf("missing extra handler %q", tc.name)
			}
			if got := util.MainWithVerbs([]string{tc.name}, nil, io.Discard, &errw, verbs); got != 2 || errw.String() != tc.errw {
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
		{"shim", "report", 0}, {"quota", "--bogus", 2}, {"usage-export", "--help", 0},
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
	if got := shimRun([]string{"report"}, &errw); got != 1 || !strings.HasPrefix(errw.String(), "shim: CCMORPH_AFFINITY_HEADER must be a header name") {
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
			if got := util.MainWithVerbs(argv, strings.NewReader(tc.in), io.Discard, io.Discard, extraUtilVerbs()); got != 2 {
				t.Errorf("util.MainWithVerbs(%q) = %d, want 2 (retired verb)", argv, got)
			}
		})
	}
}
