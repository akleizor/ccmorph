package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
)

func (l *launcher) claudeAuth(dir string, args ...string) *exec.Cmd {
	return l.claudeAuthCtx(context.Background(), dir, args...)
}

// claudeInstallStep is the one command that installs Claude Code where none
// is: the native installer the setup page the refusal sentence links opens
// with as its first step, needing no package manager of its own.
const claudeInstallStep = "Install Claude Code with: curl -fsSL https://claude.ai/install.sh | bash"

// requireClaude is the look the account sign-in does before it starts (#789):
// every step it takes execs `claude`, so on a machine without one each step
// answered only "logout failed" or "login failed" — naming neither the
// missing program nor the fix. The refusal is the one sentence run and doctor
// already give for a missing claude, and recovery names the install step a
// person can run from it, or the sign-in method that needs no claude at all:
// a first-time user meets a blocked default with a way on, never one line
// that names nothing. The methods that exec no claude (token, apikey) are
// untouched: it guards the account flow, which is all it can fail.
func (l *launcher) requireClaude(recovery string) bool {
	if _, err := exec.LookPath("claude"); err != nil {
		l.err(ops.ClaudeMissing)
		l.err(recovery)
		return false
	}
	return true
}

// claudeAuthCtx is claudeAuth bound to ctx, for the one caller that must not
// wait forever (doctor's sign-in check); a browser login keeps no deadline.
func (l *launcher) claudeAuthCtx(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "claude", append([]string{"auth"}, args...)...)
	env := os.Environ()
	for _, k := range append(append([]string{}, l.backend...), "CLAUDE_SECURESTORAGE_CONFIG_DIR") {
		env = envDrop(env, k)
	}
	cmd.Env = append(env, "CLAUDE_CONFIG_DIR="+dir)
	return cmd
}

// handSignInSignals keeps SIGHUP, SIGTERM and SIGINT from killing this process
// while a browser sign-in waits (GH-649, GH-837). Closing a terminal or
// dropping SSH sends HUP and TERM to the whole foreground process group, and
// Ctrl-C sends INT; a parent that dies mid-wait never reaches the rollback that
// makes an interrupted sign-in clean up the way a cancelled one does. While the
// returned release is pending, those signals go on to the sign-in child — the
// child owns the wait and a terminal sends it the signals too — so the child
// exits, the caller's failure path runs, and Ctrl-C cancels setup as the help
// promises instead of leaving a half-made profile and its lock behind (GH-837).
func handSignInSignals(child *os.Process) (release func()) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for s := range sigs {
			if sig, ok := s.(syscall.Signal); ok {
				_ = child.Signal(sig) // the child may already be gone
			}
		}
	}()
	return func() {
		signal.Stop(sigs) // returns once no more signals can arrive
		close(sigs)
	}
}

// subBrowserLogin runs Claude Code's browser sign-in against the profile's
// config dir and returns the signed-in email. add and login both put a Claude
// account profile through it; the readback is what names the profile.
func (l *launcher) subBrowserLogin(name string) (string, bool) {
	dir := filepath.Join(l.profileDirs, name)
	fmt.Println(l.dim + "Opening your browser to sign in — Ctrl-C to cancel." + l.reset)
	login := l.claudeAuth(dir, "login")
	login.Stdin, login.Stdout, login.Stderr = os.Stdin, os.Stdout, os.Stderr
	if login.Start() != nil {
		l.err("login failed")
		return "", false
	}
	release := handSignInSignals(login.Process)
	err := login.Wait()
	release()
	if err != nil {
		l.err("login failed")
		return "", false
	}
	out, err := l.claudeAuth(dir, "status").CombinedOutput()
	if err != nil {
		l.err("could not read authentication status")
		return "", false
	}
	email := ""
	if m := emailRE.FindSubmatch(out); m != nil {
		email = string(m[1])
	}
	if email == "" || strings.ContainsAny(email, "\r\n") {
		l.err("no Claude account profile found after login — nothing was saved")
		return "", false
	}
	return email, true
}

