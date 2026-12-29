package rc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/cli"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

func TestEnvStripEnvCachesPerSessionAndFiltersTokens(t *testing.T) {
	calls := 0
	var gotArgv0 string
	var gotArgs []string
	var gotReadonly string

	newSession := func() *EnvSession {
		return &EnvSession{
			CorePath: "/opt/ccmorph/libexec/ccmorph-core",
			BaseEnv:  []string{"HOME=/tmp/h", "CCMORPH_DOCTOR_READONLY=0"},
			Runner: func(_ context.Context, _ string, argv0 string, args []string, env []string) (CoreResult, error) {
				calls++
				gotArgv0 = argv0
				gotArgs = slices.Clone(args)
				for _, e := range env {
					if k, v, ok := strings.Cut(e, "="); ok && k == "CCMORPH_DOCTOR_READONLY" {
						gotReadonly = v
					}
				}
				return CoreResult{
					Stdout: "ANTHROPIC_API_KEY\nCLAUDE_CODE_OAUTH_TOKEN\nnot-an-ident\n123BAD\nANTHROPIC_BASE_URL\n",
				}, nil
			},
		}
	}

	s1 := newSession()
	keys1, err := s1.StripEnv(context.Background())
	if err != nil {
		t.Fatalf("StripEnv: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if gotArgv0 != "ccmorph" || !slices.Equal(gotArgs, []string{"_backend_env", ""}) {
		t.Fatalf("runner got argv0=%q args=%v", gotArgv0, gotArgs)
	}
	if gotReadonly != "1" {
		t.Fatalf("CCMORPH_DOCTOR_READONLY = %q, want 1", gotReadonly)
	}
	want := append([]string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL"}, ProxyEnvKeys()...)
	if !slices.Equal(keys1, want) {
		t.Fatalf("keys = %v, want %v", keys1, want)
	}

	// Second call on same session hits per-session cache; mutating returned slice does not corrupt cache.
	keys1[0] = "MUTATED"
	keys2, err := s1.StripEnv(context.Background())
	if err != nil {
		t.Fatalf("StripEnv cached: %v", err)
	}
	if calls != 1 {
		t.Fatalf("cached StripEnv re-invoked runner: calls=%d", calls)
	}
	if !slices.Equal(keys2, want) {
		t.Fatalf("cached keys corrupted: %v", keys2)
	}

	// A fresh EnvSession has no global cache and queries the runner independently.
	s2 := newSession()
	if _, err := s2.StripEnv(context.Background()); err != nil {
		t.Fatalf("s2 StripEnv: %v", err)
	}
	if calls != 2 {
		t.Fatalf("fresh session should not share cache: calls=%d", calls)
	}
}

func TestStripEnvBackendCommandHelper(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--" {
			home := os.Getenv("HOME")
			code := cli.Entry(os.Args[i+1:], os.Stderr)
			if got := os.Getenv("HOME"); got != home {
				t.Fatalf("_backend_env changed HOME from %q to %q", home, got)
			}
			os.Exit(code)
		}
	}
}

