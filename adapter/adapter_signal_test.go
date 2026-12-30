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

const ensureSignalTimeout = 5 * time.Second

type sigChild struct {
	*exec.Cmd
	out  bytes.Buffer
	done chan struct{}
	err  error
}

func sigCmd(ctx context.Context, mode string, env ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalHelper$")
	cmd.Env = append(append(os.Environ(), "CCMORPH_TEST_SIG_MODE="+mode, "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0"), env...)
	return cmd
}

func startSigChild(t *testing.T, cmd *exec.Cmd, waitPort bool) (*sigChild, string) {
	t.Helper()
	p := &sigChild{Cmd: cmd, done: make(chan struct{})}
	cmd.Stderr = &p.out
	var r io.ReadCloser
	if waitPort {
		var err error
		if r, err = cmd.StdoutPipe(); err != nil {
			t.Fatal(err)
		}
	} else {
		cmd.Stdout = &p.out
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	addr := ""
	if waitPort {
		for scan := bufio.NewScanner(r); scan.Scan(); {
			if port, ok := strings.CutPrefix(scan.Text(), "PORT="); ok {
				addr = "http://127.0.0.1:" + port
				break
			}
		}
		if addr == "" {
			t.Fatalf("no PORT=: %v\n%s", cmd.Wait(), &p.out)
		}
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-p.done })
	return p, addr
}

func ping(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func cancelSrv(ctx context.Context) (*httptest.Server, <-chan struct{}, <-chan struct{}) {
	entered, canceled := make(chan struct{}, 1), make(chan struct{}, 1)
	return httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ping(entered)
		select {
		case <-r.Context().Done():
			ping(canceled)
		case <-ctx.Done():
		}
	})), entered, canceled
}

func waitCh(t *testing.T, ctx context.Context, ch, done <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-done:
		t.Fatalf("%s: child exited early", msg)
	case <-ctx.Done():
		t.Fatal(msg)
	}
}

func readPID(path string) int {
	raw, _ := os.ReadFile(path)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return max(pid, 0)
}

