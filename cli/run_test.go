package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/router"
)

// #1208: a launch with no profile named reads the default pointer through the
// same validated resolver every other reader uses. A pointer naming no live
// profile stops the pass instead of falling through to a bare launch; a truly
// missing pointer keeps the internal bare launch that _ccm_launch relies on.
func TestResolveLaunchRefusesAnInvalidDefaultPointer(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", "")
	profileDirs := filepath.Join(t.TempDir(), "profiles")
	newLauncher := func() *launcher {
		return &launcher{dir: state, profileDirs: profileDirs, memo: map[string]string{},
			logPath: filepath.Join(t.TempDir(), "ccmorph.log")}
	}
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("ghost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newLauncher()
	var plan *launchPlan
	var rc int
	bad := captureStderr(t, func() { plan, rc = l.resolveLaunch("", false, false, nil) })
	if plan != nil || rc != 1 {
		t.Fatalf("a stale default must stop the pass: plan=%v rc=%d", plan, rc)
	}
	if !strings.Contains(bad, "no profile 'ghost'") {
		t.Fatalf("stderr=%q; the stale name must be named", bad)
	}

	// A stale name is also caught by the launch-time existence guard; an
	// invalid spelling was not: the spelling-only reader answered "" and the
	// pass went on to launch bare. The resolver must refuse it here.
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if plan, rc = newLauncher().resolveLaunch("", false, false, nil); plan != nil || rc != 1 {
		t.Fatalf("an invalid default must stop the pass: plan=%v rc=%d", plan, rc)
	}

	if err := os.Remove(filepath.Join(state, "active")); err != nil {
		t.Fatal(err)
	}
	if plan, rc = newLauncher().resolveLaunch("", false, false, nil); rc != 0 || plan == nil || plan.name != "" {
		t.Fatalf("an absent default keeps the bare launch: plan=%v rc=%d", plan, rc)
	}
}

// A router worker is launched by the parent session with os.Environ(), so it
// inherits the parent's CLAUDE_CODE_PLUGIN_DIRS, which names the router plugin
// there. pluginDirs must drop that inherited entry: the worker must never load
// the router's hooks that the launch guard refuses it, and a nested
// ccmorph run must not accumulate a second copy.
func TestPluginDirsNeverInheritsTheRouterPlugin(t *testing.T) {
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	tmp := t.TempDir()
	lib := filepath.Join(tmp, "lib")
	own := filepath.Join(tmp, "share", "claude-plugin")
	routerDir := filepath.Join(tmp, "share", "claude-plugin-router")
	if err := router.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := router.SetEnabled(false); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", "/opt/other/plugin:"+routerDir)
	t.Setenv(router.WorkerEnv, "1")
	if got, want := pluginDirs(lib), "/opt/other/plugin:"+own; got != want {
		t.Fatalf("a worker must not inherit the router plugin: got %q, want %q", got, want)
	}
	t.Setenv(router.WorkerEnv, "")
	got := pluginDirs(lib)
	if want := "/opt/other/plugin:" + own + ":" + routerDir; got != want {
		t.Fatalf("a non-worker must name the router plugin exactly once: got %q, want %q", got, want)
	}
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", got)
	if again := pluginDirs(lib); strings.Count(again, routerDir) != 1 {
		t.Fatalf("a second ccmorph run layer must not duplicate the router plugin: got %q", again)
	}
}

// Under Homebrew a session's plugin path came from the versioned Cellar keg
// the launch ran from. A session that outlives the upgrade keeps that path in
// its own environment, so once the keg is cleaned its plugin hooks run a
// missing file. The inline plugin registration must name brew's stable
// opt/ccmorph share instead, the link every upgrade re-points; a Cellar-shaped
// path with no plugin behind the link keeps its own share.
func TestPluginDirsUnderACellarPathNameTheStableOptShare(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cellar := filepath.Join(tmp, "brew", "Cellar", "ccmorph", "0.6.14", "libexec")
	plugin := filepath.Join(cellar, "share", "claude-plugin")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	opt := filepath.Join(tmp, "brew", "opt", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "brew", "Cellar", "ccmorph", "0.6.14"), opt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", "")
	t.Setenv(router.WorkerEnv, "")
	lib := filepath.Join(cellar, "lib")
	want := filepath.Join(opt, "libexec", "share", "claude-plugin")
	if got := pluginDirs(lib); got != want {
		t.Fatalf("hook = %q, want the stable opt plugin %q", got, want)
	}
	// No plugin behind the link: a Cellar-shaped path is not a brew install,
	// and the launch names the plugin that wrote it.
	if err := os.Remove(opt); err != nil {
		t.Fatal(err)
	}
	if got, want := pluginDirs(lib), plugin; got != want {
		t.Fatalf("without the opt link, hook = %q, want %q", got, want)
	}
}

// A parent session launched before an upgrade hands its child the versioned
// Cellar spelling of ccmorph's own plugin. The child re-adds the stable opt
// spelling, so the old one must be dropped rather than loaded as a second,
// gone copy.
func TestPluginDirsDropThePreUpgradeCellarSpellingOfItsOwnPlugin(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cellar := filepath.Join(tmp, "brew", "Cellar", "ccmorph", "0.6.14", "libexec")
	plugin := filepath.Join(cellar, "share", "claude-plugin")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	opt := filepath.Join(tmp, "brew", "opt", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "brew", "Cellar", "ccmorph", "0.6.14"), opt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	t.Setenv(router.WorkerEnv, "")
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", "/opt/other/plugin:"+plugin)
	want := "/opt/other/plugin:" + filepath.Join(opt, "libexec", "share", "claude-plugin")
	if got := pluginDirs(filepath.Join(cellar, "lib")); got != want {
		t.Fatalf("hook = %q, want the inherited Cellar copy dropped and the opt copy added: %q", got, want)
	}
}

func TestStableCoreResolvesHomebrewOptSymlinkWithoutHomebrewPrefix(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Seed a stale legacy installer copy alongside a Homebrew opt->Cellar keg.
	home := filepath.Join(root, "home")
	legacy := filepath.Join(home, ".config", "ccmorph", "libexec", "ccmorph-core")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOMEBREW_PREFIX", "")

	cellarLibexec := filepath.Join(root, "brew", "Cellar", "ccmorph", "0.6.6", "libexec", "libexec")
	if err := os.MkdirAll(cellarLibexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cellarLibexec, "ccmorph-core"), []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	optDir := filepath.Join(root, "brew", "opt")
	if err := os.MkdirAll(optDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../Cellar/ccmorph/0.6.6", filepath.Join(optDir, "ccmorph")); err != nil {
		t.Fatal(err)
	}
	optLibexec := filepath.Join(optDir, "ccmorph", "libexec", "libexec")
	want := filepath.Join(optLibexec, "ccmorph-core")
	if got := stableCore(optLibexec); got != want {
		t.Fatalf("stableCore(opt symlink) = %q, want %q (must not fall back to legacy %q)", got, want, legacy)
	}
	if got := stableCore(cellarLibexec); got != want {
		t.Fatalf("stableCore(cellar) = %q, want %q", got, want)
	}
}
