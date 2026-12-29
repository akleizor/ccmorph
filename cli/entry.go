package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// extractHomeFlag peels a leading `--home <dir>` or `--home=<dir>` option off
// args (before the verb, never touching arguments after a verb or `--`),
// exports CCMORPH_HOME as an absolute path, and clears CCMORPH_STATE_DIR so the
// explicit flag wins over an inherited profile-root override. When no flag is
// given, a relative CCMORPH_HOME already in the environment is normalized to an
// absolute path so child processes stay anchored if they change directory.
func extractHomeFlag(args []string, errw io.Writer) ([]string, bool) {
	if len(args) > 0 {
		if args[0] == "--home" {
			if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
				fmt.Fprintln(errw, "ccmorph: --home requires a directory path")
				return nil, false
			}
			home := strings.TrimSpace(args[1])
			if !filepath.IsAbs(home) {
				if abs, err := filepath.Abs(home); err == nil {
					home = abs
				}
			}
			os.Setenv("CCMORPH_HOME", filepath.Clean(home))
			os.Unsetenv("CCMORPH_STATE_DIR")
			return args[2:], true
		}
		if raw, ok := strings.CutPrefix(args[0], "--home="); ok {
			home := strings.TrimSpace(raw)
			if home == "" {
				fmt.Fprintln(errw, "ccmorph: --home requires a directory path")
				return nil, false
			}
			if !filepath.IsAbs(home) {
				if abs, err := filepath.Abs(home); err == nil {
					home = abs
				}
			}
			os.Setenv("CCMORPH_HOME", filepath.Clean(home))
			os.Unsetenv("CCMORPH_STATE_DIR")
			return args[1:], true
		}
	}
	if raw := strings.TrimSpace(os.Getenv("CCMORPH_HOME")); raw != "" && !filepath.IsAbs(raw) {
		if abs, err := filepath.Abs(raw); err == nil {
			os.Setenv("CCMORPH_HOME", filepath.Clean(abs))
		}
	}
	return args, true
}

// Entry is the `ccmorph` command: the core run under that name (bin/ccmorph is
// a link to it). It finds the install's lib/ directory, applies the host's
// local.sh, and runs the verb. No shell sits between the person and the core,
// so the install needs no zsh at run time.
func Entry(args []string, errw io.Writer) (rc int) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, paths.ErrNoHome) {
				fmt.Fprintln(errw, err.Error())
				rc = 1
				return
			}
			panic(r)
		}
	}()
	var ok bool
	args, ok = extractHomeFlag(args, errw)
	if !ok {
		return 2
	}
	lib, ok := entryLibDir(errw)
	if !ok {
		return 1
	}
	// A child session's `! ccmorph hop` reaches the same install that launched it.
	os.Setenv("CCMORPH_LIB_DIR", lib)
	if os.Getenv("CCMORPH_DOCTOR_READONLY") != "1" {
		local := filepath.Join(paths.ProfileRoot(), "local.sh")
		if !readOnlyRequest(args) {
			loadLocal(local, errw)
		} else if len(args) > 0 && args[0] == "doctor" && !helpAsked(args[1:]) {
			// doctor skips host opt-ins (CCMORPH_PRELAUNCH, etc.) while help/version
			// must never touch local.sh at all; doctor still inherits the host's
			// egress proxy vars so endpoint probes work when direct DNS fails closed.
			loadLocalProxy(local, errw)
		}
	}
	return Verb(append([]string{"main"}, args...))
}

// ApplyLocal applies the host's local.sh under the state root unconditionally
// (including proxy vars, even if an inherited loopback proxy is set) when not in
// read-only mode. Used by upstream processes (adapter, edge-proxy).
func ApplyLocal(errw io.Writer) {
	if os.Getenv("CCMORPH_DOCTOR_READONLY") != "1" {
		applyLocal(filepath.Join(paths.ProfileRoot(), "local.sh"), errw, localAll)
	}
}

// readOnlyRequest reports whether args only ask for help, the version or the
// doctor: those never apply the host's opt-ins. A help flag anywhere is a
// help request, except after a run profile, where the words are Claude Code's.
func readOnlyRequest(args []string) bool {
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[:i] // the words after -- are Claude Code's
	}
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	switch first {
	case "doctor", "", "-h", "--help", "help", "-v", "-V", "--version", "version":
		return true
	case "run":
		return len(args) > 1 && (args[1] == "-h" || args[1] == "--help")
	}
	if strings.HasPrefix(first, "_") {
		return false
	}
	return slices.Contains(args, "-h") || slices.Contains(args, "--help")
}

