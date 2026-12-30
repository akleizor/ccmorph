package rc

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/modelid"
)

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
	base := map[string]string{
		"HOME":                    "/tmp/h",
		"ANTHROPIC_API_KEY":       "sk-secret",
		"CLAUDE_CODE_OAUTH_TOKEN": "oauth-secret",
		"HTTPS_PROXY":             "http://corp-proxy:3128",
		"http_proxy":              "http://corp-proxy:3128",
	}
	got := BuildAdapterEnv(base)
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
		env := BuildSessionEnv(base, routeEnv, false, map[string]string{
			"haiku":   "explicit-haiku",
			"unknown": "ignored",
			"sonnet":  "",
		})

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
		env := BuildSessionEnv(base, routeEnv, true, map[string]string{"opus": "override-opus"})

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
