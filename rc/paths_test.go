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
	if got, want := install.Here, filepath.Join(root, "addons", "remote-control"); got != want {
		t.Errorf("Here = %q, want %q", got, want)
	}
	if got, want := install.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := install.LibDir, filepath.Join(root, "lib"); got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	if got, want := install.CorePath, core; got != want {
		t.Errorf("CorePath = %q, want %q", got, want)
	}
	if got, want := install.ResolvedCore(), canonicalPath(t, core); got != want {
		t.Errorf("ResolvedCore = %q, want %q", got, want)
	}
	if got, want := install.CoreStamp(), wantStamp(t, core); got != want {
		t.Errorf("CoreStamp = %q, want %q", got, want)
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
	if install.Here != wantHere {
		t.Errorf("Here = %q, want logical opt path %q", install.Here, wantHere)
	}
	if strings.Contains(install.Here, "Cellar") {
		t.Errorf("Here must preserve opt symlink, got Cellar path %q", install.Here)
	}
	if got, want := install.InstallRoot, filepath.Join(opt, "libexec"); got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := install.LibDir, filepath.Join(opt, "libexec", "lib"); got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	wantCore := filepath.Join(opt, "libexec", "libexec", "ccmorph-core")
	if install.CorePath != wantCore {
		t.Errorf("CorePath = %q, want logical path %q", install.CorePath, wantCore)
	}
	if strings.Contains(install.CorePath, "Cellar") {
		t.Errorf("CorePath must stay logical, got %q", install.CorePath)
	}
	realCoreResolved := canonicalPath(t, realCore)
	if got := install.ResolvedCore(); got != realCoreResolved {
		t.Errorf("ResolvedCore = %q, want Cellar identity %q", got, realCoreResolved)
	}
	if !strings.Contains(install.ResolvedCore(), filepath.Join("Cellar", "ccmorph", "1.2.3")) {
		t.Errorf("ResolvedCore = %q, want resolved Cellar version", install.ResolvedCore())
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
	if got, want := install.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := install.Here, filepath.Join(root, "addons", "remote-control"); got != want {
		t.Errorf("Here = %q, want %q", got, want)
	}
	if got, want := install.LibDir, filepath.Join(alt, "lib"); got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	if got, want := install.CorePath, altCore; got != want {
		t.Errorf("CorePath = %q, want %q", got, want)
	}
	if got, want := install.ResolvedCore(), canonicalPath(t, altCore); got != want {
		t.Errorf("ResolvedCore = %q, want %q", got, want)
	}
	if got, want := install.CoreStamp(), wantStamp(t, altCore); got != want {
		t.Errorf("CoreStamp = %q, want %q", got, want)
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
	if got, want := install.InstallRoot, repoRoot; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := install.LibDir, libOverride; got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	wantCore := joinWithoutCleaning(link, "..", "libexec", "ccmorph-core")
	if got := install.CorePath; got != wantCore {
		t.Errorf("CorePath = %q, want %q", got, wantCore)
	}
	if got, want := install.ResolvedCore(), canonicalPath(t, core); got != want {
		t.Errorf("ResolvedCore = %q, want %q", got, want)
	}
	if got, want := install.CoreStamp(), wantStamp(t, core); got != want {
		t.Errorf("CoreStamp = %q, want %q", got, want)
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
	if stamp1 == "" {
		t.Fatal("stamp1 is empty")
	}
	want1 := wantStamp(t, coreV1)
	if stamp1 != want1 {
		t.Fatalf("stamp1 = %q, want %q", stamp1, want1)
	}

	// Touching mtime alone must invalidate the stamp.
	t1 := t0.Add(time.Hour)
	if err := os.Chtimes(coreV1, t1, t1); err != nil {
		t.Fatal(err)
	}
	if got := install.CoreStamp(); got == stamp1 {
		t.Error("stamp did not change after core mtime changed")
	} else if want := wantStamp(t, coreV1); got != want {
		t.Errorf("stamp after touch = %q, want %q", got, want)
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
	if got, want := upgraded.CoreStamp(), wantStamp(t, coreV2); got != want {
		t.Errorf("stamp after upgrade = %q, want %q", got, want)
	}
	if upgraded.CoreStamp() == stamp1 {
		t.Error("stamp did not change after Cellar upgrade")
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

func TestPathsStateRootPrecedence(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "state dir overrides xdg and home",
			env:  map[string]string{"CCMORPH_STATE_DIR": "/custom/rc-state", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"},
			want: "/custom/rc-state",
		},
		{
			name: "state dir normalizes dot and slashes but keeps dotdot",
			env:  map[string]string{"CCMORPH_STATE_DIR": "/custom//a/./../state/", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"},
			want: "/custom/a/../state",
		},
		{
			name: "xdg config home when state dir empty",
			env:  map[string]string{"CCMORPH_STATE_DIR": "", "XDG_CONFIG_HOME": "/xdg/config/", "HOME": "/home/u"},
			want: "/xdg/config/ccmorph",
		},
		{
			name: "xdg config home keeps dotdot",
			env:  map[string]string{"CCMORPH_STATE_DIR": "", "XDG_CONFIG_HOME": "/xdg/link/../config/", "HOME": "/home/u"},
			want: "/xdg/link/../config/ccmorph",
		},
		{
			name: "home fallback when xdg empty",
			env:  map[string]string{"XDG_CONFIG_HOME": "", "HOME": "/home/u/"},
			want: "/home/u/.config/ccmorph",
		},
		{
			name: "home fallback keeps dotdot",
			env:  map[string]string{"XDG_CONFIG_HOME": "", "HOME": "/home/link/../u/"},
			want: "/home/link/../u/.config/ccmorph",
		},
		{
			name: "missing keys fall through to home",
			env:  map[string]string{"HOME": "/home/u"},
			want: "/home/u/.config/ccmorph",
		},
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
			bridge := joinWithoutCleaning(tc.want, "profiles", ".rc-bridge")
			if state.StateRoot != tc.want {
				t.Errorf("StateRoot = %q, want %q", state.StateRoot, tc.want)
			}
			if state.Bridge != bridge {
				t.Errorf("Bridge = %q, want %q", state.Bridge, bridge)
			}
			if want := joinWithoutCleaning(bridge, "edges"); state.Edges != want {
				t.Errorf("Edges = %q, want %q", state.Edges, want)
			}
			if want := joinWithoutCleaning(bridge, "logs"); state.Logs != want {
				t.Errorf("Logs = %q, want %q", state.Logs, want)
			}
			if want := joinWithoutCleaning(tc.want, "rc-hosts"); state.Config != want {
				t.Errorf("Config = %q, want %q", state.Config, want)
			}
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

	cases := []struct {
		name     string
		env      map[string]string
		wantRoot string
		wantReal string
		oldClean string
	}{
		{
			name:     "CCMORPH_STATE_DIR",
			env:      map[string]string{"CCMORPH_STATE_DIR": joinWithoutCleaning(linkDotDot, "state")},
			wantRoot: joinWithoutCleaning(linkDotDot, "state"),
			wantReal: filepath.Join(real, "state"),
			oldClean: filepath.Join(base, "state"),
		},
		{
			name:     "XDG_CONFIG_HOME",
			env:      map[string]string{"XDG_CONFIG_HOME": joinWithoutCleaning(linkDotDot, "xdg"), "HOME": filepath.Join(base, "unused-home")},
			wantRoot: joinWithoutCleaning(linkDotDot, "xdg", "ccmorph"),
			wantReal: filepath.Join(real, "xdg", "ccmorph"),
			oldClean: filepath.Join(base, "xdg", "ccmorph"),
		},
		{
			name:     "HOME fallback",
			env:      map[string]string{"HOME": joinWithoutCleaning(linkDotDot, "home")},
			wantRoot: joinWithoutCleaning(linkDotDot, "home", ".config", "ccmorph"),
			wantReal: filepath.Join(real, "home", ".config", "ccmorph"),
			oldClean: filepath.Join(base, "home", ".config", "ccmorph"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, err := ResolveState(mapGetenv(tc.env))
			if err != nil {
				t.Fatalf("ResolveState: %v", err)
			}
			if state.StateRoot != tc.wantRoot {
				t.Errorf("StateRoot = %q, want %q", state.StateRoot, tc.wantRoot)
			}
			wantBridge := joinWithoutCleaning(tc.wantRoot, "profiles", ".rc-bridge")
			if state.Bridge != wantBridge {
				t.Errorf("Bridge = %q, want %q", state.Bridge, wantBridge)
			}
			if want := joinWithoutCleaning(wantBridge, "edges"); state.Edges != want {
				t.Errorf("Edges = %q, want %q", state.Edges, want)
			}
			if want := joinWithoutCleaning(wantBridge, "logs"); state.Logs != want {
				t.Errorf("Logs = %q, want %q", state.Logs, want)
			}
			if want := joinWithoutCleaning(tc.wantRoot, "rc-hosts"); state.Config != want {
				t.Errorf("Config = %q, want %q", state.Config, want)
			}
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
}

func TestPathsSymlinkLoop(t *testing.T) {
	t.Run("self loop", func(t *testing.T) {
		dir := t.TempDir()
		self := filepath.Join(dir, "self")
		if err := os.Symlink(self, self); err != nil {
			t.Fatalf("symlink self: %v", err)
		}
		_, err := ScriptDir(self)
		if err == nil {
			t.Fatal("ScriptDir succeeded on self loop, want ELOOP")
		}
		if !errors.Is(err, syscall.ELOOP) {
			t.Errorf("errors.Is(%v, syscall.ELOOP) = false", err)
		}
		var loopErr *SymlinkLoopError
		if !errors.As(err, &loopErr) {
			t.Fatalf("error type = %T, want *SymlinkLoopError", err)
		}
		if loopErr.Path == "" {
			t.Error("SymlinkLoopError.Path is empty")
		}
	})

	t.Run("two-link cycle", func(t *testing.T) {
		dir := t.TempDir()
		a := filepath.Join(dir, "a")
		b := filepath.Join(dir, "b")
		if err := os.Symlink(b, a); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(a, b); err != nil {
			t.Fatal(err)
		}
		_, err := ResolveInstall(a, mapGetenv(nil))
		if !errors.Is(err, syscall.ELOOP) {
			t.Errorf("ResolveInstall error = %v, want ELOOP", err)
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
		if hops == 0 {
			return target
		}
		return names[0]
	}

	t.Run("39 links resolve", func(t *testing.T) {
		root, script, core := repoLayout(t)
		chainDir := t.TempDir()
		first := makeChain(t, chainDir, 39, script)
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
		chainDir := t.TempDir()
		first := makeChain(t, chainDir, 40, script)
		_, err := ResolveInstall(first, mapGetenv(nil))
		if !errors.Is(err, syscall.ELOOP) {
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
