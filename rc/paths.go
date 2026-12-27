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
	"strings"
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

// logicalPath is a filesystem path normalized the way Python pathlib's Path
// normalizes one: duplicate separators, "." components and trailing
// separators collapse, while ".." components are kept. Keeping ".." is what
// preserves filesystem meaning when a preceding component is a symlink:
// "link/../state" follows link before taking its parent. filepath.Clean and
// filepath.Join both collapse ".." lexically, so overrides and paths built
// from them must go through this type instead.
type logicalPath string

func parseLogicalPath(p string) (root string, parts []string) {
	if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
		root = "//"
		p = p[2:]
	} else if strings.HasPrefix(p, "/") {
		root = "/"
		p = p[1:]
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return root, parts
}

func formatLogicalPath(root string, parts []string) logicalPath {
	if len(parts) == 0 {
		if root != "" {
			return logicalPath(root)
		}
		return logicalPath(".")
	}
	return logicalPath(root + strings.Join(parts, "/"))
}

func newLogicalPath(p string) logicalPath {
	root, parts := parseLogicalPath(p)
	return formatLogicalPath(root, parts)
}

func (p logicalPath) String() string { return string(p) }

// parent mirrors pathlib Path.parent without resolving "..".
func (p logicalPath) parent() logicalPath {
	root, parts := parseLogicalPath(string(p))
	if len(parts) == 0 {
		return formatLogicalPath(root, nil)
	}
	return formatLogicalPath(root, parts[:len(parts)-1])
}

// splitLogicalFile splits a non-directory file path into its logical parent
// (preserving ".." before symlinks) and final file name in a single parse.
// Returns ok=false for empty paths, trailing slashes, roots, or trailing "..".
func splitLogicalFile(path string) (parent logicalPath, base string, ok bool) {
	if path == "" || strings.HasSuffix(path, "/") {
		return "", "", false
	}
	root, parts := parseLogicalPath(path)
	if len(parts) == 0 || parts[len(parts)-1] == ".." {
		return "", "", false
	}
	return formatLogicalPath(root, parts[:len(parts)-1]), parts[len(parts)-1], true
}

// join mirrors pathlib's "/" operator without resolving "..". An absolute
// element replaces the current path, as pathlib does.
func (p logicalPath) join(elems ...string) logicalPath {
	root, parts := parseLogicalPath(string(p))
	for _, elem := range elems {
		if elem == "" {
			continue
		}
		if strings.HasPrefix(elem, "/") {
			root, parts = parseLogicalPath(elem)
			continue
		}
		_, more := parseLogicalPath(elem)
		parts = append(parts, more...)
	}
	return formatLogicalPath(root, parts)
}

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
	herePath := newLogicalPath(here)
	root := herePath.parent().parent()
	var lib logicalPath
	if raw := getenv("CCMORPH_LIB_DIR"); raw != "" {
		lib = newLogicalPath(raw)
	} else {
		lib = root.join("lib")
	}
	return InstallPaths{
		Executable:  executable,
		Here:        herePath.String(),
		InstallRoot: root.String(),
		LibDir:      lib.String(),
		CorePath:    lib.parent().join("libexec", "ccmorph-core").String(),
	}, nil
}

// evalAbs resolves symlinks in p and returns its canonical absolute path.
// When p is relative and EvalSymlinks yields a relative result, the second
// EvalSymlinks resolves any symlinked ancestor in the working directory.
func evalAbs(p string) (string, bool) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	if filepath.IsAbs(r) {
		return r, true
	}
	abs, err := filepath.Abs(r)
	if err != nil {
		return "", false
	}
	if r2, err := filepath.EvalSymlinks(abs); err == nil {
		return r2, true
	}
	return abs, true
}

// resolveLogicalPath mirrors Python pathlib's Path(p).resolve() (strict=False):
// symlinks are followed before ".." through the OS on the deepest existing
// prefix, and any non-existent trailing segments are joined onto it.
func resolveLogicalPath(p string) (string, error) {
	if resolved, ok := evalAbs(p); ok {
		return resolved, nil
	}
	root, parts := parseLogicalPath(p)
	for cut := len(parts) - 1; cut >= 0; cut-- {
		prefix := formatLogicalPath(root, parts[:cut]).String()
		if abs, ok := evalAbs(prefix); ok {
			segs := append([]string{abs}, parts[cut:]...)
			return filepath.Join(segs...), nil
		}
	}
	return filepath.Abs(p)
}

// ResolvedCore returns the symlink-resolved path of the core executable, or
// "" when CorePath cannot be resolved (for example, a missing core). This is
// the Cellar identity on Homebrew while CorePath keeps the opt spelling.
func (p InstallPaths) ResolvedCore() string {
	if abs, ok := evalAbs(p.CorePath); ok {
		return abs
	}
	return ""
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
// HOME/.config/ccmorph (falling back to the passwd home directory). Values
// are normalized like pathlib Path (duplicate separators and "." collapse)
// but ".." is preserved so the filesystem resolves it after any symlink, and
// the result is not symlink-resolved.
func StateRootFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := getenv("CCMORPH_STATE_DIR"); v != "" {
		return newLogicalPath(v).String(), nil
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return newLogicalPath(xdg).join("ccmorph").String(), nil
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
	return newLogicalPath(home).join(".config", "ccmorph").String(), nil
}

// ResolveState resolves the state, edges, logs and config paths from getenv.
func ResolveState(getenv func(string) string) (StatePaths, error) {
	root, err := StateRootFromEnv(getenv)
	if err != nil {
		return StatePaths{}, err
	}
	rootPath := newLogicalPath(root)
	bridge := rootPath.join("profiles", ".rc-bridge")
	return StatePaths{
		StateRoot: rootPath.String(),
		Bridge:    bridge.String(),
		Edges:     bridge.join("edges").String(),
		Logs:      bridge.join("logs").String(),
		Config:    rootPath.join("rc-hosts").String(),
	}, nil
}
