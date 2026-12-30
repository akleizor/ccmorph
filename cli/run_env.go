package cli

// Adapter lifecycle, usage-hook pricing and routing, core-path resolution,
// and session env file helpers: the adapter a gateway launch starts, joins
// and leaves go of, the usage hook a launch installs for its own usage rows
// with the price slice and stable core path it names, the edge markers and
// what a nested native launch inherits from them, claude as this launcher's
// child, and the 0600 env file it starts from. Moved verbatim from run.go
// (GH-1723); behavior unchanged.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

func (flow *sessionState) route(penv []string, port, key string, adapter bool) ([]string, bool) {
	return ops.LaunchEnv(penv, port, key, adapter, flow.routes.adapter.port, os.Getenv("CCMORPH_TASK"), os.Getenv("CCMORPH_ATTEMPT"), os.Getenv("CLAUDE_CODE_SESSION_ID")), true
}

// routeInspector checks profile route hooks and served-model listings.
type routeInspector struct{ env *runtimeEnv }

// usageHookFor is the Stop hook a launch installs to record its own usage. A
// subscription, long-lived token or provider profile never touches its network
// path: Claude Code records each response's usage in its transcript, and this
// hook reads the new lines. It is empty for every other profile type and for
// `usage_route=direct`, which is also how a launch removes a hook an earlier
// one installed. It only builds the command: the price refresh is the launch's
// (usagePricing plus refreshOwnedPrices), never a caller's side effect. The
// command is frozen into the profile's settings for the sessions that outlive
// this launch, so it names a core whose path outlives this build (stableCore,
// #287, #987). Where the machine holds no install to name, a profile that
// already carries a hook keeps that command verbatim — the fold re-lays the
// same line — and a profile that carries none gets no hook: a build outside
// the install never freezes its own location into a live profile. The next
// launch from an installed build writes the hook. The command is built by
// settingscompose's one builder, which also matches it, so the spelling and
// the recognition cannot drift (#638).
func (r routeInspector) usageHookFor(name, typ, usageRoute string) string {
	pricing := usagePricing(typ, usageRoute)
	if pricing == "" {
		return ""
	}
	core := stableCore(r.env.libexec)
	if core == "" {
		// No install on the machine and no core of its own to name: a build
		// outside the install never freezes its location into a live profile
		// (#987). A profile that already carries a hook keeps that command —
		// the fold re-lays the same line — and one that carries none gets
		// none. The next launch from an installed build writes the hook.
		return r.currentUsageHook(name)
	}
	return settingscompose.UsageHookCommand(core, name, pricing)
}

// currentUsageHook is the usage hook a profile's live settings already carry,
// verbatim, or "" when they carry none. Passing it back as this launch's hook
// leaves it exactly where it is: settingscompose drops the old entry and re-
// adds this command unchanged. A settings file that cannot be read or parsed
// carries no hook to keep.
func (r routeInspector) currentUsageHook(name string) string {
	b, err := paths.ReadRegularFile(filepath.Join(r.env.profileDirs, name, settingscompose.GeneratedFile))
	if err != nil {
		return ""
	}
	return settingscompose.LiveUsageHook(b)
}

// brewCellarRE is Homebrew's versioned install prefix, <prefix>/Cellar/ccmorph/
// <version>: where the running binary sits under brew. An upgrade moves it and
// a cleanup deletes it, so a path frozen under it at launch time is stale
// against the sessions that still run.
var brewCellarRE = regexp.MustCompile(`^(.+)/Cellar/ccmorph/[^/]+(/.*)?$`)

// coreBin returns the ccmorph binary beside a given libexec directory (<root>/bin/ccmorph).
func coreBin(libexec string) string {
	return filepath.Join(filepath.Dir(libexec), "bin", "ccmorph")
}

