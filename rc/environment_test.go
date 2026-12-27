package rc

import (
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

type fakeCore struct {
	calls   []CoreCall
	respond func(CoreCall) (CoreResult, error)
}

func (f *fakeCore) run(call CoreCall) (CoreResult, error) {
	f.calls = append(f.calls, call)
	if f.respond == nil {
		return CoreResult{}, nil
	}
	return f.respond(call)
}

func assertEqualMap(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got: %#v\nwant: %#v", label, got, want)
	}
}

func assertEqualSlice(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got: %#v\nwant: %#v", label, got, want)
	}
}

func TestEnvStripEnvCoversBackendAndProxy(t *testing.T) {
	got := StripEnv()
	want := make([]string, 0, len(profile.BackendEnv)+len(profile.ProxyEnv))
	want = append(want, profile.BackendEnv...)
	want = append(want, profile.ProxyEnv...)
	sort.Strings(got)
	sort.Strings(want)
	assertEqualSlice(t, "strip_env", got, want)

	seen := map[string]int{}
	for _, key := range StripEnv() {
		seen[key]++
		if seen[key] > 1 {
			t.Fatalf("strip_env repeats %q", key)
		}
	}
	for _, key := range append([]string{
		"CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_REFRESH_TOKEN",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL",
	}, profile.ProxyEnv...) {
		if seen[key] != 1 {
			t.Fatalf("strip_env is missing %q: %#v", key, got)
		}
	}
}

func TestEnvAdapterEnvKeepsProxyDropsCredentials(t *testing.T) {
	environ := map[string]string{
		"PATH":                    "/usr/bin",
		"HOME":                    "/home/tester",
		"ANTHROPIC_API_KEY":       "inherited-key",
		"ANTHROPIC_AUTH_TOKEN":    "inherited-auth",
		"ANTHROPIC_BASE_URL":      "https://inherited.example",
		"CLAUDE_CODE_OAUTH_TOKEN": "inherited-oauth",
		"CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR": "7",
		"HTTPS_PROXY":                  "http://bridge:1",
		"https_proxy":                  "http://bridge:1",
		"HTTP_PROXY":                   "http://bridge:2",
		"ALL_PROXY":                    "socks5://bridge:3",
		"NO_PROXY":                     "office.internal",
		"no_proxy":                     "localhost",
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
	}
	got := AdapterEnv(environ)
	want := map[string]string{
		"PATH":                         "/usr/bin",
		"HOME":                         "/home/tester",
		"HTTPS_PROXY":                  "http://bridge:1",
		"https_proxy":                  "http://bridge:1",
		"HTTP_PROXY":                   "http://bridge:2",
		"ALL_PROXY":                    "socks5://bridge:3",
		"NO_PROXY":                     "office.internal",
		"no_proxy":                     "localhost",
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
	}
	// ALL_PROXY is in profile.ProxyEnv and therefore kept by AdapterEnv; only
	// the credential/backend keys are dropped.
	assertEqualMap(t, "adapter_env", got, want)

	empty := AdapterEnv(map[string]string{"HTTPS_PROXY": "http://bridge:1", "ANTHROPIC_API_KEY": "k"})
	assertEqualMap(t, "adapter_env drops credentials only", empty, map[string]string{"HTTPS_PROXY": "http://bridge:1"})
	if got := AdapterEnv(nil); got == nil || len(got) != 0 {
		t.Fatalf("adapter_env(nil) = %#v, want empty non-nil map", got)
	}
	if environ["ANTHROPIC_API_KEY"] != "inherited-key" {
		t.Fatal("adapter_env mutated its input")
	}
}

