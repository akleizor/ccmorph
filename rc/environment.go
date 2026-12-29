package rc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

// ProxyEnvKeys returns the caller proxy environment keys stripped from RC
// sessions (whose only proxy is the edge proxy) while preserved for adapter
// launches.
func ProxyEnvKeys() []string {
	return []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy",
	}
}

// RouteEnvKeys returns the behavioral endpoint flags carried from a route
// profile into an RC session and exported via CCMORPH_EDGE_ROUTE_ENV so nested
// launches keep the session's effective endpoint flags.
func RouteEnvKeys() []string {
	return []string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL",
		"CLAUDE_CODE_MODEL_CAPABILITIES",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT",
	}
}

// AdapterModelCapabilities is the default model-capability mask applied to RC
// sessions routed through the adapter when neither the route profile nor the
// caller sets CLAUDE_CODE_MODEL_CAPABILITIES.
const AdapterModelCapabilities = "-mid_conv_system,-mid_conv_tool_change,-per_turn_effort"

// ModelEnvKeys returns the full model-routing environment variable list owned
// by RC sessions: each modelid tier env key plus ANTHROPIC_SMALL_FAST_MODEL
// and CLAUDE_CODE_SUBAGENT_MODEL.
func ModelEnvKeys() []string {
	words := modelid.TierWords()
	keys := make([]string, 0, len(words)+2)
	for _, tier := range words {
		keys = append(keys, modelid.TierEnvKey(tier))
	}
	keys = append(keys, "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL")
	return keys
}

func isModelEnvKey(key string) bool {
	if key == "ANTHROPIC_SMALL_FAST_MODEL" || key == "CLAUDE_CODE_SUBAGENT_MODEL" {
		return true
	}
	for _, tier := range modelid.TierWords() {
		if key == modelid.TierEnvKey(tier) {
			return true
		}
	}
	return false
}

func isRouteEnvKey(key string) bool {
	return slices.Contains(RouteEnvKeys(), key)
}

func isProxyEnvKey(key string) bool {
	return slices.Contains(ProxyEnvKeys(), key)
}

func isEnvIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

// CoreResult holds the captured output of one ccmorph-core invocation.
type CoreResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CoreRunner executes ccmorph-core (or a test double) with the given argv0,
// arguments, and environment. A non-zero exit code is returned in CoreResult
// with a nil error; execution failures (missing binary, timeout) return err.
type CoreRunner func(ctx context.Context, corePath, argv0 string, args []string, env []string) (CoreResult, error)

func defaultCoreRunner(ctx context.Context, corePath, argv0 string, args []string, env []string) (CoreResult, error) {
	cmd := exec.CommandContext(ctx, corePath, args...)
	if argv0 != "" {
		cmd.Args = append([]string{argv0}, args...)
	}
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return CoreResult{
				Stdout:   stdout.String(),
				Stderr:   stderr.String(),
				ExitCode: exitErr.ExitCode(),
			}, nil
		}
		return CoreResult{
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			ExitCode: -1,
		}, err
	}
	return CoreResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: 0,
	}, nil
}

type profileJSONEntry struct {
	doc map[string]any
	ok  bool
}

// EnvSession is the per-invocation environment and profile-tier state for RC.
// It owns scoped caches (strip-env keys, profile JSON snapshots, and route
// tier memos) with no package-level mutable globals.
type EnvSession struct {
	CorePath  string
	StateRoot string
	BaseEnv   []string
	Runner    CoreRunner
	Log       func(string)

	stripKeys      []string
	stripLoaded    bool
	profileJSON    map[string]profileJSONEntry
	routeTiers     map[string]map[string]string
	routeModelMaps map[string]map[string]string
	routeTypes     map[string]string
	unreadRoutes   map[string]bool
}

// NewEnvSession creates an EnvSession bound to rt's resolved CorePath and
// StateRoot. A nil Runtime produces an unconfigured session suitable for tests
// that inject CorePath/Runner directly.
func NewEnvSession(rt *Runtime) *EnvSession {
	s := &EnvSession{Runner: defaultCoreRunner}
	if rt != nil {
		s.CorePath = rt.CorePath
		if rt.StateRoot != nil {
			s.StateRoot = rt.StateRoot()
		}
	}
	return s
}

