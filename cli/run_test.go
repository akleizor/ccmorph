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

// GH-1377 (the profile half): headless `run -i` printed the bare profile IDs,
// named the missing terminal, and stopped — the advice never named the command
// that answers it, and `run` has no pipe form to guess from. The resolution
// now ends that refusal with `Use: ccmorph run <profile>` and keeps its exit
// status 1. No terminal answers here (the state #725 refuses in), and PATH is
// pinned (Rule 3): one pass has no fzf at all, the other only this test's
// stub, which marks any body that reaches a selection — only the --version
// probe, which no selection follows, may run.
func TestResolveLaunchHeadlessRunInteractiveNamesRunCommandIssue1377(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", t.TempDir())
	state := filepath.Join(root, "state")
	profileDirs := filepath.Join(root, "profiles")
	for _, d := range []string{state, profileDirs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"dead", "gw2"} {
		body := "type=sub\nemail=" + n + "@example.com\n"
		if err := os.WriteFile(filepath.Join(state, n+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTTY, oldProbe := isTTY, pickerHasTerminal
	isTTY = func(int) bool { return false }
	pickerHasTerminal = func() bool { return false }
	t.Cleanup(func() { isTTY, pickerHasTerminal = oldTTY, oldProbe })
	for _, withFzf := range []bool{false, true} {
		name, refusal := "no fzf on PATH", "ccmorph: selection needs a terminal or fzf; pass the value directly"
		if withFzf {
			name, refusal = "fzf on PATH, no terminal", "ccmorph: selection needs a terminal; pass the value directly"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "picked")
			if withFzf {
				stub := fzf1377Stub
				if err := os.WriteFile(filepath.Join(dir, "fzf"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("_CCM1377_MARKER", marker)
			}
			t.Setenv("PATH", dir)
			t.Setenv("TERM", "xterm")
			l := &launcher{dir: state, profileDirs: profileDirs, memo: map[string]string{},
				logPath: filepath.Join(t.TempDir(), "ccmorph.log")}
			var plan *launchPlan
			var rc int
			out := captureStderr(t, func() { plan, rc = l.resolveLaunch("", true, false, nil) })
			if plan != nil || rc != 1 {
				t.Errorf("a refused headless run must stop the pass with 1: plan=%v rc=%d", plan, rc)
			}
			want := strings.Join([]string{"dead", "gw2", refusal, "Use: ccmorph run <profile>"}, "\n")
			if got := strings.TrimSuffix(out, "\n"); got != want {
				t.Errorf("refusal stderr =\n%s\nwant\n%s", got, want)
			}
			if strings.Contains(out, "Cancelled") {
				t.Errorf("a headless refusal is not a cancel: %q", out)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("fzf was launched to select with no terminal to answer it")
			}
			if cb, err := os.ReadFile(filepath.Join(filepath.Dir(marker), "calls")); err == nil {
				t.Errorf("no terminal answered the picker, yet fzf ran, argv: %q", cb)
			}
		})
	}
}
