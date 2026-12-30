package paths

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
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
	base := t.TempDir()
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

// SameFile follows symlinks and recognizes hard links.
func TestSameFileFollowsLinks(t *testing.T) {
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
	if !SameFile(hard, file) {
		t.Error("a hardlink pair is one file")
	}
	if SameFile(file, other) {
		t.Error("two files are never one file")
	}
	missing := filepath.Join(dir, "missing")
	if SameFile(file, missing) {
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

func TestAnchorRootEnv(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_HOME", " rel-home/../anchored-home ")
	t.Setenv("CCMORPH_STATE_DIR", "rel-state")
	t.Setenv("CCMORPH_LIB_DIR", "rel-lib")
	t.Setenv("XDG_CONFIG_HOME", "rel-xdg-cfg")
	t.Setenv("XDG_STATE_HOME", "rel-xdg-state")
	AnchorRootEnv()
	for name, want := range map[string]string{
		"CCMORPH_HOME":      filepath.Join(cwd, "anchored-home"),
		"CCMORPH_STATE_DIR": filepath.Join(cwd, "rel-state"),
		"CCMORPH_LIB_DIR":   filepath.Join(cwd, "rel-lib"),
		"XDG_CONFIG_HOME":   filepath.Join(cwd, "rel-xdg-cfg"),
		"XDG_STATE_HOME":    filepath.Join(cwd, "rel-xdg-state"),
	} {
		if got := os.Getenv(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	t.Setenv("CCMORPH_HOME", "   ")
	t.Setenv("CCMORPH_STATE_DIR", "")
	AnchorRootEnv()
	if got := os.Getenv("CCMORPH_HOME"); got != "   " {
		t.Fatalf("whitespace CCMORPH_HOME mutated to %q", got)
	}

	// Symlinked prefix before `..` resolves physically (never lexically), while
	// a symlinked final component stays un-dereferenced so root checks see it.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realInner := filepath.Join(base, "real", "inner")
	realCfg := filepath.Join(base, "real", "cfg")
	work := filepath.Join(base, "work")
	for _, dir := range []string{realInner, realCfg, work} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realInner, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	leafTarget := filepath.Join(base, "leaf-target")
	if err := os.MkdirAll(leafTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	leafLink := filepath.Join(base, "real", "leaf-link")
	if err := os.Symlink(leafTarget, leafLink); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "link/../cfg")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(work, "link")+"/../cfg")
	t.Setenv("XDG_STATE_HOME", filepath.Join(work, "link")+"/../leaf-link")
	AnchorRootEnv()
	if got := os.Getenv("CCMORPH_STATE_DIR"); got != realCfg {
		t.Fatalf("relative symlink/.. CCMORPH_STATE_DIR = %q, want %q", got, realCfg)
	}
	if got, want := ProfileRoot(), realCfg; got != want || ProfileRootSpelling() != want {
		t.Fatalf("ProfileRoot=%q Spelling=%q, want both %q", got, ProfileRootSpelling(), want)
	}
	// Absolute symlink/.. keeps its env spelling for uninstall reports while
	// ProfileRoot and StateDir resolve `symlink/..` physically and leave a
	// symlinked final component un-dereferenced.
	t.Setenv("CCMORPH_STATE_DIR", "")
	if got, want := ProfileRoot(), filepath.Join(realCfg, "ccmorph"); got != want {
		t.Fatalf("absolute symlink/.. ProfileRoot = %q, want %q", got, want)
	}
	if got, want := StateDir(), filepath.Join(leafLink, "ccmorph"); got != want {
		t.Fatalf("symlinked final component StateDir = %q, want un-dereferenced %q", got, want)
	}
	if got := AnchorPath(filepath.Join(work, "link") + "/../leaf-link"); got != leafLink {
		t.Fatalf("AnchorPath final symlink = %q, want %q", got, leafLink)
	}

	// Whitespace-padded absolute root vars trim consistently across AnchorRootEnv
	// and *Spelling readers so uninstall and runtime never split.
	t.Setenv("CCMORPH_STATE_DIR", "  "+realCfg+"  ")
	t.Setenv("XDG_STATE_HOME", "  "+realCfg+"  ")
	if got := ProfileRootSpelling(); got != realCfg {
		t.Fatalf("padded ProfileRootSpelling = %q, want %q", got, realCfg)
	}
	if got := StateDirSpelling(); got != realCfg+"/ccmorph" {
		t.Fatalf("padded StateDirSpelling = %q, want %q", got, realCfg+"/ccmorph")
	}
	AnchorRootEnv()
	if got := os.Getenv("CCMORPH_STATE_DIR"); got != realCfg {
		t.Fatalf("AnchorRootEnv padded CCMORPH_STATE_DIR = %q, want %q", got, realCfg)
	}
	if got, err := ResolveReal(filepath.Join(work, "link") + "/../missing-tail/sub"); err != nil || got != filepath.Join(base, "real", "missing-tail", "sub") {
		t.Fatalf("ResolveReal missing tail = (%q, %v)", got, err)
	}

	// AnchorPath and ResolveReal are pure filesystem helpers: trailing spaces
	// in real directory names must never be trimmed.
	spaced := filepath.Join(base, "proj ")
	if err := os.MkdirAll(spaced, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := AnchorPath(spaced); got != spaced {
		t.Fatalf("AnchorPath trimmed spaced path: got %q, want %q", got, spaced)
	}
	if got, err := ResolveReal(spaced); err != nil || got != spaced {
		t.Fatalf("ResolveReal trimmed spaced path: got (%q, %v), want %q", got, err, spaced)
	}

	// HOME with symlink/.. must resolve ProfileRoot, StateDir, and ClaudeHome
	// to the same physical home tree; unset HOME must never return a relative
	// StateDir.
	t.Setenv("CCMORPH_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", filepath.Join(work, "link")+"/../home")
	wantHome := filepath.Join(base, "real", "home")
	if got := ProfileRoot(); got != filepath.Join(wantHome, ".config", "ccmorph") {
		t.Fatalf("symlink/.. HOME ProfileRoot = %q, want %q", got, filepath.Join(wantHome, ".config", "ccmorph"))
	}
	if got := StateDir(); got != filepath.Join(wantHome, ".local", "state", "ccmorph") {
		t.Fatalf("symlink/.. HOME StateDir = %q, want %q", got, filepath.Join(wantHome, ".local", "state", "ccmorph"))
	}
	if got := ClaudeHome(); got != filepath.Join(wantHome, ".claude") {
		t.Fatalf("symlink/.. HOME ClaudeHome = %q, want %q", got, filepath.Join(wantHome, ".claude"))
	}
	if acct := AccountHome(); acct != "" {
		t.Setenv("HOME", "")
		if got := StateDir(); !filepath.IsAbs(got) || got != filepath.Join(AnchorPath(acct), ".local", "state", "ccmorph") {
			t.Fatalf("unset HOME StateDir = %q, want absolute under %q", got, acct)
		}
	}
}

func TestHomePathsAndSpellings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")

	if got, want := ClaudeHome(), filepath.Join(home, ".claude"); got != want {
		t.Errorf("ClaudeHome() = %q, want %q", got, want)
	}
	if got, want := ClaudeHomeFor("/alt/home"), "/alt/home/.claude"; got != want {
		t.Errorf("ClaudeHomeFor = %q, want %q", got, want)
	}
	if got, want := ProfileRoot(), filepath.Join(home, ".config", "ccmorph"); got != want {
		t.Errorf("ProfileRoot() default = %q, want %q", got, want)
	}
	if got, want := InstallerSpelling("lib"), home+"/.config/ccmorph/lib"; got != want {
		t.Errorf("InstallerSpelling default = %q, want %q", got, want)
	}
	if got, want := ProfileRootSpelling(), home+"/.config/ccmorph"; got != want {
		t.Errorf("ProfileRootSpelling default = %q, want %q", got, want)
	}
	if got, want := StateDirSpelling(), home+"/.local/state/ccmorph"; got != want {
		t.Errorf("StateDirSpelling default = %q, want %q", got, want)
	}

	t.Setenv("XDG_CONFIG_HOME", "/xdg/cfg")
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if got := ProfileRoot(); got != "/xdg/cfg/ccmorph" {
		t.Errorf("ProfileRoot() XDG = %q", got)
	}
	if got := InstallerSpelling("lib"); got != "/xdg/cfg/ccmorph/lib" {
		t.Errorf("InstallerSpelling XDG = %q", got)
	}
	if got := ProfileRootSpelling(); got != "/xdg/cfg/ccmorph" {
		t.Errorf("ProfileRootSpelling XDG = %q", got)
	}
	if got := StateDirSpelling(); got != "/xdg/state/ccmorph" {
		t.Errorf("StateDirSpelling XDG = %q", got)
	}

	t.Setenv("CCMORPH_STATE_DIR", "/override/profiles/")
	if got := ProfileRoot(); got != "/override/profiles" {
		t.Errorf("ProfileRoot() override = %q", got)
	}
	if got := ProfileRootSpelling(); got != "/override/profiles/" {
		t.Errorf("ProfileRootSpelling override = %q", got)
	}

	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("CCMORPH_STATE_DIR", "")
	if got := InstallerSpelling("lib"); got != "" {
		t.Errorf("InstallerSpelling with unset HOME/XDG = %q, want empty", got)
	}
	home = AccountHome()
	if home == "" {
		t.Skip("no account home available")
	}
	gotHome, err := HomeErr()
	if err != nil || gotHome != home {
		t.Fatalf("HomeErr() fallback = (%q, %v), want (%q, nil)", gotHome, err, home)
	}
	if got := StateDirSpelling(); got != home+"/.local/state/ccmorph" || os.Getenv("HOME") != home {
		t.Errorf("StateDirSpelling after AccountHome fallback = %q", got)
	}
}

func TestPredicatesAndLiveUpgrade(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if !IsDir(sub) || IsDir(file) || IsDir(filepath.Join(dir, "missing")) {
		t.Error("IsDir mismatch")
	}
	if !IsFile(file) || !IsFile(link) || IsFile(sub) || IsFile(filepath.Join(dir, "missing")) {
		t.Error("IsFile mismatch")
	}
	if !IsSymlink(link) || IsSymlink(file) || IsSymlink(filepath.Join(dir, "missing")) {
		t.Error("IsSymlink mismatch")
	}

	lockPath := filepath.Join(dir, "live.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !FlockWithin(f, syscall.LOCK_SH) {
		t.Fatal("FlockWithin shared failed")
	}
	if upgraded, _ := TryUpgradeLive(f); !upgraded {
		t.Fatal("TryUpgradeLive uncontended returned false")
	}
	// Contended upgrade fails and restores shared lock.
	f2, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if !FlockWithin(f, syscall.LOCK_SH) {
		t.Fatal("re-acquire shared lock on f failed")
	}
	if !FlockWithin(f2, syscall.LOCK_SH) {
		t.Fatal("acquire shared lock on f2 failed")
	}
	if upgraded, restored := TryUpgradeLive(f); upgraded || !restored {
		t.Fatalf("TryUpgradeLive contended = (%v, %v), want (false, true)", upgraded, restored)
	}
}

func TestUsageStoreHelpers(t *testing.T) {
	if !IsDayName("2026-12-29") || IsDayName("2026-13-40") || IsDayName("not-a-day") {
		t.Error("IsDayName mismatch")
	}
	if !IsReceiptName("row.json") || IsReceiptName("._row.json") || IsReceiptName("row.txt") {
		t.Error("IsReceiptName mismatch")
	}
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	if got := UsageOpenFrom(now); got != "2026-12-28" {
		t.Errorf("UsageOpenFrom = %q, want 2026-12-28", got)
	}

	dir := t.TempDir()
	ad := filepath.Join(dir, "._sidecar.json")
	keep := filepath.Join(dir, "._notmagic.json")
	if err := os.WriteFile(ad, []byte{0x00, 0x05, 0x16, 0x07, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	SweepAppleDouble(dir)
	if Exists(ad) {
		t.Error("SweepAppleDouble did not remove AppleDouble file")
	}
	if !Exists(keep) {
		t.Error("SweepAppleDouble removed non-AppleDouble dotfile")
	}
	SweepAppleDouble(filepath.Join(dir, "nonexistent"))

	if got := DayNames(filepath.Join(dir, "missing"), "2026-01-01", "2026-12-31"); got != nil {
		t.Errorf("DayNames missing dir = %v, want nil", got)
	}
	if err := os.Mkdir(filepath.Join(dir, "2026-12-20"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-21.jsonl"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-22.jsonl.idx"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-25.txt"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "2026-12-29"), 0o700); err != nil {
		t.Fatal(err)
	}
	gotDays := DayNames(dir, "2026-12-20", "2026-12-26")
	wantDays := []string{"2026-12-20", "2026-12-21", "2026-12-22"}
	if !slices.Equal(gotDays, wantDays) {
		t.Errorf("DayNames = %v, want %v", gotDays, wantDays)
	}

	info, err := os.Stat(filepath.Join(dir, "2026-12-21.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := UsageFileStamp(info); !ok {
		t.Error("UsageFileStamp on regular file returned !ok")
	}
	if _, ok := UsageFileStamp(nil); ok {
		t.Error("UsageFileStamp(nil) returned ok")
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-21.jsonl.idx"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	st, ok := UsageArchiveStamp(filepath.Join(dir, "2026-12-21.jsonl"))
	if !ok || st.String() == "" {
		t.Errorf("UsageArchiveStamp = (%+v, %v), want ok with non-empty String()", st, ok)
	}
}
