package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// add is `ccmorph add [name]`: a sign-in method, its credential, and a saved
// profile, rolled back whole on any failure.
func (l *launcher) add(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" && isTTY(0) {
		v, rc := uiInput("New profile name: ", false)
		if rc != 0 {
			return 1
		}
		name = v
	}
	if name == "" {
		l.err("usage: " + usageLine("add"))
		return 1
	}
	if !profile.ValidName(name) {
		return l.badName("add", name)
	}
	if l.exists(name) {
		// A broken conf reads as no type here; existsMsg's default still answers
		// with config, and readQuiet keeps its own refusal off the screen.
		f, _ := l.readQuiet(name)
		for _, line := range existsMsg(name, f["type"]) {
			l.err(line)
		}
		return 1
	}
	if twin := l.caseTwin(name); twin != "" {
		l.err(caseClashMsg(name, twin))
		return 1
	}
	if paths.Lexists(filepath.Join(l.profileDirs, name)) || paths.Lexists(filepath.Join(l.dir, "auth", name)) {
		l.err("leftover private state for '" + name + "'; run ccmorph rm " + name + " to review and remove it, or choose another name")
		return 1
	}
	providers, haveBridge := addProviders()
	rows := "sub\tClaude account\tBrowser sign-in to your Claude account\n" +
		"token\tClaude token\tPaste an sk-ant-oat01- token for scripts/CI\n" +
		"apikey\tAPI key\tPaste an API key from Anthropic or your gateway"
	for _, p := range providers {
		rows += "\n" + p + "\t" + providerLabel(p) + "\t" + providerDetail(p)
	}
	if !haveBridge {
		// Issue #283: a person without cliproxyapi still learns the browser
		// logins exist and the prerequisite that turns them on; the
		// prerequisite leads the row so the cut cannot hide it (#1210). Where
		// the row must cut, it ends on a whole word (#369), and the answer
		// below names the machine's own install step.
		rows += "\nmore\tMore sign-ins\tNeeds cliproxyapi: " + browserLogins
	}
	choice, ok := l.menu("native", "Sign-in method — "+name, rows, addHelpFooter, signInInputEnded(name), func(v string) (string, string, bool) {
		if _, _, ok := methodAction(v, providers, haveBridge); !ok {
			return "", "not a sign-in method — enter a number from the list or a name", false
		}
		if !haveBridge && v == strconv.Itoa(4+len(providers)) {
			v = "more"
		}
		return v, "", true
	})
	if !ok {
		return 1
	}
	kind, provider, _ := methodAction(choice, providers, haveBridge) // the menu guaranteed an answer
	var rc int
	switch kind {
	case "sub":
		rc = l.addSub(name)
	case "token":
		rc = l.addToken(name)
	case "apikey":
		rc = l.addAPIKey(name)
	case "more":
		fmt.Println("Browser or device sign-in to " + browserLogins + " needs cliproxyapi.")
		fmt.Println("Install it: " + util.ClipInstallStep() + ", then run: ccmorph add " + name)
		return 1
	default:
		rc = l.addProvider(name, provider)
	}
	if rc != 0 {
		return rc
	}
	if active := filepath.Join(l.dir, "active"); !paths.Lexists(active) {
		if atomicWrite(active, name+"\n") == nil {
			fmt.Println(l.dim + "Default profile: " + name + " (first profile)" + l.reset)
		}
	}
	fmt.Println("Next: ccmorph run " + name)
	return 0
}

// menuTryLimit is how many wrong answers a piped menu re-asks for before it
// gives up as cancelled: enough to recover from one answer typed from instinct,
// few enough that a stream of wrong lines still ends the wizard.
const menuTryLimit = 3

// addHelpFooter is the one line the first add menu prints under its rows: the
// help page that explains every offered sign-in mode. Defined once so the
// picker, the help page and its tests cannot drift apart.
const addHelpFooter = "details: ccmorph help add"

// signInInputEnded is what the first add menu says to a piped stream that ends
// before it answers: the same refusal every other picker prints for a selection
// no terminal is there to carry, with the shape of the pipe that works on that
// one line (#1246). A reader told only that a terminal is needed has nothing to
// run instead — INTENT promise 8 wants the reason and the next step together,
// since a refusal the reader cannot act on is the same silence in another font.
//
// The example is `2`, the Claude token: that row is second whatever the machine
// carries, while the gateway rows after it move with the bridge's own list
// (#414), and the numbers this line teaches are the ones the menu above prints.
// The credential is named and never spelled, so the sentence a reader copies
// out of the scrollback cannot carry a secret into their shell history or this
// run's log (INTENT promise 5).
func signInInputEnded(name string) string {
	return "selection needs a terminal; pass the value directly: pipe one answer per line to ccmorph add " +
		name + " (for example, 2 then the Claude token)"
}

