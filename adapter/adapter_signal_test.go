package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/shim"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

func TestServeExternalTranslatorEarlySignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ADAPTER_EARLY_SIGNAL") != "1" {
		return
	}
	ctx, stop := watchAdapterSignals()
	defer stop()
	run := &adapterRun{exitCh: make(chan int, 1), signalCtx: ctx}
	defer run.runCleanups()
	done := make(chan int, 1)
	go func() {
		a := &cliArgs{profile: "p", reserved: -1}
		spec := inProcessSpec{
			rows:          []Row{{Model: "m1", Dialect: "openai"}},
			usable:        []Row{{Model: "m1", Dialect: "openai"}},
			upstream:      "https://api.example.invalid",
			key:           "sk-test-secret",
			routeIdentity: "id-1",
		}
		done <- run.serveExternalTranslator(a, spec)
	}()
	select {
	case <-done:
	case <-run.exitCh:
	}
}

func TestServeExternalTranslatorCleansUpBeforeShimOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			tmpRoot := filepath.Join(root, "tmp")
			if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			readyFile := filepath.Join(root, "translator.pid")
			fakeTranslator := filepath.Join(root, "fake-translator")
			script := "#!/bin/sh\n" +
				"echo $$ > " + strconv.Quote(readyFile) + "\n" +
				"exec sleep 300\n"
			if err := os.WriteFile(fakeTranslator, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestServeExternalTranslatorEarlySignalHelper$")
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_ADAPTER_EARLY_SIGNAL=1",
				"CCMORPH_TRANSLATOR="+fakeTranslator,
				"TMPDIR="+tmpRoot,
			)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				done <- cmd.Wait()
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-reaped
			})

			deadline := time.Now().Add(5 * time.Second)
			var childPID int
			for time.Now().Before(deadline) {
				if raw, err := os.ReadFile(readyFile); err == nil {
					if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
						childPID = pid
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
			}
			if childPID == 0 {
				t.Fatalf("fake translator never became ready")
			}

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("adapter hung after %v before shim started", sig)
			}

			entries, err := os.ReadDir(tmpRoot)
			if err != nil {
				t.Fatal(err)
			}
			var leaked []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "ccmorph-adapter-") {
					leaked = append(leaked, e.Name())
				}
			}
			if len(leaked) != 0 {
				t.Fatalf("adapter temp state leaked after %v: %v", sig, leaked)
			}
			goneDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(goneDeadline) {
				if pidstate.Probe(childPID) == pidstate.Gone {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("translator child pid %d survived %v", childPID, sig)
		})
	}
}

const ensureSignalTimeout = 5 * time.Second

func TestEnsureConfigSignalHelper(t *testing.T) {
	conf := os.Getenv("CCMORPH_TEST_ENSURE_CONFIG")
	if conf == "" {
		return
	}
	port, err := strconv.Atoi(os.Getenv("CCMORPH_TEST_ENSURE_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	upstream := os.Getenv("CCMORPH_TEST_ENSURE_UPSTREAM")
	const key = "k"
	stubProfile(t, map[string]string{"ANTHROPIC_BASE_URL": upstream, "ANTHROPIC_API_KEY": key})
	swap(t, &profileDirs, filepath.Dir(conf))
	identity := hashHex("[" + q(upstream) + ", " + q(key) + "]")
	if code := Main([]string{"demo", "--model", "m1", "--ensure-config", conf,
		"--ensure-port", strconv.Itoa(port), "--ensure-identity", identity}); code != 0 {
		t.Fatalf("ensureConfig exit = %d, want 0 after signal", code)
	}
}

func TestEnsureConfigRestoresPreviousRouteOnSignal(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m1", "supported_endpoints": []any{"/v1/chat/completions"}}}})
	}))
	defer gw.Close()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
			defer cancel()
			entered := make(chan struct{}, 1)
			canceled := make(chan struct{}, 1)
			tr := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				select {
				case <-r.Context().Done():
					canceled <- struct{}{}
				case <-ctx.Done():
				}
			}))
			defer tr.Close()
			port := tr.Listener.Addr().(*net.TCPAddr).Port
			conf := filepath.Join(t.TempDir(), "config.json")
			want := map[string]string{
				conf:                 `{ "port": 1 }`,
				activeRowsFile(conf): `[{"model":"prev","dialect":"chat","status":200}]`,
			}
			for path, value := range want {
				writeFile(t, path, value, 0o600)
			}

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEnsureConfigSignalHelper$")
			cmd.Env = append(os.Environ(), "CCMORPH_TEST_ENSURE_CONFIG="+conf,
				"CCMORPH_TEST_ENSURE_UPSTREAM="+gw.URL, "CCMORPH_TEST_ENSURE_PORT="+strconv.Itoa(port),
				"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var waitErr error
			go func() {
				defer close(done)
				waitErr = cmd.Wait()
			}()
			defer func() {
				cancel()
				<-done
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatalf("helper exited before translator poll: %v\n%s", waitErr, &output)
			case <-ctx.Done():
				t.Fatal("helper never entered translator poll")
			}
			for path, old := range want {
				if raw, err := os.ReadFile(path); err != nil || string(raw) == old {
					t.Fatalf("%s not replaced before translator poll: %s, %v", path, raw, err)
				}
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			<-done
			if waitErr != nil {
				t.Errorf("helper after %s: %v\n%s", sig, waitErr, &output)
			}
			for path, old := range want {
				if raw, err := os.ReadFile(path); err != nil || string(raw) != old {
					t.Errorf("%s not restored: %s, %v", path, raw, err)
				}
			}
			select {
			case <-canceled:
			case <-ctx.Done():
				t.Fatal("signal did not cancel the in-flight translator request")
			}
		})
	}
}

