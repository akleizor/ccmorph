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
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
)

func hasDotDot(p string) bool {
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if part == ".." {
			return true
		}
	}
	return false
}

// AnchorPath turns raw into an absolute path without collapsing `..` across
// symlinks lexically. Each `..` resolves the prefix before it with Resolve so
// `link/../cfg` reaches the physical parent of `link`'s target, while the final
// component is never dereferenced so symlink checks on the root itself still
// see it. Leading or trailing whitespace in raw is preserved verbatim because
// filesystem names may contain spaces; callers reading environment variables
// trim before passing the value.
func AnchorPath(raw string) string {
	if raw == "" {
		return ""
	}
	p := raw
	if !filepath.IsAbs(p) {
		cwd, err := os.Getwd()
		if err != nil {
			return p
		}
		p = cwd + string(filepath.Separator) + p
	}
	if !hasDotDot(p) {
		return filepath.Clean(p)
	}
	cur := string(filepath.Separator)
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		switch part {
		case "", ".":
			continue
		case "..":
			if IsSymlink(cur) {
				cur = Resolve(cur)
			}
			cur = filepath.Dir(cur)
		default:
			cur = filepath.Join(cur, part)
		}
	}
	return cur
}

// ResolveReal canonicalizes p like Python's Path(p).resolve(strict=False):
// `symlink/..` prefixes resolve physically via AnchorPath, and when leaf
// directories do not exist yet it resolves the deepest existing prefix and
// joins the missing tail. Errors other than ENOENT/ENOTDIR (such as ELOOP) are
// returned directly.
func ResolveReal(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errors.New("embedded null byte")
	}
	p = AnchorPath(p)
	if p == "" {
		return "", nil
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, nil
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", err
	}
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == filepath.Separator {
			if r, err := filepath.EvalSymlinks(p[:i]); err == nil {
				return filepath.Join(r, p[i+1:]), nil
			}
		}
	}
	return p, nil
}

// CcmorphHome is the single self-contained root directory selected by
// $CCMORPH_HOME, or "" when unset. Setting CCMORPH_HOME redirects all three
// ccmorph roots under one directory (config/, state/, claude/) so a sandboxed
// or read-only $HOME never receives writes. A relative path or one containing
// `..` resolves via AnchorPath so symlinks and child processes stay anchored.
func CcmorphHome() string {
	return AnchorPath(CcmorphHomeSpelling())
}

// CcmorphHomeSpelling is the raw trimmed $CCMORPH_HOME without lexical cleaning,
// matching ProfileRootSpelling and StateDirSpelling so a `..` after a symlink
// reaches physical leaf resolution intact.
func CcmorphHomeSpelling() string {
	return strings.TrimSpace(os.Getenv("CCMORPH_HOME"))
}

// AnchorRootEnv resolves relative CCMORPH_HOME, CCMORPH_STATE_DIR,
// CCMORPH_LIB_DIR, XDG_CONFIG_HOME, and XDG_STATE_HOME values in the process
// environment via AnchorPath and trims surrounding whitespace on absolute
// values once so child processes and spelling readers agree without collapsing
// already-absolute `symlink/..` spellings needed for uninstall reports.
func AnchorRootEnv() {
	for _, name := range []string{"CCMORPH_HOME", "CCMORPH_STATE_DIR", "CCMORPH_LIB_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		raw := os.Getenv(name)
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if !filepath.IsAbs(trimmed) {
			os.Setenv(name, AnchorPath(trimmed))
		} else if trimmed != raw {
			os.Setenv(name, trimmed)
		}
	}
}

