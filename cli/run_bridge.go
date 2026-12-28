package cli

// Shared bridge lifecycle and route guards: why a profile's bridge cannot start
// or cannot serve a session, starting and joining the bridge, a route's hold on
// it, and the launch's first question to a gateway. Moved verbatim from run.go
// (GH-1706); behavior unchanged.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
)

// providerStartRefusal is why a profile's bridge cannot start at all, in the
// words its own launch would say; "" when the prerequisites are there. hop asks
// before it ends the session it runs in (#286).
func (flow *sessionRunner) providerStartRefusal(name string) string {
	if flow.l.adapter.ticket != nil && !flow.l.adapter.ticket.Metered() {
		// The bridge is shared by every session of the profile and is not
		// guarded by this launch's knobs; joining it would silently drop the
		// opt-in, so a guarded launch refuses instead (#1285).
		return "a guarded launch (CCMORPH_REMAINING_BUDGET_MICRO_USD) cannot run on a shared provider bridge: the bridge is not guarded; start this session without the budget knobs"
	}
	return bridgeRefusal(flow.l.dir, name)
}

func validateMeteredSettings(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("empty settings value")
	}
	var data []byte
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		var err error
		data, err = os.ReadFile(raw)
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", raw, err)
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil || doc == nil {
		return errors.New("settings must be a valid JSON object")
	}
	for _, key := range []string{"apiKeyHelper", "awsAuthRefresh", "awsCredentialExport"} {
		if _, exists := doc[key]; exists {
			return fmt.Errorf("settings key %q is not allowed on a metered session", key)
		}
	}
	rawEnv, hasEnv := doc["env"]
	if !hasEnv || rawEnv == nil {
		return nil
	}
	envMap, ok := rawEnv.(map[string]any)
	if !ok {
		return errors.New("settings env must be a JSON object")
	}
	for k := range envMap {
		if meteredSettingsForbidsEnv(k) {
			return fmt.Errorf("settings env key %q cannot override a metered session route", k)
		}
	}
	return nil
}

func meteredSettingsForbidsEnv(k string) bool {
	upper := strings.ToUpper(k)
	if strings.HasPrefix(upper, "CCMORPH_") || strings.HasPrefix(upper, "_CCMORPH_") {
		return true
	}
	switch upper {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS":
		return true
	}
	return slices.Contains(profile.BackendEnv, k) ||
		slices.Contains(profile.BackendEnv, upper) ||
		slices.Contains(profile.SessionProxyEnv, k) ||
		slices.Contains(profile.TicketBudgetEnv, k)
}

func bridgeRefusal(dir, name string) string {
	return bridge.BridgeRefusal(dir, name)
}

// acquireBridge starts or joins the profile's shared bridge and holds this
// caller's use of it until the returned bridge is released. It reads no
// launcher state, so the agent proxy's goroutines may call it; the bridge's own
// notices go to errw.
func acquireBridge(dir, libexec, logPath, name string, errw io.Writer) (*bridge.SharedBridge, error) {
	bin, why := bridge.BridgeDriverForConf(filepath.Join(dir, name+".conf")).CheckPrereq(dir, name)
	if why != "" {
		return nil, errors.New(why)
	}
	root := filepath.Join(dir, "auth")
	auth := filepath.Join(root, name)
	start := func() (pid, port, key, tmp string, ok bool) {
		cmd := exec.Command(filepath.Join(libexec, "ccmorph-core"), "util", "bridge-start", name, bin, auth, logPath)
		cmd.Stderr = errw
		out, err := cmd.Output()
		if err != nil {
			return "", "", "", "", false
		}
		for _, line := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(line, "=")
			switch k {
			case "PID":
				pid = v
			case "PORT":
				port = v
			case "KEY":
				key = v
			case "TMPDIR":
				tmp = v
			}
		}
		return pid, port, key, tmp, true
	}
	b, ok, err := bridge.AcquireBridge(root, name, start)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, bridge.ErrBridgeNotStarted
	}
	return b, nil
}

// providerStart starts or joins the profile's shared bridge, recording the
// handle every session of the profile shares. A route env joins it too, and a
// holder process keeps the route's use of it until the route retires (#300).
func (flow *sessionRunner) providerStart(name string) bool {
	if why := flow.providerStartRefusal(name); why != "" {
		flow.l.err(why)
		return false
	}
	flow.l.logInit()
	b, err := acquireBridge(flow.l.dir, flow.l.libexec, flow.logOrNull(), name, os.Stderr)
	if err != nil && !errors.Is(err, bridge.ErrBridgeNotStarted) {
		flow.l.err(err.Error())
	}
	if err != nil {
		return false
	}
	flow.l.provider.bridge = b
	flow.l.provider.pid, flow.l.provider.port, flow.l.provider.key, flow.l.provider.td = b.PID, b.Port, b.Key, b.TmpDir
	flow.l.provider.auth, flow.l.provider.active = filepath.Join(flow.l.dir, "auth", name), name
	return true
}

// stopForeignBridge is the zsh driver's EXIT teardown, once per pass: a pass
// keeps the bridge only for the provider it is about to run, so a hop from a
// provider to any other profile starts its session with the bridge gone.
func (flow *sessionRunner) stopForeignBridge(name string, isProvider bool) {
	if !isProvider || flow.l.provider.active != name {
		flow.providerStop()
	}
}

