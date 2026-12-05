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
// the router's hooks and MCP server the launch guard refuses it, and a nested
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
