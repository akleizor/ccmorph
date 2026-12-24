package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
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
			if addInputEnded(rc) {
				l.err(configNeedsTerminal)
			}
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
	providers, haveBridge := addProvidersIn(l.dir)
	rows := "sub\tClaude account\tBrowser sign-in to your Claude account\n" +
		"token\tClaude token\tPaste an sk-ant-oat01- token for scripts/CI\n" +
		"apikey\tAPI key\tPaste an API key from Anthropic or your gateway"
	for _, p := range providers {
		rows += "\n" + p + "\t" + providerLabel(l.dir, p) + "\t" + providerDetail(l.dir, p)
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
		fmt.Println("Install it: " + adapter.ClipInstallStep() + ", then run: ccmorph add " + name)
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
		if addInputEnded(rc) {
			l.err(configNeedsTerminal)
		}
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
			l.configInputEnded()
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

var emailRE = regexp.MustCompile(`"email": "([^"]*)"`)

// claudeStatusRE reads `claude auth status`'s JSON: whether Claude Code holds
// a sign-in for the config dir it was pointed at.
var claudeStatusRE = regexp.MustCompile(`"loggedIn":\s*(true|false)`)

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
	fmt.Println(l.accent + "Added" + l.reset + " " + name + " (" + providerLabel(l.dir, provider) + " · via " + util.BridgeDriverForIn(l.dir, provider).DisplayBinary() + ")")
	fmt.Println(l.dim + "Set a default model:  ccmorph set " + name + " model <model-id>" + l.reset)
	fmt.Println(l.dim + "Configure defaults: ccmorph config " + name + l.reset)
	return 0
}

// browserLogins is what the provider sign-ins sign in to, in menu order. Both
// Kimi services are named — with the names the provider list uses — so the
// list names one login per row, never one Kimi for two (#366).
const browserLogins = "Antigravity, Codex, Devin, Kimi For Coding (global), " +
	"Kimi For Coding (China), Meta and xAI"

// providerLogin checks CLI-owned sign-in or runs cliproxyapi's login into auth/<name>.
func (l *launcher) providerLogin(name, provider string) bool {
	driver := util.BridgeDriverForIn(l.dir, provider)
	bin, why := driver.LookupBinary()
	if why != "" {
		l.err(why)
		return false
	}
	auth := filepath.Join(l.dir, "auth", name)
	if driver.UsesAuthDir {
		root := filepath.Join(l.dir, "auth")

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
	}
	if driver.VerifyLogin != nil {
		fmt.Println(l.dim + providerSignInNotice(l.dir, provider) + l.reset)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if !driver.VerifyLogin(ctx, bin) {
			l.err(driver.DisplayBinary() + " is not signed in — run '" + driver.DisplayBinary() + "' to sign in with the " + driver.CLIName + ", then retry")
			return false
		}
		return true
	}
	fmt.Println(l.dim + providerSignInNotice(l.dir, provider) + " — Ctrl-C to cancel." + l.reset)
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
	confPath := filepath.Join(l.dir, name+".conf")
	yaml := "host: \"127.0.0.1\"\nport: 0\nauth-dir: \"" + auth + "\"\napi-keys:\n  - \"unused\"\n" +
		util.ClipProxyLine(util.ProviderProxy(confPath))
	if atomicWrite(conf, yaml) != nil {
		return false
	}
	cmd := exec.Command(bin, "-"+provider+"-login", "-config", conf)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if cmd.Run() != nil {
		l.err(providerLabel(l.dir, provider) + " login failed")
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
	if driver := util.BridgeDriverForIn(l.dir, f["provider"]); driver.VerifyLogin != nil {
		fmt.Println(driver.CLIName + " (" + driver.DisplayBinary() + ") is signed in (to switch accounts, run: " + driver.DisplayBinary() + ")")
	}
	return 0
}
