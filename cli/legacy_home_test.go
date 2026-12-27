package cli

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	if err := os.Symlink("foreign", filepath.Join(home, ".claude-profiles")); err != nil {
		t.Fatal(err)
	}
	return home
}

// A harness home is vouched by a pair only this harness mints: a token file
// inside the home, and the matching token in the environment. A marker alone
// proves nothing — a shell can export one — so a process honors an inherited
// HOME only when both halves answer, which is the way (and only way) a
// harness ancestor hands a home down.
const harnessHomeProof = ".ccmorph-test-home.nonce"

func writeHarnessHome(home string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(buf)
	return nonce, os.WriteFile(filepath.Join(home, harnessHomeProof), []byte(nonce), 0o600)
}

// harnessHomeVouched reports whether this process's HOME was handed to it by
// a harness ancestor: the marker names the home, and the token this harness
// exported matches the file the ancestor wrote inside it. Any other answer —
// a fresh `go test ./cli/...`, even one whose shell carries a stale marker,
// even a marker naming the incoming HOME — leaves the harness to pin a home
// of its own rather than consult the incoming one.
func harnessHomeVouched() bool {
	home := os.Getenv("HOME")
	nonce := os.Getenv("CCMORPH_TEST_HOME_NONCE")
	if home == "" || nonce == "" || os.Getenv("CCMORPH_TEST_HOME") != home {
		return false
	}
	want, err := os.ReadFile(filepath.Join(home, harnessHomeProof))
	return err == nil && string(want) == nonce
}

// vouchHome marks a home a fixture deliberately hands to a harness child, so
// that child's TestMain keeps it instead of pinning a fresh one. Callers add
// the returned entries to the child's environment alongside HOME=home, after
// any inherited pair.
func vouchHome(t *testing.T, home string) []string {
	t.Helper()
	nonce, err := writeHarnessHome(home)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"CCMORPH_TEST_HOME=" + home, "CCMORPH_TEST_HOME_NONCE=" + nonce}
}

// legacyLinkChild re-runs this test binary as a process over home — -test.v
// so a regex that matches nothing cannot read as a pass. The extra entries
// say what kind of process it is: one the harness handed the home to, or one
// whose home nobody vouched and which must therefore pin its own.
func legacyLinkChild(t *testing.T, home string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRetiredTopLevelVerbsPointToReplacements$", "-test.v")
	cmd.Env = append(os.Environ(), append([]string{"HOME=" + home}, extraEnv...)...)
	out, err := cmd.CombinedOutput()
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

// goEnvForPin asks the Go toolchain, under the home this process started in,
// where it keeps and finds things — so the harness pin below shields fixtures
// from the operator's home without silently moving the compiler's caches and
// settings out from under a test that compiles. A toolchain that will not
// answer is not the harness's to fix: tests that need `go` fail as they
// already would.
func goEnvForPin() []string {
	args := append([]string{"env"}, goEnvKeysUnderHome...)
	out, err := exec.Command("go", args...).Output()
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != len(goEnvKeysUnderHome) {
		return nil
	}
	env := make([]string, len(goEnvKeysUnderHome))
	for i, line := range lines {
		env[i] = goEnvKeysUnderHome[i] + "=" + strings.TrimSuffix(line, "\r")
	}
	return env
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
	out, err := legacyLinkChild(t, legacyLinkHome(t), noHarnessHome()...)
	if err != nil {
		t.Fatalf("a fresh harness process over a legacy outer home failed (the harness home must shield the fixture): %v\n%s", err, out)
	}
	if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
		t.Fatalf("the child never ran the fixture:\n%s", out)
	}
}

// The shield is one decision per fresh harness process, not per process: a
// child the harness handed a home to must keep it — TestMain re-pinning there
// would clobber a parent's deliberate per-child home. So the same child, on
// the token pair vouchHome mints, must still reach the production refusal
// over the same link: this is the suite's own witness that a legacy link does
// reach secureDirs, that the vouch reaches across the exec, and that the
// shield above has a failure to shield itself from.
func TestAHarnessChildKeepsTheHomeItWasGiven(t *testing.T) {
	home := legacyLinkHome(t)
	out, err := legacyLinkChild(t, home, vouchHome(t, home)...)
	if err == nil {
		t.Fatalf("a vouched child passed with a legacy link in its HOME — TestMain re-pinned the child's home\n%s", out)
	}
	if !strings.Contains(out, "legacy profile link points elsewhere") {
		t.Fatalf("the child failed for another reason:\n%s", out)
	}
}

// An inherited marker is not proof a harness handed the home over. Each input
// below is a fresh process over the legacy link whose environment carries
// some shape of marker without the matching pair — a stale value, a marker
// that names the incoming HOME, and the home's token file met by an
// environment token that does not match it. None vouches; each must pin its
// own home
// and pass, or a stray export in the operator's shell would let a fresh run
// consult the incoming home, including the operator's real one. The full
// pair is the counterweight above: it must still reach the refusal.
func TestAFreshRunPinsItsOwnHomeDespiteAnInheritedMarker(t *testing.T) {
	home := legacyLinkHome(t)
	if _, err := writeHarnessHome(home); err != nil {
		t.Fatal(err)
	}
	for _, in := range []struct {
		name string
		env  []string
	}{
		{"stale-value", []string{"CCMORPH_TEST_HOME=stale", "CCMORPH_TEST_HOME_NONCE="}},
		{"marker-names-home", []string{"CCMORPH_TEST_HOME=" + home, "CCMORPH_TEST_HOME_NONCE="}},
		{"file-met-by-wrong-token", []string{"CCMORPH_TEST_HOME=" + home, "CCMORPH_TEST_HOME_NONCE=not-the-file's-token"}},
	} {
		t.Run(in.name, func(t *testing.T) {
			out, err := legacyLinkChild(t, home, in.env...)
			if err != nil {
				t.Fatalf("a fresh run with %s pinned no home of its own (it must not consult the incoming one): %v\n%s", in.name, err, out)
			}
			if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
				t.Fatalf("the child never ran the fixture:\n%s", out)
			}
		})
	}
}
