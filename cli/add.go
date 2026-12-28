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
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

// add is `ccmorph add [name]`: a sign-in method, its credential, and a saved
// profile, rolled back whole on any failure.
func (flow *addFlow) add(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" && isTTY(0) {
		v, rc := uiInput("New profile name: ", false)
		if rc != 0 {
			if addInputEnded(rc) {
				flow.l.err(configNeedsTerminal)
			}
			return 1
		}
		name = v
	}
	if name == "" {
		flow.l.err("usage: " + usageLine("add"))
		return 1
	}
	if !profile.ValidName(name) {
		return flow.l.verbs().badName("add", name)
	}
	if flow.l.exists(name) {
		// A broken conf reads as no type here; existsMsg's default still answers
		// with config, and readQuiet keeps its own refusal off the screen.
		f, _ := flow.l.readQuiet(name)
		for _, line := range existsMsg(name, f["type"]) {
			flow.l.err(line)
		}
		return 1
	}
	if twin := flow.l.caseTwin(name); twin != "" {
		flow.l.err(caseClashMsg(name, twin))
		return 1
	}
	if paths.Lexists(filepath.Join(flow.l.profileDirs, name)) || paths.Lexists(filepath.Join(flow.l.dir, "auth", name)) {
		flow.l.err("leftover private state for '" + name + "'; run ccmorph rm " + name + " to review and remove it, or choose another name")
		return 1
	}
	rc := addWithSignIn(flow.l, name)
	if rc != 0 {
		return rc
	}
	if active := filepath.Join(flow.l.dir, "active"); !paths.Lexists(active) {
		if atomicWrite(active, name+"\n") == nil {
			fmt.Println(flow.l.colors.dim + "Default profile: " + name + " (first profile)" + flow.l.colors.reset)
		}
	}
	fmt.Println("Next: ccmorph run " + name)
	return 0
}

