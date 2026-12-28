package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// legacyLinkHome is GH-2138's outer home: a directory that already carries a
// .claude-profiles link pointing at its own unrelated target, the shape a
// home from before the profile-storage move still carries. It sits outside
// every fixture's own temp dirs, so a fixture that consults it is reading
// someone else's home.
func legacyLinkHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	foreign := filepath.Join(home, "foreign")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(home, ".config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(cfgDir, "ccmorph")); err != nil {
		t.Fatal(err)
	}
	return home
}

// homeTree snapshots every entry in home, so a fixture that writes into the
// incoming home fails a before/after comparison even if it cleans up nothing.
func homeTree(t *testing.T, home string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := rel + " " + info.Mode().String()
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entry += " -> " + target
		}
		out = append(out, entry)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// harnessHomeProof is where an ancestor harness once wrote a token inside
// HOME. Nothing validates a handoff from it now; the name stays so tests can
// plant stale marker locations (a regular file, even a FIFO) and prove the
// harness never opens them.
const harnessHomeProof = ".ccmorph-test-home.nonce"

const harnessVouchFD = 3

func newHarnessNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// harnessHomeVouched reports whether this process's HOME arrived from a
// deliberate helper handoff: the environment names the home and a token, and
// the token itself arrives on an inherited pipe. No path under the incoming
// HOME is opened to decide this, so a stale marker pair in an operator shell
// — even one matching a file or a FIFO planted in that home — never lets a
// fresh run consult the incoming home; without the pipe it pins its own.
func harnessHomeVouched() bool {
	home := os.Getenv("HOME")
	nonce := os.Getenv("CCMORPH_TEST_HOME_NONCE")
	if home == "" || nonce == "" || os.Getenv("CCMORPH_TEST_HOME") != home {
		return false
	}
	// Never wrap harnessVouchFD in os.NewFile: on macOS (XNU), kqueue_stat sets
	// st_mode = S_IFIFO, so Go's runtime kqueue on fd 3 passes an S_IFIFO check
	// and an *os.File wrapper's GC finalizer would later close fd 3 and crash
	// runtime.netpoll ("runtime: kevent on fd 3 failed with 9"). Read directly
	// with syscall.Read and close only on an exact nonce match.
	var st syscall.Stat_t
	if err := syscall.Fstat(harnessVouchFD, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return false
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, harnessVouchFD, syscall.F_GETFL, 0)
	if errno != 0 {
		return false
	}
	restoreBlock := flags&syscall.O_NONBLOCK == 0
	if restoreBlock {
		if err := syscall.SetNonblock(harnessVouchFD, true); err != nil {
			return false
		}
	}
	buf := make([]byte, len(nonce)+1)
	n, err := syscall.Read(harnessVouchFD, buf)
	if (err != nil && n == 0) || n != len(nonce) || string(buf[:n]) != nonce {
		if restoreBlock {
			_ = syscall.SetNonblock(harnessVouchFD, false)
		}
		return false
	}
	// Close the read end so harness grandchildren inherit no voucher unless
	// their own helper hands one down.
	_ = syscall.Close(harnessVouchFD)
	return true
}

// vouchHome attaches a deliberate HOME handoff to cmd: the environment names
// the home and token, and the token travels on an inherited pipe. Callers
// still set HOME=home in cmd.Env; nothing is read from or written under the
// incoming HOME to make the handoff.
func vouchHome(t *testing.T, cmd *exec.Cmd, home string) {
	t.Helper()
	nonce, err := newHarnessNonce()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(nonce); err != nil {
		r.Close()
		w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		r.Close()
		t.Fatal(err)
	}
	cmd.Env = append(cmd.Env,
		"CCMORPH_TEST_HOME="+home,
		"CCMORPH_TEST_HOME_NONCE="+nonce,
	)
	cmd.ExtraFiles = append(cmd.ExtraFiles, r)
	t.Cleanup(func() { r.Close() })
}

