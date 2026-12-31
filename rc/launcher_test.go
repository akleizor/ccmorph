package rc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
)

func TestNativeLauncherCommands(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", state)
	bridge := agentproxy.BridgeDir(state)
	path, err := SessionInferencePath(bridge, "cse_native")
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteInference("route", path); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		code int
		msg  string
	}{
		{"help", []string{"--help"}, 0, "usage:"},
		{"unswitch", []string{"--unswitch", "cse_native"}, 0, "follows every host"},
		{"unsafe-session", []string{"--unswitch", "../inference"}, 1, "not a session id"},
		{"account-chain", []string{"other,account", "--switch", "--as", "acct"}, 1, "cannot be combined"},
		{"named-account-chain", []string{"other,acct", "--switch", "--as", "acct"}, 1, "cannot be combined"},
		{"empty-component", []string{"other,,route", "--switch", "--as", "acct"}, 1, "invalid inference profile list"},
		{"missing-shared-edge", []string{"other", "--switch", "--as", "acct"}, 1, "exactly one live shared edge, found 0"},
		{"rehand-not-held", []string{"acct", "--switch", "--rehand", "--as", "acct"}, RehandNotHeld, "nothing to hand over"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			if code := Main(tc.args, "", &output, &output); code != tc.code || !strings.Contains(output.String(), tc.msg) {
				t.Fatalf("exit %d, output %q; want %d and %q", code, output.String(), tc.code, tc.msg)
			}
		})
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unswitched session still accessible: %v", err)
	}
	if word := ReadInference(agentproxy.InferencePath(bridge)); word != "" {
		t.Fatalf("refused switch wrote %q", word)
	}
}

const launcherEndpointKey = "test-key-native-rc"

func launcherTestSession(t *testing.T) *launcherSession {
	t.Helper()
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	rt, err := nativeRuntime("", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	env := NewEnvSession(rt)
	bridge := agentproxy.BridgeDir(rt.StateRoot())
	if err := os.MkdirAll(bridge, PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	return &launcherSession{rt: rt, env: env, bridge: bridge}
}

func launcherWriteFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func launcherTestListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return l
}

func TestNativeEdgePublishesAndTakesSwitch(t *testing.T) {
	s := launcherTestSession(t)
	upstream := launcherTestListener(t)
	t.Setenv("CCMORPH_NATIVE_TEST_BIN", s.rt.CorePath)
	s.rt.CorePath = writeAdapterTestCore(t, `exec "$CCMORPH_NATIVE_TEST_BIN" -test.run '^TestNativeRCChild$' -- "$@"`)
	for _, name := range []string{"shared", "next"} {
		launcherWriteFile(t, filepath.Join(s.rt.StateRoot(), name+".conf"), "type=provider\nprovider=agy\n", PrivateFileMode)
	}
	s.env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		switch args[0] {
		case "_route_env":
			return CoreResult{Stdout: "ANTHROPIC_API_KEY=" + launcherEndpointKey + "\nANTHROPIC_BASE_URL=http://" + upstream.Addr().String() + "\nANTHROPIC_DEFAULT_SONNET_MODEL=test-sonnet\n"}, nil
		case "cli":
			if len(args) == 4 && args[1] == "get" {
				return CoreResult{Stdout: `{"tiers":{"sonnet":"test-sonnet"}}`}, nil
			}
		}
		return CoreResult{}, fmt.Errorf("unhandled core call: %q", args)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	// EnvSession owns caches per invocation; the two real commands are separate.
	switcher := *s
	switchEnv := *s.env
	switcher.env = &switchEnv
	go func() { done <- s.serveEdge(ctx, LauncherArgs{Route: "shared", RouteModels: true}, nil, 0) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("edge exit: %v", err)
		}
	})
	watch, stop := context.WithTimeout(t.Context(), edgeReadyTimeout)
	defer stop()
	var edge EdgeRecord
	if err := pollUntil(watch, nil, func() (bool, error) {
		var ok bool
		edge, ok = servingEdge(s.rt.EdgesRoot(), "shared")
		return ok, nil
	}); err != nil {
		t.Fatal(err)
	}
	if edge.PID.Value != os.Getpid() || edge.Tiers.Value["sonnet"] != "test-sonnet" || edge.RouteEnv.Value["ANTHROPIC_API_KEY"] != "" {
		t.Fatalf("wrong public edge record: %+v", edge)
	}
	if err := edgeDown(watch, edge.Port.Value, edge.Upstream.Value); err != nil {
		t.Fatal(err)
	}
	if _, err := switcher.switchRoute(watch, LauncherArgs{Route: "next", Switch: true, Session: "cse_native"}, "acct"); err != nil {
		t.Fatal(err)
	}
	word, err := SessionInferencePath(s.bridge, "cse_native")
	if err != nil {
		t.Fatal(err)
	}
	up, err := ReadStateRecord[UpRecord](filepath.Join(s.bridge, "up-next.json"))
	if err != nil || up.Hand.Value == "" || ReadInference(word) != "next" {
		t.Fatalf("switch not committed: %+v, %v", up, err)
	}
	for _, glob := range []string{agentproxy.RouteKeyTempPattern(os.Getpid(), "*"), agentproxy.ProxyReadyTempPattern(os.Getpid(), "*"), agentproxy.SwitchPath("", "*"), "taken.*"} {
		if files, err := filepath.Glob(filepath.Join(s.bridge, glob)); err != nil || len(files) != 0 {
			t.Errorf("%s left files: %v (%v)", glob, files, err)
		}
	}
	_ = upstream.Close()
	if err := edgeDown(watch, edge.Port.Value, edge.Upstream.Value); err == nil || !strings.Contains(err.Error(), "upstream") {
		t.Fatalf("upstream failure: %v", err)
	}
}

