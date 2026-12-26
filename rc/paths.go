// Package rc is the optional Remote Control extension. It is deliberately
// outside the core shim, cli and cmd dispatch: only cmd may import it, and
// ordinary ccmorph commands do not load or run anything here.
package rc

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
)

// maxSymlinkHops matches the Python RC's _script_dir bound: a chain of up to
// this many file symlinks is followed before reporting ELOOP.
const maxSymlinkHops = 40

// ErrNoHome reports that no HOME, nor a passwd home directory, names the RC
// state root.
var ErrNoHome = errors.New("rc: no home directory for state root")

// SymlinkLoopError reports a file symlink chain longer than maxSymlinkHops.
// It unwraps to syscall.ELOOP so callers can test the cause with errors.Is.
type SymlinkLoopError struct {
	Path string
}

func (e *SymlinkLoopError) Error() string {
	return "rc: too many levels of symbolic links: " + e.Path
}

func (e *SymlinkLoopError) Unwrap() error { return syscall.ELOOP }

// ScriptDir returns the directory holding the RC script or executable named
// by executable, the Go counterpart of the Python RC's HERE.
//
// It mirrors _script_dir: only the final path component is followed when it
// is a symlink, so a command installed as ~/.local/bin/ccmorph-rc resolves to
// the addon directory it points at, while an ancestor directory symlink such
// as Homebrew's opt/ccmorph -> Cellar/ccmorph/<version> stays logical (opt)
// instead of collapsing into Cellar. Relative link targets are resolved
// against the link's own directory, lexically, without resolving ancestor
// symlinks. A non-symlink (or a missing path) yields its parent directory.
func ScriptDir(executable string) (string, error) {
	if executable == "" {
		return "", errors.New("rc: empty executable path")
	}
	p, err := filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	for hop := 0; hop < maxSymlinkHops; hop++ {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			return filepath.Dir(p), nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		p, err = filepath.Abs(target)
		if err != nil {
			return "", err
		}
	}
	return "", &SymlinkLoopError{Path: p}
}

// InstallPaths is the logical layout of one RC installation. Here,
// InstallRoot, LibDir and CorePath keep the spelling used to invoke the
// command (Homebrew opt, a clone, or ~/.local/bin links); ResolvedCore is the
// symlink-resolved executable identity used for core-stamp invalidation.
type InstallPaths struct {
	Executable  string
	Here        string
	InstallRoot string
	LibDir      string
	CorePath    string
}

// ResolveInstall computes the RC logical install layout for executable.
// getenv is the per-invocation environment lookup; nil means os.Getenv.
// CCMORPH_LIB_DIR, when non-empty, overrides the lib directory while HERE and
// InstallRoot still come from the executable's logical location.
func ResolveInstall(executable string, getenv func(string) string) (InstallPaths, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	here, err := ScriptDir(executable)
	if err != nil {
		return InstallPaths{}, err
	}
	root := filepath.Dir(filepath.Dir(here))
	lib := getenv("CCMORPH_LIB_DIR")
	if lib != "" {
		lib = filepath.Clean(lib)
	} else {
		lib = filepath.Join(root, "lib")
	}
	return InstallPaths{
		Executable:  executable,
		Here:        here,
		InstallRoot: root,
		LibDir:      lib,
		CorePath:    filepath.Join(filepath.Dir(lib), "libexec", "ccmorph-core"),
	}, nil
}

// ResolvedCore returns the symlink-resolved path of the core executable, or
// "" when CorePath cannot be resolved (for example, a missing core). This is
// the Cellar identity on Homebrew while CorePath keeps the opt spelling.
func (p InstallPaths) ResolvedCore() string {
	real, err := filepath.EvalSymlinks(p.CorePath)
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(real)
	if err != nil {
		return ""
	}
	return abs
}

// CoreStamp returns the cache-invalidation stamp for the core executable:
// resolved path, modification time and size, matching the Python RC. It is
// empty when the core cannot be resolved or statted.
func (p InstallPaths) CoreStamp() string {
	real := p.ResolvedCore()
	if real == "" {
		return ""
	}
	fi, err := os.Stat(real)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", real, fi.ModTime().UnixNano(), fi.Size())
}

// StatePaths is the RC state layout under one resolved state root.
type StatePaths struct {
	StateRoot string
	Bridge    string
	Edges     string
	Logs      string
	Config    string
}

// StateRootFromEnv resolves the RC state root with precedence
// CCMORPH_STATE_DIR, then XDG_CONFIG_HOME/ccmorph, then
// HOME/.config/ccmorph (falling back to the passwd home directory). The
// result is cleaned but not symlink-resolved.
func StateRootFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := getenv("CCMORPH_STATE_DIR"); v != "" {
		return filepath.Clean(v), nil
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "ccmorph"), nil
	}
	home := getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if home == "" {
		return "", ErrNoHome
	}
	return filepath.Join(filepath.Clean(home), ".config", "ccmorph"), nil
}

// ResolveState resolves the state, edges, logs and config paths from getenv.
func ResolveState(getenv func(string) string) (StatePaths, error) {
	root, err := StateRootFromEnv(getenv)
	if err != nil {
		return StatePaths{}, err
	}
	bridge := filepath.Join(root, "profiles", ".rc-bridge")
	return StatePaths{
		StateRoot: root,
		Bridge:    bridge,
		Edges:     filepath.Join(bridge, "edges"),
		Logs:      filepath.Join(bridge, "logs"),
		Config:    filepath.Join(root, "rc-hosts"),
	}, nil
}