func TestRunCommandTimeoutKillsGrandchildHoldingOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command("/bin/sh", "-c", `/bin/sleep 60 & printf '%s\n' "$!" > "$1"; wait`, "sh", pidFile)
	type result struct {
		stderr string
		code   int
	}
	done := make(chan result, 1)
	go func() {
		_, stderr, code := runCommandContext(context.Background(), 300*time.Millisecond, cmd)
		done <- result{stderr, code}
	}()
	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case got := <-done:
		if got.code != -1 || got.stderr != "timed out" {
			t.Errorf("command = %+v, want timeout", got)
		}
	case <-timer.C:
		_ = syscall.Kill(sleepGrandchildPID(t, pidFile), syscall.SIGKILL)
		<-done
		t.Fatal("runCommand did not return within 1.5s")
	}
	pid := sleepGrandchildPID(t, pidFile)
	// Check process state, not kill(pid, 0): the adopted grandchild may be an
	// unreaped zombie on CI even though it is dead.
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(exit.Stderr) != 0 {
			t.Fatal(err)
		}
	}
	if state := strings.TrimSpace(string(state)); state != "" && !strings.HasPrefix(state, "Z") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("grandchild %d survived timeout: %s", pid, state)
	}
}

func sleepGrandchildPID(t *testing.T, pidFile string) int {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad grandchild pid: %q", raw)
	}
	return pid
}