func addWithSignIn(l *launcher, name string) int {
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
	choice, ok := l.adder().menu("native", "Sign-in method — "+name, rows, addHelpFooter, signInInputEnded(name), func(v string) (string, string, bool) {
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
	switch kind {
	case "sub":
		return l.adder().addSub(name)
	case "token":
		return l.adder().addToken(name)
	case "apikey":
		return l.adder().addAPIKey(name)
	case "more":
		fmt.Println("Browser or device sign-in to " + browserLogins + " needs cliproxyapi.")
		fmt.Println("Install it: " + adapter.ClipInstallStep() + ", then run: ccmorph add " + name)
		return 1
	default:
		return l.adder().addProvider(name, provider)
	}
}

// menuTryLimit is how many wrong answers a piped menu re-asks for before it
// gives up as cancelled: enough to recover from one answer typed from instinct,
// few enough that a stream of wrong lines still ends the wizard.
const menuTryLimit = 3

// addHelpFooter is the one line the first add menu prints under its rows: the
// help page that explains every offered sign-in mode. Defined once so the
// picker, the help page and its tests cannot drift apart.
const addHelpFooter = "details: ccmorph help add"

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
func (flow *addFlow) menu(mode, title, rows, footer, inputEnded string, match func(string) (string, string, bool)) (string, bool) {
	if isTTY(0) {
		v, rc := uiSelect(mode, title, rows, "", footer)
		if addInputEnded(rc) {
			flow.l.err(configNeedsTerminal)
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
			flow.l.verbs().configInputEnded()
			if inputEnded != "" {
				uiErr(t, inputEnded) // the menu asked; the stream had nothing to answer with
			}
			return "", false
		}
		if v == "q" || v == "Q" {
			flow.l.err("cancelled")
			return "", false
		}
		answer, hint, ok := match(v)
		if ok {
			return answer, true
		}
		if wrong >= menuTryLimit {
			flow.l.err(fmt.Sprintf("too many wrong answers at the menu (%d) — cancelled", menuTryLimit))
			return "", false
		}
		if hint == "" {
			hint = "not a menu answer — enter a number from the list or a name"
		}
		flow.l.err(fmt.Sprintf("%s (try %d of %d)", hint, wrong, menuTryLimit))
	}
}

// rollback removes a half-made profile: private state, its live lock and conf.
// The lock is the profile's own cover (GH-185): a profile that is being taken
// back owns no session, and a lock file left behind is state no verb shows
// (GH-837). A lock another launch holds survives the rollback.
func (flow *addFlow) rollback(name string) {
	flow.l.verbs().removeProfileDir(name)
	_ = store.RemoveLive(flow.l.profileDirs, name)
	os.Remove(flow.l.conf(name))
	delete(flow.l.cache.confReads, name) // what was half-made must not be read back (GH-561)
}

var emailRE = regexp.MustCompile(`"email": "([^"]*)"`)

// claudeStatusRE reads `claude auth status`'s JSON: whether Claude Code holds
// a sign-in for the config dir it was pointed at.
var claudeStatusRE = regexp.MustCompile(`"loggedIn":\s*(true|false)`)

func (flow *addFlow) addProvider(name, provider string) int {
	if !flow.providerLogin(name, provider) {
		os.RemoveAll(filepath.Join(flow.l.dir, "auth", name))
		return 1
	}
	if flow.l.writeConf(name, "type=provider\nprovider="+provider+"\n") != nil {
		flow.l.err("could not save profile '" + name + "'")
		os.RemoveAll(filepath.Join(flow.l.dir, "auth", name))
		return 1
	}
	if _, ok := flow.l.readRaw(name); !ok || !flow.l.runner().setupDir(name, "provider", liveNote) {
		flow.rollback(name)
		return 1
	}
	fmt.Println(flow.l.colors.accent + "Added" + flow.l.colors.reset + " " + name + " (" + providerLabel(flow.l.dir, provider) + " · via " + bridge.BridgeDriverForIn(flow.l.dir, provider).DisplayBinary() + ")")
	fmt.Println(flow.l.colors.dim + "Set a default model:  ccmorph set " + name + " model <model-id>" + flow.l.colors.reset)
	fmt.Println(flow.l.colors.dim + "Configure defaults: ccmorph config " + name + flow.l.colors.reset)
	return 0
}

// browserLogins is what the provider sign-ins sign in to, in menu order. Both
// Kimi services are named — with the names the provider list uses — so the
// list names one login per row, never one Kimi for two (#366).
const browserLogins = "Antigravity, Codex, Devin, Kimi For Coding (global), " +
	"Kimi For Coding (China), Meta and xAI"

// providerLogin checks CLI-owned sign-in or runs cliproxyapi's login into auth/<name>.
func (flow *addFlow) providerLogin(name, provider string) bool {
	driver := bridge.BridgeDriverForIn(flow.l.dir, provider)
	bin, why := driver.LookupBinary()
	if why != "" {
		flow.l.err(why)
		return false
	}
	auth := filepath.Join(flow.l.dir, "auth", name)
	if driver.UsesAuthDir {
		root := filepath.Join(flow.l.dir, "auth")

		if paths.IsSymlink(root) {
			flow.l.err("auth directory root is a symlink, refusing: " + root)
			return false
		}
		if paths.IsSymlink(auth) {
			flow.l.err("auth directory for '" + name + "' is a symlink, refusing: " + auth)
			return false
		}
		if os.MkdirAll(root, 0o700) != nil {
			return false
		}
		os.Chmod(root, 0o700)
		if os.MkdirAll(auth, 0o700) != nil || os.Chmod(auth, 0o700) != nil {
			flow.l.err("could not create auth directory")
			return false
		}
	}
	if driver.VerifyLogin != nil {
		fmt.Println(flow.l.colors.dim + providerSignInNotice(flow.l.dir, provider) + flow.l.colors.reset)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if !driver.VerifyLogin(ctx, bin) {
			flow.l.err(driver.DisplayBinary() + " is not signed in — run '" + driver.DisplayBinary() + "' to sign in with the " + driver.CLIName + ", then retry")
			return false
		}
		return true
	}
	fmt.Println(flow.l.colors.dim + providerSignInNotice(flow.l.dir, provider) + " — Ctrl-C to cancel." + flow.l.colors.reset)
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
	confPath := filepath.Join(flow.l.dir, name+".conf")
	yaml := "host: \"127.0.0.1\"\nport: 0\nauth-dir: \"" + auth + "\"\napi-keys:\n  - \"unused\"\n" +
		bridge.ClipProxyLine(bridge.ProviderProxy(confPath))
	if atomicWrite(conf, yaml) != nil {
		return false
	}
	cmd := exec.Command(bin, "-"+provider+"-login", "-config", conf)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if cmd.Run() != nil {
		flow.l.err(providerLabel(flow.l.dir, provider) + " login failed")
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
		flow.l.err("no credential appeared after login — check your browser")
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
func (flow *addFlow) login(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !flow.l.verbs().requireProfile(&name, "login", "sub", "provider", "apikey") {
		return 1
	}
	// readRaw's reading, printed exactly as it prints it — with one exception
	// (GH-649): the sub conf missing its email is login's own patient. A
	// sign-in interrupted before that line left a refusal here that pointed
	// away from this command, while `add` pointed at it — two repairs for one
	// conf, and the profile was one sign-in from whole.
	f, err := flow.l.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if err != nil && f["type"] != "sub" {
		flow.l.err(err.Error())
		return 1
	}
	if f["type"] == "sub" {
		// The sign-in rewrites the conf's email line, so it takes the profile
		// context lock config takes for the same write.
		release, ok := flow.l.verbs().acquireLock(name)
		if !ok {
			return 1
		}
		defer release()
		return flow.subLogin(name, f)
	}
	if f["type"] == "apikey" {
		// The profile's key is already stored; what was refused is Claude
		// Code's answer to using it. Record the answer again.
		if f["api_key"] == "" {
			flow.l.err("'" + name + "' has no api_key — replace it: ccmorph config " + name)
			return 1
		}
		if !flow.l.runner().setupDir(name, "apikey", liveSilent) {
			return 1
		}
		if err := store.ApproveKey(flow.l.profileDirs, name, f["api_key"]); err != nil {
			if errors.Is(err, store.ErrProfileInUse) {
				// A session or launch of the profile is open and rewrites the
				// file itself; the answer is kept for the next launch to record
				// (#299) instead of racing it.
				if serr := store.SaveApproval(flow.l.profileDirs, name, f["api_key"]); serr != nil {
					flow.l.err("could not save the key approval for '" + name + "' while it is in use: " + serr.Error())
					return 1
				}
				fmt.Println("A session or launch of '" + name + "' is still open, so Claude Code's answer cannot be written into its config now; it is saved, and the next launch records it once it ends. Then start it: ccmorph run " + name)
				return 0
			}
			flow.l.err("could not record the key approval for '" + name + "': " + err.Error())
			return 1
		}
		store.DropApproval(flow.l.profileDirs, name, f["api_key"])
		fmt.Println("Claude Code will use the API key of '" + name + "' again. Start it: ccmorph run " + name)
		return 0
	}
	if f["type"] != "provider" {
		// Only a token profile is left, and its credential is replaced, not
		// renewed: name the command that does that.
		flow.l.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile — replace its credential: ccmorph config " + name)
		return 1
	}
	if !flow.providerLogin(name, f["provider"]) {
		return 1
	}
	if driver := bridge.BridgeDriverForIn(flow.l.dir, f["provider"]); driver.VerifyLogin != nil {
		fmt.Println(driver.CLIName + " (" + driver.DisplayBinary() + ") is signed in (to switch accounts, run: " + driver.DisplayBinary() + ")")
	}
	return 0
}
