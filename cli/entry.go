package cli

import (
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
func Entry(args []string, errw io.Writer) int {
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

type localSet struct {
	name, val string
	export    bool
}

type localMode int

const (
	localAll           localMode = iota
	localKeepEdgeProxy           // apply all exported entries except SessionProxyEnv
	localProxyOnly               // apply only SessionProxyEnv entries
)

// parseLocal reads the host's local.sh: NAME=value lines, optionally behind
// `export`. It is read, never run, and parsed whole or not at all: when any
// line is one only a shell could evaluate (a command, control flow, `$(...)`,
// `${NAME:-x}`, a backslash), every such line is named on errw and nothing is
// applied, since the assignments around it may depend on it. Values follow
// the shell's quoting: single quotes are literal, double quotes and bare words
// expand $NAME and ${NAME}, and a bare word drops a trailing # comment and
// expands a leading ~. As in a shell, `export NAME=` and a NAME already in the
// environment reach the process, and so do ccmorph's own CCMORPH_* opt-ins,
// which the library always read unexported; any other plain NAME= only feeds
// later lines.
// The state root and the install are fixed before local.sh is read, so it
// cannot move them.
func parseLocal(path string, errw io.Writer) ([]localSet, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var sets []localSet
	local := map[string]string{}
	lookup := func(k string) (string, bool) {
		if v, ok := local[k]; ok {
			return v, true
		}
		return os.LookupEnv(k)
	}
	bad := false
	for i, line := range strings.Split(string(b), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s[0] == '#' {
			continue
		}
		export := false
		if rest, ok := strings.CutPrefix(s, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			s, export = strings.TrimSpace(rest), true
		}
		name, raw, ok := strings.Cut(s, "=")
		val, valid := localValue(raw, lookup)
		if !ok || !util.IsEnvName(name) || !valid || name == "CCMORPH_HOME" || name == "CCMORPH_STATE_DIR" || name == "CCMORPH_LIB_DIR" {
			fmt.Fprintf(errw, "ccmorph: %s:%d is not a NAME=value line ccmorph can apply\n", path, i+1)
			bad = true
			continue
		}
		_, inEnv := os.LookupEnv(name)
		local[name] = val
		sets = append(sets, localSet{name, val, export || inEnv || strings.HasPrefix(name, "CCMORPH_")})
	}
	if bad {
		fmt.Fprintf(errw, "ccmorph: %s not applied (it is read, not run); fix the lines above\n", path)
		return nil, false
	}
	return sets, true
}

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
	sets, ok := parseLocal(path, errw)
	if !ok {
		return
	}
	for _, v := range sets {
		if !v.export {
			continue
		}
		isProxy := slices.Contains(profile.SessionProxyEnv, v.name)
		if (mode == localKeepEdgeProxy && isProxy) || (mode == localProxyOnly && !isProxy) {
			continue
		}
		os.Setenv(v.name, v.val)
	}
}

// localValue is one assignment's value, or false when only a shell could
// evaluate it.
func localValue(raw string, lookup func(string) (string, bool)) (string, bool) {
	if len(raw) > 0 && raw[0] == '\'' {
		end := strings.IndexByte(raw[1:], '\'')
		if end < 0 || !commentOnly(raw[2+end:]) {
			return "", false
		}
		return raw[1 : 1+end], true
	}
	if strings.ContainsAny(raw, "`\\") {
		return "", false
	}
	if len(raw) > 0 && raw[0] == '"' {
		end := strings.IndexByte(raw[1:], '"')
		if end < 0 || !commentOnly(raw[2+end:]) {
			return "", false
		}
		return expandLocal(raw[1:1+end], lookup)
	}
	if i := strings.Index(raw, " #"); i >= 0 {
		raw = raw[:i]
	}
	raw = strings.TrimSpace(raw)
	if strings.ContainsAny(raw, " \t;|&<>'\"(){}*?[]") && !plainBraces(raw) {
		return "", false
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		raw = paths.Home() + raw[1:]
	}
	return expandLocal(raw, lookup)
}

func commentOnly(tail string) bool {
	tail = strings.TrimSpace(tail)
	return tail == "" || tail[0] == '#'
}

// plainBraces reports whether every special character in a bare word is the
// brace of a ${NAME} reference, which expandLocal checks.
func plainBraces(raw string) bool {
	return !strings.ContainsAny(strings.NewReplacer("${", "", "}", "").Replace(raw), " \t;|&<>'\"(){}*?[]")
}

// expandLocal expands $NAME and ${NAME}; any other $ form ($(...), ${NAME:-x},
// $1, $?) needs a shell, so the value is refused rather than guessed.
func expandLocal(s string, lookup func(string) (string, bool)) (string, bool) {
	var out strings.Builder
	for {
		i := strings.IndexByte(s, '$')
		if i < 0 {
			out.WriteString(s)
			return out.String(), true
		}
		out.WriteString(s[:i])
		s = s[i+1:]
		var name string
		if strings.HasPrefix(s, "{") {
			end := strings.IndexByte(s, '}')
			if end < 0 {
				return "", false
			}
			name, s = s[1:end], s[end+1:]
		} else {
			n := 0
			for n < len(s) && util.IsEnvName(s[:n+1]) {
				n++
			}
			name, s = s[:n], s[n:]
		}
		if !util.IsEnvName(name) {
			return "", false
		}
		v, _ := lookup(name)
		out.WriteString(v)
	}
}