// menu is a wizard menu: a native picker on a terminal, which cannot be
// answered wrongly; on a pipe, the list and a loop (#727). Before, the piped
// menu read one line and shared its exit with cancel, so the issue's typed
// gateway URL ended the whole wizard. Now an answer that matches no row re-asks
// — naming the limit it states — so every answer already given stands; the
// deliberate ways out stay: EOF, and q, the word the numbered menu names.
// footer is the optional non-row line under the rows; a caller that passes ""
// gets none, and only the first add menu passes one.
//
// inputEnded is said when a piped menu asks and the stream has nothing left to
// answer with. Only the menu a reader has no other way into says it — the first
// add menu (#1246) — and every later menu passes "": a reader who reached the
// second one already answered this numeric format once, so a stream that ends
// there ran short of lines rather than lacking a terminal, and the terminal's
// advice would be a false diagnosis. The loop's other ways out name themselves
// and are left alone: `q` and the exhausted retry budget print their own lines
// below, and a terminal's Escape is answered in the branch above, which returns
// before this loop.
func (l *launcher) menu(mode, title, rows, footer, inputEnded string, match func(string) (string, string, bool)) (string, bool) {
	if isTTY(0) {
		v, rc := uiSelect(mode, title, rows, "", footer)
		return v, rc == 0
	}
	t := themeFor(2)
	t.footer = footer
	t.list(title, splitRows(rows), "labels")
	if footer != "" {
		_, columns := termSize()
		fmt.Fprintln(os.Stderr, t.footLine(columns))
	}
	for wrong := 1; ; wrong++ {
		v, rc := uiInput("> ", false)
		if rc != 0 {
			if inputEnded != "" {
				uiErr(t, inputEnded) // the menu asked; the stream had nothing to answer with
			}
			return "", false
		}
		if v == "q" || v == "Q" {
			l.err("cancelled")
			return "", false
		}
		answer, hint, ok := match(v)
		if ok {
			return answer, true
		}
		if wrong >= menuTryLimit {
			l.err(fmt.Sprintf("too many wrong answers at the menu (%d) — cancelled", menuTryLimit))
			return "", false
		}
		if hint == "" {
			hint = "not a menu answer — enter a number from the list or a name"
		}
		l.err(fmt.Sprintf("%s (try %d of %d)", hint, wrong, menuTryLimit))
	}
}

// methodAction is what a sign-in menu answer chooses: the row's kind and, for
// a browser login, its provider. The old inline switch's order is kept whole —
// the fixed rows answer first, then a provider number, then a provider name,
// then a "sub…" prefix — so a name a provider could also answer with keeps
// resolving to the row it always did. Only the rows the menu prints are
// answers: the More sign-ins row exists without the bridge alone, so `more`
// with the bridge on PATH re-asks like any unlisted word (#727).
func methodAction(choice string, providers []string, haveBridge bool) (kind, provider string, ok bool) {
	if !haveBridge && choice == strconv.Itoa(4+len(providers)) {
		choice = "more"
	}
	switch choice {
	case "1", "sub", "subscription":
		return "sub", "", true
	case "2", "token", "oauth_token", "oauth-token":
		return "token", "", true
	case "3", "apikey", "api_key", "api-key":
		return "apikey", "", true
	case "more":
		if haveBridge {
			return "", "", false
		}
		return "more", "", true
	}
	if n, err := strconv.Atoi(choice); err == nil && n >= 4 && n < 4+len(providers) {
		return "provider", providers[n-4], true
	}
	for _, p := range providers {
		if strings.EqualFold(choice, p) {
			return "provider", p, true
		}
	}
	if strings.HasPrefix(choice, "sub") {
		return "sub", "", true
	}
	return "", "", false
}

// urlHostShape is an address typed without its scheme: a dotted host, an
// optional port and path — the way a gateway reads on a first read of the
// question (#727). A preset id has no dot, so nothing a row answers with
// carries this shape.
var urlHostShape = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)+(:[0-9]{1,5})?(/\S*)?$`)

// looksLikeURL reports an answer shaped like an endpoint a person meant to
// give: it carries a scheme, or it reads as a dotted host (#727).
func looksLikeURL(s string) bool {
	return strings.Contains(s, "://") || urlHostShape.MatchString(s)
}

// rollback removes a half-made profile: private state, its live lock and conf.
// The lock is the profile's own cover (GH-185): a profile that is being taken
// back owns no session, and a lock file left behind is state no verb shows
// (GH-837). A lock another launch holds survives the rollback.
func (l *launcher) rollback(name string) {
	l.removeProfileDir(name)
	_ = util.RemoveLive(l.profileDirs, name)
	os.Remove(l.conf(name))
	delete(l.confReads, name) // what was half-made must not be read back (GH-561)
}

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
		l.err(util.ClaudeMissing)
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

var emailRE = regexp.MustCompile(`"email": "([^"]*)"`)

// claudeStatusRE reads `claude auth status`'s JSON: whether Claude Code holds
// a sign-in for the config dir it was pointed at.
var claudeStatusRE = regexp.MustCompile(`"loggedIn":\s*(true|false)`)

// signInSignalGuard keeps SIGHUP, SIGTERM and SIGINT from killing this process
// while a browser sign-in waits (GH-649, GH-837). Closing a terminal or
// dropping SSH sends HUP and TERM to the whole foreground process group, and
// Ctrl-C sends INT; a parent that dies mid-wait never reaches the rollback that
// makes an interrupted sign-in clean up the way a cancelled one does. The guard
// is installed before the child is spawned, not after (GH-837, #1361): between
// the spawn and the install the core still held the default disposition — kill —
// and a cancel landing there died before Wait, release and rollback, leaving a
// half-made profile home and its lock to block the name. Registered first, a
// signal that arrives before attach — or between two children, with the first
// already reaped — is held and applied the moment a live child exists, and
// every path from before Start to after the last Wait ends as `login failed`
// with the rollback run.
type signInSignalGuard struct {
	sigs      chan os.Signal
	done      chan struct{} // closed when the forwarding goroutine exits
	once      sync.Once     // release() joins exactly once
	mu        sync.Mutex
	child     *os.Process      // nil until attach names the child
	pending   []syscall.Signal // banked while no live child can take them
	signalled bool             // any of the three has arrived
}