// legacyLinkChild re-runs this test binary as a process over home — -test.v
// so a regex that matches nothing cannot read as a pass. vouched says whether
// the harness deliberately hands home to the child; the extra entries carry
// marker shapes a fresh process might inherit from an operator shell.
func legacyLinkChild(t *testing.T, home string, vouched bool, extraEnv ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRetiredTopLevelVerbsPointToReplacements$", "-test.v")
	cmd.Env = append(os.Environ(), append([]string{"HOME=" + home}, extraEnv...)...)
	if vouched {
		vouchHome(t, cmd, home)
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return string(out), err
}

// noHarnessHome returns this process to the state `go test ./cli/...` starts
// one in: no marker, no token — a home the harness has not pinned.
func noHarnessHome() []string {
	return []string{"CCMORPH_TEST_HOME=", "CCMORPH_TEST_HOME_NONCE="}
}

// goEnvKeysUnderHome are the go env keys whose default the toolchain resolves
// from $HOME; pinning a home without handing these down would change what a
// test's own `go build` sees, so TestMain exports the answers it gets before
// the pin.
var goEnvKeysUnderHome = []string{"GOMODCACHE", "GOCACHE", "GOPATH", "GOPROXY", "GOFLAGS", "GOENV"}

// pathInside reports whether child names parent or a path beneath it. Both
// sides are resolved through symlinks when they exist, so an alias spelling
// cannot make a directory inside HOME look like a sibling, and components are
// compared case-insensitively: on a case-insensitive volume (macOS's default,
// where EvalSymlinks keeps the caller's spelling) HOME/tmp and home/TMP are
// one directory, and a case-only difference must not pass for a sibling.
func pathInside(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	resolve := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return real
		}
		return abs
	}
	parentParts := pathParts(resolve(parent))
	childParts := pathParts(resolve(child))
	if len(childParts) < len(parentParts) {
		return false
	}
	for i := range parentParts {
		if !strings.EqualFold(parentParts[i], childParts[i]) {
			return false
		}
	}
	return true
}

// pathParts splits a cleaned absolute path into its volume and components, so
// two spellings can be compared component by component.
func pathParts(p string) []string {
	vol := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, vol)
	rest = strings.Trim(rest, string(filepath.Separator))
	if rest == "" {
		return []string{vol}
	}
	return append([]string{vol}, strings.Split(rest, string(filepath.Separator))...)
}

// privateTempDir creates a temporary directory guaranteed to sit outside home.
// os.MkdirTemp("", ...) derives its parent from TMPDIR, which a runner can
// point inside the home being inspected; a caller redirecting child writes
// into a "private" scratch directory must not then write into that home even
// transiently. Bases inside home are skipped before creating anything, and
// conventional temp roots outside it are tried as fallbacks.
func privateTempDir(home, pattern string) (string, error) {
	bases := []string{os.TempDir()}
	if home != "" {
		// A disposable test home usually has a writable parent, which keeps
		// this working even where global temp roots are sealed off.
		bases = append(bases, filepath.Dir(home))
	}
	bases = append(bases, "/tmp", "/var/tmp")
	seen := make(map[string]bool, len(bases))
	var failures []string
	for _, base := range bases {
		if base == "" {
			continue
		}
		base = filepath.Clean(base)
		if seen[base] {
			continue
		}
		seen[base] = true
		if pathInside(home, base) {
			failures = append(failures, base+" (inside home)")
			continue
		}
		dir, err := os.MkdirTemp(base, pattern)
		if err != nil {
			failures = append(failures, base+" ("+err.Error()+")")
			continue
		}
		if pathInside(home, dir) {
			_ = os.RemoveAll(dir)
			failures = append(failures, base+" (result inside home)")
			continue
		}
		return dir, nil
	}
	return "", fmt.Errorf("no temporary directory outside home %q: %s", home, strings.Join(failures, "; "))
}