// addSub signs in before it saves (GH-649): the conf appears only with its
// email, the way addProvider signs in before writing type=provider. An early
// `type=sub` stub made every abnormal exit — a closed terminal, a dropped SSH —
// a self-contradictory wall: list read the stub as a broken profile and told
// the user to re-create it while add called the same name taken and pointed at
// login. A profile that was never signed in is not a profile, and no cleanup
// can promise what a save that comes last simply never owes.
func (l *launcher) addSub(name string) int {
	if !l.requireClaude(claudeInstallStep +
		" — or pick another sign-in method: 2) Claude token, 3) API key") {
		// Before setupDir: a machine with no claude can complete no part of
		// this flow, so it leaves nothing that needs the rollback below.
		return 1
	}
	if !l.setupDir(name, "sub", liveNote) {
		l.rollback(name)
		return 1
	}
	dir := filepath.Join(l.profileDirs, name)
	if l.claudeAuth(dir, "logout").Run() != nil {
		l.err("logout failed")
		l.rollback(name)
		return 1
	}
	email, ok := l.subBrowserLogin(name)
	if !ok {
		l.rollback(name)
		return 1
	}
	if l.writeConf(name, "type=sub\nemail="+email+"\n") != nil {
		l.err("could not save profile '" + name + "'")
		l.rollback(name)
		return 1
	}
	fmt.Println(l.accent + "Added" + l.reset + " " + name + " (Claude account: " + email + ")")
	return 0
}

// subLogin is `ccmorph login` on a Claude account profile: the browser sign-in
// add performs, run on the profile's existing home, so a signed-out profile
// signs in again without being re-created. Only the email line changes; the
// sign-in itself lives in the profile home, where Claude Code keeps it.
func (l *launcher) subLogin(name string, f map[string]string) int {
	if !l.requireClaude(claudeInstallStep + ", then run: ccmorph login " + name) {
		return 1
	}
	if !l.setupDir(name, "sub", liveSilent) {
		return 1
	}
	email, ok := l.subBrowserLogin(name)
	if !ok {
		return 1
	}
	if f["email"] != email {
		if err := l.setEmail(name, email); err != nil {
			l.err("could not save profile '" + name + "'")
			return 1
		}
	}
	fmt.Println("Signed in to Claude as " + email + ". Start it: ccmorph run " + name)
	return 0
}

// setEmail rewrites the profile conf's email line, leaving every other line as
// it is, so a renewed sign-in does not discard what config wrote around it.
func (l *launcher) setEmail(name, email string) error {
	raw, err := os.ReadFile(l.conf(name))
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "email=") {
			lines[i] = "email=" + email
			return l.writeConf(name, strings.Join(lines, "\n"))
		}
	}
	// GH-649: the line can be absent, not just stale — that is what an
	// interrupted sign-in used to leave behind, and silently reporting success
	// over a conf it never repaired is the lie this verb may not tell. What a
	// completed sign-in knows and the conf lacks, the conf gets.
	return l.writeConf(name, strings.TrimSuffix(string(raw), "\n")+"\nemail="+email+"\n")
}

func (l *launcher) addToken(name string) int {
	fmt.Println(l.dim + "Make one with claude setup-token; a valid one starts with sk-ant-oat01-." + l.reset)
	// A Claude token has one shape, so a paste without it is refused at the
	// prompt. A shaped one is offered to Anthropic here — Bearer-only, like the
	// launch that will spend it — and only Anthropic can judge it: a refusal is
	// reported and the token asked for again before anything is saved; no
	// answer is not a verdict, so it is said as not-checked and the add saves.
	for {
		token, ok := l.askCredential("Paste the Claude token (starts with "+"sk-ant-oat01-…"+"), hidden — for "+name+": ", "token")
		if !ok {
			return 1
		}
		if !store.TokenShaped(token) {
			l.err("that is not a Claude token's shape — copy the whole token again")
			continue
		}
		switch code := store.ProbeToken(token); probeVerdict(code) {
		case probeAccepted:
			fmt.Println(l.dim + "Anthropic accepted the token (HTTP " + code + ")" + l.reset)
		case probeRejected:
			l.err("Anthropic rejected the token (HTTP " + code + ") — paste it again")
			continue
		case probeSilent:
			fmt.Println(l.dim + "Anthropic did not answer, so the token was not checked" + l.reset)
		default:
			fmt.Println(l.dim + "Anthropic answered HTTP " + code + ", so the token was not checked" + l.reset)
		}
		if l.writeConf(name, "type=token\ntoken="+token+"\n") != nil {
			l.err("could not save profile '" + name + "'")
			return 1
		}
		if _, ok := l.readRaw(name); !ok || !l.setupDir(name, "token", liveNote) {
			l.rollback(name)
			return 1
		}
		fmt.Println(l.accent + "Added" + l.reset + " " + name + " (Claude token)")
		return 0
	}
}