func waitPID(t *testing.T, ctx context.Context, path string, done <-chan struct{}) int {
	t.Helper()
	for {
		if pid := readPID(path); pid > 0 {
			return pid
		}
		select {
		case <-done:
			t.Fatalf("child exited before %s", path)
		case <-ctx.Done():
			t.Fatalf("timeout waiting for %s", path)
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func killGroup(pid int) {
	if pgid, err := syscall.Getpgid(pid); pid > 0 && pid != os.Getpid() && err == nil && pgid == pid {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func assertGone(t *testing.T, pid int, label string, kill func()) {
	t.Helper()
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(exit.Stderr) != 0 {
			t.Fatal(err)
		}
	}
	if s := strings.TrimSpace(string(state)); s != "" && !strings.HasPrefix(s, "Z") {
		kill()
		t.Fatalf("%s pid %d survived: %s", label, pid, s)
	}
}

func mustSig(t *testing.T, p *os.Process, sig syscall.Signal) {
	t.Helper()
	if err := p.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

func TestSignalHelper(t *testing.T) {
	switch mode := os.Getenv("CCMORPH_TEST_SIG_MODE"); mode {
	case "":
	case "early":
		ctx, stop := watchAdapterSignals()
		defer stop()
		run := &adapterRun{exitCh: make(chan int, 1), signalCtx: ctx}
		defer run.runCleanups()
		done, row := make(chan int, 1), Row{Model: "m1", Dialect: "openai"}
		go func() {
			done <- run.serveExternalTranslator(&cliArgs{profile: "p", reserved: -1}, inProcessSpec{
				rows: []Row{row}, usable: []Row{row}, upstream: "https://api.example.invalid", key: "test-key", routeIdentity: "id-1",
			})
		}()
		select {
		case <-done:
		case <-run.exitCh:
		}
	case "ensure":
		conf, up := os.Getenv("CCMORPH_TEST_ENSURE_CONFIG"), os.Getenv("CCMORPH_TEST_ENSURE_UPSTREAM")
		port, err := strconv.Atoi(os.Getenv("CCMORPH_TEST_ENSURE_PORT"))
		if err != nil {
			t.Fatal(err)
		}
		stubProfile(t, map[string]string{"ANTHROPIC_BASE_URL": up, "ANTHROPIC_API_KEY": "k"})
		swap(t, &profileDirs, filepath.Dir(conf))
		if rc := Main([]string{"demo", "--model", "m1", "--ensure-config", conf, "--ensure-port", strconv.Itoa(port), "--ensure-identity", hashHex("[" + q(up) + ", " + q("k") + "]")}); rc != 0 {
			t.Fatalf("ensureConfig exit = %d", rc)
		}
	case "sepgroup":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		defer signal.Stop(sigCh)
		hook := exec.Command("/bin/sleep", "60")
		hook.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if hook.Start() != nil {
			os.Exit(3)
		}
		hookDone := make(chan struct{})
		go func() { defer close(hookDone); _ = hook.Wait() }()
		for path, val := range map[string]int{os.Getenv("CCMORPH_TEST_HOOK_CHILD"): hook.Process.Pid, os.Getenv("CCMORPH_TEST_HOOK_READY"): os.Getpid()} {
			if os.WriteFile(path, []byte(strconv.Itoa(val)+"\n"), 0o600) != nil {
				killGroup(hook.Process.Pid)
				<-hookDone
				os.Exit(4)
			}
		}
		<-sigCh
		time.Sleep(100 * time.Millisecond)
		pidstate.StopGroup(hook.Process.Pid, hookDone, time.Second)
		if os.WriteFile(os.Getenv("CCMORPH_TEST_HOOK_MARKER"), []byte("stopped"), 0o600) != nil {
			os.Exit(6)
		}
		os.Exit(0)
	case "serving":
		swap(t, &detachStdin, false)
		if rc := Main([]string{"demo"}); rc != 0 {
			t.Fatalf("serving Main exit = %d", rc)
		}
	default: // audit18: env, prepare, drain, classify
		swap(t, &parentPoll, 10*time.Millisecond)
		root := os.Getenv("HOME")
		swap(t, &profileDirs, root)
		env := map[string]string{"ANTHROPIC_BASE_URL": os.Getenv("CCMORPH_TEST_AUDIT18_UPSTREAM"), "ANTHROPIC_API_KEY": "k"}
		if mode == "env" {
			swap(t, &profileEnvFn, func(_ *adapterRun, ctx context.Context, _ string) map[string]string {
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					panic(err)
				}
				<-ctx.Done()
				return env
			})
		} else {
			stubProfile(t, env)
			if mode == "prepare" {
				swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
					var spec map[string]any
					if err := json.Unmarshal([]byte(env["CCMORPH_MODEL_ROUTE"]), &spec); err != nil {
						return nil, err
					}
					spec["adapter"], spec["config"] = filepath.Join(root, "ensure"), filepath.Join(root, "route")
					env["CCMORPH_MODEL_ROUTE"] = mustJSON(spec)
					return startShim(o, env)
				})
			}
		}
		os.Exit(Main([]string{"demo", "--auto", "--model", "known"}))
	}
}

func TestServeExternalTranslatorCleansUpBeforeShimOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			tmpRoot, ready, fake := filepath.Join(root, "tmp"), filepath.Join(root, "t.pid"), filepath.Join(root, "fake")
			if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, fake, "#!/bin/sh\necho $$ > "+strconv.Quote(ready)+"\nexec sleep 300\n", 0o700)
			ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
			defer cancel()
			p, _ := startSigChild(t, sigCmd(t.Context(), "early", "CCMORPH_TRANSLATOR="+fake, "TMPDIR="+tmpRoot), false)
			childPID := waitPID(t, ctx, ready, p.done)
			mustSig(t, p.Process, sig)
			waitCh(t, ctx, p.done, nil, "adapter hung after "+sig.String())
			entries, err := os.ReadDir(tmpRoot)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "ccmorph-adapter-") {
					t.Fatalf("temp leaked after %v: %s", sig, e.Name())
				}
			}
			for dl := time.Now().Add(3 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
				if pidstate.Probe(childPID) == pidstate.Gone {
					return
				}
			}
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("translator pid %d survived %v", childPID, sig)
		})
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
			tr, entered, canceled := cancelSrv(ctx)
			defer tr.Close()
			conf := filepath.Join(t.TempDir(), "config.json")
			want := map[string]string{conf: `{ "port": 1 }`, activeRowsFile(conf): `[{"model":"prev","dialect":"chat","status":200}]`}
			for path, v := range want {
				writeFile(t, path, v, 0o600)
			}
			p, _ := startSigChild(t, sigCmd(ctx, "ensure", "CCMORPH_TEST_ENSURE_CONFIG="+conf,
				"CCMORPH_TEST_ENSURE_UPSTREAM="+gw.URL, "CCMORPH_TEST_ENSURE_PORT="+strconv.Itoa(tr.Listener.Addr().(*net.TCPAddr).Port)), false)
			waitCh(t, ctx, entered, p.done, "helper never entered translator poll")
			for path, old := range want {
				if raw, err := os.ReadFile(path); err != nil || string(raw) == old {
					t.Fatalf("%s not replaced: %s, %v", path, raw, err)
				}
			}
			mustSig(t, p.Process, sig)
			<-p.done
			if p.err != nil {
				t.Errorf("helper after %s: %v\n%s", sig, p.err, &p.out)
			}
			for path, old := range want {
				if raw, err := os.ReadFile(path); err != nil || string(raw) != old {
					t.Errorf("%s not restored: %s, %v", path, raw, err)
				}
			}
			waitCh(t, ctx, canceled, nil, "signal did not cancel translator request")
		})
	}
}

