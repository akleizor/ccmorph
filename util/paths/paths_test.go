package paths

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLibDirDefaults(t *testing.T) { // moved from adapter: the CCMORPH path half of test_profile_env_sources_the_packaged_ccmorph_script
	t.Setenv("CCMORPH_LIB_DIR", "/somewhere/lib")
	if got := LibDir(); got != "/somewhere/lib" {
		t.Errorf("override ignored: %s", got)
	}
	if got := Core(); got != "/somewhere/libexec/ccmorph-core" {
		t.Errorf("core %s, want /somewhere/libexec/ccmorph-core", got)
	}
	t.Setenv("CCMORPH_LIB_DIR", "")
	exe, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if want := filepath.Join(filepath.Dir(filepath.Dir(exe)), "lib"); LibDir() != want {
		t.Errorf("default %s, want %s", LibDir(), want)
	}
}

func TestStateDir(t *testing.T) { // where usage rows live: the XDG state root, $XDG_STATE_HOME or ~/.local/state
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("XDG_STATE_HOME", "  /var/state  ")
	if got := StateDir(); got != "/var/state/ccmorph" {
		t.Errorf("override ignored: %s", got)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got := StateDir(); got != "/home/u/.local/state/ccmorph" {
		t.Errorf("default %s, want /home/u/.local/state/ccmorph", got)
	}
	// GH-2181: CCMORPH_STATE_DIR redirects the profiles, never the usage
	// ledger. A launched session carries CCMORPH_STATE_DIR set to the config
	// root, so folding the two roots here would move every session's rows into
	// it; XDG_STATE_HOME is the ledger's only override.
	t.Setenv("CCMORPH_STATE_DIR", "/profiles/elsewhere")
	if got := StateDir(); got != "/home/u/.local/state/ccmorph" {
		t.Errorf("CCMORPH_STATE_DIR moved the usage root: %s", got)
	}
}

func TestCcmorphHomeRedirectsAllThreeRoots(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "/readonly/home")
	t.Setenv("XDG_CONFIG_HOME", "/readonly/home/.config")
	t.Setenv("XDG_STATE_HOME", "/readonly/home/.local/state")
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("CCMORPH_HOME", base)

	if got, want := ProfileRoot(), filepath.Join(base, "config"); got != want {
		t.Errorf("ProfileRoot = %q, want %q", got, want)
	}
	if got, want := StateDir(), filepath.Join(base, "state"); got != want {
		t.Errorf("StateDir = %q, want %q", got, want)
	}
	if got, want := ClaudeHome(), filepath.Join(base, "claude"); got != want {
		t.Errorf("ClaudeHome = %q, want %q", got, want)
	}
	if got, want := ProfileRootSpelling(), base+"/config"; got != want {
		t.Errorf("ProfileRootSpelling = %q, want %q", got, want)
	}
	if got, want := StateDirSpelling(), base+"/state"; got != want {
		t.Errorf("StateDirSpelling = %q, want %q", got, want)
	}

	// Explicit CCMORPH_STATE_DIR still takes precedence for ProfileRoot, while
	// StateDir and ClaudeHome stay under CCMORPH_HOME.
	t.Setenv("CCMORPH_STATE_DIR", "/explicit/profiles")
	if got := ProfileRoot(); got != "/explicit/profiles" {
		t.Errorf("CCMORPH_STATE_DIR precedence broken: %q", got)
	}
	if got, want := StateDir(), filepath.Join(base, "state"); got != want {
		t.Errorf("StateDir moved under CCMORPH_STATE_DIR: %q, want %q", got, want)
	}
	if got, want := ClaudeHome(), filepath.Join(base, "claude"); got != want {
		t.Errorf("ClaudeHome moved under CCMORPH_STATE_DIR: %q, want %q", got, want)
	}

	// Relative CCMORPH_HOME resolves to an absolute cleaned path.
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("CCMORPH_HOME", "rel-ccmorph-home")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := CcmorphHome(), filepath.Join(wd, "rel-ccmorph-home"); got != want {
		t.Errorf("relative CcmorphHome = %q, want %q", got, want)
	}
}

func TestLexistsCountsABrokenSymlink(t *testing.T) { // #520: the Lstat half of the predicate pair
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken")
	if err := os.Symlink(filepath.Join(dir, "gone"), broken); err != nil {
		t.Fatal(err)
	}
	if !Lexists(broken) || Exists(broken) {
		t.Errorf("a broken symlink: Lexists %v, Exists %v; want true, false",
			Lexists(broken), Exists(broken))
	}
	if !Lexists(real) || !Exists(real) {
		t.Errorf("a real file: Lexists %v, Exists %v; want true, true",
			Lexists(real), Exists(real))
	}
	if Lexists(filepath.Join(dir, "gone")) {
		t.Error("a missing path does not lexist")
	}
}