// installedCore is the ccmorph binary of this machine's install — the tree whose
// path outlives any one build. Candidates, first binary found wins: brew's
// stable <prefix>/opt/ccmorph keg (its formula layout, libexec/bin/ccmorph) found
// through $HOMEBREW_PREFIX, which brew's own shellenv exports in every shell
// of a brew machine — the prefix is deliberately never hardcoded, so an
// isolated test home answers for itself and not for some install elsewhere on
// the host, exactly as the suite isolates HOME and XDG_CONFIG_HOME. Then
// the config-dir bin/ccmorph, under paths.InstallerSpelling — not
// ProfileRoot, because CCMORPH_STATE_DIR moves profiles but never an install.
// "" when this machine holds no install at all.
func installedCore() string {
	if hp := os.Getenv("HOMEBREW_PREFIX"); hp != "" {
		core := filepath.Join(hp, "opt", "ccmorph", "libexec", "bin", "ccmorph")
		if paths.IsFile(core) {
			return core
		}
	}
	if core := paths.InstallerSpelling("bin/ccmorph"); core != "" && paths.IsFile(core) {
		return core
	}
	return ""
}

// stableCore is the ccmorph binary a usage hook names, under Homebrew the stable
// <prefix>/opt/ccmorph path brew re-points at every upgrade, so the hook
// survives `brew upgrade` and `brew cleanup` (#287); the opt path is taken
// only when a binary sits behind it, since a Cellar-shaped path without brew's
// link is not a brew install. Anywhere else the launch's own path counts only
// when it is the install's: a build outside it — a worktree, a scratch
// `go build` — must never freeze its own location into a live profile,
// because removing that build leaves every hook in the profile running a
// missing file (#987). Such a launch names the installed binary instead. ""
// means this machine holds no install for the hook to name, and the caller
// decides what that leaves (#987, usageHookFor).
func stableCore(libexec string) string {
	core := coreBin(libexec)
	if m := brewCellarRE.FindStringSubmatch(core); m != nil {
		stable := filepath.Clean(m[1] + "/opt/ccmorph" + m[2])
		if !paths.IsFile(stable) {
			return core
		}
		return stable
	}
	if r, err := filepath.EvalSymlinks(core); err == nil {
		if m := brewCellarRE.FindStringSubmatch(r); m != nil {
			stableCorePath := filepath.Clean(m[1] + "/opt/ccmorph" + m[2])
			if paths.IsFile(stableCorePath) {
				if paths.SameFile(stableCorePath, core) {
					return core
				}
				return stableCorePath
			}
		}
	}
	installed := installedCore()
	if installed != "" && paths.SameFile(installed, core) {
		return core // this launch runs from the install: its own path is the stable one
	}
	return installed
}

// usagePricing is the models.dev provider slice a launch's usage rows are priced
// against, or "" when the profile installs no usage hook at all.
func usagePricing(typ, usageRoute string) string {
	if usageRoute == "direct" {
		return ""
	}
	switch typ {
	case "sub", "token":
		return "anthropic"
	case "provider":
		return "any"
	}
	return ""
}

// loopbackHTTPSProxy: HTTPS_PROXY (or https_proxy) is http://127.0.0.1:<port>.
func loopbackHTTPSProxy() bool {
	_, ok := util.LoopbackProxyPort()
	return ok
}

// inEdge: this process runs inside a Remote Control bridge session, whose add-on
// sets CCMORPH_EDGE_ROUTE_ENV beside its loopback proxy. A loopback proxy alone may
// be the user's own, which a launch must keep.
func inEdge() bool {
	return os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "" && loopbackHTTPSProxy()
}

// nestedEdgeEnv returns the requested route environment entries for a native
// launch inside the Remote Control edge.
func nestedEdgeEnv(keys ...string) []string {
	if !loopbackHTTPSProxy() {
		return nil
	}
	var out []string
	for _, line := range strings.Split(os.Getenv("CCMORPH_EDGE_ROUTE_ENV"), "\n") {
		k, _, ok := strings.Cut(line, "=")
		if ok {
			for _, want := range keys {
				if k == want {
					out = append(out, line)
				}
			}
		}
	}
	return out
}

