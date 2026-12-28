package cli

// zsh completion doctor checks: the ${(q)}-quoting and shell-word spelling
// install.sh's hint shares, the bounded probe that asks a fresh login shell
// whether a completion is bound to the ccmorph command, and the two halves of
// the completion hint doctor prints. Moved from doctor.go (GH-1695); the
// completion verdict comes only from the live probe, never from a static
// reading of the person's startup files.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// zshQuote is zsh's ${(q)s} for printable ASCII, the spelling install.sh prints
// the fpath directory in, so a path with a space or a quote reads the same in
// both lines (GH-971): a backslash before each byte zsh would read as syntax.
// A letter, digit, byte >= 0x80 or one of ! % + , - . / : @ _ is bare, and so
// is = or ~ unless it comes first. A control byte has no backslash spelling
// (zsh prints $'...'), so that path falls back to shellWord's.
func zshQuote(s string) string {
	if s == "" {
		return "''"
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c < 0x20 || c == 0x7f:
			return shellWord(s)
		case zshBareByte(c):
		case (c == '=' || c == '~') && i > 0:
		default:
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

func zshBareByte(c byte) bool {
	return c >= 0x80 || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' || strings.IndexByte("!%+,-./:@_", c) >= 0
}

// shellWord spells s as one shell word: bare when it is plain, else in single quotes.
func shellWord(s string) string {
	plain := s != ""
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+,:@%=", r)) {
			plain = false
		}
	}
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// completionProbeDeadline bounds the zsh the completion row starts; a shell
// that cannot answer in time is read as "cannot tell": the row then says what
// the startup files still miss — never a guess, and never silence, which would
// read as a working completion. A variable so the test can shorten it.
var completionProbeDeadline = 5 * time.Second

// completionProbeAnswer is completionBound's test seam: when non-nil it
// answers the probe in place of the login shell, so a check can pin what a
// new zsh would say and bind its verdict to that answer instead of to a
// clock (#929). Production never sets it; every real probe keeps the
// deadline above and the fail-safe row that answers for a shell which cannot.
var completionProbeAnswer func(zdot string) (bound, answered bool)

// completionBound asks a new zsh the only question that matters: does that
// shell have a completion bound to the ccmorph command? It starts the login
// shell a new terminal would ($SHELL, or zsh from PATH) with ZDOTDIR forced to
// zdot so the person's own startup files are the ones that load, and FPATH
// dropped so the shell rebuilds fpath from those files exactly as a fresh
// terminal does — a leaked FPATH would replace the whole array and hide even
// compinit. answered is false when no marker came back (no shell, a broken
// rc, a timeout); bound is true only when the shell named a completion. The
// shell may write a zcompdump or touch nothing else a terminal's shells do
// not; nothing of the person's is edited.
func (flow *doctorRunner) completionBound(zdot string) (bound, answered bool) {
	if completionProbeAnswer != nil {
		return completionProbeAnswer(zdot)
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		if p, err := exec.LookPath("zsh"); err == nil {
			shell = p
		} else {
			return false, false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), completionProbeDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc",
		`print -r -- "__ccmorph_completion_${_comps[ccmorph]-}"`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "FPATH=") || strings.HasPrefix(kv, "ZDOTDIR=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "ZDOTDIR="+zdot)
	out, _ := cmd.Output()
	if ctx.Err() != nil {
		return false, false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "__ccmorph_completion_"); ok {
			return v != "", true
		}
	}
	return false, false
}

// zshCompletion is what doctor learned about Tab completion in a new zsh
// (#363): zsh completes ccmorph only when the install's directory is on fpath
// and something has run compinit, so the hint has two halves, each its own
// method. ask is false when there is nothing to say: no completion file
// installed, or a bash or fish login shell.
type zshCompletion struct {
	ask    bool
	dir    string // the install's share/zsh/site-functions, resolved
	shown  string // install.sh's spelling of dir, "" when dir is not the installer's path
	rcName string // the .zshrc as a person writes it: ~/.zshrc under HOME
	bound  bool   // a new zsh answered with a completion bound to ccmorph
}

// fpathWord is the directory as the fpath line spells it: in install.sh's own
// spelling and quoting when dir is the installer's path, so the two lines are
// byte-identical, and in doctor's single quotes for an install elsewhere.
func (c zshCompletion) fpathWord() string {
	if c.shown != "" {
		return zshQuote(c.shown)
	}
	return shellWord(c.dir)
}

// completionSpelling is the installer's spelling of dir, or "" when the
// installer's path is not this directory. It is dir as install.sh prints it: the configured
// ~/.config/ccmorph/share/zsh/site-functions when that path is this very
// directory, so the line doctor asks a person to add is byte-identical to the
// installer's own. The install is usually reached through a symlink — macOS
// resolves /tmp to /private/tmp, and a package manager links the library into
// place — so doctor's own path is not the one the startup file names, and a
// reader comparing the two lines saw two folders (GH-971). XDG_CONFIG_HOME's
// empty value means unset, as zsh's :- reads it, and the spelling is joined by
// plain string concatenation, as install.sh joins it, never cleaned by
// filepath.Join — the comparison is os.SameFile's, the bytes are the config
// path's.
func completionSpelling(dir string) string {
	spelled := paths.InstallerSpelling("share/zsh/site-functions")
	if spelled == "" {
		return ""
	}
	if paths.SameFile(spelled, dir) {
		return spelled
	}
	return ""
}

// doctorCompletion asks a new zsh whether it completes ccmorph and prints the
// fpath half of the completion hint when it does not. The live probe is the
// only verdict (see completionBound): a shell that cannot answer is never a
// working verdict, and doctor never statically reads the person's startup
// files. doctorCompinit, given what this returns, prints the compinit half;
// together the two methods stay quiet only when a new zsh answers that it
// completes the ccmorph command. The whole hint fits in two short lines at an
// 80-column terminal. Like the PATH row it reports and never edits.
func (flow *doctorRunner) doctorCompletion() zshCompletion {
	dir := filepath.Join(filepath.Dir(flow.env.libDir), "share", "zsh", "site-functions")
	c := zshCompletion{dir: dir, shown: completionSpelling(dir)}
	if !paths.IsFile(filepath.Join(c.dir, "_ccmorph")) {
		return c
	}
	switch filepath.Base(os.Getenv("SHELL")) {
	case "bash", "fish":
		return c
	}
	c.ask = true
	zdot := os.Getenv("ZDOTDIR")
	if zdot == "" {
		zdot = os.Getenv("HOME")
	}
	rcFile := filepath.Join(zdot, ".zshrc")
	c.rcName = rcFile
	if home := os.Getenv("HOME"); home != "" {
		if rest, ok := strings.CutPrefix(rcFile, home+"/"); ok {
			c.rcName = "~/" + rest
		}
	}
	bound, answered := flow.completionBound(zdot)
	c.bound = answered && bound
	if c.bound {
		return c
	}
	// Every line is its own row: doctor's report keeps one status word a line.
	printStatus("INFO", "  fpath=("+c.fpathWord()+" $fpath)")
	return c
}

// doctorCompinit prints the compinit half of the completion hint: nothing when
// a new zsh completes ccmorph, or the compinit line carrying the lead as a
// comment, so the two lines read as one self-contained hint.
func (flow *doctorRunner) doctorCompinit(c zshCompletion) {
	if !c.ask || c.bound {
		return
	}
	printStatus("INFO", "  autoload -Uz compinit && compinit # add both lines to "+c.rcName)
}