func TestEnvProfileEnvAndResolveRoute(t *testing.T) {
	const corePath = "/opt/ccmorph/libexec/ccmorph-core"
	core := &fakeCore{respond: func(call CoreCall) (CoreResult, error) {
		switch call.Args[1] {
		case "_route_env":
			return CoreResult{Stdout: "ANTHROPIC_BASE_URL=https://gw\n" +
				"CCMORPH_ROUTE_HANDLE=provider|1|/t|/a\n" +
				"CLAUDE_CODE_MODEL_CAPABILITIES=mask=-x\n" +
				"BROKEN LINE\n" +
				"EMPTY=\n" +
				"QUERY=a=b\n" +
				"DUP=1\nDUP=2\n"}, nil
		default:
			return CoreResult{Stdout: "PATH=/bin\n"}, nil
		}
	}}

	env, err := ResolveRoute(core.run, corePath, "agy")
	if err != nil {
		t.Fatalf("ResolveRoute: %v", err)
	}
	assertEqualMap(t, "resolved route env", env, map[string]string{
		"ANTHROPIC_BASE_URL":             "https://gw",
		"CCMORPH_ROUTE_HANDLE":           "provider|1|/t|/a",
		"CLAUDE_CODE_MODEL_CAPABILITIES": "mask=-x",
		"EMPTY":                          "",
		"QUERY":                          "a=b",
		"DUP":                            "2",
	})
	if len(core.calls) != 1 {
		t.Fatalf("ResolveRoute made %d core calls, want 1", len(core.calls))
	}
	call := core.calls[0]
	if call.Path != corePath {
		t.Fatalf("core path = %q, want %q", call.Path, corePath)
	}
	assertEqualSlice(t, "ResolveRoute argv", call.Args, []string{"ccmorph", "_route_env", "agy"})
	if call.Timeout != routeCoreTimeout {
		t.Fatalf("_route_env timeout = %v, want %v", call.Timeout, routeCoreTimeout)
	}

	profileEnv, err := ProfileEnv(core.run, corePath, "gw", "_env")
	if err != nil {
		t.Fatalf("ProfileEnv: %v", err)
	}
	assertEqualMap(t, "profile _env", profileEnv, map[string]string{"PATH": "/bin"})
	if len(core.calls) != 2 {
		t.Fatalf("ProfileEnv made %d core calls total, want 2", len(core.calls))
	}
	call = core.calls[1]
	assertEqualSlice(t, "ProfileEnv argv", call.Args, []string{"ccmorph", "_env", "gw"})
	if call.Timeout != coreTimeout {
		t.Fatalf("_env timeout = %v, want %v", call.Timeout, coreTimeout)
	}

	failing := &fakeCore{respond: func(CoreCall) (CoreResult, error) {
		return CoreResult{ExitCode: 3, Stderr: "  no such profile\n"}, nil
	}}
	_, err = ProfileEnv(failing.run, corePath, "gw", "_route_env")
	if err == nil {
		t.Fatal("ProfileEnv succeeded on a non-zero exit")
	}
	var diag *DiagnosticError
	if !errors.As(err, &diag) {
		t.Fatalf("ProfileEnv error = %T, want *DiagnosticError", err)
	}
	if diag.Program != ProgramLauncher || diag.Message != "ccmorph _route_env gw failed: no such profile" {
		t.Fatalf("ProfileEnv error = %q, want launcher diagnostic with trimmed stderr", diag.Error())
	}

	execErr := &fakeCore{respond: func(CoreCall) (CoreResult, error) {
		return CoreResult{}, errors.New("exec: boom")
	}}
	_, err = ProfileEnv(execErr.run, corePath, "gw", "_env")
	if err == nil || !strings.Contains(err.Error(), "ccmorph _env gw failed: exec: boom") {
		t.Fatalf("ProfileEnv executor error = %v, want failure naming cmd/profile/error", err)
	}
}