// goEnvProbeDir selects the probe's private scratch directory outside the
// incoming home, so TEST_TELEMETRY_DIR and XDG_CONFIG_HOME cannot point back
// into the home the probe is inspecting when TMPDIR does.
func goEnvProbeDir(home string) (string, error) {
	dir, err := privateTempDir(home, "ccmorph-goenv.")
	if err != nil {
		return "", err
	}
	// Go's telemetry parent forks a sidecar upload child whenever the local
	// upload token is absent; that child outlives `go env` and keeps writing
	// under TEST_TELEMETRY_DIR, racing whoever removes the private directory.
	// Pre-seeding the token the toolchain itself uses for the same throttle
	// keeps the counter file write (done by the go process itself) while
	// spawning no sidecar.
	local := filepath.Join(dir, "telemetry", "local")
	if err := os.MkdirAll(local, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(local, "upload.token"), nil, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// removePrivateDir removes a probe scratch directory. Go's telemetry child
// can still be writing inside it just after the go command exits, so a first
// RemoveAll can fail with a non-empty directory; retry briefly instead of
// leaving the dir behind or failing the test's TempDir cleanup.
func removePrivateDir(dir string) error {
	var err error
	for range 20 {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return err
}

// goEnvProbeEnv builds the environment for the go env probe: GOENV names the
// config file the incoming home selects, GOTOOLCHAIN=local keeps the probe off
// the network, and the remaining overrides keep the probe from writing into
// the home it is inspecting.
func goEnvProbeEnv(goenv, private string) []string {
	overrides := map[string]string{
		"GOENV":              goenv,
		"GOTOOLCHAIN":        "local",
		"XDG_CONFIG_HOME":    private,
		"TEST_TELEMETRY_DIR": filepath.Join(private, "telemetry"),
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrides[name]; !replaced {
			env = append(env, kv)
		}
	}
	for name, value := range overrides {
		env = append(env, name+"="+value)
	}
	return env
}

// goEnvForPin asks the Go toolchain, under the home this process started in,
// where it keeps and finds things — so the harness pin below shields fixtures
// from the operator's home without silently moving the compiler's caches and
// settings out from under a test that compiles. The probe must not change the
// incoming home either, so it runs with GOTOOLCHAIN=local and telemetry
// redirected to a private directory on every platform: XDG_CONFIG_HOME covers
// Unix, but os.UserConfigDir ignores it on macOS and resolves telemetry under
// $HOME/Library/Application Support, which TEST_TELEMETRY_DIR overrides. GOENV
// still names the config file the incoming home selects: go env then reads the
// same settings and writes nothing into the home it is inspecting. A toolchain
// that will not answer is not the harness's to fix: tests that need `go` fail
// as they already would.
func goEnvForPin() []string {
	config, err := os.UserConfigDir()
	if err != nil {
		return nil
	}
	home, _ := os.UserHomeDir()
	goenv := os.Getenv("GOENV")
	if goenv == "" {
		goenv = filepath.Join(config, "go", "env")
	}
	private, err := goEnvProbeDir(home)
	if err != nil {
		return nil
	}
	defer removePrivateDir(private)
	args := append([]string{"env"}, goEnvKeysUnderHome...)
	cmd := exec.Command("go", args...)
	cmd.Env = goEnvProbeEnv(goenv, private)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != len(goEnvKeysUnderHome) {
		return nil
	}
	parsed := make([]string, len(goEnvKeysUnderHome))
	for i, line := range lines {
		parsed[i] = goEnvKeysUnderHome[i] + "=" + strings.TrimSuffix(line, "\r")
	}
	return parsed
}

// TestGoEnvProbeRedirectsTelemetryOutOfTheIncomingHome pins the probe's
// ability to inspect the incoming home without writing to it. Go telemetry
// follows os.UserConfigDir, which ignores XDG_CONFIG_HOME on macOS, so the
// probe must redirect the toolchain's telemetry directory itself, and its
// private directory must stay outside the incoming home even when TMPDIR
// points inside it. The test uses the probe's own directory selection, removes
// XDG_CONFIG_HOME to stand in for a platform that does not honor it, checks
// that the toolchain's answers still come from the incoming home's GOENV
// file, and requires the incoming home tree and that file to stay unchanged
// while telemetry lands in the probe's private directory.
func TestGoEnvProbeRedirectsTelemetryOutOfTheIncomingHome(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inherited string
		tmpdir    string
	}{
		{"xdg-ignored", "", ""},
		{"inherited-telemetry-dir-in-home", "inherited-telemetry", ""},
		{"tmpdir-under-home", "", "under-home"},
		{"tmpdir-is-home", "", "home"},
		{"tmpdir-case-variant-under-home", "", "case-under-home"},
		{"tmpdir-case-variant-is-home", "", "case-home"},
		{"inherited-telemetry-dir-and-tmpdir-under-home", "inherited-telemetry", "under-home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := legacyLinkHome(t)
			goenv := filepath.Join(home, "go-env")
			if err := os.WriteFile(goenv, []byte("GOFLAGS=-mod=readonly\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			switch tc.tmpdir {
			case "under-home":
				tmp := filepath.Join(home, "tmp")
				if err := os.MkdirAll(tmp, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", tmp)
			case "home":
				t.Setenv("TMPDIR", home)
			case "case-under-home":
				// A case-insensitive volume treats this as home/tmp.
				t.Setenv("TMPDIR", filepath.Join(strings.ToUpper(home), "TMP"))
			case "case-home":
				t.Setenv("TMPDIR", strings.ToUpper(home))
			}
			if tc.inherited != "" {
				t.Setenv("TEST_TELEMETRY_DIR", filepath.Join(home, tc.inherited))
			} else {
				t.Setenv("TEST_TELEMETRY_DIR", "")
			}
			before := homeTree(t, home)
			private, err := goEnvProbeDir(home)
			if err != nil {
				t.Fatalf("the probe could not choose a private directory outside the incoming home: %v", err)
			}
			defer removePrivateDir(private)
			if pathInside(home, private) {
				t.Fatalf("the probe chose a private directory inside the incoming home: %q", private)
			}
			raw := goEnvProbeEnv(goenv, private)
			env := make([]string, 0, len(raw))
			for _, kv := range raw {
				name, _, _ := strings.Cut(kv, "=")
				// Also drop an inherited GOFLAGS so the answer must come from
				// the incoming home's GOENV file.
				if name == "XDG_CONFIG_HOME" || name == "GOFLAGS" {
					continue
				}
				env = append(env, kv)
			}
			args := append([]string{"env"}, goEnvKeysUnderHome...)
			cmd := exec.Command("go", args...)
			cmd.Env = env
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go env under the probe environment failed: %v", err)
			}
			lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			if len(lines) != len(goEnvKeysUnderHome) {
				t.Fatalf("go env answered %d lines, want %d: %q", len(lines), len(goEnvKeysUnderHome), out)
			}
			values := map[string]string{}
			for i, line := range lines {
				values[goEnvKeysUnderHome[i]] = strings.TrimSuffix(line, "\r")
			}
			if values["GOENV"] != goenv {
				t.Errorf("GOENV = %q, want %q", values["GOENV"], goenv)
			}
			if values["GOFLAGS"] != "-mod=readonly" {
				t.Errorf("GOFLAGS = %q, want %q", values["GOFLAGS"], "-mod=readonly")
			}
			if after := homeTree(t, home); !slices.Equal(before, after) {
				t.Fatalf("the probe changed the incoming home:\nbefore: %v\nafter:  %v", before, after)
			}
			if got, err := os.ReadFile(goenv); err != nil || string(got) != "GOFLAGS=-mod=readonly\n" {
				t.Fatalf("the probe changed the incoming GOENV file: err=%v content=%q", err, got)
			}
			entries, err := os.ReadDir(filepath.Join(private, "telemetry", "local"))
			if err != nil {
				t.Fatalf("the probe wrote no telemetry to its private directory: err=%v", err)
			}
			wroteCounter := false
			for _, e := range entries {
				if e.Name() != "upload.token" {
					wroteCounter = true
				}
			}
			if !wroteCounter {
				t.Fatalf("the probe wrote no telemetry counter to its private directory: entries=%v", entries)
			}
		})
	}
}

// pathInside must see a case-only spelling difference as the same directory:
// on macOS's default case-insensitive volume EvalSymlinks keeps the caller's
// spelling and filepath.Rel compares case-sensitively, so a TMPDIR spelled
// with different case from HOME would otherwise pass as outside it.
func TestPathInsideComparesComponentsCaseInsensitively(t *testing.T) {
	home := "/Users/someone/Home"
	for _, in := range []struct {
		child string
		want  bool
	}{
		{"/users/someone/home/tmp", true},
		{"/USERS/SOMEONE/HOME", true},
		{"/users/someone/homework/tmp", false},
		{"/Users/someone/tmp", false},
	} {
		if got := pathInside(home, in.child); got != in.want {
			t.Errorf("pathInside(%q, %q) = %v, want %v", home, in.child, got, in.want)
		}
	}
}

// GH-2138: dispatch's secureDirs reads paths.Home() before any fixture's own
// assertions, so with a legacy ~/.claude-profiles link pointing elsewhere in
// the operator's home — a refusal that is right for that real home — every
// dispatch-style fixture that pinned no HOME died at "profile directory
// migration incomplete" on exactly the machines still carrying one. The
// suite's TestMain pins a private home for a fresh harness process: this
// starts one over the legacy link and requires the fixture to answer its own
// assertions. Without that pin the child refuses at secureDirs and this
// fails, naming the refusal.
func TestTheHarnessHomeShieldsFixturesFromALegacyLinkOutside(t *testing.T) {
	home := legacyLinkHome(t)
	before := homeTree(t, home)
	out, err := legacyLinkChild(t, home, false, noHarnessHome()...)
	if err != nil {
		t.Fatalf("a fresh harness process over a legacy outer home failed (the harness home must shield the fixture): %v\n%s", err, out)
	}
	if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
		t.Fatalf("the child never ran the fixture:\n%s", out)
	}
	if after := homeTree(t, home); !slices.Equal(before, after) {
		t.Fatalf("the child changed its incoming home:\nbefore: %v\nafter:  %v", before, after)
	}
}

// A fresh harness process must keep all of its private scratch directories
// out of the incoming home even when TMPDIR points inside it: TestMain's state
// root, pinned home and TMPDIR and the go env probe's private directory all
// derive from temporary directories that would otherwise land under the home
// the guard asserts is untouched.
func TestHarnessScratchStaysOutOfTheIncomingHomeWhenTmpdirPointsInside(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tmpdir string
	}{
		{"tmpdir-under-home", "under-home"},
		{"tmpdir-is-home", "home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := legacyLinkHome(t)
			tmp := home
			if tc.tmpdir == "under-home" {
				tmp = filepath.Join(home, "tmp")
				if err := os.MkdirAll(tmp, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			before := homeTree(t, home)
			out, err := legacyLinkChild(t, home, false, append(noHarnessHome(), "TMPDIR="+tmp)...)
			if err != nil {
				t.Fatalf("a fresh harness process with TMPDIR inside its incoming home failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
				t.Fatalf("the child never ran the fixture:\n%s", out)
			}
			if after := homeTree(t, home); !slices.Equal(before, after) {
				t.Fatalf("the child changed its incoming home:\nbefore: %v\nafter:  %v", before, after)
			}
		})
	}
}

// The shield is one decision per fresh harness process, not per process: a
// child the harness handed a home to must keep it — TestMain re-pinning there
// would clobber a parent's deliberate per-child home. So the same child, on
// the token pair vouchHome mints, must still reach the production refusal
// over the same link: this is the suite's own witness that a legacy link does
// reach secureDirs, that the vouch reaches across the exec, and that the
// shield above has a failure to shield itself from.
func TestHarnessHomeDefaultRootProbe(t *testing.T) {
	root := paths.ProfileRoot()
	l := &launcher{dir: root, profileDirs: filepath.Join(root, "profiles")}
	_, errText, rc := dispatchOutput(t, l, "list")
	if rc != 0 {
		t.Fatalf("dispatch(list) failed (rc=%d): %s", rc, errText)
	}
}

func TestAHarnessChildKeepsTheHomeItWasGiven(t *testing.T) {
	home := legacyLinkHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHarnessHomeDefaultRootProbe$", "-test.v")
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME=")
	vouchHome(t, cmd, home)
	outB, err := cmd.CombinedOutput()
	out := string(outB)
	if err == nil {
		t.Fatalf("a vouched child passed with a symlinked state root in its HOME — TestMain re-pinned the child's home\n%s", out)
	}
	if !strings.Contains(out, "refusing symlinked state root") {
		t.Fatalf("the child failed for another reason:\n%s", out)
	}
}

// An inherited marker is not proof a harness handed the home over. Each input
// below is a fresh process over the legacy link whose environment carries a
// stale marker pair — including one matching a token file or a FIFO planted
// inside the incoming HOME. None vouches: the harness never opens a path
// under the incoming home and has no inherited pipe voucher, so every child
// pins its own home and passes, or a stray export in the operator's shell
// would let a fresh run consult the incoming home, including the operator's
// real one. The vouched child above is the counterweight: it must still reach
// the refusal.
func TestAFreshRunPinsItsOwnHomeDespiteAnInheritedMarker(t *testing.T) {
	home := legacyLinkHome(t)
	const nonce = "planted-token-in-incoming-home"
	if err := os.WriteFile(filepath.Join(home, harnessHomeProof), []byte(nonce), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, in := range []struct {
		name string
		env  []string
	}{
		{"stale-value", []string{"CCMORPH_TEST_HOME=stale", "CCMORPH_TEST_HOME_NONCE="}},
		{"marker-names-home", []string{"CCMORPH_TEST_HOME=" + home, "CCMORPH_TEST_HOME_NONCE="}},
		{"matching-token-in-home", []string{"CCMORPH_TEST_HOME=" + home, "CCMORPH_TEST_HOME_NONCE=" + nonce}},
	} {
		t.Run(in.name, func(t *testing.T) {
			out, err := legacyLinkChild(t, home, false, in.env...)
			if err != nil {
				t.Fatalf("a fresh run with %s pinned no home of its own (it must not consult the incoming one): %v\n%s", in.name, err, out)
			}
			if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
				t.Fatalf("the child never ran the fixture:\n%s", out)
			}
		})
	}
	t.Run("home-token-is-never-opened", func(t *testing.T) {
		fifoHome := legacyLinkHome(t)
		if err := syscall.Mkfifo(filepath.Join(fifoHome, harnessHomeProof), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := legacyLinkChild(t, fifoHome, false,
			"CCMORPH_TEST_HOME="+fifoHome, "CCMORPH_TEST_HOME_NONCE="+nonce)
		if err != nil {
			t.Fatalf("a fresh run opened the marker under its incoming HOME (a FIFO read would block): %v\n%s", err, out)
		}
		if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
			t.Fatalf("the child never ran the fixture:\n%s", out)
		}
	})
}