func readPIDFile(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func waitForPIDFile(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	for {
		if pid := readPIDFile(path); pid > 0 {
			return pid
		}
		if ctx.Err() != nil {
			t.Fatalf("timed out waiting for pid file %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func killOwnGroup(pid int) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func assertProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(exit.Stderr) != 0 {
			t.Fatal(err)
		}
	}
	if s := strings.TrimSpace(string(state)); s != "" && !strings.HasPrefix(s, "Z") {
		killOwnGroup(pid)
		t.Fatalf("%s pid %d survived: %s", label, pid, s)
	}
}

func assertSeparateHookGroups(t *testing.T, envPID, hookPID, parentPID int) {
	t.Helper()
	envPGID, err := syscall.Getpgid(envPID)
	if err != nil {
		t.Fatalf("getpgid(env %d): %v", envPID, err)
	}
	if envPGID != envPID || envPGID == parentPID {
		t.Fatalf("env pgid = %d (pid %d), want separate group from %d", envPGID, envPID, parentPID)
	}
	hookPGID, err := syscall.Getpgid(hookPID)
	if err != nil {
		t.Fatalf("getpgid(hook %d): %v", hookPID, err)
	}
	if hookPGID != hookPID || hookPGID == envPGID {
		t.Fatalf("hook pgid = %d (pid %d), want separate group from env pgid %d", hookPGID, hookPID, envPGID)
	}
}

type sepGroupHookFixture struct {
	readyFile  string
	hookFile   string
	markerFile string
}

func newSepGroupHookFixture(t *testing.T, root string) sepGroupHookFixture {
	t.Helper()
	fx := sepGroupHookFixture{
		readyFile:  filepath.Join(root, "env.pid"),
		hookFile:   filepath.Join(root, "hook.pid"),
		markerFile: filepath.Join(root, "cleaned"),
	}
	t.Cleanup(func() {
		killOwnGroup(readPIDFile(fx.hookFile))
		killOwnGroup(readPIDFile(fx.readyFile))
	})
	return fx
}

func (fx sepGroupHookFixture) env() []string {
	return []string{
		"CCMORPH_TEST_SEPGROUP_HOOK=1",
		"CCMORPH_TEST_HOOK_READY=" + fx.readyFile,
		"CCMORPH_TEST_HOOK_CHILD=" + fx.hookFile,
		"CCMORPH_TEST_HOOK_MARKER=" + fx.markerFile,
	}
}

func (fx sepGroupHookFixture) assertCleaned(t *testing.T, envPID, hookPID int) {
	t.Helper()
	if raw, err := os.ReadFile(fx.markerFile); err != nil || string(raw) != "stopped" {
		t.Fatalf("SIGTERM cleanup marker = %q, err=%v; want \"stopped\"", raw, err)
	}
	assertProcessGone(t, envPID, "_env")
	assertProcessGone(t, hookPID, "separately-grouped hook")
}

// TestSeparateGroupHookHelper acts as a fake _env process that spawns a
// separately-grouped hook (Setpgid: true) and only stops/reaps it on SIGTERM.
func TestSeparateGroupHookHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_SEPGROUP_HOOK") != "1" {
		return
	}
	readyFile := os.Getenv("CCMORPH_TEST_HOOK_READY")
	hookFile := os.Getenv("CCMORPH_TEST_HOOK_CHILD")
	markerFile := os.Getenv("CCMORPH_TEST_HOOK_MARKER")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	hook := exec.Command("/bin/sleep", "60")
	hook.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := hook.Start(); err != nil {
		os.Exit(3)
	}
	hookDone := make(chan struct{})
	go func() {
		defer close(hookDone)
		_ = hook.Wait()
	}()
	if err := os.WriteFile(hookFile, []byte(strconv.Itoa(hook.Process.Pid)+"\n"), 0o600); err != nil {
		killOwnGroup(hook.Process.Pid)
		<-hookDone
		os.Exit(4)
	}
	if err := os.WriteFile(readyFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		killOwnGroup(hook.Process.Pid)
		<-hookDone
		os.Exit(5)
	}

	<-sigCh
	time.Sleep(100 * time.Millisecond)
	pidstate.StopGroup(hook.Process.Pid, hookDone, time.Second)
	if err := os.WriteFile(markerFile, []byte("stopped"), 0o600); err != nil {
		os.Exit(6)
	}
	os.Exit(0)
}

func TestRunCommandContextCancelStopsGroupGracefully(t *testing.T) {
	fx := newSepGroupHookFixture(t, t.TempDir())
	cmd := exec.Command(os.Args[0], "-test.run=^TestSeparateGroupHookHelper$")
	cmd.Env = append(os.Environ(), fx.env()...)

	waitCtx, stopWait := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer stopWait()
	cmdCtx, cancelCmd := context.WithCancel(context.Background())
	defer cancelCmd()

	type result struct {
		stderr string
		code   int
	}
	done := make(chan result, 1)
	go func() {
		_, stderr, code := runCommandContext(cmdCtx, 10*time.Second, cmd)
		done <- result{stderr, code}
	}()

	envPID := waitForPIDFile(t, waitCtx, fx.readyFile)
	hookPID := waitForPIDFile(t, waitCtx, fx.hookFile)
	assertSeparateHookGroups(t, envPID, hookPID, os.Getpid())

	cancelCmd()
	select {
	case got := <-done:
		if got.code != -1 || got.stderr != "timed out" {
			t.Fatalf("runCommandContext = %+v, want cancel status -1/timed out", got)
		}
	case <-waitCtx.Done():
		killOwnGroup(hookPID)
		killOwnGroup(envPID)
		<-done
		t.Fatal("runCommandContext did not return after cancel")
	}
	fx.assertCleaned(t, envPID, hookPID)
}

func TestServingSIGTERMHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_SERVING_SIGTERM") != "1" {
		return
	}
	swap(t, &detachStdin, false)
	if code := Main([]string{"demo"}); code != 0 {
		t.Fatalf("serving Main exit = %d, want 0 after SIGTERM", code)
	}
}