func (s *EnvSession) runner() CoreRunner {
	if s != nil && s.Runner != nil {
		return s.Runner
	}
	return defaultCoreRunner
}

func (s *EnvSession) baseEnvSlice() []string {
	if s != nil && s.BaseEnv != nil {
		return slices.Clone(s.BaseEnv)
	}
	return os.Environ()
}

func (s *EnvSession) logf(format string, args ...any) {
	if s != nil && s.Log != nil {
		s.Log(fmt.Sprintf(format, args...))
	}
}

func (s *EnvSession) runCore(ctx context.Context, timeout time.Duration, argv0 string, args []string, env []string) (CoreResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return s.runner()(ctx, s.CorePath, argv0, args, env)
}

// StripEnv returns ccmorph's backend/credential key list (read once per
// EnvSession from `ccmorph _backend_env` with CCMORPH_DOCTOR_READONLY=1 so
// profile/envkeys.go remains the sole owner) plus ProxyEnvKeys.
func (s *EnvSession) StripEnv(ctx context.Context) ([]string, error) {
	if s.stripLoaded {
		return slices.Clone(s.stripKeys), nil
	}
	env := setEnvSliceKey(s.baseEnvSlice(), "CCMORPH_DOCTOR_READONLY", "1")
	res, err := s.runCore(ctx, 90*time.Second, "ccmorph", []string{"_backend_env", ""}, env)
	if err != nil {
		return nil, fmt.Errorf("ccmorph _backend_env failed: %w", err)
	}
	var names []string
	for _, tok := range strings.Fields(res.Stdout) {
		if isEnvIdent(tok) {
			names = append(names, tok)
		}
	}
	if res.ExitCode != 0 || len(names) == 0 {
		return nil, fmt.Errorf("ccmorph _backend_env failed: %s", strings.TrimSpace(res.Stderr))
	}
	names = append(names, ProxyEnvKeys()...)
	s.stripKeys = names
	s.stripLoaded = true
	return slices.Clone(names), nil
}