// adapterModel is the gateway id the adapter serves: the explicit or default
// model, a tier word resolved by resolveTier — the one spelling of that rule.
func (flow *sessionState) adapterModel(name string, penv []string, explicit, defaultModel string) (string, bool) {
	model := explicit
	if model == "" {
		model = defaultModel
	}
	resolved, ok := resolveTier(model,
		func(key string) (string, bool) { return wire.EnvGet(penv, key) },
		func(tier string) (string, bool) { return flow.env.profiles.tierAlias(name, tier) })
	if !ok {
		origin := profileGuard{env: flow.env}.modelOrigin(name)
		if explicit != "" {
			origin = "given with --model"
		}
		base, _ := wire.EnvGet(penv, "ANTHROPIC_BASE_URL")
		flow.env.err(ops.UnservedTier(name, modelid.TierWord(model), origin, ops.ServedSample(flow.env.conf(name), flow.routes.listed(base, authKey(penv)))))
		return "", false
	}
	return resolved, true
}

// validateFallbackModels checks every --fallback-model entry on a routed
// gateway or provider profile using the same tier resolution (resolveTier) and
// served-listing refusal (ops.ServedRefusal) that --model uses, while leaving
// the caller's --fallback-model flag untouched on claude's argv.
func (flow *sessionState) validateFallbackModels(name string, penv, fallbacks []string, base, key string) bool {
	cf, hasConf := flow.env.profiles.readQuiet(name)
	listing, hasListing := flow.routes.listing(base, key)
	var modelMap string
	if hasConf {
		modelMap = cf["model_map"]
	}
	for _, fb := range fallbacks {
		resolved, ok := resolveTier(fb,
			func(k string) (string, bool) { return wire.EnvGet(penv, k) },
			func(tier string) (string, bool) { return flow.env.profiles.tierAlias(name, tier) })
		if !ok {
			flow.env.err(ops.UnservedTier(name, modelid.TierWord(fb), "given with --fallback-model", ops.ServedSample(flow.env.conf(name), flow.routes.listed(base, key))))
			return false
		}
		if hasListing {
			if msg, refuse := ops.ServedRefusal(listing, resolved, modelMap, name); refuse {
				flow.env.err(msg)
				return false
			}
		}
	}
	return true
}

// daemonCore returns the ccmorph binary path used to auto-spawn a daemon if no
// supervised serve is listening. Under a Homebrew Cellar path, prefer the
// stable <prefix>/opt/ccmorph link when present so a long-lived session whose
// launch Cellar version was cleaned up after `brew upgrade` still finds the
// upgraded binary. Elsewhere keep libexec's sibling bin/ccmorph so isolated test
// builds never fall back to a host install.
func daemonCore(libexec string) string {
	core := coreBin(libexec)
	for _, candidate := range []string{core, func() string { r, _ := filepath.EvalSymlinks(core); return r }()} {
		if m := brewCellarRE.FindStringSubmatch(candidate); m != nil {
			stable := filepath.Clean(m[1] + "/opt/ccmorph" + m[2])
			if paths.IsExecutable(stable) {
				return stable
			}
		}
	}
	return core
}

func (flow *adapterSession) adapterStart(name, model string) bool {
	bin := daemonCore(flow.env.libexec)
	if !paths.IsExecutable(bin) {
		flow.env.err("profile '" + name + "' needs an adapter but " + bin + " is not executable")
		return false
	}
	ctx := flow.prepCtx()
	if flow.adapter.ticket != nil {
		// A guarded launch (issue #1285) gets its own adapter, tailed to this
		// process and registered nowhere: a shared listener serves its profile
		// without a guard, and two guarded launches of one profile cannot
		// share one allowance or one listener. The knobs travel to it in the
		// inherited environment, where its shim parses them.
		_, port, stop, ok := ops.GuardedAdapter(ctx, bin, name, model, logOrNull(flow.env.logPath), flow.adapter.ticket, os.Stderr)
		if !ok {
			return false
		}
		flow.mu.Lock()
		flow.adapter.port, flow.adapter.profile, flow.adapter.modelHint, flow.adapter.guardedStop = port, name, model, stop
		flow.mu.Unlock()
		return true
	}
	pid := flow.env.launcherPID
	if pid <= 0 {
		pid = os.Getpid()
	}
	lease, ok := daemonclient.AcquireDaemonLeaseContext(ctx, bin, Version, flow.env.dir, flow.env.profileDirs, name, model, daemonclient.RoleSession, pid, os.Stderr)
	if !ok {
		if ctx.Err() != nil {
			return false
		}
		if !lease.Refused {
			if why := flow.routeRefusal(name); why != "" {
				fmt.Fprintln(os.Stderr, "  "+why+".")
			}
			fmt.Fprintln(os.Stderr, "  Check the route: ccmorph doctor "+name)
		}
		if lease.Log != "" && paths.Exists(lease.Log) {
			fmt.Fprintln(os.Stderr, "  Log: "+lease.Log)
		}
		return false
	}
	flow.mu.Lock()
	flow.adapter.profile = name
	flow.adapter.modelHint = model
	if lease.Native {
		flow.adapter.port = ""
		flow.mu.Unlock()
		lease.Close()
		return true
	}
	flow.mu.Unlock()
	flow.replaceAdapter(lease).Close()
	return true
}