func TestEnvSessionEnvStripsCredentialsAndAppliesRouteFlags(t *testing.T) {
	base := map[string]string{
		"PATH":                         "/usr/bin",
		"HOME":                         "/home/tester",
		"CCMORPH_PROFILE":              "route-a",
		"NO_PROXY":                     "localhost,127.0.0.1",
		"ANTHROPIC_API_KEY":            "inherited-api",
		"ANTHROPIC_AUTH_TOKEN":         "inherited-auth",
		"CLAUDE_CODE_OAUTH_TOKEN":      "inherited-oauth",
		"ANTHROPIC_BASE_URL":           "https://inherited.example",
		"ANTHROPIC_UNIX_SOCKET":        "/tmp/inherited.sock",
		"HTTPS_PROXY":                  "http://ambient-proxy:8080",
		"https_proxy":                  "http://ambient-proxy:8080",
		"CLAUDE_CODE_TETHER_LIVE":      "1",
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "inherited-opus",
	}
	routeEnv := map[string]string{
		"ANTHROPIC_BASE_URL":               "http://127.0.0.1:4321",
		"ANTHROPIC_API_KEY":                "route-key",
		"ANTHROPIC_AUTH_TOKEN":             "route-token",
		"CLAUDE_CODE_OAUTH_TOKEN":          "route-oauth",
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
		"CLAUDE_CODE_MODEL_CAPABILITIES":   "route-mask=-x",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "0",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":     "claude-opus-5-5[1m]",
		"ANTHROPIC_SMALL_FAST_MODEL":       "fast-model",
		"CLAUDE_CODE_SUBAGENT_MODEL":       "subagent-model",
	}
	wantEdge := strings.Join([]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0",
		"CLAUDE_CODE_MODEL_CAPABILITIES=route-mask=-x",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0",
	}, "\n")

	for _, routeModels := range []bool{false, true} {
		got := SessionEnv(base, routeEnv, routeModels, nil)
		for _, stripped := range append([]string{
			"ANTHROPIC_BASE_URL",
			"ANTHROPIC_UNIX_SOCKET",
			"CLAUDE_CODE_OAUTH_TOKEN",
			"HTTPS_PROXY",
			"https_proxy",
		}, profile.BackendEnv...) {
			if value, ok := got[stripped]; ok {
				t.Fatalf("routeModels=%v: stripped key %q leaked as %q", routeModels, stripped, value)
			}
		}
		if got["PATH"] != "/usr/bin" || got["HOME"] != "/home/tester" || got["CCMORPH_PROFILE"] != "route-a" {
			t.Fatalf("routeModels=%v: inherited non-secret env lost: %#v", routeModels, got)
		}
		if got["NO_PROXY"] != "localhost,127.0.0.1" {
			t.Fatalf("routeModels=%v: NO_PROXY exemption lost: %#v", routeModels, got["NO_PROXY"])
		}
		if got["CLAUDE_CODE_TETHER_LIVE"] != "0" {
			t.Fatalf("routeModels=%v: tether = %q, want 0", routeModels, got["CLAUDE_CODE_TETHER_LIVE"])
		}
		if got["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" ||
			got["CLAUDE_CODE_MODEL_CAPABILITIES"] != "route-mask=-x" ||
			got["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] != "0" {
			t.Fatalf("routeModels=%v: route flags not applied: %#v", routeModels, got)
		}
		if got["CCMORPH_EDGE_ROUTE_ENV"] != wantEdge {
			t.Fatalf("routeModels=%v: edge route env = %q, want %q", routeModels, got["CCMORPH_EDGE_ROUTE_ENV"], wantEdge)
		}
		if routeModels {
			if got["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "claude-opus-5-5[1m]" {
				t.Fatalf("routeModels=true: route opus model = %q, want marker preserved", got["ANTHROPIC_DEFAULT_OPUS_MODEL"])
			}
			if got["ANTHROPIC_SMALL_FAST_MODEL"] != "fast-model" || got["CLAUDE_CODE_SUBAGENT_MODEL"] != "subagent-model" {
				t.Fatalf("routeModels=true: route model env missing: %#v", got)
			}
		} else {
			if got["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "inherited-opus" {
				t.Fatalf("routeModels=false: inherited opus pin = %q, want inherited-opus", got["ANTHROPIC_DEFAULT_OPUS_MODEL"])
			}
			if _, ok := got["ANTHROPIC_SMALL_FAST_MODEL"]; ok {
				t.Fatal("routeModels=false: route small-fast model leaked")
			}
		}
	}

	if base["ANTHROPIC_API_KEY"] != "inherited-api" || routeEnv["ANTHROPIC_API_KEY"] != "route-key" {
		t.Fatal("session_env mutated its inputs")
	}
}