// StateDir is the derived-state root, where usage rows, receipts, prices and
// the mask key live: $CCMORPH_HOME/state, else $XDG_STATE_HOME/ccmorph, else
// ~/.local/state/ccmorph. It is derived state (docs/ARCHITECTURE.md): deleting
// it loses no configuration, no profile and no credential.
func StateDir() string {
	return AnchorPath(StateDirSpelling())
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
// unset.
func AccountHome() string {
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

// ErrNoHome is returned by HomeErr (and panicked by Home) when neither HOME nor
// an account home directory is known. Command entrypoints in cmd/ recover it,
// print its message to stderr, and exit 1.
var ErrNoHome = errors.New("ccmorph: HOME is unset and no home directory is known; set HOME")

// HomeErr resolves the home directory without panicking: $HOME, else the
// account's own from the password database (re-exported as HOME for every later
// reader), else ErrNoHome.
func HomeErr() (string, error) {
	if home, err := os.UserHomeDir(); err == nil {
		return home, nil
	}
	home := AccountHome()
	if home == "" {
		return "", ErrNoHome
	}
	os.Setenv("HOME", home)
	return home, nil
}

// Home is the home directory the profile root is built on: $HOME, else the
// account's own from the password database — and when it had to look, the
// answer is re-exported as HOME for every later reader (#138: canonical
// settings, the projects stores, doctor, rm, setup-profile, settings-compose
// and Claude Code itself all read HOME), never a path relative to the cwd.
// With neither HOME nor an account home nothing absolute can be built on, so
// Home panics with ErrNoHome for the command entrypoint to report and exit 1.
func Home() string {
	home, err := HomeErr()
	if err != nil {
		panic(err)
	}
	return home
}

// ClaudeHomeFor returns Claude Code's own directory (~/.claude) under home.
// Every caller that constructs a user's .claude root over an explicit home
// directory goes through this single owner instead of spelling ".claude" again.
func ClaudeHomeFor(home string) string { return filepath.Join(home, ".claude") }

// ClaudeHome is Claude Code's shared directory: $CCMORPH_HOME/claude when
// CCMORPH_HOME is set, else ~/.claude over Home. Canonical settings, the
// shared projects store and the profile links all hang off it. Built on Home,
// never on a raw $HOME, so an unset HOME never makes it relative to the cwd (#138).
func ClaudeHome() string {
	return AnchorPath(ClaudeHomeSpelling())
}

// ClaudeHomeSpelling is Claude Code's shared directory as install.sh spells it:
// $CCMORPH_HOME/claude when CCMORPH_HOME is set, else $HOME/.claude, never
// lexically cleaned so `symlink/..` segments reach physical leaf resolution.
func ClaudeHomeSpelling() string {
	if h := CcmorphHomeSpelling(); h != "" {
		return h + "/claude"
	}
	return Home() + "/.claude"
}

func selectProfileRoot(getenv func(string) string, resolveHome func() (string, error)) (base, rel string, err error) {
	if v := strings.TrimSpace(getenv("CCMORPH_STATE_DIR")); v != "" {
		return v, "", nil
	}
	if h := strings.TrimSpace(getenv("CCMORPH_HOME")); h != "" {
		return h, "config", nil
	}
	if cfg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); cfg != "" {
		return cfg, "ccmorph", nil
	}
	home, err := resolveHome()
	if err != nil {
		return "", "", err
	}
	return home, ".config/ccmorph", nil
}

func profileRootFrom(getenv func(string) string, resolveHome func() (string, error)) (string, error) {
	base, rel, err := selectProfileRoot(getenv, resolveHome)
	if err != nil {
		return "", err
	}
	base = AnchorPath(base)
	if rel == "" {
		return base, nil
	}
	return filepath.Join(base, rel), nil
}

// ProfileRootFromEnv resolves the profile/state root from getenv using the
// canonical precedence CCMORPH_STATE_DIR, CCMORPH_HOME/config,
// XDG_CONFIG_HOME/ccmorph, HOME/.config/ccmorph (then passwd AccountHome),
// anchoring `symlink/..` physically via AnchorPath without mutating os.Environ.
func ProfileRootFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	return profileRootFrom(getenv, func() (string, error) {
		home := strings.TrimSpace(getenv("HOME"))
		if home == "" {
			home = AccountHome()
		}
		if home == "" {
			return "", ErrNoHome
		}
		return home, nil
	})
}

// ProfileRoot is where profiles and the registry live, the ladder every
// builder of that root answers: $CCMORPH_STATE_DIR, else $CCMORPH_HOME/config,
// else $XDG_CONFIG_HOME/ccmorph, else ~/.config/ccmorph over Home — matching
// tests/harness/ccmorph.sh and share/zsh/site-functions/_ccmorph. The three Go
// spellings this replaced (#523) agreed only under a launch, and answered
// two different nonexistent roots when the core ran on its own with HOME
// unset.
func ProfileRoot() string {
	root, err := profileRootFrom(os.Getenv, HomeErr)
	if err != nil {
		panic(err)
	}
	return root
}

// InstallerSpelling is the install's directory as install.sh spells it:
// "${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph/<rel>", joined as a string the way
// the installer joins it (never cleaned), and deliberately not ProfileRoot —
// CCMORPH_STATE_DIR redirects the profiles, not where the installer put the
// code (GH-971). "" when neither XDG_CONFIG_HOME nor HOME names a root.
func InstallerSpelling(rel string) string {
	root := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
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
// "${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph", never lexically cleaned so a
// `..` after a symlink reaches physical leaf resolution intact.
func ProfileRootSpelling() string {
	base, rel, err := selectProfileRoot(os.Getenv, HomeErr)
	if err != nil {
		panic(err)
	}
	if rel == "" {
		return base
	}
	return base + "/" + rel
}

// StateDirSpelling is the usage-receipts root as install.sh spells it:
// $CCMORPH_HOME/state, else "${XDG_STATE_HOME:-$HOME/.local/state}/ccmorph",
// never lexically cleaned so trailing slashes and `symlink/..` segments reach
// physical leaf resolution.
func StateDirSpelling() string {
	if h := CcmorphHomeSpelling(); h != "" {
		return h + "/state"
	}
	if root := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); root != "" {
		return root + "/ccmorph"
	}
	return Home() + "/.local/state/ccmorph"
}

// LibDirFromEnv returns the anchored CCMORPH_LIB_DIR override from getenv, or
// "" when unset/blank.
func LibDirFromEnv(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	return AnchorPath(strings.TrimSpace(getenv("CCMORPH_LIB_DIR")))
}

// LibDirOverride returns the anchored $CCMORPH_LIB_DIR override, or "" when
// unset/blank.
func LibDirOverride() string { return LibDirFromEnv(nil) }

// LibDir is the installation's lib/ directory: $CCMORPH_LIB_DIR, else the
// lib/ beside the running binary (lib/ finds libexec/ and share/ beside
// itself).
func LibDir() string {
	if v := LibDirOverride(); v != "" {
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

// Resolve is p with every symlink along it evaluated — Path.resolve() with a
// missing tail kept: a path EvalSymlinks cannot follow (nothing is named, or
// a link loops) resolves to its absolute form instead, and an empty p stays
// empty, the callers' marker for an unset path.
func Resolve(p string) string {
	if p == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

// PrivateOwner is the file inside a private view's root naming the claude pid
// that runs from the view: the stale sweep reaps the view only once that
// process is gone, however long the session ran (#166).
const PrivateOwner = "ccmorph-owner"

// PrivateOwnerStart sits beside PrivateOwner: the kernel's mark of when that
// claude started (proc.StartToken), so the sweep knows the claude from a later
// process that took its number without reading any clock (#218).
const PrivateOwnerStart = "ccmorph-owner-start"