// replaceAdapter publishes the new endpoint and returns the displaced lease.
func (a *adapterSession) replaceAdapter(lease *daemonclient.DaemonLease) *daemonclient.DaemonLease {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.adapter.lease
	a.adapter.lease, a.adapter.port = lease, lease.Port
	return old
}

// adapterStop lets go of this launch's daemon lease (or private guarded adapter).
func (flow *adapterSession) adapterStop() {
	flow.mu.Lock()
	guarded := flow.adapter.guardedStop
	lease := flow.adapter.lease
	flow.adapter.guardedStop = nil
	flow.adapter.lease = nil
	flow.adapter.profile, flow.adapter.port, flow.adapter.modelHint = "", "", ""
	flow.mu.Unlock()
	if guarded != nil {
		guarded()
	}
	lease.Close()
}

// runClaude starts Claude Code through the core session helper and returns
// its exit status as a shell would report it.
func (flow *sessionState) runClaude(env, args []string) int {
	envFile, err := flow.writeSessionEnv(env)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ccmorph: "+err.Error())
		return 1
	}
	defer os.Remove(envFile) // the helper removes it on read; this is the backstop
	argv := append([]string{"--internal", "util", "claude-session", strings.Join(flow.env.env.tuning, " "), strings.Join(flow.env.env.profileEnv, " "),
		strings.Join(flow.env.env.launchEnv, " "), strings.Join(flow.env.env.backend, " "), envFile}, "--")
	argv = append(argv, args...)
	cmd := exec.Command(coreBin(flow.env.libexec), argv...)
	// The helper's own key names the run/ root the env file above already used; the
	// private view falls back there when TMPDIR cannot be written (#140). The helper
	// unsets it, so neither claude nor its children ever see it.
	cmd.Env = append(os.Environ(), "CCMORPH_NOTICE="+flow.run.notice, "_CCMORPH_RUN_DIR="+paths.RunDir(flow.env.dir))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	flow.mu.Lock()
	if flow.routes.adapter.ctx != nil && flow.routes.adapter.ctx.Err() != nil {
		flow.mu.Unlock()
		return 1
	}
	flow.run.forwarded = 0
	if err := cmd.Start(); err != nil {
		flow.mu.Unlock()
		fmt.Fprintln(os.Stderr, "ccmorph: "+err.Error())
		return 127
	}
	flow.run.ranClaude = true
	flow.run.child = cmd.Process
	flow.mu.Unlock()
	configDir, _ := wire.EnvGet(env, "CLAUDE_CONFIG_DIR")
	if recPath := flow.writeActiveSessionRecord(env, configDir, cmd.Process.Pid); recPath != "" {
		defer os.Remove(recPath)
	}
	err = cmd.Wait()
	flow.mu.Lock()
	flow.run.child = nil
	flow.mu.Unlock()
	flow.run.ended = readEndedSession(cmd.Process.Pid)
	// The child runs in this process's working directory (cmd.Dir is unset), so a
	// relative CLAUDE_CONFIG_DIR names the store transcriptStore resolves against it.
	flow.run.endedTranscript = readEndedTranscript(cmd.Process.Pid, flow.env.profileDirs, configDir)
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}