func TestServingSIGTERMStopsProfileEnvGroupGracefully(t *testing.T) {
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	libexecDir := filepath.Join(root, "libexec")
	for _, dir := range []string{libDir, libexecDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fx := newSepGroupHookFixture(t, root)
	wrapper := "#!/bin/sh\n" +
		"if [ \"$1\" != \"_env\" ]; then exit 2; fi\n" +
		"exec '" + strings.ReplaceAll(os.Args[0], "'", "'\\''") + "' -test.run='^TestSeparateGroupHookHelper$'\n"
	if err := os.WriteFile(filepath.Join(libexecDir, "ccmorph-core"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServingSIGTERMHelper$")
	cmd.Env = append(append(os.Environ(), fx.env()...),
		"CCMORPH_TEST_SERVING_SIGTERM=1",
		"CCMORPH_LIB_DIR="+libDir,
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0",
	)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		defer close(done)
		waitErr = cmd.Wait()
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	envPID := waitForPIDFile(t, ctx, fx.readyFile)
	hookPID := waitForPIDFile(t, ctx, fx.hookFile)
	assertSeparateHookGroups(t, envPID, hookPID, cmd.Process.Pid)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		killOwnGroup(hookPID)
		killOwnGroup(envPID)
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("serving adapter hung after SIGTERM:\n%s", &output)
	}
	if waitErr != nil {
		t.Fatalf("serving adapter after SIGTERM: %v\n%s", waitErr, &output)
	}
	fx.assertCleaned(t, envPID, hookPID)
}

// Exercise Main in a child so real TERM delivery and the resulting exit status
// do not depend on the test runner's own signal handlers.
func TestAdapterAudit18SignalHelper(t *testing.T) {
	mode := os.Getenv("CCMORPH_TEST_AUDIT18")
	if mode == "" {
		return
	}
	swap(t, &parentPoll, 10*time.Millisecond)
	root := os.Getenv("HOME")
	swap(t, &profileDirs, root)
	upstream := os.Getenv("CCMORPH_TEST_AUDIT18_UPSTREAM")
	env := map[string]string{"ANTHROPIC_BASE_URL": upstream, "ANTHROPIC_API_KEY": "k"}
	switch mode {
	case "env":
		swap(t, &profileEnvFn, func(_ *adapterRun, ctx context.Context, _ string) map[string]string {
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				panic(err)
			}
			<-ctx.Done()
			return env
		})
	case "prepare":
		stubProfile(t, env)
		swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
			var spec map[string]any
			if err := json.Unmarshal([]byte(env["CCMORPH_MODEL_ROUTE"]), &spec); err != nil {
				return nil, err
			}
			spec["adapter"], spec["config"] = filepath.Join(root, "ensure"), filepath.Join(root, "route")
			env["CCMORPH_MODEL_ROUTE"] = mustJSON(spec)
			return startShim(o, env)
		})
	default:
		stubProfile(t, env)
	}
	os.Exit(Main([]string{"demo", "--auto", "--model", "known"}))
}

func audit18SignalCommand(t *testing.T, ctx context.Context, root, upstream, mode string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAdapterAudit18SignalHelper$")
	cmd.Env = append(os.Environ(), "HOME="+root, "XDG_STATE_HOME="+root, "XDG_CONFIG_HOME="+root,
		"CCMORPH_STATE_DIR="+root, "CCMORPH_TEST_AUDIT18="+mode, "CCMORPH_TEST_AUDIT18_UPSTREAM="+upstream,
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	return cmd
}

func TestAdapterAudit18SIGTERMAtEnvCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer cancel()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("probe launched after SIGTERM: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected probe", http.StatusInternalServerError)
	}))
	defer gw.Close()
	cmd := audit18SignalCommand(t, ctx, t.TempDir(), gw.URL, "env")
	if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "PORT=") {
		t.Fatalf("SIGTERM at _env completion: %v\n%s", err, out)
	}
}