func TestIsRegularRefusesSymlinks(t *testing.T) { // GH-1791: IsFile's follow is wrong where a link must not be read; IsRegular reads the name's own file
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken")
	if err := os.Symlink(filepath.Join(dir, "gone"), broken); err != nil {
		t.Fatal(err)
	}
	if !IsRegular(file) {
		t.Error("a regular file is regular")
	}
	if IsRegular(link) {
		t.Error("a symlink to a regular file is not a regular file: IsFile follows the link, IsRegular refuses it")
	}
	if IsRegular(broken) {
		t.Error("a broken symlink is not a regular file")
	}
	if IsRegular(dir) {
		t.Error("a directory is not a regular file")
	}
	if IsRegular(filepath.Join(dir, "missing")) {
		t.Error("a missing path is not a regular file")
	}
}

func TestIsExecutableReadsModeBitsThroughLinks(t *testing.T) { // GH-1796: the 0o111 question three launch gates hand-rolled; Stat follows links, so a linked binary answers as its target
	dir := t.TempDir()
	exec := filepath.Join(dir, "exec")
	if err := os.WriteFile(exec, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(exec, 0o755); err != nil { // pin the mode: WriteFile filters it through the host umask
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(exec, link); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken")
	if err := os.Symlink(filepath.Join(dir, "gone"), broken); err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(dir, "d")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if !IsExecutable(exec) {
		t.Error("a file with an exec bit is executable")
	}
	if IsExecutable(file) {
		t.Error("a file without an exec bit is not executable")
	}
	if !IsExecutable(link) {
		t.Error("a symlink to an executable is executable: IsExecutable follows the link where IsRegular refuses it")
	}
	if IsExecutable(broken) {
		t.Error("a broken symlink is not executable: the Stat fails, as it did in the hand-rolled check")
	}
	if IsExecutable(filepath.Join(dir, "missing")) {
		t.Error("a missing path is not executable")
	}
	if !IsExecutable(d) {
		t.Error("a directory with exec bits answers true: the predicate reads mode bits, as the three replaced checks did")
	}
}

func TestResolve(t *testing.T) { // #520: symlinks followed, a missing tail kept, an unset path unset
	// The fixture sits on the resolved temp root: a runner may spell TMPDIR
	// through a symlink (/var → /private/var on macOS) that EvalSymlinks —
	// Resolve's own rule — folds away, and these assertions compare spellings.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("d", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if got, want := Resolve(filepath.Join(dir, "link")), filepath.Join(dir, "d"); got != want {
		t.Errorf("a symlink: %s, want %s", got, want)
	}
	missing := filepath.Join(dir, "gone", "tail")
	if got, want := Resolve(missing), missing; got != want {
		t.Errorf("a missing tail: %s, want the absolute path %s", got, want)
	}
	if got := Resolve(""); got != "" {
		t.Errorf("an unset path: %q, want empty", got)
	}
}

func TestResolveFollowsExistingSymlinkBeforeDotDotAndCleansOnlyMissingTail(t *testing.T) {
	// The contract GH-2255 pins: the OS walks a symlink before a later `..`,
	// so `lex/link/../box` names physical/target/box even while its tail is
	// missing. Lexical cleaning would silently name lex/box instead.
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

	if got, want := Resolve(spelling), filepath.Join(physical, "box"); got != want {
		t.Errorf("symlink then .. with missing box: %s, want %s", got, want)
	} else if _, err := os.Stat(filepath.Join(base, "lex", "box")); !os.IsNotExist(err) {
		t.Errorf("lexical lex/box unexpectedly exists: %v", err)
	}

	// Existing target and a nonexistent tail must agree on the same physical
	// box, including a `..` inside the missing tail itself.
	if err := os.MkdirAll(filepath.Join(physical, "box", "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := Resolve(spelling), filepath.Join(physical, "box"); got != want {
		t.Errorf("symlink then .. with existing box: %s, want %s", got, want)
	}
	if got, want := Resolve(spelling+"/state/usage"), filepath.Join(physical, "box", "state", "usage"); got != want {
		t.Errorf("missing state/usage tail: %s, want %s", got, want)
	}
	if got, want := Resolve(spelling+"/state/a/../b/"), filepath.Join(physical, "box", "state", "b"); got != want {
		t.Errorf("missing tail with internal .. and trailing slash: %s, want %s", got, want)
	}

	// A relative spelling anchors at the cwd, but still follows the symlink
	// before the `..`.
	t.Chdir(base)
	if got, want := Resolve("lex/link/../box"), filepath.Join(physical, "box"); got != want {
		t.Errorf("relative symlink then ..: %s, want %s", got, want)
	}
	fresh := filepath.Join(physical, "fresh", "state")
	if got, want := Resolve("lex/link/../fresh/state"), fresh; got != want {
		t.Errorf("relative fresh nonexistent root: %s, want %s", got, want)
	}

	// Trailing slash and `.` on an existing symlink-plus-dotdot also resolve
	// physically, not lexically.
	if got, want := Resolve(base+"/lex/link/.././"), physical; got != want {
		t.Errorf("symlink then .. with trailing /.: %s, want %s", got, want)
	}
}

func TestResolveLoopFallsBackToCleanedAbsolutePath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(base, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if got, want := Resolve(loop+"/tail/../end"), filepath.Join(base, "loop", "end"); got != want {
		t.Errorf("looping symlink fallback: %s, want the cleaned absolute path %s", got, want)
	}
}

func TestCcmorphHomeResolvesSymlinkBeforeDotDotForAllRoots(t *testing.T) {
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
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("HOME", "/readonly/home")
	t.Setenv("XDG_CONFIG_HOME", "/readonly/home/.config")
	t.Setenv("XDG_STATE_HOME", "/readonly/home/.local/state")
	t.Setenv("CCMORPH_HOME", base+"/lex/link/../box")

	wantHome := filepath.Join(physical, "box")
	if got := CcmorphHome(); got != wantHome {
		t.Errorf("CcmorphHome = %q, want %q", got, wantHome)
	}
	for _, tc := range []struct{ name, got, want string }{
		{"ProfileRoot", ProfileRoot(), filepath.Join(wantHome, "config")},
		{"ProfileRootSpelling", ProfileRootSpelling(), filepath.Join(wantHome, "config")},
		{"StateDir", StateDir(), filepath.Join(wantHome, "state")},
		{"StateDirSpelling", StateDirSpelling(), filepath.Join(wantHome, "state")},
		{"ClaudeHome", ClaudeHome(), filepath.Join(wantHome, "claude")},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}

	// The same spelling relative to the cwd resolves to the same root.
	t.Chdir(base)
	t.Setenv("CCMORPH_HOME", "lex/link/../box")
	if got := CcmorphHome(); got != wantHome {
		t.Errorf("relative CcmorphHome = %q, want %q", got, wantHome)
	}
	if got := StateDirSpelling(); got != filepath.Join(wantHome, "state") {
		t.Errorf("relative StateDirSpelling = %q, want %q", got, filepath.Join(wantHome, "state"))
	}
}

// #562: cli and shim each spelled a same-file rule and drifted apart on
// symlinks. The two semantics are both wanted, so they are split and named:
// SameFile follows a link — a native link to the same file gives way — and
// SameInode reads the name's own file, the claim a move's hardlink pair
// leaves. Hardlinks, where the two rules agree, are pinned too.
func TestSameFileFollowsLinksAndSameInodeReadsTheName(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "row")
	if err := os.WriteFile(file, []byte("a row\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("another row\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard")
	if err := os.Link(file, hard); err != nil {
		t.Fatal(err)
	}
	if !SameFile(link, file) {
		t.Error("SameFile must follow a link to the file it names")
	}
	if SameInode(link, file) {
		t.Error("SameInode must read the link's own file, not the one it points at")
	}
	if !SameFile(hard, file) || !SameInode(hard, file) {
		t.Error("a hardlink pair is one file under both rules")
	}
	if SameFile(file, other) || SameInode(file, other) {
		t.Error("two files are never one file")
	}
	missing := filepath.Join(dir, "missing")
	if SameFile(file, missing) || SameInode(file, missing) {
		t.Error("a missing path is never one file with one that exists")
	}
}

func TestSpelledFromHome(t *testing.T) { // #731: one ~/ spelling for the help pages and quota's receipts footer
	t.Setenv("HOME", "/home/u")
	for in, want := range map[string]string{
		"/home/u/.local/state/ccmorph/usage": "~/.local/state/ccmorph/usage",
		"/home/u/a/../b/":                    "~/b",
		"/home/user2/x":                      "/home/user2/x",
		"/srv/state/ccmorph/usage":           "/srv/state/ccmorph/usage",
		"/home/u":                            "/home/u",
	} {
		if got := SpelledFromHome(in); got != want {
			t.Errorf("SpelledFromHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCcmorphRunsTheCoreAsTheCommand(t *testing.T) {
	t.Setenv("CCMORPH_LIB_DIR", "/somewhere/lib")
	cmd := Ccmorph(context.Background(), "_env", "p; nope")
	if cmd.Path != "/somewhere/libexec/ccmorph-core" || !slices.Equal(cmd.Args, []string{"ccmorph", "_env", "p; nope"}) {
		t.Fatalf("path %q args %q", cmd.Path, cmd.Args)
	}
}
