package rc

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	nestedAdvisor = "CLAUDE_CODE_DISABLE_ADVISOR_TOOL"
	nestedCaps    = "CLAUDE_CODE_MODEL_CAPABILITIES"
	nestedEdge    = "CCMORPH_EDGE_ROUTE_ENV"
	nestedProxy   = "http://127.0.0.1:47670"
	nestedClaude  = `#!/bin/sh
[ "$1" = --help ] && exit 0
{ printf "ARGS"; for a do printf " [%s]" "$a"; done; echo
  echo "DISABLE_ADVISOR=${CLAUDE_CODE_DISABLE_ADVISOR_TOOL-<unset>}"
  echo "MODEL_CAPS=${CLAUDE_CODE_MODEL_CAPABILITIES-<unset>}"
  echo "PROXY=${HTTPS_PROXY-<unset>}"
  echo "CA=${NODE_EXTRA_CA_CERTS-<unset>}"
  echo "TETHER=${CLAUDE_CODE_TETHER_LIVE-<unset>}"
  echo "EDGE=${CCMORPH_EDGE_ROUTE_ENV-<unset>}"
  echo "CUSTOM_HEADERS=${ANTHROPIC_CUSTOM_HEADERS-<unset>}"
} >> "$HOME/claude.log"
`
)

