package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOnlyRequestsSkipTheHostOptIns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		want bool
	}{
		{nil, true}, {[]string{"doctor"}, true}, {[]string{"--version"}, true}, {[]string{"help"}, true},
		{[]string{"run", "--help"}, true}, {[]string{"ls", "-h"}, true},
		{[]string{"run", "gw", "--help"}, false}, // Claude Code's own help
		{[]string{"_env", "--help"}, false},
		{[]string{"run", "gw"}, false}, {[]string{"ls"}, false},
	} {
		if got := readOnlyRequest(c.args); got != c.want {
			t.Errorf("%q: %v, want %v", c.args, got, c.want)
		}
	}
}

// local.sh is read as assignments, never run: the shell spellings a host
// writes come through, exported as a shell would export them.
func TestLoadLocalReadsAssignments(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("BASE", "/b")
	for _, k := range []string{"A", "B", "C", "D", "G", "H", "CCMORPH_X"} {
		t.Setenv(k, "")
	}
	os.Unsetenv("PRIV")
	local := filepath.Join(dir, "local.sh")
	os.WriteFile(local, []byte(strings.Join([]string{
		"# a comment",
		`export A="$BASE/x"`,
		`B='$BASE/$(y)' # literal`,
		"C=~/bin/pre # trailing comment",
		"PRIV=p",
		"CCMORPH_X=$PRIV",
		"export\tD=${BASE}/$PRIV",
		"G=",
		`H="${A}"`,
	}, "\n")), 0o600)
	var errw bytes.Buffer
	loadLocal(local, &errw)
	want := map[string]string{"A": "/b/x", "B": "$BASE/$(y)", "C": dir + "/bin/pre", "D": "/b/p", "G": "", "H": "/b/x", "CCMORPH_X": "p"}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	if _, ok := os.LookupEnv("PRIV"); ok {
		t.Error("a plain new NAME= reached the environment")
	}
	if errw.Len() != 0 {
		t.Errorf("warned: %q", errw.String())
	}
}

// A line only a shell could evaluate stops the whole file: nothing runs, no
// assignment around it applies, and each such line is named.
func TestLoadLocalRunsNothingAndAppliesNothingWhenALineNeedsAShell(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("A", "")
	ran := filepath.Join(dir, "ran")
	local := filepath.Join(dir, "local.sh")
	bad := []string{
		"if [ -x /opt/pre ]; then",
		"E=$(touch " + ran + ")",
		"touch " + ran,
		"F=a b",
		`G="${HOME:-/x}"`,
		`H="a\"b"`,
		"CCMORPH_HOME=/elsewhere",
		"CCMORPH_STATE_DIR=/elsewhere",
		"fi",
	}
	os.WriteFile(local, []byte("export A=1\n"+strings.Join(bad, "\n")), 0o600)
	var errw bytes.Buffer
	loadLocal(local, &errw)
	if os.Getenv("A") != "" {
		t.Error("an assignment beside a shell-only line was applied")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("a local.sh line was run")
	}
	for i := range bad {
		if !strings.Contains(errw.String(), fmt.Sprintf("%s:%d ", local, i+2)) {
			t.Errorf("line %d not named: %q", i+2, errw.String())
		}
	}
}

func TestEntryRefusesAWrongLibDir(t *testing.T) {
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(t.TempDir(), "nowhere"))
	var errw bytes.Buffer
	if rc := Entry([]string{"--version"}, &errw); rc != 1 || !strings.Contains(errw.String(), "CCMORPH_LIB_DIR is set but") {
		t.Fatalf("rc %d: %s", rc, errw.String())
	}
}

func TestExtractHomeFlag(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "/inherited/state")
	var errw bytes.Buffer

	rest, ok := extractHomeFlag([]string{"--home", dir, "run", "work"}, &errw)
	if !ok || strings.Join(rest, " ") != "run work" {
		t.Fatalf("separate flag: ok=%v rest=%v err=%q", ok, rest, errw.String())
	}
	if got := os.Getenv("CCMORPH_HOME"); got != filepath.Clean(dir) {
		t.Errorf("CCMORPH_HOME=%q, want %q", got, filepath.Clean(dir))
	}
	if _, set := os.LookupEnv("CCMORPH_STATE_DIR"); set {
		t.Error("--home did not clear inherited CCMORPH_STATE_DIR")
	}

	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "/inherited/state")
	rest, ok = extractHomeFlag([]string{"--home=" + dir, "list"}, &errw)
	if !ok || strings.Join(rest, " ") != "list" {
		t.Fatalf("equals flag: ok=%v rest=%v err=%q", ok, rest, errw.String())
	}
	if got := os.Getenv("CCMORPH_HOME"); got != filepath.Clean(dir) {
		t.Errorf("CCMORPH_HOME=%q, want %q", got, filepath.Clean(dir))
	}

	for _, bad := range [][]string{{"--home"}, {"--home", "  "}, {"--home="}} {
		errw.Reset()
		if _, ok := extractHomeFlag(bad, &errw); ok || !strings.Contains(errw.String(), "--home requires a directory path") {
			t.Errorf("bad %v: ok=%v err=%q", bad, ok, errw.String())
		}
	}
}

