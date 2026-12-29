package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
)

func (flow *addWizard) claudeAuth(dir string, args ...string) *exec.Cmd {
	return gatewayd.ClaudeAuthCmd(context.Background(), dir, args...)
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
func (flow *addWizard) requireClaude(recovery string) bool {
	if _, err := exec.LookPath("claude"); err != nil {
		flow.env.err(ops.ClaudeMissing)
		flow.env.err(recovery)
		return false
	}
	return true
}

// handSignInSignals keeps SIGHUP, SIGTERM, SIGINT and SIGQUIT from killing this
// process while a browser sign-in waits (GH-649, GH-837). Closing a terminal or
// dropping SSH sends HUP and TERM to the whole foreground process group, Ctrl-C
// sends INT, and Ctrl-\ sends QUIT; a parent that dies mid-wait never reaches
// the rollback that makes an interrupted sign-in clean up the way a cancelled
// one does. While the returned release is pending, those signals go on to the
// sign-in child — the child owns the wait and a terminal sends it the signals
// too — so the child exits, the caller's failure path runs, and Ctrl-C cancels
// setup as the help promises instead of leaving a half-made profile and its
// lock behind (GH-837).
func handSignInSignals(child *os.Process) (release func()) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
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

func signalPending(sigs <-chan os.Signal) bool {
	select {
	case <-sigs:
		return true
	default:
		return false
	}
}

// subBrowserLogin runs Claude Code's browser sign-in against the profile's
// config dir and returns the signed-in email. add and login both put a Claude
// account profile through it; the readback is what names the profile.
func (flow *addWizard) subBrowserLogin(name string, sigs <-chan os.Signal) (string, bool) {
	dir := filepath.Join(flow.env.profileDirs, name)
	fmt.Println(flow.env.colors.dim + "Opening your browser to sign in — Ctrl-C to cancel." + flow.env.colors.reset)
	login := flow.claudeAuth(dir, "login")
	login.Stdin, login.Stdout, login.Stderr = os.Stdin, os.Stdout, os.Stderr
	if runWithForwardedSignals(login, sigs) != nil {
		flow.env.err("login failed")
		return "", false
	}
	var out bytes.Buffer
	status := flow.claudeAuth(dir, "status")
	status.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	status.WaitDelay = 500 * time.Millisecond
	status.Stdout, status.Stderr = &out, &out
	if runWithForwardedSignals(status, sigs) != nil {
		flow.env.err("could not read authentication status")
		return "", false
	}
	email := ""
	if m := emailRE.FindSubmatch(out.Bytes()); m != nil {
		email = string(m[1])
	}
	if email == "" || strings.ContainsAny(email, "\r\n") {
		flow.env.err("no Claude account profile found after login — nothing was saved")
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
func (flow *addWizard) addSub(name string) int {
	if !flow.requireClaude(claudeInstallStep +
		" — or pick another sign-in method: 2) Claude token, 3) API key") {
		// Before setupDir: a machine with no claude can complete no part of
		// this flow, so it leaves nothing that needs the rollback below.
		return 1
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if signalPending(sigs) {
		return 1
	}
	if !(profileSetup{env: flow.env}).setupProfileDir(name, "sub", liveNote) || signalPending(sigs) {
		flow.rollback(name)
		return 1
	}
	dir := filepath.Join(flow.env.profileDirs, name)
	logout := flow.claudeAuth(dir, "logout")
	logout.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logout.WaitDelay = 500 * time.Millisecond
	if runWithForwardedSignals(logout, sigs) != nil {
		flow.env.err("logout failed")
		flow.rollback(name)
		return 1
	}
	email, ok := flow.subBrowserLogin(name, sigs)
	if !ok || signalPending(sigs) {
		flow.rollback(name)
		return 1
	}
	if flow.env.profiles.writeConf(name, "type=sub\nemail="+email+"\n") != nil {
		flow.env.err("could not save profile '" + name + "'")
		flow.rollback(name)
		return 1
	}
	fmt.Println(flow.env.colors.accent + "Added" + flow.env.colors.reset + " " + name + " (Claude account: " + email + ")")
	return 0
}

// subLogin is `ccmorph login` on a Claude account profile: the browser sign-in
// add performs, run on the profile's existing home, so a signed-out profile
// signs in again without being re-created. Only the email line changes; the
// sign-in itself lives in the profile home, where Claude Code keeps it.
func (flow *addWizard) subLogin(name string, f map[string]string) int {
	if !flow.requireClaude(claudeInstallStep + ", then run: ccmorph login " + name) {
		return 1
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if signalPending(sigs) {
		return 1
	}
	if !(profileSetup{env: flow.env}).setupProfileDir(name, "sub", liveSilent) || signalPending(sigs) {
		return 1
	}
	email, ok := flow.subBrowserLogin(name, sigs)
	if !ok || signalPending(sigs) {
		return 1
	}
	if f["email"] != email {
		if err := flow.setEmail(name, email); err != nil {
			flow.env.err("could not save profile '" + name + "'")
			return 1
		}
	}
	fmt.Println("Signed in to Claude as " + email + ". Start it: ccmorph run " + name)
	return 0
}

// setEmail rewrites the profile conf's email line, leaving every other line as
// it is, so a renewed sign-in does not discard what config wrote around it.
func (flow *addWizard) setEmail(name, email string) error {
	raw, err := os.ReadFile(flow.env.conf(name))
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "email=") {
			lines[i] = "email=" + email
			return flow.env.profiles.writeConf(name, strings.Join(lines, "\n"))
		}
	}
	// GH-649: the line can be absent, not just stale — that is what an
	// interrupted sign-in used to leave behind, and silently reporting success
	// over a conf it never repaired is the lie this verb may not tell. What a
	// completed sign-in knows and the conf lacks, the conf gets.
	return flow.env.profiles.writeConf(name, strings.TrimSuffix(string(raw), "\n")+"\nemail="+email+"\n")
}

func (flow *addWizard) addToken(name string) int {
	fmt.Println(flow.env.colors.dim + "Make one with claude setup-token; a valid one starts with sk-ant-oat01-." + flow.env.colors.reset)
	// A Claude token has one shape, so a paste without it is refused at the
	// prompt. A shaped one is offered to Anthropic here — Bearer-only, like the
	// launch that will spend it — and only Anthropic can judge it: a refusal is
	// reported and the token asked for again before anything is saved; no
	// answer is not a verdict, so it is said as not-checked and the add saves.
	for {
		token, ok := flow.askCredential("Paste the Claude token (starts with "+"sk-ant-oat01-…"+"), hidden — for "+name+": ", "token")
		if !ok {
			return 1
		}
		if !store.TokenShaped(token) {
			flow.env.err("that is not a Claude token's shape — copy the whole token again")
			continue
		}
		switch code := store.ProbeToken(token); probeVerdict(code) {
		case probeAccepted:
			fmt.Println(flow.env.colors.dim + "Anthropic accepted the token (HTTP " + code + ")" + flow.env.colors.reset)
		case probeRejected:
			flow.env.err("Anthropic rejected the token (HTTP " + code + ") — paste it again")
			continue
		case probeSilent:
			fmt.Println(flow.env.colors.dim + "Anthropic did not answer, so the token was not checked" + flow.env.colors.reset)
		default:
			fmt.Println(flow.env.colors.dim + "Anthropic answered HTTP " + code + ", so the token was not checked" + flow.env.colors.reset)
		}
		if flow.env.profiles.writeConf(name, "type=token\ntoken="+token+"\n") != nil {
			flow.env.err("could not save profile '" + name + "'")
			return 1
		}
		if _, ok := flow.env.profiles.readRaw(name); !ok || !(profileSetup{env: flow.env}).setupProfileDir(name, "token", liveNote) {
			flow.rollback(name)
			return 1
		}
		fmt.Println(flow.env.colors.accent + "Added" + flow.env.colors.reset + " " + name + " (Claude token)")
		return 0
	}
}
