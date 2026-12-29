// Package paths holds the installed layout's durable contracts: where
// machine-local state lives, where profiles and the registry live, where the
// core binary lives, the file predicates and the symlink resolver every
// package asks of a path, and the atomic write every state file goes through.
// Each was a small helper hand-written in every package that needed it, and
// copies drift (#303, #422, #521, #523, #520); each has this one definition
// instead. The test harness tests/harness/ccmorph.sh spells the same state path.
package paths

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

// CcmorphHome is the single self-contained root directory selected by
// $CCMORPH_HOME, or "" when unset. Setting CCMORPH_HOME redirects all three
// ccmorph roots under one directory (config/, state/, claude/) so a sandboxed
// or read-only $HOME never receives writes. Every subroot and spelling derives
// from Resolve here, so a relative path anchors at the current working
// directory and a symlink followed by `..` reaches the directory the OS names
// instead of one lexically collapsed path.
func CcmorphHome() string {
	v := strings.TrimSpace(os.Getenv("CCMORPH_HOME"))
	if v == "" {
		return ""
	}
	return Resolve(v)
}

// StateDir is the derived-state root, where usage rows, receipts, prices and
// the mask key live: $CCMORPH_HOME/state, else $XDG_STATE_HOME/ccmorph, else
// ~/.local/state/ccmorph. It is derived state (docs/ARCHITECTURE.md): deleting
// it loses no configuration, no profile and no credential.
func StateDir() string {
	if h := CcmorphHome(); h != "" {
		return filepath.Join(h, "state")
	}
	if root := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); root != "" {
		return filepath.Join(root, "ccmorph")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "ccmorph")
}

// SpelledFromHome is path cleaned and spelled ~/… under the home directory, the
// way a page names a path a person will type: the default roots spell
// themselves ~/.config/ccmorph and ~/.local/state/ccmorph, and only a
// redirected root changes the page. Elsewhere, and the home itself, it is the
// cleaned path.
func SpelledFromHome(path string) string {
	root := filepath.Clean(path)
	if home, err := os.UserHomeDir(); err == nil {
		if rel, ok := strings.CutPrefix(root, home+string(filepath.Separator)); ok {
			return "~/" + rel
		}
	}
	return root
}

// AccountHome is the passwd entry's home, for a process started with HOME
// unset. A variable so a test can pin the account the way a real one cannot.
var AccountHome = func() string {
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

// Home is the home directory the profile root is built on: $HOME, else the
// account's own from the password database — and when it had to look, the
// answer is re-exported as HOME for every later reader (#138: canonical
// settings, the projects stores, doctor, rm, setup-profile, settings-compose
// and Claude Code itself all read HOME), never a path relative to the cwd.
// With neither HOME nor an account home nothing absolute can be built on, so
// the process stops there with the one reason and the fix, as the launcher
// always has.
func Home() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	home := AccountHome()
	if home == "" {
		fmt.Fprintln(os.Stderr, "ccmorph: HOME is unset and no home directory is known; set HOME")
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	return home
}

// ClaudeHome is Claude Code's shared directory: $CCMORPH_HOME/claude when
// CCMORPH_HOME is set, else ~/.claude over Home. Canonical settings, the
// shared projects store and the profile links all hang off it. Built on Home,
// never on a raw $HOME, so an unset HOME never makes it relative to the cwd (#138).
func ClaudeHome() string {
	if h := CcmorphHome(); h != "" {
		return filepath.Join(h, "claude")
	}
	return filepath.Join(Home(), ".claude")
}

// ProfileRoot is where profiles and the registry live, the ladder every
// builder of that root answers: $CCMORPH_STATE_DIR, else $CCMORPH_HOME/config,
// else $XDG_CONFIG_HOME/ccmorph, else ~/.config/ccmorph over Home — the ladder
// tests/harness/ccmorph.sh spells as
// _CCMORPH_DIR="${CCMORPH_STATE_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph}".
// The three Go
// spellings this replaced (#523) agreed only under a launch, and answered
// two different nonexistent roots when the core ran on its own with HOME
// unset.
func ProfileRoot() string {
	if v := os.Getenv("CCMORPH_STATE_DIR"); v != "" {
		return filepath.Clean(v)
	}
	if h := CcmorphHome(); h != "" {
		return filepath.Join(h, "config")
	}
	if cfg := os.Getenv("XDG_CONFIG_HOME"); cfg != "" {
		return filepath.Join(cfg, "ccmorph")
	}
	return filepath.Join(Home(), ".config", "ccmorph")
}

// InstallerSpelling is the install's directory as install.sh spells it:
// "${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph/<rel>", joined as a string the way
// the installer joins it (never cleaned), and deliberately not ProfileRoot —
// CCMORPH_STATE_DIR redirects the profiles, not where the installer put the
// code (GH-971). "" when neither XDG_CONFIG_HOME nor HOME names a root.
func InstallerSpelling(rel string) string {
	root := os.Getenv("XDG_CONFIG_HOME")
	if root == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return ""
		}
		root = home + "/.config"
	}
	return root + "/ccmorph/" + rel
}

// ProfileRootSpelling is the profile/state root as install.sh spells it:
// $CCMORPH_STATE_DIR, else $CCMORPH_HOME/config, else
// "${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph". CCMORPH_HOME comes from
// CcmorphHome, the one resolver every subroot uses; the legacy overrides keep
// their raw spelling so a `..` after a symlink reaches physical leaf
// resolution intact (#731).
func ProfileRootSpelling() string {
	if v := os.Getenv("CCMORPH_STATE_DIR"); v != "" {
		return v
	}
	if h := CcmorphHome(); h != "" {
		return filepath.Join(h, "config")
	}
	if root := os.Getenv("XDG_CONFIG_HOME"); root != "" {
		return root + "/ccmorph"
	}
	return Home() + "/.config/ccmorph"
}