// The edge flags describe the route, not an explicitly selected profile (#1).
func TestNestedBridgeLaunch(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	install := t.TempDir()
	core := filepath.Join(install, "bin", "ccmorph")
	if err := os.MkdirAll(filepath.Join(install, "libexec"), 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(install, "ccmorph")
	ctx := nestedContext(t)
	build := exec.CommandContext(ctx, "go", "build", "-o", core, "./cmd/ccmorph")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build ccmorph: %v\n%s", err, out)
	}
	if err := os.Symlink(core, binary); err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(install, "lib")
	proxy, ca := nestedKeyStub(t, ctx, root)
	var gatewayEnv map[string]string
	if !t.Run("gateway-route-declares-neither-flag", func(t *testing.T) {
		_, _, base := nestedHome(t, library, proxy, ca)
		rc := nestedEnvSession(t, binary, base)
		var err error
		gatewayEnv, err = rc.ResolveRoute(ctx, "gateway")
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{nestedAdvisor, nestedCaps} {
			if _, ok := gatewayEnv[key]; ok {
				t.Errorf("gateway route declares %s; want it absent", key)
			}
		}
	}) {
		return
	}

	for _, tc := range []struct {
		name     string
		profile  string
		prompt   string
		routeEnv map[string]string
		prepare  func(*testing.T, string, map[string]string)
		want     map[string]string
	}{
		{name: "named-profile", profile: "demo", prompt: "Reply ok", want: map[string]string{
			"PROXY": "<unset>", "DISABLE_ADVISOR": "<unset>", "MODEL_CAPS": "<unset>",
			"CA": "<unset>", "TETHER": "<unset>", "EDGE": "<unset>",
		}},
		{name: "user-loopback-proxy", profile: "demo", prompt: "ok",
			prepare: func(_ *testing.T, _ string, env map[string]string) { delete(env, nestedEdge) },
			want:    map[string]string{"PROXY": nestedProxy}},
		{name: "profileless-advisor-enabled", prompt: "ok", routeEnv: map[string]string{nestedAdvisor: "0"},
			want: map[string]string{"DISABLE_ADVISOR": "0", "PROXY": nestedProxy}},
		{name: "no-loopback-proxy", profile: "demo", prompt: "ok",
			prepare: func(_ *testing.T, _ string, env map[string]string) { delete(env, "HTTPS_PROXY") },
			want:    map[string]string{"DISABLE_ADVISOR": "<unset>", "MODEL_CAPS": "<unset>"}},
		{name: "remote-proxy", profile: "demo", prompt: "ok",
			prepare: func(_ *testing.T, _ string, env map[string]string) {
				env["HTTPS_PROXY"] = "http://proxy.example.invalid:3128"
			},
			want: map[string]string{"DISABLE_ADVISOR": "<unset>"}},
		{name: "profile-with-own-endpoint", profile: "gw2", prompt: "ok", routeEnv: map[string]string{nestedAdvisor: "0"},
			prepare: func(t *testing.T, state string, env map[string]string) {
				nestedWrite(t, filepath.Join(state, "gw2.conf"), "type=apikey\nbase_url=https://other.example.invalid\napi_key=k\n", 0o600)
				env["CCMORPH_LIB_DIR"] = nestedAdapterLib(t, root, core, state)
			}, want: map[string]string{"DISABLE_ADVISOR": "1", "PROXY": "<unset>", "EDGE": "<unset>"}},
		{name: "native-url", profile: "gw2", prompt: "ok", prepare: nestedNativeProfile("https://api.anthropic.com", proxy, ca),
			want: map[string]string{"PROXY": "<unset>"}},
		{name: "native-url-trailing-slash", profile: "gw2", prompt: "ok", prepare: nestedNativeProfile("https://api.anthropic.com/", proxy, ca),
			want: map[string]string{"PROXY": "<unset>"}},
		{name: "profileless-inherits-route-flags", prompt: "ok",
			prepare: func(_ *testing.T, _ string, env map[string]string) {
				delete(env, nestedAdvisor)
				env[nestedEdge] = nestedAdvisor + "=1"
			}, want: map[string]string{"DISABLE_ADVISOR": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, state, base := nestedHome(t, library, proxy, ca)
			routeEnv := tc.routeEnv
			if routeEnv == nil {
				routeEnv = gatewayEnv
			}
			env := BuildSessionEnv(base, routeEnv, false, nil)
			maps.Copy(env, map[string]string{
				"HTTPS_PROXY": nestedProxy, "NO_PROXY": "localhost,127.0.0.1,::1", "NODE_EXTRA_CA_CERTS": "/edge/mitm-ca.pem",
			})
			if tc.prepare != nil {
				tc.prepare(t, state, env)
			}
			cmd := exec.CommandContext(ctx, core, "--internal", "launch", "-p", tc.prompt)
			if tc.profile != "" {
				cmd = exec.CommandContext(ctx, binary, "run", tc.profile, "--", "-p", tc.prompt)
			}
			cmd.Dir, cmd.Env = home, envMapToSlice(env)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("launch: %v\n%s", err, out)
			}
			log, err := os.ReadFile(filepath.Join(home, "claude.log"))
			if err != nil {
				t.Fatal(err)
			}
			observed := envMap(strings.Split(string(log), "\n"))
			for key, value := range tc.want {
				if observed[key] != value {
					t.Errorf("%s = %q; want %q\n%s", key, observed[key], value, log)
				}
			}
		})
	}
}