func startAudit18SignalAdapter(t *testing.T, ctx context.Context, root, upstream, mode string) (*exec.Cmd, string, *bytes.Buffer) {
	t.Helper()
	cmd := audit18SignalCommand(t, ctx, root, upstream, mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	output := new(bytes.Buffer)
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(stdout)
	for reader.Scan() {
		if port, ok := strings.CutPrefix(reader.Text(), "PORT="); ok {
			return cmd, "http://127.0.0.1:" + port, output
		}
	}
	waitErr := cmd.Wait()
	t.Fatalf("adapter never published its port: %v, %v\n%s", reader.Err(), waitErr, output)
	return nil, "", nil
}

func audit18Message(ctx context.Context, base, model string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", strings.NewReader(
		`{"model":"`+model+`","max_tokens":8,"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "k")
	resp, err := loopback.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestAdapterAudit18SIGTERMDrainsShimAndReapsPreparation(t *testing.T) {
	for _, mode := range []string{"drain", "prepare"} {
		t.Run(mode, func(t *testing.T) { testAudit18ShimSignal(t, mode) })
	}
}

func testAudit18ShimSignal(t *testing.T, mode string) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout+defaultInstanceShutdownTimeout)
	defer cancel()
	entered, signalSent := make(chan struct{}), make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "known", "supported_endpoints": []string{"/v1/messages"}}}})
			return
		}
		close(entered)
		select {
		case <-signalSent:
		case <-r.Context().Done():
			return
		}
		// Keep the request active across many supervisor ticks after TERM.
		time.Sleep(500 * time.Millisecond)
		jsonReply(w, map[string]any{"id": "msg_drain", "type": "message", "role": "assistant", "model": "known",
			"content": []any{map[string]any{"type": "text", "text": "complete response"}}, "usage": map[string]any{}})
	}))
	defer gw.Close()
	model := "known"
	if mode == "prepare" {
		model = "new"
		writeFile(t, filepath.Join(root, "ensure"), `#!/bin/sh
case "$*" in *--ensure-config*) ;; *) exit 42;; esac
trap 'wait "$child" 2>/dev/null; exit 0' TERM
sleep 60 &
child=$!
printf '%s\n' "$$" > "$HOME/ensure.pid"
wait "$child"
`, 0o700)
	}
	cmd, base, output := startAudit18SignalAdapter(t, ctx, root, gw.URL, mode)
	done := make(chan struct{})
	var waitErr error
	go func() { defer close(done); waitErr = cmd.Wait() }()
	defer func() { cancel(); <-done }()
	body := make(chan string, 1)
	go func() {
		raw, err := audit18Message(ctx, base, model)
		if err != nil {
			raw = err.Error()
		}
		body <- raw
	}()
	if mode == "prepare" {
		assertAudit18PrepareReaped(t, ctx, cmd, done, filepath.Join(root, "ensure.pid"))
	} else {
		assertAudit18Drain(t, ctx, cmd, entered, signalSent, body)
	}
	<-done
	if waitErr != nil || strings.Contains(output.String(), "shim exited") {
		t.Fatalf("adapter did not exit cleanly: %v\n%s", waitErr, output)
	}
}

func assertAudit18Drain(t *testing.T, ctx context.Context, cmd *exec.Cmd, entered <-chan struct{}, signalSent chan<- struct{}, body <-chan string) {
	t.Helper()
	select {
	case <-entered:
	case got := <-body:
		t.Fatalf("request ended before TERM: %s", got)
	case <-ctx.Done():
		t.Fatal("request never reached upstream")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	close(signalSent)
	select {
	case got := <-body:
		if !json.Valid([]byte(got)) || !strings.Contains(got, "complete response") {
			t.Fatalf("in-flight response was incomplete: %s", got)
		}
	case <-ctx.Done():
		t.Fatal("request did not drain")
	}
}

func assertAudit18PrepareReaped(t *testing.T, ctx context.Context, cmd *exec.Cmd, done <-chan struct{}, pidPath string) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	pid := readPIDFile(pidPath)
	for pid == 0 {
		select {
		case <-done:
			t.Fatal("adapter exited before preparing the model")
		case <-ctx.Done():
			t.Fatal("shim did not launch --ensure-config")
		case <-ticker.C:
			pid = readPIDFile(pidPath)
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-done
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("--ensure-config PID %d was not reaped at adapter exit: %v", pid, err)
	}
	if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("--ensure-config process group %d survived adapter exit: %v", pid, err)
	}
}

func TestAdapterAudit18SIGTERMCancelsClassification(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
	defer cancel()
	entered := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-ctx.Done():
		}
	}))
	defer gw.Close()
	cmd := audit18SignalCommand(t, ctx, t.TempDir(), gw.URL, "classify")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	defer func() { cancel(); <-done }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("adapter exited before classification: %v\n%s", err, &output)
	case <-ctx.Done():
		t.Fatal("classification never reached the upstream")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || strings.Contains(output.String(), "PORT=") {
		t.Fatalf("SIGTERM during classification: %v\n%s", err, &output)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("SIGTERM did not cancel the classification request")
	}
}
