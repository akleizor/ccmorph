package cli

import (
	"context"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/profile"
)

// signInStatus asks Claude Code whether it holds a sign-in for the profile's
// config dir. answered is false when claude did not finish in time — a hang is
// "cannot tell", never a guess. The answer is read from the output: a real
// signed-out status still prints its JSON and exits 1.
func (l *doctorRunner) signInStatus(name string) (out []byte, answered bool) {
	ctx, cancel := context.WithTimeout(context.Background(), authStatusDeadline)
	defer cancel()
	cmd := gatewayd.ClaudeAuthCmd(ctx, filepath.Join(l.env.profileDirs, name), "status")
	// A wedged claude's helpers can outlive it holding the output pipe; after
	// the kill, wait at most this long for the pipe before reading what came.
	cmd.WaitDelay = time.Second
	out, _ = cmd.CombinedOutput()
	if ctx.Err() != nil {
		return nil, false
	}
	return out, true
}

// subSignInVerdict turns `claude auth status` into doctor's credential row for
// a Claude account profile: kind is "OK", "WARN" (cannot tell) or "FAIL"
// (signed out), msg is the row's plain words, and fix is the repair a FAIL row
// names. Hop reads the same verdict so its refusal cannot drift from doctor's.
func subSignInVerdict(name string, out []byte, answered bool) (kind, msg, fix string) {
	m := claudeStatusRE.FindSubmatch(out)
	switch {
	case !answered:
		return "WARN", "credentials: cannot tell (claude auth status did not answer within 10 seconds)", ""
	case m == nil:
		return "WARN", "credentials: cannot tell (claude auth status reported no sign-in state)", ""
	case string(m[1]) != "true":
		return "FAIL", "credentials: not signed in — sign in again: ccmorph login " + name, "sign in again: ccmorph login " + name
	default:
		if e := emailRE.FindSubmatch(out); e != nil {
			return "OK", "credentials: signed in to Claude as " + string(e[1]), ""
		}
		return "OK", "credentials: signed in to Claude", ""
	}
}

func (l *doctorRunner) status(kind, msg string) { printStatus(kind, msg) }

// doctorClaude is the claude row; false only when it printed a FAIL.
func (l *doctorRunner) doctorClaude() bool {
	if p, err := exec.LookPath("claude"); err == nil {
		printStatus("OK", "claude executable: "+p)
		return true
	}
	printStatus("FAIL", "claude executable: "+ops.ClaudeMissing)
	return false
}

// doctorEnvironment is what a fresh install can say before any profile exists.
func (l *doctorRunner) doctorEnvironment() int {
	failed := 0
	printStatus("OK", "ccmorph: "+l.env.version)
	// GH-2209: `ccmorph serve` starts the single daemon without requiring any
	// profile, so the environment report — what a no-profile install runs —
	// carries the daemon row too; staleness must not live only in the
	// profile-specific report.
	l.doctorDaemonBinary()
	if !l.doctorClaude() {
		failed = 1
	}
	tool := func(name, missing string) {
		if p, err := exec.LookPath(name); err == nil {
			printStatus("INFO", name+": "+p)
		} else {
			printStatus("INFO", name+": not found ("+missing+")")
		}
	}
	tool("fzf", "numbered menus")
	tool("cliproxyapi", "provider OAuth profiles")
	if p, err := exec.LookPath("ccmorph"); err == nil {
		printStatus("OK", "PATH: ccmorph is on PATH ("+filepath.Dir(p)+")")
	} else {
		printStatus("INFO", "PATH: ccmorph is not on PATH (add the directory it was installed to)")
	}
	l.doctorCompinit(l.doctorCompletion())
	printStatus("INFO", "state: "+l.env.dir+" (no profiles yet) — next: ccmorph add <name>")
	return failed
}

// credentialStorageRow is doctor's one line about where a present credential
// rests. A conf-held credential is a choice with a consequence, reported as
// INFO — never an OK that reads as "plaintext is fine", and never a WARN that
// reads as "something is wrong" (GH-1085). A keychain reference keeps its OK
// row, and a raw conf that cannot answer says so rather than guessing.
func credentialStorageRow(conf, field string) (kind, msg string) {
	account, known := credentialLocation(conf, field)
	switch {
	case !known:
		return "INFO", "credentials: cannot tell where the credential is stored (value hidden)"
	case account != "":
		if profile.IsLoginKeychainRef("keychain:" + account) {
			return "OK", "credentials: present in the login keychain (value hidden)"
		}
		return "OK", "credentials: present in a keychain (value hidden)"
	}
	return "INFO", "credentials: keeping the credential in the conf instead of the login keychain leaves it unencrypted; a copy of the conf includes it (value hidden)"
}
