package cli

// Launch argument, flag, plugin-dir, and formatting helpers: the option and
// flag rewrites that put this pass's decisions on claude's argv, the resumed
// session's permission-mode inheritance, the session's plugin path with its
// own-entry filter, the reachability progress line a waiting gateway earns,
// and the probe verdict and native-endpoint rules every credential probe
// reads. Moved verbatim from run.go (GH-1714); behavior unchanged.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/router"
)

func runFlag(a string) bool {
	return a == "-a" || a == "--profile" || strings.HasPrefix(a, "--profile=") || a == "-i" || a == "--interactive"
}

// gatewayProgress returns the reachability wait progress callback and its
// cleanup. On an interactive TTY the line is transient and erased when the
// probe finishes so a healthy launch leaves no terminal clutter.
func gatewayProgress(name string) (onProgress func(), clear func()) {
	shown := false
	tty := isTTY(2)
	onProgress = func() {
		shown = true
		if tty {
			fmt.Fprintf(os.Stderr, "\rccmorph: connecting to '%s' (up to %ds, Ctrl-C to cancel)…", name, ops.ReachBoundSeconds())
			return
		}
		fmt.Fprintf(os.Stderr, "ccmorph: connecting to '%s' (up to %ds, Ctrl-C to cancel)\n", name, ops.ReachBoundSeconds())
	}
	clear = func() {
		if shown && tty {
			fmt.Fprint(os.Stderr, "\r\033[2K")
		}
	}
	return onProgress, clear
}

// gatewayStrip names the environment keys a gateway request must not carry:
// inside the Remote Control edge, its proxy belongs to the edge's own route and
// a named profile never dials through it (see resolveLaunch).
func gatewayStrip() []string {
	if inEdge() {
		return edgeEnv
	}
	return nil
}

// savedEffort is the effort level a new session on this profile starts at:
// the per-model override for the model it runs at — Claude Code consults those
// before the top-level default, so the launch does too — else the profile's
// own default. Empty when neither is saved (#356).
func (flow *profileStore) savedEffort(name, model string) string {
	if model != "" {
		if v, rc := flow.storeGet(name, "effort."+model, os.Stderr); rc == 0 && v != "" {
			return v
		}
	}
	v, _ := flow.storeGet(name, "effort", os.Stderr)
	return v
}

// insertOption puts an option and its value on claude's argv before the `--`
// that would end its options, else at the end.
func insertOption(args []string, opt, value string) []string {
	at := len(args)
	if i := slices.Index(args, "--"); i >= 0 {
		at = i
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, args[:at]...)
	out = append(out, opt, value)
	return append(out, args[at:]...)
}

// insertFlag puts a bare flag on claude's argv before `--`, else at the end.
func insertFlag(args []string, flag string) []string {
	at := len(args)
	if i := slices.Index(args, "--"); i >= 0 {
		at = i
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[:at]...)
	out = append(out, flag)
	return append(out, args[at:]...)
}

// stripPermissionModeRelay removes active permission-mode flags from relay args
// while keeping --allow-dangerously-skip-permissions so a resumed hop can
// inherit the session's live permissionMode from its transcript.
func stripPermissionModeRelay(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dangerously-skip-permissions":
			continue
		case args[i] == "--permission-mode":
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(args[i], "--permission-mode="):
			continue
		default:
			out = append(out, args[i])
		}
	}
	return out
}

// inheritResumePermission restores the resumed session's last permission mode
// from its transcript when the caller did not explicitly pass a permission
// flag on argv. Claude Code records permissionMode in the transcript but does
// not restore it on --resume, falling back to settings.permissions.defaultMode.
func (flow *sessionState) inheritResumePermission(args []string, resume string, flags launchFlags, opensSession bool, table map[string]string) ([]string, map[string]string) {
	if !opensSession || resume == "" || flags.UserPermission {
		return args, table
	}
	mode, ok := flow.env.history().resumePermissionMode(resume)
	if !ok {
		return args, table
	}
	if table == nil {
		table = flow.env.claudeArgs.claudeArity()
	}
	if mode == "bypassPermissions" {
		if table["--dangerously-skip-permissions"] == "flag" {
			return insertFlag(args, "--dangerously-skip-permissions"), table
		}
		if table["--permission-mode"] == "value" {
			return insertOption(args, "--permission-mode", mode), table
		}
		return args, table
	}
	if table["--permission-mode"] == "value" {
		return insertOption(args, "--permission-mode", mode), table
	}
	return args, table
}

// inheritResumeEffort restores the resumed session's last effort level from
// its transcript when the caller did not explicitly pass --effort on argv.
// A resume with no recorded effort leaves argv untouched so the profile's
// saved default never overwrites the conversation's own effort.
func (flow *sessionState) inheritResumeEffort(args []string, resume string, flags launchFlags, opensSession bool, table map[string]string) ([]string, map[string]string) {
	if !opensSession || resume == "" || flags.UserEffort {
		return args, table
	}
	eff, ok := flow.env.history().resumeEffort(resume)
	if !ok {
		return args, table
	}
	if table == nil {
		table = flow.env.claudeArgs.claudeArity()
	}
	if table["--effort"] == "value" {
		return insertOption(args, "--effort", eff), table
	}
	return args, table
}

func flagAhead(rest []string) bool {
	for _, a := range rest {
		if a == "--" {
			return false
		}
		if runFlag(a) {
			return true
		}
	}
	return false
}

func field(rec []string, n int) string {
	if n-1 < len(rec) {
		return rec[n-1]
	}
	return ""
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// pluginDirs is the session's plugin path: ccmorph's own plugin, and the
// router's Agent hooks only while it is on and never in its own workers. A worker inherits the parent session's value, which names the
// router plugin there, so the inherited entries are filtered first: the guard
// below owns that entry alone.
func (l *runtimeEnv) pluginDirs() string {
	return sessionPluginDirs(l.libDir, l.launchRouterEnabled())
}

func (l *runtimeEnv) launchRouterEnabled() bool {
	on, err := router.Enabled(l.dir)
	if err != nil {
		l.warn("router disabled: " + err.Error())
	}
	return on
}

func sessionPluginDirs(libDir string, withRouter bool) string {
	withRouter = withRouter && os.Getenv(router.WorkerEnv) != "1"
	share := filepath.Join(filepath.Dir(libDir), "share")
	dirs := prefixed(withoutOwn(os.Getenv("CLAUDE_CODE_PLUGIN_DIRS"), share)) + filepath.Join(share, "claude-plugin")
	if withRouter {
		dirs += ":" + filepath.Join(share, "claude-plugin-router")
	}
	return dirs
}

// withoutOwn drops ccmorph's own plugin entries from an inherited plugin path,
// keeping every other entry: a nested session re-adds them below, so they are
// never duplicated, and the router's entry is the guard's alone.
func withoutOwn(value, share string) string {
	own := map[string]bool{filepath.Join(share, "claude-plugin"): true, filepath.Join(share, "claude-plugin-router"): true}
	kept := []string{}
	for _, d := range strings.Split(value, ":") {
		if d != "" && !own[d] {
			kept = append(kept, d)
		}
	}
	return strings.Join(kept, ":")
}

func prefixed(s string) string {
	if s == "" {
		return ""
	}
	return s + ":"
}

func tmpDir() string {
	if t := os.Getenv("TMPDIR"); t != "" {
		return t
	}
	return "/tmp"
}