// routeHold spawns the holder that owns a route's use of the shared bridge it
// runs on: a `util route-hold` process holding the users lock until the route
// retires it. The route env process exits with its env, so without a holder
// nothing owns the route's use — the last session out, or a sibling route's
// retirement, would stop the bridge under a live route (#300). Ok is false
// when the hold never lands: the route must then refuse, not run unprotected.
func (flow *sessionRunner) routeHold(root, name string) (string, bool) {
	users := bridge.BridgeFiles(root, name)[2]
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", false
	}
	defer pr.Close()
	cmd := exec.Command(filepath.Join(flow.l.libexec, "ccmorph-core"), "util", "route-hold", users)
	if hp := bridge.BridgeHoldersPath(flow.l.provider.td); hp != "" {
		cmd.Env = append(os.Environ(), "CCMORPH_BRIDGE_HOLDERS="+hp)
	}
	// The holder outlives this process by design, so it keeps none of the
	// caller's streams: a caller capturing _route_env's output (Remote Control,
	// probe) reads until every writer is gone, and an inherited stderr would
	// hold that read open past the env's exit — until a retirement registered
	// only once the read returns (#300). Its one word is the readiness byte on
	// its own pipe; its stdin and stderr are /dev/null.
	cmd.Stdout = pw
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlive the env process and its terminal
	if err := cmd.Start(); err != nil {
		pw.Close()
		return "", false
	}
	go cmd.Wait() // reap it; a holder this process leaves behind reparents to launchd
	pw.Close()
	one := make([]byte, 1)
	pr.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(pr, one); err != nil || one[0] != '1' {
		cmd.Process.Kill()
		return "", false
	}
	return strconv.Itoa(cmd.Process.Pid), true
}

func (flow *sessionRunner) providerStop() {
	if flow.l.provider.bridge != nil {
		flow.l.provider.bridge.Release(flow.l.provider.auth)
		flow.l.provider.bridge = nil
	} else if flow.l.provider.pid+flow.l.provider.td+flow.l.provider.auth != "" {
		// No SharedBridge: the handle came from a route (_route_stop). Retire
		// it — ending the route's hold first — without stopping a bridge a
		// session of the profile still uses (#300).
		bridge.RetireRoute(flow.l.provider.auth, flow.l.provider.pid, flow.l.provider.td, flow.l.provider.holder)
	}
	flow.l.provider.pid, flow.l.provider.active, flow.l.provider.port, flow.l.provider.key, flow.l.provider.td, flow.l.provider.auth, flow.l.provider.holder = "", "", "", "", "", "", ""
}

func (flow *sessionRunner) logOrNull() string {
	if flow.l.logPath == "" {
		return "/dev/null"
	}
	return flow.l.logPath
}

// routeRefusal is a definite reason the profile's endpoint cannot serve a
// session, in doctor's words; "" when the route answered or has nothing to
// probe. Only sure causes refuse — nothing answered, or the key was rejected —
// because a hop must not strand a session over a guess (#286).
func (flow *sessionRunner) routeRefusal(name string) string {
	typ, env, err := util.ProfileEnv(flow.l.dir, flow.l.profileDirs, name, func(string) {})
	if err != nil || typ != "apikey" {
		return ""
	}
	base, _ := envGet(env, "ANTHROPIC_BASE_URL")
	if util.NativeBase(base) {
		// A native endpoint's launch now asks Anthropic whether the key works
		// before a session opens (#255), so the hop asks the same question, with
		// the same header, before it ends one (#286). Only a rejection refuses:
		// silence keeps out of the way, exactly as at launch.
		base, _ = nativeBase(base)
		if _, code := ops.ProbeListing(base, authKey(env), "anthropic-version: 2023-06-01"); probeVerdict(code) == probeRejected {
			return "Anthropic rejected the API key (HTTP " + code + ")"
		}
		return ""
	}
	_, code, why := ops.ProbeListingWhy(base, authKey(env))
	switch probeVerdict(code) {
	case probeSilent:
		if why != "" {
			return "could not reach '" + profile.RedactURL(base) + "' — " + why
		}
		return "the endpoint " + profile.RedactURL(base) + " did not answer"
	case probeRejected:
		return "the endpoint rejected the API key (HTTP " + code + ")"
	}
	return ""
}

// reachGateway is the launch's first question to a gateway (#260): the
// profile's base_url and api_key — the route profile.Env builds, since an
// env.* line may not override either (profile.BackendEnv) — asked with
// doctor's bounds, through the profile's env.CCMORPH_UPSTREAM_PROXY (via)
// when it names one, the route the session's own requests take; one connect
// timeout inside the bounds is dialed again before the question ends (#1021).
// A progress line follows one second of waiting. why is the cause, said here in the sentence models and doctor use,
// "" when the gateway answered or failed in a way the four causes do not name;
// down is true when nothing answered within the bound: then the route check is
// named too, and the caller ends the launch, because every later wait (the
// picker's, the adapter's) would sit on the same silence.
func (flow *sessionRunner) reachGateway(name, base, key, via string) (why string, down bool) {
	if base == "" || key == "" {
		return "", false
	}
	// A key Claude Code was told to refuse stops the launch before any
	// request (#236): keyApproval says so, and the probe must not ask first.
	if store.KeyResponse(filepath.Join(flow.l.profileDirs, name), key) == store.KeyRefused {
		return "", false
	}
	onProgress, clear := gatewayProgress(name)
	r := reachListing(base, key, via, flow.gatewayStrip(), onProgress)
	clear()
	if r.Why == "" {
		return "", false
	}
	flow.l.err(listingFailureWhy(name, profile.RedactURL(base), 0, r.Why))
	if r.Waited {
		fmt.Fprintf(os.Stderr, "  Check the route: ccmorph doctor %s\n", name)
	}
	return r.Why, r.Waited
}
