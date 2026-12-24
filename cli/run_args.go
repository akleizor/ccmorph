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

	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util"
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
			fmt.Fprintf(os.Stderr, "\rccmorph: connecting to '%s' (up to %ds, Ctrl-C to cancel)…", name, util.ReachBoundSeconds())
			return
		}
		fmt.Fprintf(os.Stderr, "ccmorph: connecting to '%s' (up to %ds, Ctrl-C to cancel)\n", name, util.ReachBoundSeconds())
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
func (l *launcher) gatewayStrip() []string {
	if inEdge() {
		return edgeEnv
	}
	return nil
}

func probeVerdict(code string) probeStatus { return util.ProbeVerdict(code) }

// nativeBase is the one rule for Anthropic's own endpoint: the URL an empty
// base_url means, and the spellings that count as that endpoint — the bare URL
// and the trailing-slash form, util.NativeBase's list, which doctor and masking
// already read — so the defaults launch, models, quota and config fill in and
// the native tests run and inspect make cannot drift apart (#488). b is the
// URL to talk to, a typed base untouched; native is whether base is
// Anthropic's own.
func nativeBase(base string) (b string, native bool) {
	if base == "" {
		return "https://api.anthropic.com", true
	}
	return base, util.NativeBase(base)
}

// savedEffort is the effort level a new session on this profile starts at:
// the per-model override for the model it runs at — Claude Code consults those
// before the top-level default, so the launch does too — else the profile's
// own default. Empty when neither is saved (#356).
func (l *launcher) savedEffort(name, model string) string {
	if model != "" {
		if v, rc := l.configStore("get", name, "effort."+model); rc == 0 && v != "" {
			return v
		}
	}
	v, _ := l.configStore("get", name, "effort")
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
func (l *launcher) inheritResumePermission(args []string, resume string, flags launchFlags, opensSession bool, table map[string]string) ([]string, map[string]string) {
	if !opensSession || resume == "" || flags.UserPermission {
		return args, table
	}
	mode, ok := l.resumePermissionMode(resume)
	if !ok {
		return args, table
	}
	if table == nil {
		table = l.claudeArity()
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

// defaultPrintCacheTTL defaults prompt cache TTLs to 5m on one-shot -p/--print
// launches via --settings when the installed claude supports --settings and the
// caller did not explicitly set TTLs. Interactive TUI, --sdk-url, and
// --input-format stream-json sessions pass through untouched.
func (l *launcher) defaultPrintCacheTTL(args []string, opensSession bool, table map[string]string) ([]string, map[string]string) {
	if !opensSession || !maybePrint(args) {
		return args, table
	}
	if table == nil {
		table = l.claudeArity()
	}
	if table["--settings"] != "value" || !isOneShotPrint(args, table) {
		return args, table
	}
	return util.WithDefaultCacheTTL(args, ""), table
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
func pluginDirs(libDir string) string {
	return sessionPluginDirs(libDir, os.Getenv(router.WorkerEnv) != "1" && router.Enabled())
}

func sessionPluginDirs(libDir string, withRouter bool) string {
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