func TestNativeHandoffFailureRemovesKey(t *testing.T) {
	s := launcherTestSession(t)
	name := agentproxy.SwitchPath(s.bridge, "next")
	for _, tc := range []struct {
		name    string
		want    error
		makeCtx func(context.Context) (context.Context, context.CancelFunc)
		stop    func(context.CancelFunc)
	}{
		{"cancelled", context.Canceled, func(ctx context.Context) (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }, func(cancel context.CancelFunc) { cancel() }},
		{"timed-out", context.DeadlineExceeded, func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 300*time.Millisecond)
		}, func(context.CancelFunc) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.makeCtx(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- s.deliverHandoff(ctx, "next", HandoffRecord{Key: Some(launcherEndpointKey), ID: Some("test")})
			}()
			watch, stop := context.WithTimeout(t.Context(), handoffTimeout)
			defer stop()
			var info os.FileInfo
			err := pollUntil(watch, nil, func() (bool, error) {
				var err error
				info, err = os.Stat(name)
				if errors.Is(err, os.ErrNotExist) {
					return false, nil
				}
				return err == nil, err
			})
			tc.stop(cancel)
			result := <-done
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != PrivateFileMode || !errors.Is(result, tc.want) {
				t.Fatalf("mode=%o, handoff error=%v; want 0600 and %v", info.Mode().Perm(), result, tc.want)
			}
			if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed handoff left a key: %v", err)
			}
		})
	}
}

func TestSweepOrphansChecksTakenArtifactOwnerStart(t *testing.T) {
	s := launcherSession{bridge: t.TempDir()}
	pid := os.Getpid()
	started, ok := agentproxy.ProcStarted(pid)
	if !ok {
		t.Fatal("could not read test process start")
	}
	tag := agentproxy.StartTag(started)
	staleTag := "0000000000000000"
	if tag == staleTag {
		staleTag = "1111111111111111"
	}
	paths := map[string]error{}
	for candidate, wantErr := range map[string]error{tag: nil, staleTag: os.ErrNotExist, "unknown": nil} {
		path := filepath.Join(s.bridge, fmt.Sprintf("taken.%d.%s.gw.json", pid, candidate))
		launcherWriteFile(t, path, "{}", PrivateFileMode)
		paths[path] = wantErr
	}
	if err := s.sweepOrphans(t.Context()); err != nil {
		t.Fatal(err)
	}
	for path, wantErr := range paths {
		if _, err := os.Stat(path); !errors.Is(err, wantErr) {
			t.Errorf("stat %q after sweep: %v, want %v", filepath.Base(path), err, wantErr)
		}
	}
}

func TestNativeProxyStartFailureRemovesTemporaryFiles(t *testing.T) {
	s := launcherTestSession(t)
	s.rt.CorePath = writeAdapterTestCore(t, `exit 1`)
	_, _, err := s.startProxy(t.Context(), LauncherArgs{Route: "test"}, 0, "http://127.0.0.1:1",
		launcherEndpointKey, "", map[string]string{}, nil, nil)
	if err == nil {
		t.Fatal("launcher accepted the failed proxy")
	}
	entries, err := os.ReadDir(s.bridge)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if pid, _ := agentproxy.ParsePIDArtifact(entry.Name()); pid != 0 {
			t.Errorf("failed startup left %s", entry.Name())
		}
	}
}

func TestNativeProxyValidatesBinaryBeforeWritingKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
	}{
		{"missing-audit-33", func(*testing.T, string) {}},
		{"not-executable-audit-33", func(t *testing.T, path string) {
			launcherWriteFile(t, path, "#!/bin/sh\nexit 0\n", PrivateFileMode)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := launcherTestSession(t)
			s.rt.CorePath = filepath.Join(t.TempDir(), "ccmorph")
			tc.setup(t, s.rt.CorePath)
			// Creating and unlinking a temporary entry also changes the directory mtime.
			past := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := os.Chtimes(s.bridge, past, past); err != nil {
				t.Fatal(err)
			}
			_, _, err := s.startProxy(t.Context(), LauncherArgs{Route: "test"}, 0, "http://127.0.0.1:1",
				launcherEndpointKey, "", map[string]string{}, nil, nil)
			if err == nil {
				t.Fatal("launcher accepted an unavailable proxy binary")
			}
			info, err := os.Stat(s.bridge)
			if err != nil {
				t.Fatal(err)
			}
			if !info.ModTime().Equal(past) {
				t.Fatal("unavailable proxy binary did not prevent temporary files from being created")
			}
		})
	}
}