func TestEnvSessionBehaviorFlagDefaultsAndCallerWins(t *testing.T) {
	// With no caller and no route value, session_env fills the adapter defaults.
	defaults := SessionEnv(map[string]string{"PATH": "/bin"}, map[string]string{}, false, nil)
	if defaults["CLAUDE_CODE_MODEL_CAPABILITIES"] != AdapterModelCapabilities {
		t.Fatalf("default capabilities = %q, want %q", defaults["CLAUDE_CODE_MODEL_CAPABILITIES"], AdapterModelCapabilities)
	}
	if defaults["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "1" {
		t.Fatalf("default advisor = %q, want 1", defaults["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"])
	}
	if defaults["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] != "1" {
		t.Fatalf("default effort = %q, want 1", defaults["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"])
	}
	if defaults["CLAUDE_CODE_TETHER_LIVE"] != "0" {
		t.Fatalf("default tether = %q, want 0", defaults["CLAUDE_CODE_TETHER_LIVE"])
	}
	wantDefaultEdge := strings.Join([]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1",
		"CLAUDE_CODE_MODEL_CAPABILITIES=" + AdapterModelCapabilities,
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1",
	}, "\n")
	if defaults["CCMORPH_EDGE_ROUTE_ENV"] != wantDefaultEdge {
		t.Fatalf("default edge env = %q, want %q", defaults["CCMORPH_EDGE_ROUTE_ENV"], wantDefaultEdge)
	}

	// A value the caller set itself is never overruled by a default.
	caller := SessionEnv(map[string]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "1",
		"CLAUDE_CODE_MODEL_CAPABILITIES":   "x=-y",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "0",
	}, map[string]string{}, false, nil)
	if caller["CLAUDE_CODE_MODEL_CAPABILITIES"] != "x=-y" {
		t.Fatalf("caller capabilities = %q, want x=-y", caller["CLAUDE_CODE_MODEL_CAPABILITIES"])
	}
	if caller["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] != "0" {
		t.Fatalf("caller effort = %q, want 0", caller["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"])
	}
	wantCallerEdge := "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1\nCLAUDE_CODE_MODEL_CAPABILITIES=x=-y\nCLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0"
	if caller["CCMORPH_EDGE_ROUTE_ENV"] != wantCallerEdge {
		t.Fatalf("caller edge env = %q, want %q", caller["CCMORPH_EDGE_ROUTE_ENV"], wantCallerEdge)
	}

	// The route wins over the caller, including an explicit empty or "0" value.
	routeWins := SessionEnv(map[string]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "1",
		"CLAUDE_CODE_MODEL_CAPABILITIES":   "caller-mask=-x",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "1",
	}, map[string]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "",
		"CLAUDE_CODE_MODEL_CAPABILITIES":   "route-mask=-y",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "0",
	}, false, nil)
	if value, ok := routeWins["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"]; !ok || value != "" {
		t.Fatalf("empty route advisor = %q (present=%v), want present empty", value, ok)
	}
	if routeWins["CLAUDE_CODE_MODEL_CAPABILITIES"] != "route-mask=-y" {
		t.Fatalf("route mask = %q, want route-mask=-y", routeWins["CLAUDE_CODE_MODEL_CAPABILITIES"])
	}
	if routeWins["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] != "0" {
		t.Fatalf("route effort = %q, want 0", routeWins["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"])
	}
	wantRouteEdge := "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=\nCLAUDE_CODE_MODEL_CAPABILITIES=route-mask=-y\nCLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0"
	if routeWins["CCMORPH_EDGE_ROUTE_ENV"] != wantRouteEdge {
		t.Fatalf("route edge env = %q, want %q", routeWins["CCMORPH_EDGE_ROUTE_ENV"], wantRouteEdge)
	}

	// Only the caller's set keys supply defaults; a route key absent from both
	// still gets the adapter default in the edge record.
	partial := SessionEnv(map[string]string{
		"CLAUDE_CODE_MODEL_CAPABILITIES": "x=-y",
	}, map[string]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
	}, false, nil)
	if partial["CCMORPH_EDGE_ROUTE_ENV"] != "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0\nCLAUDE_CODE_MODEL_CAPABILITIES=x=-y\nCLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1" {
		t.Fatalf("partial edge env = %q", partial["CCMORPH_EDGE_ROUTE_ENV"])
	}
}