// startSignInSignalGuard registers the handler synchronously — the moment it
// returns, SIGHUP, SIGTERM and SIGINT go to the channel instead of the default
// disposition — and starts the one goroutine that forwards what arrives to the
// child the guard holds, or banks it until attach names one. A forward that
// fails because the named child is already reaped re-banks the signal for the
// next attach: subBrowserLogin names two children in turn, and a signal that
// lands between login's Wait reaping the first and attach naming the readback
// child has no live target — dropping it there would leave the readback child
// waiting on a signal that arrived and was thrown away. The forward runs under
// the same lock attach takes to swap children, so every signal is ordered
// either before or after a swap, never between reading a child and killing it:
// each delivery either reaches a live child or is banked for the next one.
func startSignInSignalGuard() *signInSignalGuard {
	g := &signInSignalGuard{
		sigs: make(chan os.Signal, 4),
		done: make(chan struct{}),
	}
	signal.Notify(g.sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		defer close(g.done)
		for s := range g.sigs {
			sig, ok := s.(syscall.Signal)
			if !ok {
				continue
			}
			g.mu.Lock()
			g.signalled = true
			if p := g.child; p == nil {
				g.pending = append(g.pending, sig)
			} else if err := p.Signal(sig); err != nil {
				// The named child is gone (its Wait reaped it): not
				// delivered, not lost — banked for the next attach.
				g.pending = append(g.pending, sig)
			}
			g.mu.Unlock()
		}
	}()
	return g
}

// attach names the child and hands it every signal the guard banked while no
// live child could take them: the child owns the wait from here, and a
// terminal sends it the signals too (GH-837). A nil child keeps the guard
// holding. A replayed signal whose child turned out to be gone by the time it
// was sent is banked again rather than dropped.
func (g *signInSignalGuard) attach(child *os.Process) {
	if child == nil {
		return
	}
	g.mu.Lock()
	g.child = child
	held := g.pending
	g.pending = nil
	g.mu.Unlock()
	for _, sig := range held {
		if err := child.Signal(sig); err != nil {
			g.mu.Lock()
			g.pending = append(g.pending, sig)
			g.mu.Unlock()
		}
	}
}

// interrupted reports whether one of the three arrived. release() joins the
// forwarding goroutine, so asking after release sees everything that landed
// before the handler came off.
func (g *signInSignalGuard) interrupted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.signalled
}

// release takes the handler off — signal.Stop returns once no more signals can
// arrive — then closes and joins the drain, so every signal that landed while
// it was registered has been counted before release returns. Idempotent: the
// sign-in's defers and its early returns may each call it.
func (g *signInSignalGuard) release() {
	g.once.Do(func() {
		signal.Stop(g.sigs) // returns once no more signals can arrive
		close(g.sigs)
		<-g.done
	})
}

// handSignInSignals is the guard installed around an already-spawned child:
// the shape GH-837 shipped, now a wrapper over the type that lets
// subBrowserLogin register before login.Start instead of only after it.
func handSignInSignals(child *os.Process) (release func()) {
	g := startSignInSignalGuard()
	g.attach(child)
	return g.release
}