// ProfileEnv invokes `ccmorph <cmd> <profile>` (defaulting cmd to "_env", with
// a 180s timeout for "_route_env" and 90s otherwise) and parses its KEY=VALUE
// output lines using Python splitlines semantics.
func (s *EnvSession) ProfileEnv(ctx context.Context, profileName, cmd string) (map[string]string, error) {
	if cmd == "" {
		cmd = "_env"
	}
	timeout := 90 * time.Second
	if cmd == "_route_env" {
		timeout = 180 * time.Second
	}
	res, err := s.runCore(ctx, timeout, "ccmorph", []string{cmd, profileName}, nil)
	if err != nil {
		return nil, fmt.Errorf("ccmorph %s %s failed: %w", cmd, profileName, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("ccmorph %s %s failed: %s", cmd, profileName, strings.TrimSpace(res.Stderr))
	}
	out := make(map[string]string)
	for _, line := range splitLines(res.Stdout) {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out, nil
}

// ResolveRoute resolves a route profile's live endpoint and credentials through
// `ccmorph _route_env <profile>`.
func (s *EnvSession) ResolveRoute(ctx context.Context, profileName string) (map[string]string, error) {
	return s.ProfileEnv(ctx, profileName, "_route_env")
}

// AdapterEnv filters base by removing backend/credential keys from StripEnv
// while preserving ProxyEnvKeys so the adapter dials through the caller's proxy.
func (s *EnvSession) AdapterEnv(ctx context.Context, base map[string]string) (map[string]string, error) {
	strip, err := s.StripEnv(ctx)
	if err != nil {
		return nil, err
	}
	return BuildAdapterEnv(base, strip), nil
}

// BuildAdapterEnv is the pure filter behind AdapterEnv: removes keys in
// stripKeys unless the key is in ProxyEnvKeys.
func BuildAdapterEnv(base map[string]string, stripKeys []string) map[string]string {
	stripSet := make(map[string]struct{}, len(stripKeys))
	for _, k := range stripKeys {
		stripSet[k] = struct{}{}
	}
	out := make(map[string]string, len(base))
	for k, v := range base {
		if _, stripped := stripSet[k]; !stripped || isProxyEnvKey(k) {
			out[k] = v
		}
	}
	return out
}

// PluginDirs queries `ccmorph-core cli _plugin_dirs` with env to obtain the
// session's plugin path, matching `ccmorph run`.
func (s *EnvSession) PluginDirs(ctx context.Context, env map[string]string) (string, error) {
	var envSlice []string
	if env != nil {
		envSlice = envMapToSlice(env)
	}
	res, err := s.runCore(ctx, 90*time.Second, s.CorePath, []string{"cli", "_plugin_dirs"}, envSlice)
	if err != nil {
		return "", fmt.Errorf("ccmorph-core cli _plugin_dirs failed: %w", err)
	}
	trimmed := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || trimmed == "" {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = fmt.Sprintf("%d", res.ExitCode)
		}
		return "", fmt.Errorf("ccmorph-core cli _plugin_dirs failed: %s", detail)
	}
	return trimmed, nil
}

// SessionEnv builds the RC session environment via StripEnv and BuildSessionEnv.
func (s *EnvSession) SessionEnv(ctx context.Context, base, routeEnv map[string]string, routeModels bool, tierOverrides map[string]string) (map[string]string, error) {
	strip, err := s.StripEnv(ctx)
	if err != nil {
		return nil, err
	}
	return BuildSessionEnv(base, strip, routeEnv, routeModels, tierOverrides), nil
}

// BuildSessionEnv assembles a session's environment:
//   - strips inherited backend/credential/proxy keys in stripKeys
//   - carries ROUTE_ENV behavioral flags from routeEnv
//   - disables live tether (CLAUDE_CODE_TETHER_LIVE=0) and sets adapter defaults
//     only when the key is absent (matching Python dict.setdefault)
//   - clears and applies routeEnv's MODEL_ENV keys only when routeModels is true
//   - applies explicit tierOverrides for valid modelid tier aliases
//   - exports the effective ROUTE_ENV entries in CCMORPH_EDGE_ROUTE_ENV so
//     nested launches under the loopback edge proxy inherit them.
func BuildSessionEnv(base map[string]string, stripKeys []string, routeEnv map[string]string, routeModels bool, tierOverrides map[string]string) map[string]string {
	stripSet := make(map[string]struct{}, len(stripKeys))
	for _, k := range stripKeys {
		stripSet[k] = struct{}{}
	}
	routeKeys := RouteEnvKeys()
	env := make(map[string]string, len(base)+len(routeKeys)+2)
	for k, v := range base {
		if _, stripped := stripSet[k]; !stripped {
			env[k] = v
		}
	}
	for _, k := range routeKeys {
		if v, ok := routeEnv[k]; ok {
			env[k] = v
		}
	}
	env["CLAUDE_CODE_TETHER_LIVE"] = "0"
	setDefaultEnv(env, "CLAUDE_CODE_MODEL_CAPABILITIES", AdapterModelCapabilities)
	setDefaultEnv(env, "CLAUDE_CODE_DISABLE_ADVISOR_TOOL", "1")
	setDefaultEnv(env, "CLAUDE_CODE_ALWAYS_ENABLE_EFFORT", "1")

	if routeModels {
		modelKeys := ModelEnvKeys()
		for _, k := range modelKeys {
			delete(env, k)
		}
		for _, k := range modelKeys {
			if v, ok := routeEnv[k]; ok {
				env[k] = v
			}
		}
	}
	for alias, model := range tierOverrides {
		if model == "" {
			continue
		}
		key := modelid.TierEnvKey(alias)
		if isModelEnvKey(key) {
			env[key] = model
		}
	}
	edgeLines := make([]string, 0, len(routeKeys))
	for _, k := range routeKeys {
		if v, ok := env[k]; ok {
			edgeLines = append(edgeLines, k+"="+v)
		}
	}
	env["CCMORPH_EDGE_ROUTE_ENV"] = strings.Join(edgeLines, "\n")
	return env
}

func setDefaultEnv(env map[string]string, key, value string) {
	if _, exists := env[key]; !exists {
		env[key] = value
	}
}

func setEnvSliceKey(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func envMapToSlice(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}