func TestRunCommandSignals(t *testing.T) {
	runAsync := func(ctx context.Context, d time.Duration, cmd *exec.Cmd) <-chan string {
		ch := make(chan string, 1)
		go func() { _, s, c := runCommandContext(ctx, d, cmd); ch <- strconv.Itoa(c) + ":" + s }()
		return ch
	}
	t.Run("timeout_kills_grandchild", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "g.pid")
		done := runAsync(context.Background(), 300*time.Millisecond, exec.Command("/bin/sh", "-c", `/bin/sleep 60 & printf '%s\n' "$!" > "$1"; wait`, "sh", pidFile))
		select {
		case got := <-done:
			if got != "-1:timed out" {
				t.Errorf("command = %q, want -1:timed out", got)
			}
		case <-time.After(1500 * time.Millisecond):
			_ = syscall.Kill(readPID(pidFile), syscall.SIGKILL)
			<-done
			t.Fatal("runCommand did not return within 1.5s")
		}
		if pid := readPID(pidFile); pid == 0 {
			t.Fatalf("invalid pid file %s", pidFile)
		} else {
			assertGone(t, pid, "grandchild", func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		}
	})
	for _, serving := range []bool{false, true} {
		name := map[bool]string{false: "cancel_stops_group", true: "serving_sigterm_stops_group"}[serving]
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			epFile, hpFile, marker := filepath.Join(root, "env.pid"), filepath.Join(root, "hook.pid"), filepath.Join(root, "cleaned")
			t.Cleanup(func() { killGroup(readPID(hpFile)); killGroup(readPID(epFile)) })
			env := []string{"CCMORPH_TEST_HOOK_READY=" + epFile, "CCMORPH_TEST_HOOK_CHILD=" + hpFile, "CCMORPH_TEST_HOOK_MARKER=" + marker}
			ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
			defer cancel()
			var (
				done      <-chan struct{}
				res       <-chan string
				stop      func()
				parentPID int
				p         *sigChild
			)
			if serving {
				lib, libexec := filepath.Join(root, "lib"), filepath.Join(root, "libexec")
				if err := os.MkdirAll(lib, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(libexec, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(libexec, "ccmorph-core"), "#!/bin/sh\n[ \"$1\" = \"_env\" ] || exit 2\nCCMORPH_TEST_SIG_MODE=sepgroup; export CCMORPH_TEST_SIG_MODE\nexec '"+strings.ReplaceAll(os.Args[0], "'", "'\\''")+"' -test.run='^TestSignalHelper$'\n", 0o700)
				p, _ = startSigChild(t, sigCmd(ctx, "serving", append(env, "CCMORPH_LIB_DIR="+lib)...), false)
				done, parentPID, stop = p.done, p.Process.Pid, func() { mustSig(t, p.Process, syscall.SIGTERM) }
			} else {
				cmdCtx, cancelCmd := context.WithCancel(context.Background())
				defer cancelCmd()
				res, parentPID, stop = runAsync(cmdCtx, 10*time.Second, sigCmd(context.Background(), "sepgroup", env...)), os.Getpid(), cancelCmd
			}
			ep, hp := waitPID(t, ctx, epFile, done), waitPID(t, ctx, hpFile, done)
			eg, err1 := syscall.Getpgid(ep)
			hg, err2 := syscall.Getpgid(hp)
			if err1 != nil || err2 != nil || eg != ep || eg == parentPID || hg != hp || hg == eg {
				t.Fatalf("groups env=%d/%d(%v) hook=%d/%d(%v) parent=%d", ep, eg, err1, hp, hg, err2, parentPID)
			}
			stop()
			if serving {
				waitCh(t, ctx, p.done, nil, "serving adapter hung")
				if p.err != nil {
					t.Fatalf("serving adapter: %v\n%s", p.err, &p.out)
				}
			} else {
				select {
				case got := <-res:
					if got != "-1:timed out" {
						t.Fatalf("runCommandContext = %q, want -1:timed out", got)
					}
				case <-ctx.Done():
					killGroup(hp)
					killGroup(ep)
					<-res
					t.Fatal("runCommandContext did not return after cancel")
				}
			}
			if raw, err := os.ReadFile(marker); err != nil || string(raw) != "stopped" {
				t.Fatalf("cleanup marker = %q, err=%v", raw, err)
			}
			assertGone(t, ep, "_env", func() { killGroup(ep) })
			assertGone(t, hp, "hook", func() { killGroup(hp) })
		})
	}
}