func TestExtractHomeFlagResolvesSymlinkBeforeDotDot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	physical := filepath.Join(base, "physical", "target")
	if err := os.MkdirAll(filepath.Join(physical, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "lex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(physical, "child"), filepath.Join(base, "lex", "link")); err != nil {
		t.Fatal(err)
	}
	spelling := base + "/lex/link/../box"
	want := filepath.Join(physical, "box")
	var errw bytes.Buffer
	for _, tc := range []struct {
		name string
		env  string
		args []string
		rest string
	}{
		{"env", spelling, []string{"list"}, "list"},
		{"flag separate", "", []string{"--home", spelling, "run", "work"}, "run work"},
		{"flag equals", "", []string{"--home=" + spelling, "list"}, "list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CCMORPH_HOME", tc.env)
			t.Setenv("CCMORPH_STATE_DIR", "/inherited/state")
			rest, ok := extractHomeFlag(tc.args, &errw)
			if !ok || strings.Join(rest, " ") != tc.rest {
				t.Fatalf("ok=%v rest=%v err=%q", ok, rest, errw.String())
			}
			if got := os.Getenv("CCMORPH_HOME"); got != want {
				t.Errorf("CCMORPH_HOME=%q, want %q", got, want)
			}
			_, stateSet := os.LookupEnv("CCMORPH_STATE_DIR")
			if tc.env == "" && stateSet {
				t.Error("--home did not clear inherited CCMORPH_STATE_DIR")
			}
			if tc.env != "" && !stateSet {
				t.Error("env spelling unexpectedly cleared inherited CCMORPH_STATE_DIR")
			}
		})
	}

	// A relative env spelling anchors at the cwd while following the symlink
	// before `..`.
	t.Chdir(base)
	t.Setenv("CCMORPH_HOME", "lex/link/../box")
	if _, ok := extractHomeFlag([]string{"list"}, &errw); !ok {
		t.Fatalf("relative env rejected: %q", errw.String())
	}
	if got := os.Getenv("CCMORPH_HOME"); got != want {
		t.Errorf("relative CCMORPH_HOME=%q, want %q", got, want)
	}
}

func TestLoadLocalPreservesRemoteControlEdgeProxy(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.sh")
	os.WriteFile(local, []byte(strings.Join([]string{
		"export HTTPS_PROXY='http://100.100.14.24:3128'",
		"export NO_PROXY='exempt.test'",
		"CCMORPH_TEST_OPT=from-local",
	}, "\n")), 0o600)

	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1,::1")
	t.Setenv("CCMORPH_TEST_OPT", "")

	var errw bytes.Buffer
	loadLocal(local, &errw)
	if errw.Len() != 0 {
		t.Fatalf("warned: %q", errw.String())
	}
	if got := os.Getenv("HTTPS_PROXY"); got != "http://127.0.0.1:47670" {
		t.Fatalf("RC edge loopback HTTPS_PROXY clobbered: got %q", got)
	}
	if got := os.Getenv("NO_PROXY"); got != "localhost,127.0.0.1,::1" {
		t.Fatalf("RC edge NO_PROXY clobbered: got %q", got)
	}
	if got := os.Getenv("CCMORPH_TEST_OPT"); got != "from-local" {
		t.Fatalf("non-proxy opt-in not applied: got %q", got)
	}
}

func TestLoadLocalProxyAppliesProxyOnlyAndPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "local.sh")
	os.WriteFile(local, []byte(strings.Join([]string{
		"export HTTPS_PROXY='http://100.100.14.24:3128'",
		"export NO_PROXY='exempt.test'",
		"CCMORPH_PRELAUNCH='/bin/false'",
	}, "\n")), 0o600)

	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("CCMORPH_PRELAUNCH", "")

	var errw bytes.Buffer
	loadLocalProxy(local, &errw)
	if errw.Len() != 0 {
		t.Fatalf("warned: %q", errw.String())
	}
	if got := os.Getenv("HTTPS_PROXY"); got != "http://100.100.14.24:3128" {
		t.Fatalf("HTTPS_PROXY=%q, want host proxy", got)
	}
	if got := os.Getenv("NO_PROXY"); got != "exempt.test" {
		t.Fatalf("NO_PROXY=%q, want exempt.test", got)
	}
	if got := os.Getenv("CCMORPH_PRELAUNCH"); got != "" {
		t.Fatalf("doctor proxy load applied host opt-in CCMORPH_PRELAUNCH=%q", got)
	}

	// Already-set HTTPS_PROXY (e.g. RC edge or caller override) stays untouched.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
	t.Setenv("NO_PROXY", "localhost")
	loadLocalProxy(local, &errw)
	if got := os.Getenv("HTTPS_PROXY"); got != "http://127.0.0.1:47670" {
		t.Fatalf("existing HTTPS_PROXY overwritten: %q", got)
	}
	if got := os.Getenv("NO_PROXY"); got != "localhost" {
		t.Fatalf("existing NO_PROXY overwritten: %q", got)
	}
}