func nestedEnvSession(t *testing.T, binary string, base map[string]string) *EnvSession {
	t.Helper()
	rt, err := newRuntime(binary, nil, func(k string) string { return base[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := NewEnvSession(rt)
	session.BaseEnv = envMapToSlice(base)
	// ResolveRoute inherits the process environment by default. Run its
	// real core subprocess in the same test home as SessionEnv.
	session.Runner = func(ctx context.Context, core, argv0 string, args, env []string) (CoreResult, error) {
		if env == nil {
			env = session.BaseEnv
		}
		return defaultCoreRunner(ctx, core, argv0, args, env)
	}
	return session
}

func nestedContext(t *testing.T) context.Context {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		t.Cleanup(cancel)
		return ctx
	}
	return t.Context()
}

func nestedHome(t *testing.T, library, proxy, ca string) (string, string, map[string]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("TMPDIR", home)
	state := filepath.Join(home, ".config", "ccmorph")
	for _, dir := range []string{filepath.Join(state, "profiles"), filepath.Join(home, "bin"), filepath.Join(home, ".claude", "projects")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	nestedWrite(t, filepath.Join(home, "bin", "claude"), nestedClaude, 0o700)
	nestedWrite(t, filepath.Join(state, "demo.conf"), "type=sub\nemail=me@example.invalid\n", 0o600)
	nestedWrite(t, filepath.Join(state, "gateway.conf"), "type=apikey\nbase_url=https://gw.example.invalid/\napi_key=route-key\nadapter=true\n", 0o600)
	return home, state, map[string]string{
		"HOME": home, "ZDOTDIR": home, "XDG_CONFIG_HOME": filepath.Dir(state), "TMPDIR": home,
		"CCMORPH_STATE_DIR": state, "CCMORPH_LIB_DIR": library, "CCMORPH_MODELSDEV_OFFLINE": "1",
		"PATH": filepath.Join(home, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"LANG": "C.UTF-8", "LC_ALL": "C.UTF-8", "NO_COLOR": "1",
		"HTTP_PROXY": proxy, "http_proxy": proxy, "HTTPS_PROXY": proxy, "https_proxy": proxy,
		"SSL_CERT_FILE": ca, "NODE_EXTRA_CA_CERTS": ca,
	}
}

func nestedNativeProfile(url, proxy, ca string) func(*testing.T, string, map[string]string) {
	return func(t *testing.T, state string, env map[string]string) {
		t.Helper()
		nestedWrite(t, filepath.Join(state, "gw2.conf"), "type=apikey\nbase_url="+url+"\napi_key=k\n", 0o600)
		// The key probe must still reach the stub after launch strips the edge.
		env["ALL_PROXY"], env["SSL_CERT_FILE"] = proxy, ca
	}
}

func nestedKeyStub(t *testing.T, ctx context.Context, root string) (string, string) {
	t.Helper()
	// Reuse the TLS forward proxy that answered the Python suite's key checks.
	cmd := exec.CommandContext(ctx, "python3", "-I", "-u", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
from httpstub import StubServer
stub = StubServer()
try:
    print(json.dumps([stub.proxy_url, stub.ca_file]))
    sys.stdin.read()
finally:
    stub.stop()
`, filepath.Join(root, "tests"))
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
	})
	var info [2]string
	if err := json.NewDecoder(out).Decode(&info); err != nil {
		t.Fatalf("read key stub address and CA: %v", err)
	}
	return info[0], info[1]
}

func nestedAdapterLib(t *testing.T, root, core, state string) string {
	t.Helper()
	install := t.TempDir()
	libexec := filepath.Join(install, "libexec")
	if err := os.Mkdir(libexec, 0o700); err != nil {
		t.Fatal(err)
	}
	hold := filepath.Join(install, "adapter-lease")
	if err := syscall.Mkfifo(hold, 0o600); err != nil {
		t.Fatal(err)
	}
	quote := paths.ShellSingleQuote
	sock := daemonclient.DaemonSocketPath(state)
	// The Python fixture predates the long-path socket fallback. Pass the
	// production path so the fixture exercises the lease, not its naming.
	const daemonStub = `
import sys
sys.path.insert(0, sys.argv.pop(1))
import fake_daemon
sock = sys.argv.pop(1)
fake_daemon.daemon_socket_path = lambda _state: sock
raise SystemExit(fake_daemon.main())
`
	stub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --internal ]; then
  case "$2" in
    adapter) echo PORT=1; exec /bin/cat %s ;;
    daemon) shift 2; exec python3 -I -B -c %s %s %s "$0" %s "$@" ;;
  esac
fi
exec %s "$@"
`, quote(hold), quote(daemonStub), quote(filepath.Join(root, "tests")), quote(sock), quote(core), quote(core))
	if err := os.MkdirAll(filepath.Join(install, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	nestedWrite(t, filepath.Join(install, "bin", "ccmorph"), stub, 0o700)
	t.Cleanup(func() { _ = daemonclient.SendDaemonDrain(sock) })
	return filepath.Join(install, "lib")
}

func nestedWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}