// StateDirSpelling is the usage-receipts root as install.sh spells it:
// $CCMORPH_HOME/state, else "${XDG_STATE_HOME:-$HOME/.local/state}/ccmorph".
// CCMORPH_HOME comes from CcmorphHome, the one resolver every subroot uses;
// the legacy fallback stays raw so trailing slashes and `symlink/..` segments
// reach physical leaf resolution.
func StateDirSpelling() string {
	if h := CcmorphHome(); h != "" {
		return filepath.Join(h, "state")
	}
	if root := os.Getenv("XDG_STATE_HOME"); root != "" {
		return root + "/ccmorph"
	}
	return Home() + "/.local/state/ccmorph"
}

// LibDir is the installation's lib/ directory: $CCMORPH_LIB_DIR, else the
// lib/ beside the running binary (lib/ finds libexec/ and share/ beside
// itself).
func LibDir() string {
	if v := os.Getenv("CCMORPH_LIB_DIR"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Join(filepath.Dir(filepath.Dir(exe)), "lib")
}

// Core is the install's ccmorph-core: libexec/ beside LibDir. Run under the
// name "ccmorph" (argv[0]) it is the `ccmorph` command itself.
func Core() string { return filepath.Join(filepath.Dir(LibDir()), "libexec", "ccmorph-core") }

// Ccmorph is the `ccmorph` command as a child: the install's core under that
// name, so it reads the host's local.sh exactly as the command does.
func Ccmorph(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Core(), args...)
	cmd.Args[0] = "ccmorph"
	return cmd
}

// Exists reports whether path can be stat'ed at all.
func Exists(path string) bool { _, err := os.Stat(path); return err == nil }

// IsDir reports whether path is a directory.
func IsDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// IsFile reports whether path is a regular file.
func IsFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// IsRegular reports whether path itself is a regular file, refusing symlinks
// where IsFile follows them: IsFile answers for the file a link points at,
// IsRegular reads the name's own file (os.Lstat), so a linked credential or
// settings file is refused, not followed (GH-1791, where eight call sites
// spelled this out inline).
func IsRegular(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

// IsExecutable reports whether path's mode carries an exec bit for someone:
// os.Stat + Perm()&0o111, links followed. It reads mode bits, not the
// effective uid's X_OK — adapter's syscall.Access keeps that different
// question — so a name's mode alone answers, same as the three hand-rolled
// gates it replaced (GH-1796).
func IsExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().Perm()&0o111 != 0
}

// IsSymlink reports whether path itself is a symbolic link (a link to a
// directory is a symlink, not a directory).
func IsSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// Lexists reports whether path itself can be lstat'ed: a broken symlink
// lexists, where Exists follows the link and answers no.
func Lexists(path string) bool { _, err := os.Lstat(path); return err == nil }

// SameFile is whether the two paths name one file, links followed: a symlink
// at either path is the file it points at, so a native link to a history file
// and the file itself are one file — the follow keepHistory's "a native link
// to the same file gives way" needs. A path that cannot be stat'ed is never
// the same file (#562).
func SameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

// SameInode is whether both paths each hold one file: the same inode under
// both names, the claim a move's hardlink pair leaves. A symlink is its own
// file here — it does not count as the file it points at, where SameFile
// follows it — so a link sitting at a taken name is another row's, never the
// claim (#562).
func SameInode(a, b string) bool {
	ia, err := os.Lstat(a)
	if err != nil {
		return false
	}
	ib, err := os.Lstat(b)
	return err == nil && os.SameFile(ia, ib)
}

// Resolve is p resolved the way the OS walks it — Path.resolve() with a
// missing tail kept: relative paths anchor at the current working directory,
// every existing symlink prefix is evaluated before any later `..`, and only
// then is a nonexistent tail applied lexically. Thus symlink/../box names the
// directory the OS opens even when box does not exist yet. A path no prefix of
// which can be followed (for example a link loop) resolves to its cleaned
// absolute form instead, and an empty p stays empty, the callers' marker for an
// unset path.
func Resolve(p string) string {
	if p == "" {
		return ""
	}
	raw := p
	if !filepath.IsAbs(raw) {
		cwd, err := os.Getwd()
		if err != nil {
			return p
		}
		raw = cwd + string(filepath.Separator) + raw
	}
	queue := strings.Split(raw, string(filepath.Separator))
	resolved := make([]string, 0, len(queue))
	hops := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		candidate := string(filepath.Separator) + strings.Join(append(append([]string(nil), resolved...), comp), string(filepath.Separator))
		fi, err := os.Lstat(candidate)
		if err != nil {
			// Nothing here can be followed: the rest of the path is a missing
			// tail, applied lexically to the resolved prefix.
			return joinResolvedTail(resolved, append([]string{comp}, queue...))
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > 255 {
				return filepath.Clean(raw)
			}
			target, err := os.Readlink(candidate)
			if err != nil {
				return filepath.Clean(raw)
			}
			if filepath.IsAbs(target) {
				resolved = resolved[:0]
			}
			queue = append(strings.Split(target, string(filepath.Separator)), queue...)
			continue
		}
		resolved = append(resolved, comp)
	}
	return string(filepath.Separator) + strings.Join(resolved, string(filepath.Separator))
}

func joinResolvedTail(resolved, tail []string) string {
	stack := append([]string(nil), resolved...)
	for _, comp := range tail {
		switch comp {
		case "", ".":
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, comp)
		}
	}
	return string(filepath.Separator) + strings.Join(stack, string(filepath.Separator))
}