// subBrowserLogin runs Claude Code's browser sign-in against the profile's
// config dir and returns the signed-in email. add and login both put a Claude
// account profile through it; the readback is what names the profile.
func (l *launcher) subBrowserLogin(name string) (string, bool) {
	dir := filepath.Join(l.profileDirs, name)
	// The banner invites Ctrl-C, so the guard must already hold the signal
	// when it prints, and hold it when login.Start spawns the child: an
	// install after the spawn (the GH-837 shape, #1361) left the window where
	// the kill still landed, taking neither the child nor the rollback with it.
	guard := startSignInSignalGuard()
	defer guard.release()
	fmt.Println(l.dim + "Opening your browser to sign in — Ctrl-C to cancel." + l.reset)
	if guard.interrupted() {
		// Cancelled before a browser could open: no child to spawn, the
		// cancel path still runs.
		guard.release()
		l.err("login failed")
		return "", false
	}
	login := l.claudeAuth(dir, "login")
	login.Stdin, login.Stdout, login.Stderr = os.Stdin, os.Stdout, os.Stderr
	if login.Start() != nil {
		guard.release()
		l.err("login failed")
		return "", false
	}
	// A signal between Start and this line was held; attach forwards it now.
	guard.attach(login.Process)
	err := login.Wait()
	if err != nil || guard.interrupted() {
		// interrupted() as well as err: a cancel that landed while the child
		// exited reads as a cancelled sign-in, not a signed-in one, and the
		// readback below must not run on it.
		guard.release()
		l.err("login failed")
		return "", false
	}
	// The window #1361 closes runs through the whole sign-in, not only to
	// login.Wait: the readback is the sign-in naming the profile, and a
	// guard released here left the status child spawned unguarded — a
	// SIGTERM during the readback took the default disposition, exit 143,
	// no `login failed`, no rollback. CombinedOutput has no attach point,
	// so the readback child is started by hand and put under the same guard
	// on the same terms as the login child.
	var out bytes.Buffer
	status := l.claudeAuth(dir, "status")
	status.Stdout, status.Stderr = &out, &out
	if status.Start() != nil {
		guard.release()
		l.err("could not read authentication status")
		return "", false
	}
	guard.attach(status.Process)
	err = status.Wait()
	guard.release()
	// interrupted() before err: a cancel that landed mid-readback is the
	// sign-in being cancelled — `login failed` and the rollback — whatever
	// the child's exit turned out to be, exactly as at the login's Wait.
	if guard.interrupted() {
		l.err("login failed")
		return "", false
	}
	if err != nil {
		l.err("could not read authentication status")
		return "", false
	}
	email := ""
	if m := emailRE.FindSubmatch(out.Bytes()); m != nil {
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

// cleanCredential strips what a paste picks up: whitespace around the value,
// one layer of matching quotes, then whitespace again. A typed credential has
// none of these and comes back unchanged.
func cleanCredential(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[0] == s[len(s)-1] {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// credentialSpace reports whitespace that cleaning cannot remove: it sits
// inside the credential, and a credential is one piece.
func credentialSpace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

// askCredential reads one credential at prompt, cleaning paste artifacts and
// refusing what cannot be cleaned at the prompt itself — never after later
// questions. An empty answer or EOF cancels the whole add.
func (l *launcher) askCredential(prompt, what string) (string, bool) {
	for {
		v, rc := uiInput(prompt, true)
		if rc != 0 {
			return "", false
		}
		if v = cleanCredential(v); v == "" {
			l.err("empty " + what)
			return "", false
		}
		if credentialSpace(v) {
			l.err(what + " contains whitespace — copy it again as one piece")
			continue
		}
		return v, true
	}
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
		if !util.TokenShaped(token) {
			l.err("that is not a Claude token's shape — copy the whole token again")
			continue
		}
		switch code := util.ProbeToken(token); probeVerdict(code) {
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

// presets reads share/provider-presets.tsv: id, label, base URL, three tier models.
func (l *launcher) presets() [][]string {
	f, err := os.Open(filepath.Join(filepath.Dir(l.libDir), "share", "provider-presets.tsv"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := sc.Text(); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, strings.Split(line, "\t"))
		}
	}
	return out
}

// tierColumns maps a preset's three tier columns to the env lines the wizard
// writes, each key built from its word in modelid.TierWords. The words are the
// ones after fable: no gateway column maps fable, which is left to `ccmorph
// config set`, not given a fourth column here. add_test.go pins the three
// columns to opus, sonnet and haiku by name, so reordering TierWords cannot
// silently point a column at another tier (#449).
func tierColumns(tiers []string) []string {
	var lines []string
	for i, tier := range modelid.TierWords[1:] {
		if i >= len(tiers) {
			break
		}
		lines = append(lines, "env."+modelid.TierEnvKey(tier)+"="+tiers[i])
	}
	return lines
}

// credentialLocation says where a profile's credential is kept, read from the
// raw conf: the keychain account when the conf carries only its
// "keychain:" reference, no account with known for a plaintext value, and
// not-known when the conf cannot be read or the field is absent or empty. The
// reference is the conf's own spelling — the caller's resolved fields hold the
// value, never this answer — and the value itself never appears (INTENT
// promise 5).
func credentialLocation(conf, field string) (account string, known bool) {
	_, raw, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return "", false
	}
	value := raw[field]
	switch {
	case value == "":
		return "", false
	case strings.HasPrefix(value, "keychain:"):
		if account = strings.TrimPrefix(value, "keychain:"); account == "" {
			return "", false
		}
		return account, true
	}
	return "", true
}

// apiKeyStorageSuffix is the Added line's clause naming where the saved key
// rests: the keychain item by service and account, the conf path when the key
// is plaintext, and an honest admission when the raw conf cannot answer. It
// never carries the key.
func apiKeyStorageSuffix(conf, field string) string {
	account, known := credentialLocation(conf, field)
	switch {
	case !known:
		return " — could not confirm where the API key is stored"
	case account != "":
		location := "a keychain"
		if profile.IsLoginKeychainRef("keychain:" + account) {
			location = "the login keychain"
		}
		return " — API key stored in " + location + " (service " + profile.KeychainService + ", account " + account + ")"
	}
	return " — API key stored in " + conf + " (plaintext)"
}

// endpointQuestion is the one question the Custom endpoint path asks: the
// scheme and host it needs, and the blank answer that means Anthropic's own.
const endpointQuestion = "Endpoint (http:// or https:// + host; blank = api.anthropic.com): "

// endpointRefusal is the whole answer to a malformed endpoint. It names the
// accepted shape and the blank default, never the parser's error or the raw
// answer: either can carry a login or a key the person pasted by mistake.
const endpointRefusal = "endpoint must be an http:// or https:// URL with a host (or leave blank for api.anthropic.com)"

// endpointUsable is add's own test of a Custom answer before any key is asked
// for or sent: blank is Anthropic's default and accepted; otherwise the shared
// http(s)-scheme/no-whitespace rule plus a parse that names a host and, when a
// port is given, one curl can connect to. A bare scheme, a port with no host,
// or a numeric port outside 1-65535 has no address to send a key to, so it is
// refused at its own question rather than saved and discovered later.
func endpointUsable(endpoint string) bool {
	if endpoint == "" {
		return true
	}
	if profile.ValidateBaseURL("", endpoint) != nil {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

func (l *launcher) addAPIKey(name string) int {
	presets := l.presets()
	// Anthropic's own API leads the list: the sign-in menu promises "Anthropic or
	// a gateway", and a blank base_url is Claude Code's default endpoint, so the
	// row needs no address and no tier mapping (#278).
	rows := []string{"anthropic\tAnthropic\tapi.anthropic.com"}
	for _, p := range presets {
		if len(p) >= 3 {
			rows = append(rows, p[0]+"\t"+p[1]+"\t"+strings.TrimPrefix(p[2], "https://"))
		}
	}
	rows = append(rows, "custom\tCustom endpoint\tAnthropic or any gateway URL")
	// "" for inputEnded: whoever reaches this second menu answered the first
	// menu's numbers, so a stream ending now is a short pipe, not a terminal
	// that was never there (#1246).
	pick, ok := l.menu("search", "Provider — "+name, strings.Join(rows, "\n"), "", "", func(v string) (string, string, bool) {
		p := v
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= len(rows) {
			p = rowID(rows[n-1])
		}
		if p == "anthropic" || p == "custom" {
			return p, "", true
		}
		for _, pr := range presets {
			if pr[0] == p {
				return p, "", true
			}
		}
		hint := "not a provider — enter a number from the list or a provider id"
		if looksLikeURL(v) {
			// The question's own wording invites the URL; the row that takes
			// one is pointed at by the number it is printed under (#727).
			hint = fmt.Sprintf("unknown provider '%s' — for your own URL pick %d) Custom endpoint", v, len(rows))
		}
		return "", hint, false
	})
	if !ok {
		return 1
	}
	service, url := "", ""
	var tiers []string
	switch pick {
	case "anthropic":
		service = "Anthropic"
	case "custom":
	default:
		// Reached with an id the list carries: the terminal picker answers with
		// row IDs, and the pipe's loop only returns a matched one (#727).
		for _, p := range presets {
			if p[0] == pick {
				p = append(p, "", "", "", "", "")
				service, url, tiers = p[1], p[2], p[3:6]
			}
		}
	}
	if service == "" {
		// Custom endpoint names its address before the key, so the key prompt
		// can name the service the key is for (#278).
		// The answer's receipt and the header below both name the service
		// through the same masking rule every endpoint line uses (GH-1038):
		// what was just typed folds away with its login hidden, while the
		// value saved stays exactly what was typed; a blank answer reads
		// as the default. The question is asked again — itself, only itself —
		// when the answer is neither blank nor an http(s) URL with a host, so
		// no key is ever asked for or sent to an address that cannot be one.
		for {
			v, rc := uiInputShown(endpointQuestion, false, shownEndpoint)
			if rc != 0 {
				return 1
			}
			url = cleanCredential(v)
			if endpointUsable(url) {
				break
			}
			l.err(endpointRefusal)
		}
		service = shownEndpoint(url)
	}
	// The expected format and the hidden state lead the one-line heading the
	// input fits; the service follows, and the profile name is last, so a long
	// name can be the only thing a narrow terminal cuts (#1210 review).
	keyPrompt := "Paste the complete API key, hidden, for " + service + " (profile " + name + "): "
	// The endpoint is asked the listing question doctor asks, in this step: a
	// key it refuses is named here and asked for again, not saved as Added and
	// discovered at launch. The endpoint was answered once, before the key; a
	// re-entered key is checked against the same endpoint.
	var key string
	for {
		var ok bool
		key, ok = l.askCredential(keyPrompt, "api key")
		if !ok {
			return 1
		}
		if strings.ContainsAny(key+url, "\r\n") {
			l.err("apikey values cannot contain CR/LF")
			return 1
		}
		if !l.checkKey(url, key) {
			continue
		}
		break
	}
	conf := "type=apikey\napi_key=" + key + "\n"
	if url != "" {
		conf += "base_url=" + url + "\n"
	}
	// The presets' three tier columns are written as the env keys the store
	// reads back through tierColumns. A word the list gains beyond the columns
	// stays unwritten here rather than hand-spelled (#539).
	if len(tiers) == 3 && tiers[0] != "" {
		for _, line := range tierColumns(tiers) {
			conf += line + "\n"
		}
	}
	if l.writeConf(name, conf) != nil {
		l.err("could not save profile '" + name + "'")
		return 1
	}
	if _, ok := l.read(name); !ok || !l.setupDir(name, "apikey", liveNote) {
		l.rollback(name)
		return 1
	}
	// GH-1085: secureDirs ran its state-wide migration before this profile
	// existed, so a new plain key would wait for the next launch to move it and
	// the success line could not say where the key rests. Try the login keychain
	// now, on the one profile just written — never the walk: a sibling is not
	// this add's to rewrite. A failed attempt is best effort: the command's
	// error is not printed (it can carry the key), the add does not fail, and
	// the classification below reads what the conf actually holds.
	if isDarwin() {
		_ = util.KeychainMigrateProfile(l.conf(name), name)
	}
	delete(l.confReads, name)
	delete(l.storeReads, name)
	receipt := l.accent + "Added" + l.reset + " " + name + " (API key → " + shownEndpoint(url) + ")"
	receipt += apiKeyStorageSuffix(l.conf(name), "api_key")
	fmt.Println(receipt)
	if url != "" {
		l.probeNudge(name)
	}
	// A gateway is asked which model at every launch until a default is saved;
	// the command that ends the question is named here, while the person is
	// still reading (#360). Custom can also name Anthropic's own endpoint,
	// which launches native — nothing asks there — so the line is gated on the
	// same predicate inspect's model row uses, not on a non-empty URL alone.
	if util.Maskable("apikey", url) {
		fmt.Println(l.dim + "Each launch asks which model until one is saved:  ccmorph set " + name + " model <model-id>" + l.reset)
	}
	// Claude Code asks whether to use a profile's key on its first launch, and
	// highlights No. The answer it would store is recorded here instead, so the
	// question never appears. A file ccmorph cannot safely rewrite leaves the
	// question in place, and the person is told which answer to give.
	if err := util.ApproveKey(l.profileDirs, name, key); err != nil {
		if errors.Is(err, util.ErrProfileInUse) && util.SaveApproval(l.profileDirs, name, key) == nil {
			fmt.Println(l.dim + "A session or launch of '" + name + "' is still open, so your answer to Claude Code's API key question is saved; the next launch records it." + l.reset)
		} else {
			fmt.Println(l.dim + keyQuestionHint + l.reset)
		}
	}
	return 0
}

// shownEndpoint is an endpoint as every human-facing line prints it — add's
// own, the profile menu's, list's, inspect's and config's (GH-1038). Without
// @, ? or # there is no login, query or fragment to hide, so show the endpoint
// as stored without changing the host's case or the path's spelling. With any
// of those markers, use RedactURL if there is a scheme and redact the whole
// value otherwise (INTENT promise 5). Blank means the default endpoint.
// Scripted reads (get base_url, get --json) return the stored value instead.
func shownEndpoint(url string) string {
	switch {
	case url == "":
		return "api.anthropic.com"
	case !strings.ContainsAny(url, "@?#"):
		return url
	case strings.Contains(url, "://"):
		return profile.RedactURL(url)
	}
	return "<redacted>"
}

// checkKey asks the endpoint the listing question doctor asks — the only
// request that can vouch for a key before a session spends it — and reports
// the answer in the add's own step. A 2xx accepts; 401 refuses and returns
// false so the key is asked for again. 403, 404 and 405 answer the question
// that was asked — the listing — and not the key: a gateway that restricts
// listing but serves chat answers 403 while taking the same key on chat, and
// one without a listing endpoint answers 404/405; the add says the listing is
// not allowed and continues unchecked (#835) — a 403 on an actual inference
// probe would refuse, but the add makes no inference probe. Anything else is
// no verdict on the key either, so it is said as not-checked and the add
// continues. The endpoint is named through shownEndpoint, never as typed: a
// URL can carry a login or a key in its query, and a note that echoes it back
// is a credential in the output (INTENT promise 5). The key reaches curl
// through its stdin config, never a command line.
func (l *launcher) checkKey(url, key string) bool {
	base, native := nativeBase(url)
	shown := shownEndpoint(url)
	var headers []string
	if native {
		headers = []string{"anthropic-version: 2023-06-01"}
	}
	_, code := util.ProbeListing(base, key, headers...)
	switch code {
	case "403", "404", "405":
		// The listing itself was refused, by rule or by absence: no word
		// here is a verdict on the key, so the save proceeds unchecked.
		fmt.Println(l.dim + shown + ": listing not allowed (HTTP " + code + ") — the key was not checked" + l.reset)
		return true
	}
	switch probeVerdict(code) {
	case probeAccepted:
		fmt.Println(l.dim + shown + " accepted the API key (HTTP " + code + ")" + l.reset)
	case probeRejected:
		l.err(shown + " rejected the API key (HTTP " + code + ") — paste it again")
		return false
	case probeSilent:
		fmt.Println(l.dim + shown + " did not answer, so the API key was not checked" + l.reset)
	default:
		fmt.Println(l.dim + shown + " answered HTTP " + code + ", so the API key was not checked" + l.reset)
	}
	return true
}

func (l *launcher) addProvider(name, provider string) int {
	if !l.providerLogin(name, provider) {
		os.RemoveAll(filepath.Join(l.dir, "auth", name))
		return 1
	}
	if l.writeConf(name, "type=provider\nprovider="+provider+"\n") != nil {
		l.err("could not save profile '" + name + "'")
		os.RemoveAll(filepath.Join(l.dir, "auth", name))
		return 1
	}
	if _, ok := l.readRaw(name); !ok || !l.setupDir(name, "provider", liveNote) {
		l.rollback(name)
		return 1
	}
	fmt.Println(l.accent + "Added" + l.reset + " " + name + " (" + providerLabel(provider) + ")")
	fmt.Println(l.dim + "Set a default model:  ccmorph set " + name + " model <model-id>" + l.reset)
	fmt.Println(l.dim + "Configure defaults: ccmorph config " + name + l.reset)
	return 0
}

// addProviders is the provider logins the add menu offers, other than Claude:
// agy (when the Antigravity CLI is on PATH) plus cliproxyapi's logins. ok is
// whether cliproxyapi is installed, so the menu can offer the step that turns
// on the cliproxyapi browser/device logins (#283).
func addProviders() ([]string, bool) {
	var out []string
	if _, err := exec.LookPath("agy"); err == nil {
		out = append(out, "agy")
	}
	list, ok := providerList()
	if ok {
		for _, p := range list {
			if p != "claude" && p != "agy" {
				out = append(out, p)
			}
		}
	}
	return out, ok
}

// browserLogins is what the provider sign-ins sign in to, in menu order. Both
// Kimi services are named — with the names the provider list uses — so the
// list names one login per row, never one Kimi for two (#366).
const browserLogins = "Antigravity, Codex, Devin, Kimi For Coding (global), " +
	"Kimi For Coding (China), Meta and xAI"

// providerList is _ccm_provider_list: the -<name>-login flags cliproxyapi offers.
func providerList() ([]string, bool) {
	bin, err := exec.LookPath("cliproxyapi")
	if err != nil {
		return nil, false
	}
	out, _ := exec.Command(bin, "--help").CombinedOutput()
	var list []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "-login") {
			continue
		}
		line = strings.TrimLeft(line, " \t")
		line = strings.TrimPrefix(line, "-")
		// The leading dash the trim removes can itself be the row's only
		// -login marker (a bridge flag like -login-proxy string, #456): with
		// none left the row is not a provider login, never a slice at -1.
		at := strings.Index(line, "-login")
		if at < 0 {
			continue
		}
		line = line[:at]
		if line != "" && !strings.Contains(line, "device") {
			list = append(list, line)
		}
	}
	return list, true
}

// signInMode is how a provider login completes: in a browser, with a device
// code (which can itself open a browser), or in a way this build cannot name
// until the bridge says. A discovered provider is never assumed to be a paste
// flow: only the three core methods are offline pastes.
type signInMode int

const (
	signInBrowser signInMode = iota
	signInDevice
	signInCLI
	signInUnknown
)

// providerSignInMode names a provider row's method and the product or plan it
// signs in to. It is the one table the picker row, help add and the login
// notice share, so the three screens cannot disagree about which logins open a
// browser and which need a device code.
func providerSignInMode(provider string) (mode signInMode, product string) {
	switch provider {
	case "agy":
		return signInCLI, "Google Antigravity CLI"
	case "antigravity":
		return signInBrowser, "Google Antigravity"
	case "codex":
		return signInBrowser, "ChatGPT (Codex)"
	case "devin":
		return signInBrowser, "Devin account"
	case "kimi-ai":
		return signInDevice, "kimi.ai account"
	case "kimi":
		return signInDevice, "kimi.com account"
	case "meta":
		return signInDevice, "Meta AI"
	case "xai":
		return signInDevice, "xAI (Grok)"
	}
	return signInUnknown, providerLabel(provider)
}

// providerDetail is the sign-in row's second column: the side effect and
// method first — a browser sign-in, or a device code that may open a browser,
// both through cliproxyapi — and then the account or plan it lands in, so two
// rows with the same label still differ (#283), the prerequisite is visible
// before the choice, and the row's fitter cannot cut the browser warning away
// (#1210). An unknown discovered provider names both possible methods and owns
// up that the bridge decides.
func providerDetail(p string) string {
	switch mode, product := providerSignInMode(p); mode {
	case signInBrowser:
		return "Browser via cliproxyapi: " + product
	case signInDevice:
		return "May open a browser: device code via cliproxyapi: " + product
	case signInCLI:
		return "CLI sign-in via agy: " + product
	}
	return "Browser/device, may open a browser, cliproxyapi: " + providerLabel(p)
}

// providerSignInHelpGroups is help add's provider list, grouped by the method
// each discovered login uses. Every group names its prerequisite (agy or
// cliproxyapi); the device group says it can open a browser, the one side
// effect a scripted reader must know before choosing.
func providerSignInHelpGroups(providers []string) []string {
	groups := map[signInMode][]string{}
	for _, p := range providers {
		mode, _ := providerSignInMode(p)
		groups[mode] = append(groups[mode], providerLabel(p))
	}
	var out []string
	if names := groups[signInCLI]; len(names) > 0 {
		out = append(out, "CLI sign-in through agy: "+strings.Join(names, ", ")+".")
	}
	if names := groups[signInBrowser]; len(names) > 0 {
		out = append(out, "Browser sign-in through cliproxyapi: "+strings.Join(names, ", ")+".")
	}
	if names := groups[signInDevice]; len(names) > 0 {
		out = append(out, "Device-code sign-in through cliproxyapi (may open a browser): "+
			strings.Join(names, ", ")+".")
	}
	if names := groups[signInUnknown]; len(names) > 0 {
		out = append(out, "Browser or device sign-in through cliproxyapi: "+
			strings.Join(names, ", ")+".")
	}
	return out
}

// providerSignInNotice is the line that precedes a provider login: it says
// which method is starting before the side effect lands. A known browser flow
// opens the browser; a known device flow may do so; an unknown one is named
// for both.
func providerSignInNotice(provider string) string {
	switch mode, product := providerSignInMode(provider); mode {
	case signInBrowser:
		return "Opening your browser to sign in to " + product
	case signInDevice:
		return "Starting device sign-in to " + product + " (may open a browser)"
	case signInCLI:
		return "Checking " + product + " (agy) sign-in"
	}
	return "Starting sign-in to " + providerLabel(provider) + " (may open a browser)"
}

// providerLogin verifies or completes a provider's sign-in. For agy, the
// Antigravity CLI owns its own sign-in (verified via `agy models`, no
// cliproxyapi or auth/ dir). Other providers run cliproxyapi's login into
// auth/<name>.
func (l *launcher) providerLogin(name, provider string) bool {
	if provider == "agy" {
		bin, err := exec.LookPath("agy")
		if err != nil {
			l.err("agy not found on PATH — install the Antigravity CLI")
			return false
		}
		fmt.Println(l.dim + providerSignInNotice(provider) + l.reset)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, err := util.AgyModels(ctx, bin)
		if err != nil || len(models) == 0 {
			l.err("agy is not signed in — run 'agy' to sign in with the Antigravity CLI, then retry")
			return false
		}
		return true
	}
	bin, err := exec.LookPath("cliproxyapi")
	if err != nil {
		l.err("cliproxyapi not found — install it: " + util.ClipInstallStep())
		return false
	}
	root := filepath.Join(l.dir, "auth")
	auth := filepath.Join(root, name)
	if paths.IsSymlink(root) {
		l.err("auth directory root is a symlink, refusing: " + root)
		return false
	}
	if paths.IsSymlink(auth) {
		l.err("auth directory for '" + name + "' is a symlink, refusing: " + auth)
		return false
	}
	if os.MkdirAll(root, 0o700) != nil {
		return false
	}
	os.Chmod(root, 0o700)
	if os.MkdirAll(auth, 0o700) != nil || os.Chmod(auth, 0o700) != nil {
		l.err("could not create auth directory")
		return false
	}
	fmt.Println(l.dim + providerSignInNotice(provider) + " — Ctrl-C to cancel." + l.reset)
	tmp, err := os.MkdirTemp(tmpDir(), fmt.Sprintf("ccmorph-login-%d-", os.Getuid()))
	if err != nil {
		return false
	}
	cred := ""
	defer func() {
		os.RemoveAll(tmp)
		if cred == "" {
			os.Remove(auth) // only when empty: a real credential is never touched
		}
	}()
	conf := filepath.Join(tmp, "config.yaml")
	yaml := "host: \"127.0.0.1\"\nport: 0\nauth-dir: \"" + auth + "\"\napi-keys:\n  - \"unused\"\n"
	if atomicWrite(conf, yaml) != nil {
		return false
	}
	cmd := exec.Command(bin, "-"+provider+"-login", "-config", conf)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if cmd.Run() != nil {
		l.err(providerLabel(provider) + " login failed")
		return false
	}
	for _, f := range util.SignInFiles(auth) {
		if cred != "" {
			break
		}
		if paths.IsFile(f) {
			cred = f
		}
	}
	if cred == "" {
		l.err("no credential appeared after login — check your browser")
		return false
	}
	for _, f := range util.AuthJSONFiles(auth) {
		os.Chmod(f, 0o600)
	}
	return true
}

// login is `ccmorph login [profile]`: sign a profile in again — a Claude
// account profile with its browser login, a provider-backed profile with its
// own, or an API-key profile by letting Claude Code use the key it refused.
func (l *launcher) login(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !l.requireProfile(&name, "login", "sub", "provider", "apikey") {
		return 1
	}
	// readRaw's reading, printed exactly as it prints it — with one exception
	// (GH-649): the sub conf missing its email is login's own patient. A
	// sign-in interrupted before that line left a refusal here that pointed
	// away from this command, while `add` pointed at it — two repairs for one
	// conf, and the profile was one sign-in from whole.
	f, err := l.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if err != nil {
		if f["type"] != "sub" {
			l.err(err.Error())
			return 1
		}
		if rc, done := l.locked(lockKey(name), []string{"login", name}); done {
			return rc
		}
		return l.subLogin(name, f)
	}
	if f["type"] == "sub" {
		// The sign-in rewrites the conf's email line, so it takes the profile
		// context lock config takes for the same write.
		if rc, done := l.locked(lockKey(name), []string{"login", name}); done {
			return rc
		}
		return l.subLogin(name, f)
	}
	if f["type"] == "apikey" {
		// The profile's key is already stored; what was refused is Claude
		// Code's answer to using it. Record the answer again.
		if f["api_key"] == "" {
			l.err("'" + name + "' has no api_key — replace it: ccmorph config " + name)
			return 1
		}
		if !l.setupDir(name, "apikey", liveSilent) {
			return 1
		}
		if err := util.ApproveKey(l.profileDirs, name, f["api_key"]); err != nil {
			if errors.Is(err, util.ErrProfileInUse) {
				// A session or launch of the profile is open and rewrites the
				// file itself; the answer is kept for the next launch to record
				// (#299) instead of racing it.
				if serr := util.SaveApproval(l.profileDirs, name, f["api_key"]); serr != nil {
					l.err("could not save the key approval for '" + name + "' while it is in use: " + serr.Error())
					return 1
				}
				fmt.Println("A session or launch of '" + name + "' is still open, so Claude Code's answer cannot be written into its config now; it is saved, and the next launch records it once it ends. Then start it: ccmorph run " + name)
				return 0
			}
			l.err("could not record the key approval for '" + name + "': " + err.Error())
			return 1
		}
		util.DropApproval(l.profileDirs, name, f["api_key"])
		fmt.Println("Claude Code will use the API key of '" + name + "' again. Start it: ccmorph run " + name)
		return 0
	}
	if f["type"] != "provider" {
		// Only a token profile is left, and its credential is replaced, not
		// renewed: name the command that does that.
		l.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile — replace its credential: ccmorph config " + name)
		return 1
	}
	if !l.providerLogin(name, f["provider"]) {
		return 1
	}
	if f["provider"] == "agy" {
		fmt.Println("Antigravity CLI (agy) is signed in (to switch accounts, run: agy)")
	}
	return 0
}
