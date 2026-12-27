package rc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

// Timeouts mirror the Python RC's subprocess calls.
const (
	coreTimeout        = 90 * time.Second
	routeCoreTimeout   = 180 * time.Second
	profileJSONTimeout = 30 * time.Second
)

// AdapterModelCapabilities is the capability mask an adapter launch gives
// Claude Code: mid-conversation system messages and tool changes and
// per-turn effort are unavailable on adapter routes.
const AdapterModelCapabilities = "-mid_conv_system,-mid_conv_tool_change,-per_turn_effort"

// CoreCall describes one ccmorph-core child process invocation. A nil Env
// inherits the caller's environment; a non-nil Env is passed exactly as given
// (no variables are added or removed).
type CoreCall struct {
	Path    string
	Args    []string
	Env     map[string]string
	Timeout time.Duration
}

// CoreResult is the captured result of a CoreCall. A non-zero exit status is
// reported through ExitCode with a nil error, matching the Python port's
// returncode checks.
type CoreResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CoreExecutor runs one ccmorph-core invocation. Tests substitute a fake; nil
// selects RunCore.
type CoreExecutor func(CoreCall) (CoreResult, error)

// RunCore executes call with os/exec, feeding a nil Stdin from the null
// device and capturing stdout and stderr separately. A process that exits
// non-zero is a CoreResult with that status and a nil error; a timeout or an
// inability to start the process is an error.
func RunCore(call CoreCall) (CoreResult, error) {
	timeout := call.Timeout
	if timeout <= 0 {
		timeout = coreTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, call.Path, call.Args...)
	if call.Env != nil {
		keys := make([]string, 0, len(call.Env))
		for key := range call.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		env := make([]string, 0, len(keys))
		for _, key := range keys {
			env = append(env, key+"="+call.Env[key])
		}
		cmd.Env = env
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	result := CoreResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, fmt.Errorf("ccmorph-core %s: %w", strings.Join(call.Args, " "), ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, err
}

// RouteFlagKeys returns the route behaviour flags ccmorph carries into a
// session and forwards into nested launches, in the fixed order Python emits
// them into CCMORPH_EDGE_ROUTE_ENV.
func RouteFlagKeys() []string {
	return []string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL",
		"CLAUDE_CODE_MODEL_CAPABILITIES",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT",
	}
}

// ModelEnvKeys returns the model-pinning variables a route may set, in the
// fixed order Python's MODEL_ENV lists them: the four tier defaults followed
// by the small/fast and subagent overrides. It deliberately excludes the
// tier NAME/DESCRIPTION mapping keys from profile.MappingEnv.
func ModelEnvKeys() []string {
	out := make([]string, 0, len(modelid.TierWords)+2)
	for _, word := range modelid.TierWords {
		out = append(out, modelid.TierEnvKey(word))
	}
	return append(out, "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL")
}

// StripEnv returns the inherited variable names a session or an adapter
// child never receives: ccmorph's backend and credential keys (owned by
// profile.BackendEnv) plus the proxy variables (profile.ProxyEnv).
func StripEnv() []string {
	out := make([]string, 0, len(profile.BackendEnv)+len(profile.ProxyEnv))
	out = append(out, profile.BackendEnv...)
	out = append(out, profile.ProxyEnv...)
	return out
}

func stripEnvSet() map[string]bool {
	out := make(map[string]bool, len(profile.BackendEnv)+len(profile.ProxyEnv))
	for _, key := range profile.BackendEnv {
		out[key] = true
	}
	for _, key := range profile.ProxyEnv {
		out[key] = true
	}
	return out
}

func proxyEnvSet() map[string]bool {
	out := make(map[string]bool, len(profile.ProxyEnv))
	for _, key := range profile.ProxyEnv {
		out[key] = true
	}
	return out
}

func modelEnvSet() map[string]bool {
	keys := ModelEnvKeys()
	out := make(map[string]bool, len(keys))
	for _, key := range keys {
		out[key] = true
	}
	return out
}

// splitlines mirrors Python str.splitlines for the line endings ccmorph's
// child processes emit: it splits on \n, \r\n and lone \r, and returns no
// trailing empty element for a final newline.
func splitlines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if text == "" {
		return nil
	}
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n")
}

// ProfileEnv runs `ccmorph <cmd> <profile>` through ccmorph-core and parses
// its `KEY=VALUE` lines into an environment map. It matches Python's
// profile_env: non-zero exits become a DiagnosticError naming the command,
// profile and trimmed stderr, while malformed stdout lines are ignored.
func ProfileEnv(run CoreExecutor, corePath, profileName, cmd string) (map[string]string, error) {
	if run == nil {
		run = RunCore
	}
	timeout := coreTimeout
	if cmd == "_route_env" {
		timeout = routeCoreTimeout
	}
	result, err := run(CoreCall{
		Path:    corePath,
		Args:    []string{"ccmorph", cmd, profileName},
		Timeout: timeout,
	})
	if err != nil {
		return nil, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("ccmorph %s %s failed: %s", cmd, profileName, err),
		}
	}
	if result.ExitCode != 0 {
		return nil, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("ccmorph %s %s failed: %s", cmd, profileName, strings.TrimSpace(result.Stderr)),
		}
	}
	out := map[string]string{}
	for _, line := range splitlines(result.Stdout) {
		if key, value, ok := strings.Cut(line, "="); ok {
			out[key] = value
		}
	}
	return out, nil
}