func TestStripEnvUsesReadOnlyBackendListWithProxies(t *testing.T) {
	home, install := t.TempDir(), t.TempDir()
	state := filepath.Join(home, ".config", "ccmorph")
	launcherWriteFile(t, filepath.Join(state, "local.sh"), "print \"PATH HOME ready\"\nexport HOME=/should-not-be-used\n", PrivateFileMode)
	if err := os.Mkdir(filepath.Join(install, "libexec"), PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	s := &EnvSession{
		CorePath: os.Args[0],
		BaseEnv: []string{
			"HOME=" + home,
			"CCMORPH_STATE_DIR=" + state,
			"CCMORPH_LIB_DIR=" + filepath.Join(install, "lib"),
		},
		Runner: func(ctx context.Context, corePath, argv0 string, args, env []string) (CoreResult, error) {
			return defaultCoreRunner(ctx, corePath, argv0, append([]string{"-test.run=^TestStripEnvBackendCommandHelper$", "--"}, args...), env)
		},
	}
	keys, err := s.StripEnv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := append(profile.BackendEnv(), "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy")
	if !slices.Equal(keys, want) {
		t.Fatalf("StripEnv = %v, want %v", keys, want)
	}
	env, err := s.SessionEnv(t.Context(), envMap(s.BaseEnv), nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := env["HOME"]; got != home {
		t.Fatalf("session HOME = %q, want %q", got, home)
	}
}

func TestEnvStripEnvErrors(t *testing.T) {
	cases := []struct {
		name string
		res  CoreResult
		err  error
	}{
		{"runner error", CoreResult{}, errors.New("boom")},
		{"non-zero exit", CoreResult{Stdout: "ANTHROPIC_API_KEY\n", Stderr: "bad", ExitCode: 1}, nil},
		{"empty valid names", CoreResult{Stdout: "invalid-name\n", ExitCode: 0}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &EnvSession{
				CorePath: "/core",
				Runner: func(context.Context, string, string, []string, []string) (CoreResult, error) {
					return tc.res, tc.err
				},
			}
			if _, err := s.StripEnv(context.Background()); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestEnvProfileEnvAndResolveRoute(t *testing.T) {
	var seenCmds []string
	s := &EnvSession{
		CorePath: "/core",
		Runner: func(_ context.Context, _ string, argv0 string, args []string, _ []string) (CoreResult, error) {
			if argv0 != "ccmorph" {
				t.Fatalf("argv0 = %q, want ccmorph", argv0)
			}
			seenCmds = append(seenCmds, strings.Join(args, " "))
			return CoreResult{
				Stdout: "ANTHROPIC_BASE_URL=http://127.0.0.1:9999\r\n" +
					"TOKEN=a=b=c\n" +
					"IGNORED_LINE_WITHOUT_EQ\n" +
					"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0\n",
			}, nil
		},
	}

	got, err := s.ResolveRoute(context.Background(), "gw")
	if err != nil {
		t.Fatalf("ResolveRoute: %v", err)
	}
	if !slices.Equal(seenCmds, []string{"_route_env gw"}) {
		t.Fatalf("seenCmds = %v", seenCmds)
	}
	if got["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:9999" ||
		got["TOKEN"] != "a=b=c" ||
		got["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" {
		t.Fatalf("unexpected route env: %#v", got)
	}
	if _, ok := got["IGNORED_LINE_WITHOUT_EQ"]; ok {
		t.Fatalf("line without '=' should be ignored: %#v", got)
	}

	if _, err := s.ProfileEnv(context.Background(), "gw", ""); err != nil {
		t.Fatalf("ProfileEnv default cmd: %v", err)
	}
	if seenCmds[1] != "_env gw" {
		t.Fatalf("default cmd = %q, want '_env gw'", seenCmds[1])
	}
}

func TestEnvAdapterEnvKeepsProxyStripsCredentials(t *testing.T) {
	rt := &Runtime{
		CorePath:  "/opt/ccmorph/libexec/ccmorph-core",
		StateRoot: func() string { return "/tmp/state" },
	}
	s := NewEnvSession(rt)
	if s.CorePath != rt.CorePath || s.StateRoot != "/tmp/state" {
		t.Fatalf("NewEnvSession = %+v", s)
	}
	s.Runner = func(context.Context, string, string, []string, []string) (CoreResult, error) {
		return CoreResult{Stdout: "ANTHROPIC_API_KEY\nCLAUDE_CODE_OAUTH_TOKEN\n"}, nil
	}
	base := map[string]string{
		"HOME":                    "/tmp/h",
		"ANTHROPIC_API_KEY":       "sk-secret",
		"CLAUDE_CODE_OAUTH_TOKEN": "oauth-secret",
		"HTTPS_PROXY":             "http://corp-proxy:3128",
		"http_proxy":              "http://corp-proxy:3128",
	}
	got, err := s.AdapterEnv(context.Background(), base)
	if err != nil {
		t.Fatalf("AdapterEnv: %v", err)
	}
	if _, leaked := got["ANTHROPIC_API_KEY"]; leaked {
		t.Fatalf("ANTHROPIC_API_KEY leaked")
	}
	if _, leaked := got["CLAUDE_CODE_OAUTH_TOKEN"]; leaked {
		t.Fatalf("CLAUDE_CODE_OAUTH_TOKEN leaked")
	}
	if got["HTTPS_PROXY"] != "http://corp-proxy:3128" || got["http_proxy"] != "http://corp-proxy:3128" {
		t.Fatalf("proxy keys lost: %#v", got)
	}
	if got["HOME"] != "/tmp/h" {
		t.Fatalf("HOME lost: %#v", got)
	}
}

func TestEnvSessionEnvNativeVsProviderAndNestedRouteFlags(t *testing.T) {
	s := &EnvSession{
		CorePath: "/core",
		Runner: func(context.Context, string, string, []string, []string) (CoreResult, error) {
			return CoreResult{Stdout: "ANTHROPIC_API_KEY\nCLAUDE_CODE_OAUTH_TOKEN\nANTHROPIC_BASE_URL\n"}, nil
		},
	}
	opusKey := modelid.TierEnvKey("opus")
	haikuKey := modelid.TierEnvKey("haiku")
	sonnetKey := modelid.TierEnvKey("sonnet")

	t.Run("native keeps caller model aliases, strips creds and proxy, exports effective route env", func(t *testing.T) {
		base := map[string]string{
			"HOME":                    "/tmp/h",
			"ANTHROPIC_API_KEY":       "sk-leaked",
			"CLAUDE_CODE_OAUTH_TOKEN": "oauth-leaked",
			"HTTPS_PROXY":             "http://old-proxy:8080",
			opusKey:                   "caller-opus",
		}
		routeEnv := map[string]string{
			"ANTHROPIC_API_KEY":              "route-secret-must-not-copy",
			"CLAUDE_CODE_MODEL_CAPABILITIES": "-custom_cap",
			opusKey:                          "route-opus",
		}
		env, err := s.SessionEnv(context.Background(), base, routeEnv, false, map[string]string{
			"haiku":   "explicit-haiku",
			"unknown": "ignored",
			"sonnet":  "",
		})
		if err != nil {
			t.Fatalf("SessionEnv: %v", err)
		}

		for _, forbidden := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "HTTPS_PROXY"} {
			if _, ok := env[forbidden]; ok {
				t.Fatalf("forbidden key %s leaked into session env", forbidden)
			}
		}
		if env[opusKey] != "caller-opus" {
			t.Fatalf("native session opus = %q, want caller-opus", env[opusKey])
		}
		if env[haikuKey] != "explicit-haiku" {
			t.Fatalf("explicit tier override haiku = %q, want explicit-haiku", env[haikuKey])
		}
		if _, ok := env[sonnetKey]; ok {
			t.Fatalf("empty override should not set sonnet")
		}
		if env["CLAUDE_CODE_TETHER_LIVE"] != "0" {
			t.Fatalf("tether = %q, want 0", env["CLAUDE_CODE_TETHER_LIVE"])
		}
		if env["CLAUDE_CODE_MODEL_CAPABILITIES"] != "-custom_cap" {
			t.Fatalf("caps = %q, want -custom_cap", env["CLAUDE_CODE_MODEL_CAPABILITIES"])
		}
		if env["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "1" || env["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] != "1" {
			t.Fatalf("route defaults missing: advisor=%q effort=%q",
				env["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"], env["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"])
		}
		wantEdge := strings.Join([]string{
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1",
			"CLAUDE_CODE_MODEL_CAPABILITIES=-custom_cap",
			"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1",
		}, "\n")
		if env["CCMORPH_EDGE_ROUTE_ENV"] != wantEdge {
			t.Fatalf("CCMORPH_EDGE_ROUTE_ENV =\n%s\nwant:\n%s", env["CCMORPH_EDGE_ROUTE_ENV"], wantEdge)
		}
	})

	t.Run("routeModels replaces caller model env and caller explicit empty route flag wins over default", func(t *testing.T) {
		base := map[string]string{
			opusKey:                          "stale-caller-opus",
			"CLAUDE_CODE_SUBAGENT_MODEL":     "stale-subagent",
			"CLAUDE_CODE_MODEL_CAPABILITIES": "", // present empty key wins over setdefault
		}
		routeEnv := map[string]string{
			haikuKey:                           "provider-haiku",
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
		}
		env, err := s.SessionEnv(context.Background(), base, routeEnv, true, map[string]string{"opus": "override-opus"})
		if err != nil {
			t.Fatalf("SessionEnv routeModels: %v", err)
		}

		if _, ok := env["CLAUDE_CODE_SUBAGENT_MODEL"]; ok {
			t.Fatalf("stale caller MODEL_ENV key was not cleared under routeModels=true")
		}
		if env[haikuKey] != "provider-haiku" {
			t.Fatalf("haiku = %q, want provider-haiku", env[haikuKey])
		}
		if env[opusKey] != "override-opus" {
			t.Fatalf("opus = %q, want override-opus", env[opusKey])
		}
		if v, ok := env["CLAUDE_CODE_MODEL_CAPABILITIES"]; !ok || v != "" {
			t.Fatalf("present empty capability mask should not be overwritten by default: ok=%v v=%q", ok, v)
		}
		if env["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" {
			t.Fatalf("route advisor flag = %q, want 0", env["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"])
		}
		wantEdge := strings.Join([]string{
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0",
			"CLAUDE_CODE_MODEL_CAPABILITIES=",
			"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1",
		}, "\n")
		if env["CCMORPH_EDGE_ROUTE_ENV"] != wantEdge {
			t.Fatalf("CCMORPH_EDGE_ROUTE_ENV =\n%s\nwant:\n%s", env["CCMORPH_EDGE_ROUTE_ENV"], wantEdge)
		}
	})
}

func TestPluginDirsQueriesCoreWithEnv(t *testing.T) {
	var gotArgs []string
	var gotEnv []string
	s := &EnvSession{
		CorePath: "/opt/ccmorph/libexec/ccmorph-core",
		Runner: func(_ context.Context, corePath, argv0 string, args []string, env []string) (CoreResult, error) {
			if corePath != "/opt/ccmorph/libexec/ccmorph-core" || argv0 != corePath {
				t.Fatalf("unexpected core invocation: path=%q argv0=%q", corePath, argv0)
			}
			gotArgs = args
			gotEnv = env
			return CoreResult{Stdout: "  /opt/ccmorph/plugins/a:/opt/ccmorph/plugins/b \n"}, nil
		},
	}

	dirs, err := s.PluginDirs(context.Background(), map[string]string{"CCMORPH_LIB_DIR": "/opt/ccmorph/lib"})
	if err != nil {
		t.Fatalf("PluginDirs: %v", err)
	}
	if dirs != "/opt/ccmorph/plugins/a:/opt/ccmorph/plugins/b" {
		t.Fatalf("dirs = %q", dirs)
	}
	if !slices.Equal(gotArgs, []string{"cli", "_plugin_dirs"}) {
		t.Fatalf("args = %v", gotArgs)
	}
	if !slices.Contains(gotEnv, "CCMORPH_LIB_DIR=/opt/ccmorph/lib") {
		t.Fatalf("env missing CCMORPH_LIB_DIR: %v", gotEnv)
	}

	// Empty output or non-zero exit must error.
	s.Runner = func(context.Context, string, string, []string, []string) (CoreResult, error) {
		return CoreResult{Stdout: "   \n", ExitCode: 0}, nil
	}
	if _, err := s.PluginDirs(context.Background(), nil); err == nil {
		t.Fatalf("expected error on empty plugin_dirs output")
	}
}