func (flow *sessionState) writeActiveSessionRecord(env []string, configDir string, claudePID int) string {
	relayID, ok := wire.EnvGet(env, "CCMORPH_RELAY_ID")
	if !ok || relayID == "" || flow.run.activeSession == nil {
		return ""
	}
	rec := *flow.run.activeSession
	rec.RelayID = relayID
	rec.RelayPID = flow.env.launcherPID
	if rec.RelayPID <= 0 {
		rec.RelayPID = os.Getpid()
	}
	rec.ClaudePID = claudePID
	rec.Version = flow.env.version
	rec.Binary = currentExecPath()
	rec.ConfigDir = configDir
	if rec.ConfigDir == "" {
		rec.ConfigDir = paths.ClaudeHome()
	}
	if cwd, cerr := os.Getwd(); cerr == nil {
		rec.CWD = cwd
	}
	if privateViewProfile(configDir) != "" {
		rec.Private = true
	}
	rec.StartedAt = currentTimestamp()
	return (&liveSessions{env: flow.env}).writeSessionRecord(rec)
}

// writeEnvFile writes the NUL-joined launch env to a fresh 0600 file in dir
// (dir "" is TMPDIR). A value can span lines (ANTHROPIC_CUSTOM_HEADERS).
func writeEnvFile(dir string, env []string) (string, error) {
	f, err := os.CreateTemp(dir, paths.SessionEnvPrefix)
	if err != nil {
		return "", err
	}
	for _, e := range env {
		if _, err = f.WriteString(e + "\x00"); err != nil {
			break
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// writeSessionEnv writes the launch env to a 0600 file in TMPDIR, or under the
// state dir's run/ (0700) when TMPDIR cannot be written: a launch must still
// start, and the env must still stay off the argument vector (#112).
func (flow *sessionState) writeSessionEnv(env []string) (string, error) {
	path, err := writeEnvFile("", env)
	if err == nil || flow.env.dir == "" {
		return path, err
	}
	run := paths.RunDir(flow.env.dir)
	if mkErr := os.MkdirAll(run, 0o700); mkErr != nil {
		return "", err
	}
	return writeEnvFile(run, env)
}

func (flow *sessionState) forwardedSig() int {
	flow.mu.Lock()
	defer flow.mu.Unlock()
	return flow.run.forwarded
}

// modelKnown returns 0 if the route serves the model, 1 if it does not, or 2 if
// it cannot tell.
func (r routeInspector) modelKnown(name, want string) int {
	if name == "" || want == "" {
		return 2
	}
	f, ok := r.env.profiles.readQuiet(name)
	if !ok || profile.Validate(name, f) != nil {
		return 2
	}
	if f["type"] == "provider" && bridge.BridgeDriverForIn(r.env.dir, f["provider"]).UsesDiscoveredCatalog {
		_, contextFields, err := ctxwindow.ReadConf(filepath.Join(r.env.dir, name+".conf"))
		if err != nil {
			return int(ops.ServedUnknown)
		}
		d := ctxwindow.ParseDiscovered(contextFields)
		if d.RouteKnown(contextFields, want) {
			return int(ops.ServedYes)
		}
		return int(ops.ProviderModelServed(want, d.Values, d.Misses))
	}
	return int(ops.ModelServed(want, f["type"], f["base_url"], f["model_map"], f["api_key"]))
}

// listingKnown is modelKnown for a read that promises discovery (`ccmorph
// context`): a key with no Base URL talks to api.anthropic.com, so it asks that
// listing — the one `ccmorph models` reads — instead of the launch check that
// calls every claude-* id served there. 0 served, 1 not served, 2 cannot tell.
func (r routeInspector) listingKnown(name, want string) int {
	f, ok := r.env.profiles.readQuiet(name)
	if ok && f["type"] == "apikey" && f["base_url"] == "" && profile.Validate(name, f) == nil {
		base, _ := gatewayd.NativeBase(f["base_url"])
		return int(ops.ModelServed(want, "apikey", base, "", f["api_key"]))
	}
	return r.modelKnown(name, want)
}