// ResolveRoute asks the core for the route profile's route environment. It is
// Python's resolve_route, kept separate from ProfileEnv/`_env` so nested
// launches and account relays resolve the same route map.
func ResolveRoute(run CoreExecutor, corePath, profileName string) (map[string]string, error) {
	return ProfileEnv(run, corePath, profileName, "_route_env")
}

// AdapterEnv copies environ for an adapter child, dropping the inherited
// backend credentials and proxy variables while keeping ambient proxy
// exemptions such as NO_PROXY (which are not part of profile.ProxyEnv). This
// is Python's adapter_env: keep every key not in strip_env, plus the keys in
// PROXY_ENV (so HTTPS_PROXY et al. survive the reverse step), never adding
// credentials.
func AdapterEnv(environ map[string]string) map[string]string {
	strip := stripEnvSet()
	proxy := proxyEnvSet()
	out := make(map[string]string, len(environ))
	for key, value := range environ {
		if !strip[key] || proxy[key] {
			out[key] = value
		}
	}
	return out
}

// PluginDirs asks ccmorph-core for Claude Code's plugin directories, passing
// env exactly as given so the child runs with the caller's already-adapter
// environment and never receives backend credentials. Failure output mirrors
// Python's plugin_dirs: a non-zero exit or blank stdout is an error carrying
// trimmed stderr, or the exit status when stderr is empty.
func PluginDirs(run CoreExecutor, corePath string, env map[string]string) (string, error) {
	if run == nil {
		run = RunCore
	}
	result, err := run(CoreCall{
		Path:    corePath,
		Args:    []string{"cli", "_plugin_dirs"},
		Env:     env,
		Timeout: coreTimeout,
	})
	if err != nil {
		return "", &DiagnosticError{
			Program: ProgramLauncher,
			Message: "ccmorph-core cli _plugin_dirs failed: " + err.Error(),
		}
	}
	out := strings.TrimSpace(result.Stdout)
	if result.ExitCode != 0 || out == "" {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = strconv.Itoa(result.ExitCode)
		}
		return "", &DiagnosticError{
			Program: ProgramLauncher,
			Message: "ccmorph-core cli _plugin_dirs failed: " + detail,
		}
	}
	return out, nil
}

// SessionEnv assembles the environment for a Claude Code session on a route.
// It starts from base with every backend credential and proxy variable
// removed, overlays the route's behaviour flags (including empty and "0"
// values), forces the tether off, fills adapter capability/advisor/effort
// defaults only when the caller did not set them, replaces all model pins
// from routeEnv when routeModels is true, applies explicit tier overrides to
// the tier default keys, and records the effective route flags in
// CCMORPH_EDGE_ROUTE_ENV for nested launches.
func SessionEnv(base, routeEnv map[string]string, routeModels bool, tierOverrides map[string]string) map[string]string {
	strip := stripEnvSet()
	env := make(map[string]string, len(base)+len(routeEnv)+len(RouteFlagKeys())+1)
	for key, value := range base {
		if !strip[key] {
			env[key] = value
		}
	}
	for _, key := range RouteFlagKeys() {
		if value, ok := routeEnv[key]; ok {
			env[key] = value
		}
	}
	env["CLAUDE_CODE_TETHER_LIVE"] = "0"
	setDefault := func(key, value string) {
		if _, ok := env[key]; !ok {
			env[key] = value
		}
	}
	setDefault("CLAUDE_CODE_MODEL_CAPABILITIES", AdapterModelCapabilities)
	setDefault("CLAUDE_CODE_DISABLE_ADVISOR_TOOL", "1")
	setDefault("CLAUDE_CODE_ALWAYS_ENABLE_EFFORT", "1")

	modelKeys := modelEnvSet()
	if routeModels {
		for key := range modelKeys {
			delete(env, key)
		}
		for key, value := range routeEnv {
			if modelKeys[key] {
				env[key] = value
			}
		}
	}
	for alias, model := range tierOverrides {
		key := tierOverrideKey(alias)
		if modelKeys[key] && model != "" {
			env[key] = model
		}
	}

	var edge []string
	for _, key := range RouteFlagKeys() {
		if value, ok := env[key]; ok {
			edge = append(edge, key+"="+value)
		}
	}
	env["CCMORPH_EDGE_ROUTE_ENV"] = strings.Join(edge, "\n")
	return env
}

// NestedEdgeEnv reads the named route behaviour flags back out of a
// session's CCMORPH_EDGE_ROUTE_ENV value, returning their KEY=VALUE lines in
// the order encoded. It is the Go counterpart of the nested-launch parser in
// cli/run_env.go and ignores unknown keys and lines without "=".
func NestedEdgeEnv(edgeRouteEnv string, keys ...string) []string {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	var out []string
	for _, line := range strings.Split(edgeRouteEnv, "\n") {
		key, _, ok := strings.Cut(line, "=")
		if ok && wanted[key] {
			out = append(out, line)
		}
	}
	return out
}