func TestNativeLauncherExecPreservesHost(t *testing.T) {
	s := launcherTestSession(t)
	account := t.TempDir()
	folder := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CCMORPH_NATIVE_TEST_ACCOUNT", account)
	t.Setenv("ANTHROPIC_API_KEY", launcherEndpointKey)
	launcherWriteFile(t, filepath.Join(bin, "claude"), `#!/bin/sh
printf '%s\n' "$CLAUDE_CONFIG_DIR" "$HTTPS_PROXY" "$NODE_EXTRA_CA_CERTS" "$CLAUDE_CODE_PLUGIN_DIRS" "${ANTHROPIC_API_KEY-unset}" "$@"
`, 0o700)
	launcherWriteFile(t, filepath.Join(s.rt.StateRoot(), "acct.conf"), "type=sub\nemail=dev@example.test\n", PrivateFileMode)
	launcherWriteFile(t, filepath.Join(s.rt.StateRoot(), "edge.conf"), "type=apikey\napi_key=test\nbase_url=https://example.invalid\n", PrivateFileMode)
	launcherWriteFile(t, SavedHostPath(folder), `{"environmentId":"env_native","pid":123}`, PrivateFileMode)
	l := launcherTestListener(t)
	port := l.Addr().(*net.TCPAddr).Port
	ca := filepath.Join(s.bridge, "ca.pem")
	launcherWriteFile(t, ca, "placeholder CA only checked for reuse", PrivateFileMode)
	if err := WriteStateRecord(filepath.Join(s.rt.EdgesRoot(), "edge.json"), EdgeRecord{PID: Some(os.Getpid()), Port: Some(port), CA: Some(ca), Route: Some("edge")}, AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name            string
		params, command []string
	}{
		{"host", []string{"--", "--name", "literal name"}, []string{"remote-control", "--name", "literal name"}},
		{"probe", []string{"--probe"}, []string{"-p", "--model", "sonnet", "Reply with exactly: rc-bridge-ok"}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), edgeReadyTimeout)
			defer stop()
			args := append([]string{"-test.run", "^TestNativeRCChild$", "--", "test-host", "edge", "--as", "acct"}, mode.params...)
			cmd := exec.CommandContext(ctx, s.rt.CorePath, args...)
			cmd.Dir = folder
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("host exec: %v (%s)", err, out)
			}
			got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			want := append([]string{account, "http://" + loopback(port), ca, "/test/plugins", "unset"}, mode.command...)
			if !slices.Equal(got, want) {
				t.Fatalf("exec env/argv = %q, want %q", got, want)
			}
		})
	}
	pointer, err := HostPointer(account, folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want, forbidden string }{
		{filepath.Join(account, ".claude.json"), `"hasTrustDialogAccepted": true`, launcherEndpointKey},
		{pointer, "env_native", `"pid"`},
	} {
		b, err := os.ReadFile(tc.path)
		if err != nil || !strings.Contains(string(b), tc.want) || strings.Contains(string(b), tc.forbidden) {
			t.Errorf("%s = %s (%v)", tc.path, b, err)
		}
	}
}

// The test binary provides the real Go proxy and an isolated launcher whose
// external CLI environment lookups have deterministic answers.
func TestNativeRCChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 == len(os.Args) {
		return
	}
	args := os.Args[i+1:]
	if len(args) > 0 && args[0] == "--internal" {
		args = args[1:]
	}
	switch args[0] {
	case "edge-proxy":
		os.Exit(agentproxy.EdgeMain(args[1:], "", os.Stdout, os.Stderr))
	case "test-host":
		rt, err := nativeRuntime("", os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		env := NewEnvSession(rt)
		env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
			switch args[0] {
			case "_env":
				return CoreResult{Stdout: "CLAUDE_CONFIG_DIR=" + os.Getenv("CCMORPH_NATIVE_TEST_ACCOUNT") + "\n"}, nil
			case "--internal":
				if slices.Equal(args, []string{"--internal", "cli", "_plugin_dirs"}) {
					return CoreResult{Stdout: "/test/plugins\n"}, nil
				}
			}
			return CoreResult{}, fmt.Errorf("unhandled core call: %q", args)
		}
		parsed, err := ParseLauncherArgs(args[1:])
		if err != nil {
			t.Fatal(err)
		}
		s := launcherSession{rt: rt, env: env, bridge: agentproxy.BridgeDir(rt.StateRoot())}
		_, err = s.run(t.Context(), parsed)
		t.Fatalf("exec returned: %v", err)
	default:
		t.Fatalf("unexpected child command %q", args[0])
	}
}
