// Package rc is the optional Remote Control extension. It is deliberately
// outside the core shim, cli and cmd dispatch: only cmd may import it, and
// ordinary ccmorph commands do not load or run anything here.
package rc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

// maxSymlinkHops is the Python RC's _script_dir symlink-chain bound.
const maxSymlinkHops = 40

// ErrNoHome reports that no HOME, nor a passwd home directory, names the RC
// state root.
var ErrNoHome = errors.New("rc: no home directory for state root")

// SymlinkLoopError reports a symlink chain longer than maxSymlinkHops and
// unwraps to syscall.ELOOP.
type SymlinkLoopError struct{ Path string }

func (e *SymlinkLoopError) Error() string { return "rc: too many levels of symbolic links: " + e.Path }
func (e *SymlinkLoopError) Unwrap() error { return syscall.ELOOP }

// logicalPath keeps ".." unresolved so "link/../state" follows link before
// taking its parent; duplicate separators, "." and trailing separators drop.
type logicalPath string

func cleanLogical(p string) string {
	root := ""
	if strings.HasPrefix(p, "/") {
		root, p = "/", strings.TrimLeft(p, "/")
	}
	var parts []string
	for _, part := range strings.Split(p, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		if root != "" {
			return root
		}
		return "."
	}
	return root + strings.Join(parts, "/")
}

func newLogicalPath(p string) logicalPath { return logicalPath(cleanLogical(p)) }
func (p logicalPath) String() string      { return string(p) }

// parent returns the logical parent without resolving "..".
func (p logicalPath) parent() logicalPath {
	s := string(p)
	if i := strings.LastIndexByte(s, '/'); i > 0 {
		return logicalPath(s[:i])
	} else if i == 0 {
		return "/"
	}
	return "."
}

// join appends elems like pathlib's "/": an absolute elem replaces the path and
// ".." stays unresolved.
func (p logicalPath) join(elems ...string) logicalPath {
	s := string(p)
	for _, e := range elems {
		if e == "" {
			continue
		}
		if strings.HasPrefix(e, "/") || s == "" || s == "." {
			s = e
		} else if strings.HasSuffix(s, "/") {
			s += e
		} else {
			s += "/" + e
		}
	}
	return logicalPath(s)
}

// splitLogicalFile splits a non-directory file path into its logical parent
// (preserving ".." before symlinks) and final file name.
func splitLogicalFile(path string) (logicalPath, string, bool) {
	if path == "" || strings.HasSuffix(path, "/") {
		return "", "", false
	}
	s := cleanLogical(path)
	i := strings.LastIndexByte(s, '/')
	base := s[i+1:]
	if base == "" || base == "." || base == ".." {
		return "", "", false
	}
	parent := s[:i]
	if i == 0 {
		parent = "/"
	} else if i < 0 {
		parent = "."
	}
	return logicalPath(parent), base, true
}

// ScriptDir returns the directory holding the RC script or executable named
// by executable, the Go counterpart of the Python RC's HERE. Only the final
// component is followed when it is a symlink, so Homebrew's opt/ccmorph
// ancestor link stays logical (opt) instead of collapsing into Cellar.
func ScriptDir(executable string) (string, error) {
	if executable == "" {
		return "", errors.New("rc: empty executable path")
	}
	p, err := filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	for hop := 0; hop < maxSymlinkHops; hop++ {
		if !paths.IsSymlink(p) {
			return filepath.Dir(p), nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		if p, err = filepath.Abs(target); err != nil {
			return "", err
		}
	}
	return "", &SymlinkLoopError{Path: p}
}

// InstallPaths is the logical layout of one RC installation: InstallRoot,
// LibDir and CorePath keep the invocation spelling (Homebrew opt, clone,
// ~/.local/bin links) while ResolvedCore is the resolved core identity.
type InstallPaths struct {
	Here, InstallRoot, LibDir, CorePath string
}

// ResolveInstall computes the RC logical install layout for executable.
// getenv is the per-invocation environment lookup; nil means os.Getenv.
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
	lib := root.join("lib")
	if raw := getenv("CCMORPH_LIB_DIR"); raw != "" {
		lib = newLogicalPath(raw)
	}
	return InstallPaths{
		Here:        herePath.String(),
		InstallRoot: root.String(),
		LibDir:      lib.String(),
		CorePath:    lib.parent().join("libexec", "ccmorph-core").String(),
	}, nil
}

// resolveLogicalPath mirrors Python's Path(p).resolve(strict=False): symlinks
// are followed before ".." through the OS, a missing tail joins the deepest
// resolved prefix, and a symlink loop reports SymlinkLoopError.
func resolveLogicalPath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errors.New("embedded null byte")
	}
	if !filepath.IsAbs(p) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = cwd + "/" + p
	}
	p = cleanLogical(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved, nil
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", &SymlinkLoopError{Path: p}
	}
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			if prefix, err := filepath.EvalSymlinks(p[:i]); err == nil {
				return filepath.Join(prefix, p[i+1:]), nil
			}
		}
	}
	return filepath.Clean(p), nil
}

// ResolvedCore returns the symlink-resolved path of the core executable, or
// "" when CorePath cannot be resolved (for example, a missing core).
func (p InstallPaths) ResolvedCore() string {
	real, err := resolveLogicalPath(p.CorePath)
	if err != nil || !paths.Exists(real) {
		return ""
	}
	return real
}

// CoreStamp returns the cache-invalidation stamp for the core executable:
// resolved path, modification time and size; empty when it cannot be statted.
func (p InstallPaths) CoreStamp() string {
	real := p.ResolvedCore()
	fi, err := os.Stat(real)
	if real == "" || err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", real, fi.ModTime().UnixNano(), fi.Size())
}

// StatePaths is the RC state layout under one resolved state root.
type StatePaths struct {
	StateRoot, Bridge, Edges, Logs, Config string
}

// StateRootFromEnv resolves the RC state root with precedence
// CCMORPH_STATE_DIR, CCMORPH_HOME/config, XDG_CONFIG_HOME/ccmorph,
// HOME/.config/ccmorph (then the passwd home). CCMORPH_HOME goes through
// paths.Resolve, the same resolver every other CCMORPH_HOME subroot uses; the
// legacy overrides keep ".." for the filesystem to resolve after symlinks.
func StateRootFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := getenv("CCMORPH_STATE_DIR"); v != "" {
		return cleanLogical(v), nil
	}
	if h := strings.TrimSpace(getenv("CCMORPH_HOME")); h != "" {
		return filepath.Join(paths.Resolve(h), "config"), nil
	}
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		return newLogicalPath(xdg).join("ccmorph").String(), nil
	}
	home := getenv("HOME")
	if home == "" {
		home = paths.AccountHome()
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
