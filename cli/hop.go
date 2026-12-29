package cli

import (
	"fmt"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/profile"
)

func relayValid(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if !(r == '_' || r == '.' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// hopSlashFlag marks the call the /ccmorph:hop slash command makes. Claude Code
// wraps a slash command's non-zero exit in "Shell command failed for pattern
// ...", so that call alone answers a wrong profile on stdout with exit 0 (#257);
// `! ccmorph hop` and a terminal keep the error and exit 1. It is hidden: never
// in help, usage or docs.
const hopSlashFlag = "--slash"

// hop is `ccmorph hop [profile]`: queue a relaunch of this Claude Code session
// on another profile, then end the session so the relay picks it up. Without a
// profile it names the choices instead of restarting where it already is.
func (flow *sessionState) hop(args []string) int {
	session, relay := os.Getenv("CLAUDE_CODE_SESSION_ID"), os.Getenv("CCMORPH_RELAY_ID")
	slash := len(args) > 0 && args[0] == hopSlashFlag
	if slash {
		args = args[1:]
	}
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if interactive(name) {
		if session == "" || !relayValid(relay) {
			flow.env.err("profile switching requires a running ccmorph session")
			return 1
		}
		picked, ok := (&configFlow{env: flow.env}).menuProfile()
		if !ok {
			return 1
		}
		name = picked
	}
	// The profile this session runs on, when it can be told: to mark it among
	// the choices and to notice a hop that would change nothing. It never picks
	// the destination — GH-257: a hop without a profile used to fill this in and
	// restart the session on the profile it was already on.
	current, table := flow.sessionCurrent(relay)
	if name == "" {
		if session == "" {
			flow.env.err("usage: " + usageLine("hop"))
			return 1
		}
		if !relayValid(relay) {
			flow.env.err("this session was not launched by the ccmorph relay")
			return 1
		}
		flow.hopChoices(current)
		return 0
	}
	f, code, ok := resolveHopProfile(flow.env, slash, name)
	if !ok {
		return code
	}
	return switchHopSession(flow, name, current, session, relay, f, table)
}

func resolveHopProfile(l *runtimeEnv, slash bool, name string) (map[string]string, int, bool) {
	if !profile.ValidName(name) {
		if slash {
			fmt.Println(l.colors.yellow + "ccmorph:" + l.colors.reset + " " + l.badNameMsg(name))
			return nil, 0, false
		}
		return nil, l.badName("hop", name), false
	}
	if !l.exists(name) {
		if slash {
			fmt.Println(l.colors.yellow + "ccmorph:" + l.colors.reset + " " + l.noProfileMsg(name))
			return nil, 0, false
		}
		l.noProfile(name)
		return nil, 1, false
	}
	f, ok := l.profiles.read(name)
	if !ok {
		return nil, 1, false
	}
	return f, 0, true
}

func switchHopSession(l *sessionState, name, current, session, relay string, f map[string]string, table ops.ProcTable) int {
	if session == "" {
		l.env.err("not inside a Claude Code session")
		return 1
	}
	if !relayValid(relay) {
		l.env.err("this session was not launched by the ccmorph relay")
		return 1
	}
	if name == current {
		// A hop to the profile this session already runs on changes nothing, so
		// the session keeps running instead of ending and relaunching (#257).
		fmt.Println("Already on " + l.env.colors.bold + name + l.env.colors.reset + " — nothing changed")
		return 0
	}
	if prof := privateViewProfile(os.Getenv("CLAUDE_CONFIG_DIR")); prof != "" {
		// A private session's conversation is deleted when the session ends
		// (#292): it cannot follow a hop, and copying it out would break the
		// promise the option makes, so the switch is refused before anything
		// closes.
		l.refuseHop(name, "the conversation is deleted when the session ends ("+prof+
			" runs with private=1), so it cannot follow a switch")
		return 1
	}
	relayPID, _, _ := strings.Cut(relay, ".")
	relayN, err := strconv.Atoi(relayPID)
	pid := 0
	if err == nil {
		if table == nil {
			table = ops.ProcessTable()
		}
		pid = ops.HopTarget(table, relayN, os.Getppid())
	}
	if pid <= 0 {
		l.env.err("cannot find the Claude Code process to end. Run hop from the Claude Code prompt (/ccmorph:hop or ! ccmorph hop)")
		return 1
	}
	if !l.hopCheck(name, f) {
		return 1
	}
	signal := "profile=" + name + "\nsession=" + session
	if model, effort, ok := l.sessionState(session); ok {
		if modelKnown(l.env, name, model) != 1 {
			signal += "\nmodel=" + model
		} else {
			fmt.Printf("%sccmorph:%s %s%s%s is not served by %s%s%s; using its default model.\n",
				l.env.colors.yellow, l.env.colors.reset, l.env.colors.bold, model, l.env.colors.reset, l.env.colors.bold, name, l.env.colors.reset)
		}
		signal += "\neffort=" + effort
	}
	// The gateway and model checks can wait seconds. Re-read the ancestry just
	// before publishing the switch; the original Claude must still own the hop.
	if ops.HopTarget(ops.ProcessTable(), relayN, os.Getppid()) != pid {
		l.env.err("the Claude Code this hop ran from is gone, so nothing was switched")
		return 1
	}
	file := filepath.Join(l.env.dir, ".reswitch."+relay)
	if atomicWrite(file, signal+"\n") != nil {
		l.env.log("hop FAILED to write relay target=" + name + " relay_id=" + relay)
		l.env.err("could not queue switch")
		return 1
	}
	l.env.log("hop queued target=" + name + " session=" + session + " relay_id=" + relay)
	fmt.Println(l.env.colors.accent + "Switching" + l.env.colors.reset + " → " + l.env.colors.bold + name + l.env.colors.reset)
	l.env.log("hop ends claude pid=" + strconv.Itoa(pid))
	if syscall.Kill(pid, syscall.SIGTERM) != nil {
		os.Remove(file)
		l.env.err("could not end Claude Code (pid " + strconv.Itoa(pid) + ")")
		return 1
	}
	return 0
}

// privateViewProfile names the profile a private session runs from, "" when the
// session is not one: the launch builds a private session's throwaway view
// under a ccmorph-private.* root named for the profile (#292).
func privateViewProfile(cfg string) string {
	if cfg == "" {
		return ""
	}
	if root := filepath.Base(filepath.Dir(cfg)); strings.HasPrefix(root, "ccmorph-private.") {
		return filepath.Base(cfg)
	}
	return ""
}

// hopCheck is what a hop owes the session it is about to end (#286): the target
// must be able to start, or the switch is refused before anything closes and
// the session keeps running. It mirrors the target's own launch aborts — a key
// Claude Code was told to refuse, a provider whose bridge cannot start, a
// Claude account whose sign-in is gone (#1554), and the endpoint probe the
// launch itself makes (a gateway's listing, a native key, #255) — so what hop
// refuses is what run would fail on. It only reads:
// recording a key answer is the relay pass's own step, after the setup that
// makes the write land, and the hint a failed write prints belongs to a session
// about to start — a hop that ends nothing starts none (#380).
//
// A gateway target is asked the launch's own question, and strictly:
// the session a hop ends cannot be un-ended, so the cutover waits for the
// endpoint's HTTP answer rather than trusting a quicker question the launch
// never asks. f is the target's own conf, read by hop for the same fields
// resolveLaunch routes on.
func (flow *sessionState) hopCheck(name string, f map[string]string) bool {
	typ, env, err := util.ProfileEnv(flow.env.dir, flow.env.profileDirs, name, func(string) {})
	if err != nil {
		return true // the target's own launch reports this in its own words
	}
	if typ == "provider" {
		if why := flow.routes.providerStartRefusal(name); why != "" {
			flow.refuseHop(name, why)
			return false
		}
	} else if typ == "sub" {
		// Claude Code owns a Claude account's sign-in, so ask it the same
		// bounded question doctor does and refuse in the same words. A target
		// whose sign-in is gone would relaunch into the login screen; one whose
		// state cannot be told is not trusted with the session either.
		out, answered := (&doctorRunner{env: flow.env}).signInStatus(name)
		if kind, why, _ := subSignInVerdict(name, out, answered); kind != "OK" {
			flow.refuseHop(name, why)
			return false
		}
	} else if k, ok := envGet(env, "ANTHROPIC_API_KEY"); ok && k != "" {
		if store.KeyResponse(filepath.Join(flow.env.profileDirs, name), k) == store.KeyRefused {
			// The refusal is the launch's own words; the session survives, and
			// `ccmorph login <name>` is the fix, not doctor.
			flow.env.err(keyRefusedMsg(name))
			fmt.Fprintln(os.Stderr, "  This session keeps running.")
			return false
		}
	}
	if typ == "apikey" && f["api_key"] != "" && f["base_url"] != "" {
		if _, native := gatewayd.NativeBase(f["base_url"]); !native {
			return flow.hopGateway(name, f["base_url"], f["api_key"], f["env.CCMORPH_UPSTREAM_PROXY"])
		}
	}
	if why := flow.routes.routeRefusal(name); why != "" {
		flow.refuseHop(name, why)
		fmt.Fprintln(os.Stderr, "  Check the route: ccmorph doctor "+name)
		return false
	}
	return true
}

// hopGateway is a hop's pre-cutover question to a destination gateway:
// the launch's own request, bounds, route and redaction, but answered only by
// an HTTP status the endpoint sent. Anything else — silence, a reply that never
// completed, a request that never started — leaves the route unconfirmed, and an
// unconfirmed route ends nothing: the session keeps running, in the same words
// an instant failure uses, with the one command that checks the route.
//
// The endpoint, key and proxy are the target's own conf fields, the ones
// resolveLaunch builds its route from; this process's environment belongs to
// the profile the session runs on, and its knob is not the destination's route
// instead. Check the stored key refusal before asking the gateway.
func (flow *sessionState) hopGateway(name, base, key, via string) bool {
	onProgress, clear := gatewayProgress(name)
	v := reachGatewayStatus(base, key, via, gatewayStrip(), onProgress)
	clear()
	code := strconv.Itoa(v.Code)
	switch {
	case v.Code == 0:
		if v.Why == "" {
			flow.refuseHop(name, "could not confirm reachability: the endpoint "+profile.RedactURL(base)+" did not answer the probe")
		} else {
			flow.refuseHop(name, "could not reach '"+profile.RedactURL(base)+"' — "+v.Why)
		}
	case probeVerdict(code) == probeRejected:
		flow.refuseHop(name, "the endpoint rejected the API key (HTTP "+code+")")
	case v.Code == 407:
		flow.refuseHop(name, "the proxy in front of the endpoint refused the request (HTTP 407)")
	default:
		return true // reachability, not which models are served
	}
	fmt.Fprintln(os.Stderr, "  Check the route: ccmorph doctor "+name)
	return false
}

// refuseHop is a hop refused before the session it runs in was ended.
func (flow *sessionState) refuseHop(name, why string) {
	flow.env.err("not switching to '" + name + "': " + why)
	fmt.Fprintln(os.Stderr, "  This session keeps running.")
}

// sessionCurrent names the profile a running session is on when it can be
// told: the relay's session marker first (the adapter or hold process the
// record's launcher runs), then the session's own profile (CCMORPH_PROFILE,
// then config dir). With no relay there is no session to ask. It hands back
// the process table it read on the way, so a caller makes one read and not
// two, and it never picks a destination.
func (flow *sessionState) sessionCurrent(relay string) (string, ops.ProcTable) {
	if relay == "" {
		return "", nil
	}
	relayPID, _, _ := strings.Cut(relay, ".")
	var table ops.ProcTable // one read, when the first question needs it
	current := ""
	if n, err := strconv.Atoi(relayPID); err == nil {
		current = daemonclient.DaemonSessionProfile(flow.env.dir, n)
		if current == "" {
			table = ops.ProcessTable()
			current = ops.SessionAdapter(table, n)
		}
	}
	if current == "" {
		current = (&verbCLI{env: flow.env}).sessionProfile()
	}
	return current, table
}

// hopChoices is the answer to a hop that named no profile: the profiles worth
// hopping to, with the one this session runs on marked.
func (flow *sessionState) hopChoices(current string) {
	fmt.Println(flow.hopChoicesText(current))
}

// hopChoicesText is that answer as one string, for `ccmorph hop` to print and
// for the bare /ccmorph:hop hook to block with (#1118). Colours come from the
// caller's theme: a hook's stdout is a pipe, so its reason arrives plain.
func (flow *sessionState) hopChoicesText(current string) string {
	names := flow.env.profiles.confNames()
	if current == "" {
		if len(names) == 0 {
			return "No profiles yet — run: ccmorph add <name>"
		}
		return "Name a profile to hop to: " + strings.Join(names, " ")
	}
	var others []string
	for _, n := range names {
		if n != current {
			others = append(others, n)
		}
	}
	if len(others) == 0 {
		return current + " is the only profile — add another with: ccmorph add <name>"
	}
	return "Name a profile to hop to (now on " + flow.env.colors.bold + current + flow.env.colors.reset + "): " + strings.Join(others, " ")
}

// sessionState is _ccm_session_state: the transcript's last model and effort.
func (flow *sessionState) sessionState(id string) (string, string, bool) {
	if id == "" || strings.ContainsAny(id, "\r\n") {
		return "", "", false
	}
	transcript, ok := flow.sessionFile(id)
	if !ok {
		return "", "", false
	}
	return ops.SessionState(transcript)
}

// configDirProfile is the profile a CLAUDE_CONFIG_DIR inside the profile store
// spells: the dir's base name, "" when it points anywhere else or is unset.
func configDirProfile(flow *runtimeEnv) string {
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	if cfg == "" {
		return ""
	}
	parent, dirs := paths.Resolve(filepath.Dir(cfg)), paths.Resolve(flow.profileDirs)
	if parent != "" && parent == dirs {
		return filepath.Base(cfg)
	}
	return ""
}