// entryLibDir is the install's lib/ directory, <root>/lib: an explicit
// CCMORPH_LIB_DIR is authoritative and fails when it is not one, rather than
// quietly running another install; otherwise it is the lib/ beside the
// libexec/ holding this binary. An install is recognized by its libexec/
// (ccmorph-core itself), the one directory every install and checkout has.
func entryLibDir(errw io.Writer) (string, bool) {
	lib, explicit := os.LookupEnv("CCMORPH_LIB_DIR")
	explicit = explicit && lib != ""
	if !explicit {
		lib = paths.LibDir()
	}
	if paths.Exists(filepath.Join(filepath.Dir(lib), "libexec")) {
		return lib, true
	}
	if explicit {
		fmt.Fprintln(errw, "ccmorph: CCMORPH_LIB_DIR is set but is not an install's lib/")
	} else {
		fmt.Fprintln(errw, "ccmorph: cannot find the install near this command")
	}
	fmt.Fprintln(errw, "  looked for: "+filepath.Join(filepath.Dir(lib), "libexec"))
	fmt.Fprintln(errw, "  Set CCMORPH_LIB_DIR to the install's lib/ directory.")
	return "", false
}

type localMode int

const (
	localAll           localMode = iota
	localKeepEdgeProxy           // apply all exported entries except SessionProxyEnv
	localProxyOnly               // apply only SessionProxyEnv entries
)

// loadLocal applies the host's local.sh. Inside a live Remote Control edge
// session (inEdge), proxy URL and exemption vars are preserved so the edge's
// loopback route stays intact for router hooks, nested edge launches, gateway
// strips and agentproxy guards; a named launch that leaves the edge re-applies
// local.sh's proxy vars via loadLocalProxy after clearing edgeEnv.
func loadLocal(path string, errw io.Writer) {
	mode := localAll
	if inEdge() {
		mode = localKeepEdgeProxy
	}
	applyLocal(path, errw, mode)
}

// loadLocalProxy applies only the proxy URL and exemption vars from local.sh,
// without applying CCMORPH_* opt-ins, and only when the caller does not already
// carry an ambient HTTPS_PROXY / https_proxy (preserving both an active RC edge
// loopback proxy and an explicit caller-supplied proxy).
func loadLocalProxy(path string, errw io.Writer) {
	if os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "" {
		return
	}
	applyLocal(path, errw, localProxyOnly)
}

func applyLocal(path string, errw io.Writer, mode localMode) {
	sets, ok := util.ParseLocal(path, errw)
	if !ok {
		return
	}
	for _, v := range sets {
		if !v.Export {
			continue
		}
		isProxy := slices.Contains(profile.SessionProxyEnv(), v.Name)
		if (mode == localKeepEdgeProxy && isProxy) || (mode == localProxyOnly && !isProxy) {
			continue
		}
		os.Setenv(v.Name, v.Val)
	}
}

// leaveEdge restores the host route for an operation on a named profile.
func leaveEdge(stateDir string) {
	if inEdge() {
		for _, k := range edgeEnv {
			os.Unsetenv(k)
		}
		// Now that the named launch has left the RC edge, apply the host's
		// egress proxy vars from local.sh (loadLocal preserved the edge's
		// loopback proxy at Entry).
		loadLocalProxy(filepath.Join(stateDir, "local.sh"), io.Discard)
	} else if os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "" {
		// local.sh or the caller may already have replaced the edge's loopback
		// HTTPS_PROXY with a host proxy, leaving inEdge() false while the edge's
		// own markers remain set. Clear those markers while keeping the host proxy:
		// leaving CCMORPH_EDGE_ROUTE_ENV set suppresses usage-row for this profile.
		os.Unsetenv("CCMORPH_EDGE_ROUTE_ENV")
		os.Unsetenv("CLAUDE_CODE_TETHER_LIVE")
		if strings.Contains(os.Getenv("NODE_EXTRA_CA_CERTS"), ".rc-bridge") {
			os.Unsetenv("NODE_EXTRA_CA_CERTS")
		}
	}
}