func TestEnvNestedLaunchReadsEdgeRouteEnv(t *testing.T) {
	senv := SessionEnv(map[string]string{"PATH": "/bin"}, map[string]string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
		"CLAUDE_CODE_MODEL_CAPABILITIES":   "nested-mask=-x",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT": "0",
	}, false, nil)
	edge := senv["CCMORPH_EDGE_ROUTE_ENV"]
	want := []string{
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0",
		"CLAUDE_CODE_MODEL_CAPABILITIES=nested-mask=-x",
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0",
	}
	assertEqualSlice(t, "nested edge env all keys", NestedEdgeEnv(edge, RouteFlagKeys()...), want)

	assertEqualSlice(t, "nested edge env subset", NestedEdgeEnv(edge, "CLAUDE_CODE_DISABLE_ADVISOR_TOOL"),
		[]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0"})

	withUnknown := edge + "\nCLAUDE_CODE_UNRELATED=1\n"
	assertEqualSlice(t, "nested edge env ignores unknown keys", NestedEdgeEnv(withUnknown, RouteFlagKeys()...), want)

	assertEqualSlice(t, "nested edge env omits unset requested keys",
		NestedEdgeEnv("CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0", RouteFlagKeys()...),
		[]string{"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0"})

	if got := NestedEdgeEnv("", RouteFlagKeys()...); len(got) != 0 {
		t.Fatalf("NestedEdgeEnv(empty) = %#v, want none", got)
	}
	if got := NestedEdgeEnv("MALFORMED LINE\nCLAUDE_CODE_DISABLE_ADVISOR_TOOL=1", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL"); !reflect.DeepEqual(got, []string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1"}) {
		t.Fatalf("NestedEdgeEnv skipped malformed line wrong: %#v", got)
	}
}

func TestEnvPluginDirs(t *testing.T) { testPluginDirs(t) }

// TestPluginDirs covers the acceptance edge case's shorter spelling too.
func TestPluginDirs(t *testing.T) { testPluginDirs(t) }

func testPluginDirs(t *testing.T) {
	const corePath = "/opt/ccmorph/libexec/ccmorph-core"
	env := map[string]string{
		"PATH":        "/usr/bin",
		"HOME":        "/home/tester",
		"HTTPS_PROXY": "http://ambient:8080",
	}
	core := &fakeCore{respond: func(CoreCall) (CoreResult, error) {
		return CoreResult{Stdout: "  /home/tester/.claude/plugins\n", Stderr: "warning\n"}, nil
	}}
	got, err := PluginDirs(core.run, corePath, env)
	if err != nil {
		t.Fatalf("PluginDirs: %v", err)
	}
	if got != "/home/tester/.claude/plugins" {
		t.Fatalf("PluginDirs = %q, want trimmed path", got)
	}
	if len(core.calls) != 1 {
		t.Fatalf("PluginDirs calls = %d, want 1", len(core.calls))
	}
	call := core.calls[0]
	if call.Path != corePath {
		t.Fatalf("plugin dirs core path = %q, want %q", call.Path, corePath)
	}
	assertEqualSlice(t, "plugin dirs argv", call.Args, []string{"cli", "_plugin_dirs"})
	assertEqualMap(t, "plugin dirs env passed unchanged", call.Env, env)
	if _, ok := call.Env["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("plugin_dirs augmented the child env with backend credentials")
	}
	if call.Timeout != coreTimeout {
		t.Fatalf("plugin dirs timeout = %v, want %v", call.Timeout, coreTimeout)
	}

	cases := []struct {
		name   string
		result CoreResult
		err    error
		want   string
	}{
		{
			name:   "stderr on failure",
			result: CoreResult{ExitCode: 2, Stderr: "  cannot read plugin dirs\n"},
			want:   "ccmorph-core cli _plugin_dirs failed: cannot read plugin dirs",
		},
		{
			name:   "exit status when stderr empty",
			result: CoreResult{ExitCode: 7},
			want:   "ccmorph-core cli _plugin_dirs failed: 7",
		},
		{
			name:   "blank stdout on success",
			result: CoreResult{ExitCode: 0, Stdout: " \n\t"},
			want:   "ccmorph-core cli _plugin_dirs failed: 0",
		},
		{
			name: "executor error",
			err:  errors.New("boom"),
			want: "ccmorph-core cli _plugin_dirs failed: boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeCore{respond: func(CoreCall) (CoreResult, error) {
				return tc.result, tc.err
			}}
			_, err := PluginDirs(run.run, corePath, env)
			if err == nil {
				t.Fatal("PluginDirs succeeded, want failure")
			}
			var diag *DiagnosticError
			if !errors.As(err, &diag) {
				t.Fatalf("PluginDirs error = %T, want *DiagnosticError", err)
			}
			if diag.Program != ProgramLauncher || diag.Message != tc.want {
				t.Fatalf("PluginDirs error = %q, want %q", diag.Error(), ProgramLauncher+": "+tc.want)
			}
		})
	}
}
