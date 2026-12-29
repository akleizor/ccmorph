package rc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mapGetenv(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func canonicalPath(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", path, err)
	}
	real, err = filepath.Abs(real)
	if err != nil {
		t.Fatalf("abs %s: %v", real, err)
	}
	return real
}

func wantStamp(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fmt.Sprintf("%s:%d:%d", canonicalPath(t, path), fi.ModTime().UnixNano(), fi.Size())
}

func joinWithoutCleaning(base string, elems ...string) string {
	for _, elem := range elems {
		if strings.HasSuffix(base, "/") {
			base += elem
		} else {
			base += "/" + elem
		}
	}
	return base
}

func assertStatePaths(t *testing.T, state StatePaths, wantRoot string) {
	t.Helper()
	bridge := joinWithoutCleaning(wantRoot, "profiles", ".rc-bridge")
	checks := []struct{ name, got, want string }{
		{"StateRoot", state.StateRoot, wantRoot},
		{"Bridge", state.Bridge, bridge},
		{"Edges", state.Edges, joinWithoutCleaning(bridge, "edges")},
		{"Logs", state.Logs, joinWithoutCleaning(bridge, "logs")},
		{"Config", state.Config, joinWithoutCleaning(wantRoot, "rc-hosts")},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

func repoLayout(t *testing.T) (root, script, core string) {
	t.Helper()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", realRoot, err)
	}
	root = filepath.Join(base, "repo")
	if err := os.Symlink(realRoot, root); err != nil {
		t.Fatalf("symlink %s: %v", root, err)
	}
	script = filepath.Join(root, "addons", "remote-control", "ccmorph-rc")
	core = filepath.Join(root, "libexec", "ccmorph-core")
	writeTestFile(t, script, "#!/usr/bin/env python3\n")
	writeTestFile(t, core, "#!/bin/sh\nexit 0\n")
	return root, script, core
}

func TestInstallRootCloneLayout(t *testing.T) {
	root, script, core := repoLayout(t)
	install, err := ResolveInstall(script, mapGetenv(nil))
	if err != nil {
		t.Fatalf("ResolveInstall: %v", err)
	}
	for _, c := range []struct{ name, got, want string }{
		{"Here", install.Here, filepath.Join(root, "addons", "remote-control")},
		{"InstallRoot", install.InstallRoot, root},
		{"LibDir", install.LibDir, filepath.Join(root, "lib")},
		{"CorePath", install.CorePath, core},
		{"ResolvedCore", install.ResolvedCore(), canonicalPath(t, core)},
		{"CoreStamp", install.CoreStamp(), wantStamp(t, core)},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

func TestInstallRootHomebrewOptSymlink(t *testing.T) {
	prefix := t.TempDir()
	cellarVersion := filepath.Join(prefix, "Cellar", "ccmorph", "1.2.3")
	realScript := filepath.Join(cellarVersion, "libexec", "addons", "remote-control", "ccmorph-rc")
	realCore := filepath.Join(cellarVersion, "libexec", "libexec", "ccmorph-core")
	writeTestFile(t, realScript, "#!/usr/bin/env python3\n")
	writeTestFile(t, realCore, "#!/bin/sh\nexit 0\n")

	opt := filepath.Join(prefix, "opt", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cellarVersion, opt); err != nil {
		t.Fatalf("symlink opt: %v", err)
	}
	script := filepath.Join(opt, "libexec", "addons", "remote-control", "ccmorph-rc")

	install, err := ResolveInstall(script, mapGetenv(nil))
	if err != nil {
		t.Fatalf("ResolveInstall: %v", err)
	}
	wantHere := filepath.Join(opt, "libexec", "addons", "remote-control")
	wantCore := filepath.Join(opt, "libexec", "libexec", "ccmorph-core")
	for _, c := range []struct{ name, got, want string }{
		{"Here", install.Here, wantHere},
		{"InstallRoot", install.InstallRoot, filepath.Join(opt, "libexec")},
		{"LibDir", install.LibDir, filepath.Join(opt, "libexec", "lib")},
		{"CorePath", install.CorePath, wantCore},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want logical opt path %q", c.name, c.got, c.want)
		}
		if strings.Contains(c.got, "Cellar") {
			t.Errorf("%s must preserve opt symlink, got Cellar path %q", c.name, c.got)
		}
	}
	if got, want := install.ResolvedCore(), canonicalPath(t, realCore); got != want {
		t.Errorf("ResolvedCore = %q, want Cellar identity %q", got, want)
	}
	if got, want := install.CoreStamp(), wantStamp(t, realCore); got != want {
		t.Errorf("CoreStamp = %q, want %q", got, want)
	}
}

func TestInstallRootLocalBinCommandLinks(t *testing.T) {
	root, script, core := repoLayout(t)
	bin := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	absLink := filepath.Join(bin, "ccmorph-rc-abs")
	if err := os.Symlink(script, absLink); err != nil {
		t.Fatalf("symlink abs: %v", err)
	}
	relTarget, err := filepath.Rel(bin, script)
	if err != nil {
		t.Fatal(err)
	}
	relLink := filepath.Join(bin, "ccmorph-rc-rel")
	if err := os.Symlink(relTarget, relLink); err != nil {
		t.Fatalf("symlink rel: %v", err)
	}

	for _, link := range []string{absLink, relLink} {
		install, err := ResolveInstall(link, mapGetenv(nil))
		if err != nil {
			t.Fatalf("ResolveInstall(%s): %v", filepath.Base(link), err)
		}
		if got, want := install.Here, filepath.Join(root, "addons", "remote-control"); got != want {
			t.Errorf("%s: Here = %q, want %q", filepath.Base(link), got, want)
		}
		if got, want := install.InstallRoot, root; got != want {
			t.Errorf("%s: InstallRoot = %q, want %q", filepath.Base(link), got, want)
		}
		if got, want := install.CorePath, core; got != want {
			t.Errorf("%s: CorePath = %q, want %q", filepath.Base(link), got, want)
		}
	}
}

func TestInstallRootCCMORPHLibDirOverride(t *testing.T) {
	root, script, defaultCore := repoLayout(t)
	alt := filepath.Join(t.TempDir(), "alt")
	altCore := filepath.Join(alt, "libexec", "ccmorph-core")
	writeTestFile(t, altCore, "#!/bin/sh\nexit 1\n")
	env := map[string]string{"CCMORPH_LIB_DIR": filepath.Join(alt, "lib") + string(filepath.Separator)}

	install, err := ResolveInstall(script, mapGetenv(env))
	if err != nil {
		t.Fatalf("ResolveInstall: %v", err)
	}
	for _, c := range []struct{ name, got, want string }{
		{"InstallRoot", install.InstallRoot, root},
		{"Here", install.Here, filepath.Join(root, "addons", "remote-control")},
		{"LibDir", install.LibDir, filepath.Join(alt, "lib")},
		{"CorePath", install.CorePath, altCore},
		{"ResolvedCore", install.ResolvedCore(), canonicalPath(t, altCore)},
		{"CoreStamp", install.CoreStamp(), wantStamp(t, altCore)},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if install.CoreStamp() == wantStamp(t, defaultCore) {
		t.Error("override stamp must not equal default core stamp")
	}
}

func TestInstallRootOverrideDotDotFollowsSymlink(t *testing.T) {
	repoRoot, script, _ := repoLayout(t)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	deep := filepath.Join(real, "deep")
	core := filepath.Join(real, "libexec", "ccmorph-core")
	writeTestFile(t, core, "#!/bin/sh\nexit 0\n")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatalf("symlink link: %v", err)
	}
	libOverride := joinWithoutCleaning(link, "..", "lib")
	install, err := ResolveInstall(script, mapGetenv(map[string]string{"CCMORPH_LIB_DIR": libOverride + "/"}))
	if err != nil {
		t.Fatalf("ResolveInstall: %v", err)
	}
	wantReal := canonicalPath(t, real)
	wantLib := filepath.Join(wantReal, "lib")
	wantCore := filepath.Join(wantReal, "libexec", "ccmorph-core")
	for _, c := range []struct{ name, got, want string }{
		{"InstallRoot", install.InstallRoot, repoRoot},
		{"LibDir", install.LibDir, wantLib},
		{"CorePath", install.CorePath, wantCore},
		{"ResolvedCore", install.ResolvedCore(), canonicalPath(t, core)},
		{"CoreStamp", install.CoreStamp(), wantStamp(t, core)},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if _, err := os.Stat(install.CorePath); err != nil {
		t.Errorf("Stat(%s) = %v, want the symlink dotdot target", install.CorePath, err)
	}
	if _, err := os.Stat(filepath.Join(base, "libexec", "ccmorph-core")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lexically cleaned core path exists (err=%v); dotdot was collapsed", err)
	}
}

func TestInstallRootCoreStampInvalidation(t *testing.T) {
	prefix := t.TempDir()
	v1 := filepath.Join(prefix, "Cellar", "ccmorph", "1.0.0")
	v2 := filepath.Join(prefix, "Cellar", "ccmorph", "2.0.0")
	scriptV1 := filepath.Join(v1, "libexec", "addons", "remote-control", "ccmorph-rc")
	coreV1 := filepath.Join(v1, "libexec", "libexec", "ccmorph-core")
	scriptV2 := filepath.Join(v2, "libexec", "addons", "remote-control", "ccmorph-rc")
	coreV2 := filepath.Join(v2, "libexec", "libexec", "ccmorph-core")
	writeTestFile(t, scriptV1, "#!/usr/bin/env python3\n")
	writeTestFile(t, coreV1, "v1\n")
	writeTestFile(t, scriptV2, "#!/usr/bin/env python3\n")
	writeTestFile(t, coreV2, "v2-longer\n")
	t0 := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(coreV1, t0, t0); err != nil {
		t.Fatal(err)
	}
	opt := filepath.Join(prefix, "opt", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, opt); err != nil {
		t.Fatalf("symlink opt v1: %v", err)
	}
	script := filepath.Join(opt, "libexec", "addons", "remote-control", "ccmorph-rc")
	install, err := ResolveInstall(script, mapGetenv(nil))
	if err != nil {
		t.Fatalf("ResolveInstall v1: %v", err)
	}
	stamp1 := install.CoreStamp()
	if stamp1 == "" || stamp1 != wantStamp(t, coreV1) {
		t.Fatalf("stamp1 = %q, want %q", stamp1, wantStamp(t, coreV1))
	}

	// Touching mtime alone must invalidate the stamp.
	t1 := t0.Add(time.Hour)
	if err := os.Chtimes(coreV1, t1, t1); err != nil {
		t.Fatal(err)
	}
	if got, want := install.CoreStamp(), wantStamp(t, coreV1); got == stamp1 || got != want {
		t.Errorf("stamp after touch = %q, want %q (changed from %q)", got, want, stamp1)
	}

	// Upgrading the Cellar target behind opt must change both identity and stamp.
	if err := os.Remove(opt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2, opt); err != nil {
		t.Fatalf("symlink opt v2: %v", err)
	}
	upgraded, err := ResolveInstall(script, mapGetenv(nil))
	if err != nil {
		t.Fatalf("ResolveInstall v2: %v", err)
	}
	if got := upgraded.ResolvedCore(); !strings.Contains(got, filepath.Join("Cellar", "ccmorph", "2.0.0")) {
		t.Errorf("ResolvedCore after upgrade = %q, want v2 identity", got)
	}
	if got, want := upgraded.CoreStamp(), wantStamp(t, coreV2); got != want || got == stamp1 {
		t.Errorf("stamp after upgrade = %q, want %q (changed from %q)", got, want, stamp1)
	}
}

func TestInstallRootMissingCoreStamp(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "addons", "remote-control", "ccmorph-rc")
	writeTestFile(t, script, "#!/usr/bin/env python3\n")
	install, err := ResolveInstall(script, mapGetenv(nil))
	if err != nil {
		t.Fatalf("ResolveInstall: %v", err)
	}
	if got := install.ResolvedCore(); got != "" {
		t.Errorf("ResolvedCore = %q, want empty for missing core", got)
	}
	if got := install.CoreStamp(); got != "" {
		t.Errorf("CoreStamp = %q, want empty for missing core", got)
	}
}

func TestPathsStateRootPrecedence(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"state dir overrides xdg and home", map[string]string{"CCMORPH_STATE_DIR": "/custom/rc-state", "CCMORPH_HOME": "/custom/home", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"}, "/custom/rc-state"},
		{"ccmorph home overrides xdg and home", map[string]string{"CCMORPH_STATE_DIR": "", "CCMORPH_HOME": "/custom/home/", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"}, "/custom/home/config"},
		{"state dir trims padding and cleans nonexistent dotdot", map[string]string{"CCMORPH_STATE_DIR": " /custom//a/./../state/ ", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"}, "/custom/state"},
		{"xdg config home when state dir empty", map[string]string{"CCMORPH_STATE_DIR": "", "XDG_CONFIG_HOME": "/xdg/link/../config/", "HOME": "/home/u"}, "/xdg/config/ccmorph"},
		{"home fallback when xdg empty", map[string]string{"XDG_CONFIG_HOME": "", "HOME": "/home/link/../u/"}, "/home/u/.config/ccmorph"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := mapGetenv(tc.env)
			root, err := StateRootFromEnv(getenv)
			if err != nil {
				t.Fatalf("StateRootFromEnv: %v", err)
			}
			if root != tc.want {
				t.Errorf("StateRootFromEnv = %q, want %q", root, tc.want)
			}
			state, err := ResolveState(getenv)
			if err != nil {
				t.Fatalf("ResolveState: %v", err)
			}
			assertStatePaths(t, state, tc.want)
		})
	}
}

func TestPathsOverrideDotDotFollowsSymlink(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	deep := filepath.Join(real, "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatalf("symlink link: %v", err)
	}
	linkDotDot := joinWithoutCleaning(link, "..")

	wantReal := canonicalPath(t, real)
	cases := []struct {
		name     string
		env      map[string]string
		wantRoot string
		wantReal string
		oldClean string
	}{
		{"CCMORPH_STATE_DIR", map[string]string{"CCMORPH_STATE_DIR": joinWithoutCleaning(linkDotDot, "state")}, filepath.Join(wantReal, "state"), filepath.Join(real, "state"), filepath.Join(base, "state")},
		{"XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": joinWithoutCleaning(linkDotDot, "xdg"), "HOME": filepath.Join(base, "unused-home")}, filepath.Join(wantReal, "xdg", "ccmorph"), filepath.Join(real, "xdg", "ccmorph"), filepath.Join(base, "xdg", "ccmorph")},
		{"HOME fallback", map[string]string{"HOME": joinWithoutCleaning(linkDotDot, "home")}, filepath.Join(wantReal, "home", ".config", "ccmorph"), filepath.Join(real, "home", ".config", "ccmorph"), filepath.Join(base, "home", ".config", "ccmorph")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, err := ResolveState(mapGetenv(tc.env))
			if err != nil {
				t.Fatalf("ResolveState: %v", err)
			}
			assertStatePaths(t, state, tc.wantRoot)
			if err := os.MkdirAll(state.Bridge, 0o755); err != nil {
				t.Fatalf("MkdirAll(%s): %v", state.Bridge, err)
			}
			realBridge := filepath.Join(tc.wantReal, "profiles", ".rc-bridge")
			if fi, err := os.Stat(realBridge); err != nil || !fi.IsDir() {
				t.Errorf("filesystem bridge %s: fi=%v err=%v", realBridge, fi, err)
			}
			if _, err := os.Stat(tc.oldClean); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("lexically cleaned path %s exists (err=%v); dotdot was collapsed", tc.oldClean, err)
			}
		})
	}

	// RC and CLI must compute identical state roots, profiles dirs, and daemon
	// socket/run paths for both symlink/.. and whitespace-padded env values.
	for _, raw := range []string{
		joinWithoutCleaning(linkDotDot, "state"),
		"  " + filepath.Join(wantReal, "state") + "  ",
	} {
		t.Setenv("CCMORPH_STATE_DIR", raw)
		rcRoot, err := StateRootFromEnv(nil)
		if err != nil {
			t.Fatalf("StateRootFromEnv(%q): %v", raw, err)
		}
		cliRoot := paths.ProfileRoot()
		if rcRoot != cliRoot || rcRoot != filepath.Join(wantReal, "state") {
			t.Fatalf("RC root %q != CLI root %q for %q", rcRoot, cliRoot, raw)
		}
		if got, want := daemonclient.DaemonSocketPath(rcRoot), daemonclient.DaemonSocketPath(cliRoot); got != want {
			t.Fatalf("RC socket %q != CLI socket %q", got, want)
		}
		if got, want := daemonclient.DaemonRunDir(rcRoot), daemonclient.DaemonRunDir(cliRoot); got != want {
			t.Fatalf("DaemonRunDir(%q)=%q != %q", rcRoot, got, want)
		}
	}
	if got, want := daemonclient.DaemonRunDir(joinWithoutCleaning(linkDotDot, "state")), daemonclient.DaemonRunDir(filepath.Join(wantReal, "state")); got != want {
		t.Fatalf("DaemonRunDir(symlink/..)=%q != %q", got, want)
	}

	// Real folder names with trailing spaces must stay distinct from their
	// trimmed sibling, and ScriptDir must resolve a relative symlink under a
	// symlinked directory physically.
	plainProj := filepath.Join(wantReal, "proj")
	spacedProj := filepath.Join(wantReal, "proj ")
	for _, dir := range []string{plainProj, spacedProj} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rPlain, err := resolveLogicalPath(plainProj)
	if err != nil {
		t.Fatalf("resolveLogicalPath(plain): %v", err)
	}
	rSpaced, err := resolveLogicalPath(spacedProj)
	if err != nil {
		t.Fatalf("resolveLogicalPath(spaced): %v", err)
	}
	if rSpaced == rPlain || rSpaced != spacedProj {
		t.Fatalf("spaced folder collided: plain=%q spaced=%q want=%q", rPlain, rSpaced, spacedProj)
	}
	scriptTarget := filepath.Join(wantReal, "bin", "ccmorph-rc")
	writeTestFile(t, scriptTarget, "#!/bin/sh\n")
	if err := os.Symlink("../bin/ccmorph-rc", filepath.Join(deep, "rel-rc")); err != nil {
		t.Fatal(err)
	}
	if got, err := ScriptDir(filepath.Join(link, "rel-rc")); err != nil || got != filepath.Join(wantReal, "bin") {
		t.Fatalf("ScriptDir(link/rel-rc) = (%q, %v), want %q", got, err, filepath.Join(wantReal, "bin"))
	}
}

func TestPathsSymlinkLoop(t *testing.T) {
	t.Run("self loop", func(t *testing.T) {
		dir := t.TempDir()
		self := filepath.Join(dir, "self")
		if err := os.Symlink(self, self); err != nil {
			t.Fatalf("symlink self: %v", err)
		}
		_, err := ScriptDir(self)
		if err == nil || !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("ScriptDir self loop error = %v, want ELOOP", err)
		}
		var loopErr *SymlinkLoopError
		if !errors.As(err, &loopErr) || loopErr.Path == "" {
			t.Errorf("error = %v, want *SymlinkLoopError with path", err)
		}
	})

	makeChain := func(t *testing.T, dir string, hops int, target string) string {
		t.Helper()
		names := make([]string, hops)
		for i := range names {
			names[i] = filepath.Join(dir, fmt.Sprintf("link-%02d", i))
		}
		for i := 0; i < hops; i++ {
			to := target
			if i+1 < hops {
				to = names[i+1]
			}
			if err := os.Symlink(to, names[i]); err != nil {
				t.Fatalf("symlink %d: %v", i, err)
			}
		}
		return names[0]
	}

	t.Run("39 links resolve", func(t *testing.T) {
		root, script, core := repoLayout(t)
		first := makeChain(t, t.TempDir(), 39, script)
		install, err := ResolveInstall(first, mapGetenv(nil))
		if err != nil {
			t.Fatalf("ResolveInstall 39 links: %v", err)
		}
		if got, want := install.Here, filepath.Join(root, "addons", "remote-control"); got != want {
			t.Errorf("Here = %q, want %q", got, want)
		}
		if got, want := install.CorePath, core; got != want {
			t.Errorf("CorePath = %q, want %q", got, want)
		}
	})

	t.Run("40 links report ELOOP", func(t *testing.T) {
		_, script, _ := repoLayout(t)
		first := makeChain(t, t.TempDir(), 40, script)
		if _, err := ResolveInstall(first, mapGetenv(nil)); !errors.Is(err, syscall.ELOOP) {
			t.Errorf("ResolveInstall error = %v, want ELOOP", err)
		}
	})

	t.Run("broken final link returns target parent", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "broken")
		target := filepath.Join(dir, "missing", "ccmorph-rc")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		got, err := ScriptDir(link)
		if err != nil {
			t.Fatalf("ScriptDir broken link: %v", err)
		}
		if want := filepath.Dir(target); got != want {
			t.Errorf("ScriptDir = %q, want %q", got, want)
		}
	})
}