func TestAdapterAudit18Signals(t *testing.T) {
	auditCmd := func(ctx context.Context, root, up, mode string) *exec.Cmd {
		return sigCmd(ctx, mode, "HOME="+root, "XDG_STATE_HOME="+root, "XDG_CONFIG_HOME="+root, "CCMORPH_STATE_DIR="+root, "CCMORPH_TEST_AUDIT18_UPSTREAM="+up)
	}
	t.Run("env", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
		defer cancel()
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("probe after SIGTERM: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		defer gw.Close()
		if out, err := auditCmd(ctx, t.TempDir(), gw.URL, "env").CombinedOutput(); err != nil || strings.Contains(string(out), "PORT=") {
			t.Fatalf("SIGTERM at _env: %v\n%s", err, out)
		}
	})
	t.Run("classify", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout)
		defer cancel()
		gw, entered, canceled := cancelSrv(ctx)
		defer gw.Close()
		p, _ := startSigChild(t, auditCmd(ctx, t.TempDir(), gw.URL, "classify"), false)
		waitCh(t, ctx, entered, p.done, "classification never reached upstream")
		mustSig(t, p.Process, syscall.SIGTERM)
		<-p.done
		if p.err != nil || strings.Contains(p.out.String(), "PORT=") {
			t.Fatalf("SIGTERM during classify: %v\n%s", p.err, &p.out)
		}
		waitCh(t, ctx, canceled, nil, "SIGTERM did not cancel classify")
	})
	for _, mode := range []string{"drain", "prepare"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), ensureSignalTimeout+defaultInstanceShutdownTimeout)
			defer cancel()
			entered, signalSent := make(chan struct{}, 1), make(chan struct{})
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "known", "supported_endpoints": []string{"/v1/messages"}}}})
					return
				}
				ping(entered)
				select {
				case <-signalSent:
				case <-r.Context().Done():
					return
				}
				time.Sleep(500 * time.Millisecond)
				jsonReply(w, map[string]any{"id": "msg_drain", "type": "message", "role": "assistant", "model": "known",
					"content": []any{map[string]any{"type": "text", "text": "complete response"}}, "usage": map[string]any{}})
			}))
			defer gw.Close()
			model := "known"
			if mode == "prepare" {
				model = "new"
				writeFile(t, filepath.Join(root, "ensure"), "#!/bin/sh\ncase \"$*\" in *--ensure-config*) ;; *) exit 42;; esac\ntrap 'wait \"$child\" 2>/dev/null; exit 0' TERM\nsleep 60 &\nchild=$!\nprintf '%s\\n' \"$$\" > \"$HOME/ensure.pid\"\nwait \"$child\"\n", 0o700)
			}
			p, base := startSigChild(t, auditCmd(ctx, root, gw.URL, mode), true)
			body := make(chan string, 1)
			go func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":8,"messages":[{"role":"user","content":"hello"}]}`))
				if err != nil {
					body <- err.Error()
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("x-api-key", "k")
				resp, err := loopback.Do(req)
				if err != nil {
					body <- err.Error()
					return
				}
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					body <- err.Error()
					return
				}
				body <- string(raw)
			}()
			if mode == "prepare" {
				pid := waitPID(t, ctx, filepath.Join(root, "ensure.pid"), p.done)
				t.Cleanup(func() {
					if t.Failed() {
						_ = syscall.Kill(-pid, syscall.SIGKILL)
					}
				})
				mustSig(t, p.Process, syscall.SIGTERM)
				<-p.done
				if e1, e2 := syscall.Kill(pid, 0), syscall.Kill(-pid, 0); !errors.Is(e1, syscall.ESRCH) || !errors.Is(e2, syscall.ESRCH) {
					t.Fatalf("ensure %d not reaped: pid=%v group=%v", pid, e1, e2)
				}
			} else {
				select {
				case <-entered:
				case got := <-body:
					t.Fatalf("request ended before TERM: %s", got)
				case <-ctx.Done():
					t.Fatal("request never reached upstream")
				}
				mustSig(t, p.Process, syscall.SIGTERM)
				close(signalSent)
				select {
				case got := <-body:
					if !json.Valid([]byte(got)) || !strings.Contains(got, "complete response") {
						t.Fatalf("incomplete response: %s", got)
					}
				case <-ctx.Done():
					t.Fatal("request did not drain")
				}
				<-p.done
			}
			if p.err != nil || strings.Contains(p.out.String(), "shim exited") {
				t.Fatalf("adapter exit: %v\n%s", p.err, &p.out)
			}
		})
	}
}
