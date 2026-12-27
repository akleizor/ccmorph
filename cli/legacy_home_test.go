package cli

import (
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

// legacyLinkChild re-runs this test binary as a fresh harness process over
// home — -test.v so a regex that matches nothing cannot read as a pass.
func legacyLinkChild(t *testing.T, home string, keepMarker bool) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRetiredTopLevelVerbsPointToReplacements$", "-test.v")
	cmd.Env = append(os.Environ(), "HOME="+home)
	if !keepMarker {
		// An empty marker is no marker: this is a process whose home the
		// harness has not pinned, the way `go test ./cli/...` starts one.
		cmd.Env = append(cmd.Env, "CCMORPH_TEST_HOME=")
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// GH-2138: dispatch's secureDirs reads paths.Home() before any fixture's
// assertions, so with a legacy ~/.claude-profiles link pointing elsewhere in
// the operator's home — a refusal that is right for that real home — every
// dispatch-style fixture that pinned no HOME died at "profile directory
// migration incomplete" on exactly the machines still carrying one. The
// suite's TestMain now pins a private home for a fresh harness process: this
// starts one over the legacy link and requires the fixture to answer its own
// assertions. Without that pin the child refuses at secureDirs and this
// fails, naming the refusal.
func TestTheHarnessHomeShieldsFixturesFromALegacyLinkOutside(t *testing.T) {
	out, err := legacyLinkChild(t, legacyLinkHome(t), false)
	if err != nil {
		t.Fatalf("a fresh harness process over a legacy outer home failed (the harness home must shield the fixture): %v\n%s", err, out)
	}
	if !strings.Contains(out, "--- PASS: TestRetiredTopLevelVerbsPointToReplacements") {
		t.Fatalf("the child never ran the fixture:\n%s", out)
	}
}

// The shield is one decision per fresh harness process, not per process: a
// child the harness started (marker inherited) must keep the HOME its parent
// gave it — TestMain re-pinning there would clobber a parent's deliberate
// per-child home. So the same child, marker and all, must still reach the
// production refusal over the same link: this is the suite's own witness
// that a legacy link does reach secureDirs, and that the shield above has a
// failure to shield itself from.
func TestAHarnessChildKeepsTheHomeItWasGiven(t *testing.T) {
	out, err := legacyLinkChild(t, legacyLinkHome(t), true)
	if err == nil {
		t.Fatalf("an unshielded child passed with a legacy link in its HOME — TestMain re-pinned the child's home\n%s", out)
	}
	if !strings.Contains(out, "legacy profile link points elsewhere") {
		t.Fatalf("the child failed for another reason:\n%s", out)
	}
}
