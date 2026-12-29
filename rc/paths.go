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

// maxSymlinkHops bounds the final-component symlink chain in followFinalSymlink.
const maxSymlinkHops = 40

// ErrNoHome reports that no HOME, nor a passwd home directory, names the RC
// state root.
var ErrNoHome = errors.New("rc: no home directory for state root")

// SymlinkLoopError reports a symlink chain longer than maxSymlinkHops and
// unwraps to syscall.ELOOP.
type SymlinkLoopError struct{ Path string }

func (e *SymlinkLoopError) Error() string { return "rc: too many levels of symbolic links: " + e.Path }
func (e *SymlinkLoopError) Unwrap() error { return syscall.ELOOP }

// cleanLogical removes empty and dot components without resolving "..".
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

// splitLogicalFile splits a non-directory file path into its logical parent
// (preserving ".." before symlinks) and final file name.
func splitLogicalFile(path string) (parent, base string, ok bool) {
	if path == "" || strings.HasSuffix(path, "/") {
		return "", "", false
	}
	s := cleanLogical(path)
	i := strings.LastIndexByte(s, '/')
	base = s[i+1:]
	if base == "" || base == "." || base == ".." {
		return "", "", false
	}
	switch {
	case i < 0:
		parent = "."
	case i == 0:
		parent = "/"
	default:
		parent = s[:i]
	}
	return parent, base, true
}

// followFinalSymlink follows symlinks only in the final path component,
// preserving logical ancestor symlinks such as Homebrew's opt/ccmorph.
func followFinalSymlink(executable string) (string, error) {
	if executable == "" {
		return "", errors.New("rc: empty executable path")
	}
	p := paths.AnchorPath(executable)
	for hop := 0; hop < maxSymlinkHops; hop++ {
		if !paths.IsSymlink(p) {
			return p, nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Dir(p) + string(filepath.Separator) + target
		}
		p = paths.AnchorPath(target)
	}
	return "", &SymlinkLoopError{Path: p}
}

// ResolveCorePath computes the core executable path while preserving the
// logical install spelling (such as Homebrew opt). When executable is the core
// binary (reached directly or via a ccmorph-rc / ccmorph-rc-hosts symlink),
// following the final link yields the core path so child invocations dispatch
// as ccmorph-core rather than re-entering the link's argv0 command.
// getenv is the per-invocation environment lookup; nil means os.Getenv.
func ResolveCorePath(executable string, getenv func(string) string) (string, error) {
	target, err := followFinalSymlink(executable)
	if err != nil {
		return "", err
	}
	here := filepath.Dir(target)
	if filepath.Base(here) == "remote-control" {
		if raw := paths.LibDirFromEnv(getenv); raw != "" {
			return filepath.Join(filepath.Dir(raw), "libexec", "ccmorph-core"), nil
		}
		return filepath.Join(filepath.Dir(filepath.Dir(here)), "libexec", "ccmorph-core"), nil
	}
	return target, nil
}

// resolveLogicalPath mirrors Python's Path(p).resolve(strict=False) via
// paths.ResolveReal, wrapping only symlink-loop errors in SymlinkLoopError.
func resolveLogicalPath(p string) (string, error) {
	real, err := paths.ResolveReal(p)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", &SymlinkLoopError{Path: p}
		}
		return "", err
	}
	return real, nil
}

// ResolvedCore returns the symlink-resolved path of the core executable, or
// "" when corePath cannot be resolved (for example, a missing core).
func ResolvedCore(corePath string) string {
	real, err := resolveLogicalPath(corePath)
	if err != nil || !paths.Exists(real) {
		return ""
	}
	return real
}

// CoreStamp returns the cache-invalidation stamp for the core executable:
// resolved path, modification time and size; empty when it cannot be statted.
func CoreStamp(corePath string) string {
	real := ResolvedCore(corePath)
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

// StateRootFromEnv resolves the RC state root via paths.ProfileRootFromEnv so
// RC and CLI always agree on the same physical state root, daemon socket, and
// profiles directory.
func StateRootFromEnv(getenv func(string) string) (string, error) {
	root, err := paths.ProfileRootFromEnv(getenv)
	if errors.Is(err, paths.ErrNoHome) {
		return "", ErrNoHome
	}
	return root, err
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
