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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
)

func TestHostsLifecycle(t *testing.T) {
	seed := launcherTestSession(t)
	rt := seed.rt
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_NATIVE_TEST_BIN", rt.CorePath)
	rt.CorePath = writeAdapterTestCore(t, `
if [ "$1" = --internal ]; then shift; fi
if [ "$1" = cli ]; then printf '{"tiers":{}}\n'; exit 0; fi
exec "$CCMORPH_NATIVE_TEST_BIN" -test.run '^TestNativeHostsChild$' -- "$@"
`)
	first, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	broken, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	brokenConfig := broken + " route=unread\n"
	config := rt.ConfigPath()
	launcherWriteFile(t, config, "route=shared\npermission=acceptEdits\nidle_days=2\npurge_days=7\npark_hours=1\n"+first+" -- --name first\n"+brokenConfig, PrivateFileMode)
	var stderr bytes.Buffer
	rt.Stderr = &stderr
	s := newHostsSupervisor(rt, config)
	t.Cleanup(s.shutdown)
	now := time.Now()
	retryNow := now
	s.reload.Now = func() time.Time { return retryNow }
	brokenReads, brokenUnavailable := 0, true
	sharedUnavailable := false
	s.reload.Env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		switch {
		case slices.Equal(args, []string{"--internal", "cli", "get", "unread", "--json"}):
			brokenReads++
			if brokenUnavailable {
				return CoreResult{ExitCode: 1}, nil
			}
		case slices.Equal(args, []string{"--internal", "cli", "get", "shared", "--json"}):
			if sharedUnavailable {
				return CoreResult{ExitCode: 1}, nil
			}
		default:
			t.Fatalf("unexpected profile read: %v", args)
		}
		return CoreResult{Stdout: `{"tiers":{}}`}, nil
	}
	cycle := func() { s.cycle(t.Context(), now); now = now.Add(hostTick) }
	cycle()
	if len(s.snapshot.Hosts) != 2 || s.snapshot.Hosts[first].Route != "shared" || !s.snapshot.UnreadableRoutes["unread"] {
		t.Fatalf("audit-36-r1: cold snapshot did not isolate the unread route: %+v", s.snapshot)
	}
	delete(s.reload.Snapshot().UnreadableRoutes, "unread")
	if !s.reload.Snapshot().UnreadableRoutes["unread"] {
		t.Fatal("snapshot exposes unread routes map by reference")
	}
	for _, name := range []string{"idle_days", "purge_days", "park_hours"} {
		want := fmt.Sprintf("ccmorph-rc-hosts: setting %q is unsupported by the native supervisor and ignored", name)
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("missing warning %q in stderr:\n%s", want, stderr.String())
		}
	}
	waitHostsCondition(t, func() bool { _, ok := servingEdge(rt.EdgesRoot(), "shared"); return ok })
	cycle()
	old := s.hosts[first]
	if old == nil || old.process == nil {
		t.Fatal("configured folder was not hosted")
	}
	waitHostsLog(t, old.log, "host --permission-mode acceptEdits --name first")
	assertUnreadRouteWaiting(t, s, broken, brokenReads, 1)
	if err := old.process.Kill(); err != nil {
		t.Fatal(err)
	}
	awaitManaged(t, old)
	cycle()
	if old.process != nil || old.next != now {
		t.Fatalf("crash did not schedule the initial backoff: %+v, next tick %v", old, now)
	}
	s.cycle(t.Context(), now.Add(-time.Nanosecond))
	if old.process != nil {
		t.Fatal("host restarted before its backoff elapsed")
	}
	cycle()
	if old.process == nil {
		t.Fatal("host was not restarted at its backoff deadline")
	}
	// The configured folder moves and the explicit folder permission wins.
	launcherWriteFile(t, config, "route=shared\npermission=acceptEdits\ninference=next\n"+second+" -- --permission-mode=plan\n"+brokenConfig, PrivateFileMode)
	if err := os.Chtimes(config, now, now); err != nil {
		t.Fatal(err)
	}
	cycle()
	awaitManaged(t, old)
	fresh := s.hosts[second]
	if fresh == nil || fresh.process == nil {
		t.Fatal("added folder was not hosted")
	}
	waitHostsLog(t, fresh.log, "host --permission-mode=plan")
	log, _ := os.ReadFile(fresh.log)
	if strings.Contains(string(log), "acceptEdits") {
		t.Fatalf("default permission overrode folder args: %s", log)
	}
	waitHostsCondition(t, func() bool { return ReadInference(agentproxy.InferencePath(s.bridge)) == "next" })
	awaitManaged(t, s.move.proc)
	cycle()
	if s.hosts[first] != nil {
		t.Fatal("removed folder is still supervised")
	}
	rec, err := ReadStateRecord[HostedRecord](s.hostedPath())
	if err != nil || !slices.Equal(rec.Routes.Value, []string{"shared", "unread"}) || rec.Supervisor.Value.PID.Value != os.Getpid() {
		t.Fatalf("hosted file: %+v, %v", rec, err)
	}
	// Changing only the route profile (not the host config) replaces the edge.
	previousEdge := s.edges["shared"]
	routeConfig := filepath.Join(rt.StateRoot(), "shared.conf")
	launcherWriteFile(t, routeConfig, "type=apikey\napi_key=test\nbase_url=http://127.0.0.1:1\n", PrivateFileMode)
	sharedUnavailable = true
	cycle()
	if s.edges["shared"] != previousEdge || !previousEdge.stopAt.IsZero() {
		t.Fatal("audit-36-m1: unread profile edit stopped the live edge")
	}
	sharedUnavailable = false
	retryNow = retryNow.Add(2 * time.Second)
	cycle()
	awaitManaged(t, previousEdge)
	cycle()
	waitHostsCondition(t, func() bool {
		edge, ok := servingEdge(rt.EdgesRoot(), "shared")
		return ok && edge.PID.Value != previousEdge.process.Pid
	})
	cycle()
	waitHostsLog(t, filepath.Join(rt.LogRoot(), "switch.log"), "switch next --switch --rehand")
	if s.hosts[second] != fresh {
		t.Fatal("an unchanged folder host was replaced with its edge")
	}
	// A symlink loop makes stat fail even as root. Moving the original file
	// back preserves its mtime, so both ticks must keep serving on this edge.
	stamp, err := MtimeOf(routeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(routeConfig, routeConfig+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(routeConfig), routeConfig); err != nil {
		t.Fatal(err)
	}
	current := s.edges["shared"]
	assertEdgeKept := func(phase string) {
		t.Helper()
		_, ready := s.reconcileEdges(now)
		if live, ok := ready["shared"]; !ok || live.PID.Value != current.process.Pid {
			t.Fatalf("audit-34-r1: %s: edge %d no longer serving: %+v", phase, current.process.Pid, ready)
		}
	}
	assertEdgeKept("during stat failure")
	if err := os.Rename(routeConfig+".saved", routeConfig); err != nil {
		t.Fatal(err)
	}
	if restored, err := MtimeOf(routeConfig); err != nil || restored != stamp {
		t.Fatalf("restored route stamp = %+v, %v; want %+v", restored, err, stamp)
	}
	assertEdgeKept("after stat recovery")
	assertUnreadRouteWaiting(t, s, broken, brokenReads, 2)
	if count := strings.Count(stderr.String(), "unread: cannot read the profile's tiers"); count != 1 {
		t.Fatalf("unread route logged %d times, want one failure log", count)
	}
	brokenUnavailable = false
	retryNow = retryNow.Add(2 * time.Second)
	cycle()
	waitHostsCondition(t, func() bool { _, ok := servingEdge(rt.EdgesRoot(), "unread"); return ok })
	cycle()
	if host := s.hosts[broken]; s.snapshot.UnreadableRoutes["unread"] || host == nil || host.process == nil {
		t.Fatal("recovered route did not start hosting its waiting folder")
	}
	s.shutdown()
	awaitManaged(t, fresh)
	if _, err := os.Stat(s.hostedPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hosted file remained on shutdown: %v", err)
	}
}

func assertUnreadRouteWaiting(t *testing.T, s *hostsSupervisor, folder string, reads, wantReads int) {
	t.Helper()
	if reads != wantReads || s.edges["unread"] != nil || s.hosts[folder] != nil {
		t.Fatalf("unread route has %d reads, edge=%v, host=%v; want %d reads and no child", reads, s.edges["unread"] != nil, s.hosts[folder] != nil, wantReads)
	}
}

func TestHostsKeepsAdoptedEdgeWhenInitialProfileReadFails(t *testing.T) {
	x := launcherTestSession(t)
	x.rt.CorePath = routeCoreCopy(t)
	config := x.rt.ConfigPath()
	now := time.Now()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFileWithMtime(t, config, []byte("route=unread\n"+folder+"\n"), now)
	writeFileWithMtime(t, filepath.Join(x.rt.StateRoot(), "unread.conf"), []byte("type=provider\nprovider=demo\n"), now)
	child := &managedRC{args: []string{"rc", "unread", "--edge", "--tier", "opus=old"}, log: filepath.Join(x.rt.LogRoot(), "preexisting.log")}
	if err := child.spawn(x.rt.CorePath, now); err != nil {
		t.Fatal(err)
	}
	defer func() { child.signal(syscall.SIGTERM); awaitManaged(t, child) }()
	pid := child.process.Pid
	stillServing := func() bool {
		edge, ok := servingEdge(x.rt.EdgesRoot(), "unread")
		return ok && edge.PID.Value == pid
	}
	waitHostsCondition(t, stillServing)

	var stderr bytes.Buffer
	x.rt.Stderr = &stderr
	s := newHostsSupervisor(x.rt, config)
	t.Cleanup(s.shutdown)
	s.reload.Now = func() time.Time { return now }
	unavailable := true
	s.reload.Env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		if !slices.Equal(args, []string{"--internal", "cli", "get", "unread", "--json"}) {
			t.Fatalf("unexpected profile read: %v", args)
		}
		if unavailable {
			return CoreResult{ExitCode: 1}, nil
		}
		return CoreResult{Stdout: `{"type":"provider","tiers_route":{"opus":"old"}}`}, nil
	}
	s.cycle(t.Context(), now)
	if !s.snapshot.UnreadableRoutes["unread"] || len(s.edges) != 0 || len(s.hosts) != 0 || !stillServing() {
		t.Fatal("audit-37-f5: expected the untracked edge to keep serving with no supervised children")
	}

	unavailable = false
	now = now.Add(routeRetryInitial + hostTick)
	s.cycle(t.Context(), now)
	assertAdoptedServingEdge(t, s.edges["unread"], pid, stillServing(), stderr.String())
	host := s.hosts[folder]
	if host == nil || !host.running() {
		t.Fatal("audit-37-f5: supervisor did not start the configured folder")
	}
	waitHostsLog(t, host.log, "host ")
}

func assertAdoptedServingEdge(t *testing.T, edge *managedRC, pid int, serving bool, logs string) {
	t.Helper()
	if edge == nil || edge.process == nil || edge.adopted == "" || edge.process.Pid != pid || !edge.stopAt.IsZero() || !serving {
		t.Fatalf("audit-37-f5: supervisor did not adopt serving PID %d: %s", pid, logs)
	}
}

func TestHostsRehandsSessionInferenceAfterEdgeRestart(t *testing.T) {
	x := launcherTestSession(t)
	x.rt.CorePath = writeAdapterTestCore(t, `printf '%s\n' "$@"`)
	launcherWriteFile(t, agentproxy.InferencePath(x.bridge), "route\n", PrivateFileMode)
	launcherWriteFile(t, filepath.Join(x.bridge, "inference-wanted"), "\n", PrivateFileMode)
	sessions := agentproxy.SessionsDir(x.bridge)
	launcherWriteFile(t, filepath.Join(sessions, "00.invalid"), "invalid-profile\n", PrivateFileMode)
	launcherWriteFile(t, filepath.Join(sessions, "01-directory", "nested"), "nested-profile\n", PrivateFileMode)
	launcherWriteFile(t, filepath.Join(sessions, "02-session"), "stale\n", PrivateFileMode)
	s := newHostsSupervisor(x.rt, x.rt.ConfigPath())
	t.Cleanup(s.shutdown)
	ready := map[string]EdgeRecord{"shared": {PID: Some(os.Getpid())}}

	now := time.Now()
	s.move.edgePID, s.move.edgeStarted = os.Getpid(), "previous edge start"
	s.move.lastRetried = "stale"
	s.move.rehandRetry = map[string]*managedRC{
		"stale": {backoff: hostBackoffMax, next: now.Add(hostBackoffMax)},
	}
	s.tendInference(now, ready)
	if s.move.rehandRetry != nil || s.move.lastRetried != "" {
		t.Fatal("rehand backoff survived the edge restart")
	}
	if s.move.proc == nil {
		t.Fatal("no rehand started for the session-only profile")
	}
	awaitManaged(t, s.move.proc)
	if s.move.proc.err != nil {
		t.Fatal(s.move.proc.err)
	}
	got, err := os.ReadFile(s.move.proc.log)
	if want := "--internal\nrc\nstale\n--switch\n--rehand\n"; err != nil || string(got) != want {
		t.Fatalf("switch child args = %q, %v; want %q", got, err, want)
	}
}

func TestHostsRehandRotatesAmongFailedProfiles(t *testing.T) {
	x := launcherTestSession(t)
	s := newHostsSupervisor(x.rt, x.rt.ConfigPath())
	now := time.Unix(100, 0)
	s.move.rehandRetry = map[string]*managedRC{
		"a": {next: now.Add(-hostTick)},
		"b": {next: now.Add(-hostTick)},
		"c": {next: now.Add(-hostTick)},
	}
	for i, want := range []string{"a", "b", "c", "a", "b", "c"} {
		if got := s.unheldInferenceTarget(now, "a,b,c", os.Getpid(), ""); got != want {
			t.Fatalf("rehand pick %d = %q, want %q", i+1, got, want)
		}
	}
}

func TestHostsRehandsLiveSessionAfterSwitchFailure(t *testing.T) {
	for _, tc := range []struct {
		name, config, failedArgs string
		staleSession             bool
	}{
		{"audit-31-defect-1-max-backoff", "", "--internal rc stale --switch --rehand", true},
		{"audit-30-defect-1", "inference=broken\n", "--internal rc broken --switch", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHostsRehandAfterFailure(t, tc.config, tc.failedArgs, tc.staleSession)
		})
	}
}

func testHostsRehandAfterFailure(t *testing.T, config, failedArgs string, staleSession bool) {
	t.Helper()
	x := launcherTestSession(t)
	pid := os.Getpid()
	started, ok := agentproxy.ProcStarted(pid)
	if !ok {
		t.Fatal("test edge has no start identity")
	}
	held := filepath.Join(x.bridge, fmt.Sprintf("held.%d.json", pid))
	record := HeldRecord{Edge: Some(pid), EdgeStarted: Some(started), Profiles: Some(ProfileIDs{"live": Some("test")})}
	if err := WriteStateRecord(held+".pending", record, AtomicWriteOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_HELD_PATH", held)
	t.Setenv("TEST_FAILED_SWITCH", failedArgs)
	x.rt.CorePath = writeAdapterTestCore(t, `
case "$*" in
  "$TEST_FAILED_SWITCH") exit 1 ;;
  '--internal rc live --switch --rehand') exec mv "$TEST_HELD_PATH.pending" "$TEST_HELD_PATH" ;;
  *) exit 2 ;;
esac
`)
	launcherWriteFile(t, filepath.Join(x.bridge, "inference-wanted"), "\n", PrivateFileMode)
	if staleSession {
		launcherWriteFile(t, filepath.Join(agentproxy.SessionsDir(x.bridge), "00-stale"), "stale\n", PrivateFileMode)
	}
	launcherWriteFile(t, x.rt.ConfigPath(), config, PrivateFileMode)
	s := newHostsSupervisor(x.rt, x.rt.ConfigPath())
	t.Cleanup(s.shutdown)
	s.reloadConfig(t.Context())
	ready := map[string]EdgeRecord{"shared": {PID: Some(pid)}}
	now := time.Now()

	for delay := hostTick; ; delay = min(2*delay, hostBackoffMax) {
		s.tendInference(now, ready)
		awaitFailedInferenceMove(t, s.move.proc)
		s.tendInference(now, ready) // Collect the failure without advancing the clock.
		if !staleSession {
			break
		}
		retry := s.move.rehandRetry["stale"]
		if retry == nil || !retry.next.Equal(now.Add(delay)) {
			t.Fatalf("stale retry = %+v, want a %s backoff", retry, delay)
		}
		if delay == hostBackoffMax {
			break
		}
		now = retry.next
	}
	launcherWriteFile(t, filepath.Join(agentproxy.SessionsDir(x.bridge), "01-live"), "live\n", PrivateFileMode)
	s.tendInference(now, ready) // The failed target is still backed off.

	if s.move.proc == nil {
		t.Fatal("first eligible tick did not start a rehand")
	}
	awaitManaged(t, s.move.proc)
	if got := s.move.proc.args[1]; got != "live" {
		t.Fatalf("first eligible tick picked %q, want live", got)
	}
	if s.move.proc.err != nil || x.heldID("live", pid, started) == "" {
		t.Fatalf("live rehand did not leave a held profile: %v", s.move.proc.err)
	}
}

func awaitFailedInferenceMove(t *testing.T, m *managedRC) {
	t.Helper()
	if m == nil {
		t.Fatal("tick did not start a switch")
	}
	awaitManaged(t, m)
	var exit *exec.ExitError
	if !errors.As(m.err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("switch exit = %v, want status 1", m.err)
	}
}

func TestHostsInferenceReloadKeepsRehandRunning(t *testing.T) {
	x := launcherTestSession(t)
	config := x.rt.ConfigPath()
	launcherWriteFile(t, config, "inference=old\n", PrivateFileMode)
	s := newHostsSupervisor(x.rt, config)
	s.reloadConfig(t.Context())

	// The child can exit successfully only after we release it following reload.
	cmd := exec.Command("/bin/sh", "-c", "read -r release", "rc", "stale", "--switch", "--rehand")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	m := &managedRC{process: cmd.Process, done: make(chan struct{})}
	go func() { m.err = cmd.Wait(); close(m.done) }()
	defer func() {
		if m.running() {
			m.signal(syscall.SIGKILL)
			awaitManaged(t, m)
		}
	}()
	s.move.proc, s.move.rehand = m, "stale"

	launcherWriteFile(t, config, "inference=replacement\n", PrivateFileMode)
	s.reloadConfig(t.Context())
	if s.asked != "replacement" {
		t.Fatalf("inference after reload = %q, want replacement", s.asked)
	}
	_, _ = io.WriteString(input, "release\n")
	awaitManaged(t, m)
	if m.err != nil {
		t.Fatalf("rehand did not survive inference reload: %v", m.err)
	}
}

func TestHostsInferenceReloadAfterSignaledSwitchLands(t *testing.T) {
	x := launcherTestSession(t)
	t.Setenv("TEST_XPROF_LANDS_ON_TERM", "1")
	t.Setenv("CCMORPH_NATIVE_TEST_BIN", x.rt.CorePath)
	x.rt.CorePath = writeAdapterTestCore(t, `if [ "$1" = --internal ]; then shift; fi; exec "$CCMORPH_NATIVE_TEST_BIN" -test.run '^TestNativeHostsChild$' -- "$@"`)
	config := x.rt.ConfigPath()
	now := time.Now()
	writeFileWithMtime(t, config, []byte("inference=xprof\n"), now)
	s := newHostsSupervisor(x.rt, config)
	t.Cleanup(s.shutdown)
	word := agentproxy.InferencePath(s.bridge)
	ready := map[string]EdgeRecord{"shared": {}}
	s.reloadConfig(t.Context())
	s.tendInference(now, ready)
	old := s.move.proc
	if old == nil {
		t.Fatal("initial reload did not start xprof")
	}
	waitHostsLog(t, old.log, "waiting for TERM before landing xprof")

	writeFileWithMtime(t, config, []byte("inference=yprof\n"), now.Add(time.Minute))
	s.reloadConfig(t.Context())
	awaitManaged(t, old)
	if got := ReadInference(word); got != "xprof" || old.err != nil {
		t.Fatalf("signaled switch landed %q, error %v; want xprof and success", got, old.err)
	}
	s.tendInference(now, ready)
	if s.applied == Some("yprof") || s.move.proc == nil || s.move.proc.args[1] != "yprof" {
		t.Fatalf("with xprof live, applied=%v, move=%v; want yprof to start, not already be applied", s.applied, s.move.proc != nil)
	}
	awaitManaged(t, s.move.proc)
	s.tendInference(now, ready)
	if got := ReadInference(word); got != "yprof" || s.applied != Some("yprof") {
		t.Fatalf("inference=%q, applied=%v; want yprof live and applied", got, s.applied)
	}
}

func TestHostsInferenceStartupWithNoConfiguredTarget(t *testing.T) {
	for _, tc := range []struct {
		name, live, want string
		applied          Optional[string]
	}{
		{"audit-34-r2-removed-while-down", "previous", "route", Some("previous")},
		{"never-configured", "manual", "manual", Optional[string]{}},
		{"previously-unset", "manual", "manual", Some("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := launcherTestSession(t)
			t.Setenv("CCMORPH_NATIVE_TEST_BIN", x.rt.CorePath)
			x.rt.CorePath = writeAdapterTestCore(t, `if [ "$1" = --internal ]; then shift; fi; exec "$CCMORPH_NATIVE_TEST_BIN" -test.run '^TestNativeHostsChild$' -- "$@"`)
			config := x.rt.ConfigPath()
			launcherWriteFile(t, config, "# no inference setting\n", PrivateFileMode)
			word := agentproxy.InferencePath(x.bridge)
			launcherWriteFile(t, word, tc.live+"\n", PrivateFileMode)
			if tc.applied.Set {
				launcherWriteFile(t, filepath.Join(x.bridge, "inference-wanted"), tc.applied.Value+"\n", PrivateFileMode)
			}

			s := newHostsSupervisor(x.rt, config)
			t.Cleanup(s.shutdown)
			now := time.Now()
			s.cycle(t.Context(), now)
			if m := s.move.proc; m != nil {
				awaitManaged(t, m)
				if m.err != nil {
					t.Fatal(m.err)
				}
				s.cycle(t.Context(), now.Add(hostTick))
			}
			if got := ReadInference(word); got != tc.want {
				t.Fatalf("live inference = %q, want %q", got, tc.want)
			}
			if s.applied != Some("") {
				t.Fatalf("applied inference = %v, want recorded empty setting", s.applied)
			}
		})
	}
}

func TestHostsMainSignal(t *testing.T) {
	var helpOut bytes.Buffer
	if code := HostsMain([]string{"--help"}, "", &helpOut, io.Discard); code != 0 || !strings.Contains(helpOut.String(), "usage: ccmorph-rc-hosts") {
		t.Fatalf("help exit %d: %s", code, &helpOut)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			s := launcherTestSession(t)
			var output bytes.Buffer
			ctx, stop := context.WithTimeout(t.Context(), edgeReadyTimeout)
			defer stop()
			cmd := exec.CommandContext(ctx, s.rt.CorePath, "-test.run", "^TestNativeHostsChild$", "--", "supervisor", "--config", filepath.Join(t.TempDir(), "rc-hosts"))
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			path := agentproxy.HostedPath(s.bridge)
			waitHostsCondition(t, func() bool {
				r, err := ReadStateRecord[HostedRecord](path)
				return err == nil && r.Supervisor.Value.PID.Value == cmd.Process.Pid
			})
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("supervisor %v: %v (%s)", sig, err, &output)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("hosted file remained after %v: %v", sig, err)
			}
		})
	}
}

func TestIsOurEdge(t *testing.T) {
	for _, tc := range []struct {
		cmd  []string
		want bool
	}{
		{[]string{"/tmp/ccmorph", "--internal", "rc", "a", "--edge", "--tier", "sonnet=test"}, true},
		{[]string{"/tmp/ccmorph", "--internal", "rc", "b", "--edge"}, false},
		{[]string{"/tmp/ccmorph", "--internal", "rc", "a", "--", "--edge"}, false},
		{[]string{"/tmp/ccmorph", "rc", "a", "--edge"}, false},
		{[]string{"/tmp/other", "--internal", "rc", "a", "--edge"}, false},
	} {
		if got := IsOurEdge(tc.cmd, "a"); got != tc.want {
			t.Errorf("match %q = %t, want %t", tc.cmd, got, tc.want)
		}
	}
}

func TestHostsSweepKeepsActiveLogs(t *testing.T) {
	x := launcherTestSession(t)
	s := newHostsSupervisor(x.rt, x.rt.ConfigPath())
	keep, old := filepath.Join(x.rt.LogRoot(), "kept.log"), filepath.Join(x.rt.LogRoot(), "old.log")
	now := time.Now()
	for _, path := range []string{keep, old} {
		launcherWriteFile(t, path, "log", PrivateFileMode)
		past := now.Add(-2 * hostLogAge)
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	s.hosts["kept"] = &managedRC{log: keep}
	s.sweepLogs(now)
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old log remains: %v", err)
	}
}

func waitHostsCondition(t *testing.T, condition func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), edgeReadyTimeout)
	defer cancel()
	if err := pollUntil(ctx, nil, func() (bool, error) { return condition(), nil }); err != nil {
		t.Fatal(err)
	}
}

func waitHostsLog(t *testing.T, path, line string) {
	t.Helper()
	waitHostsCondition(t, func() bool { b, _ := os.ReadFile(path); return strings.Contains(string(b), line) })
}

func awaitManaged(t *testing.T, m *managedRC) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hostGrace)
	defer cancel()
	select {
	case <-m.done:
	case <-ctx.Done():
		t.Fatal("managed child did not exit")
	}
}

// Keep the real launcher argv visible to the kernel for edge adoption, while
// routing the copied test binary to the existing child fixture in Go.
func init() {
	if filepath.Base(os.Args[0]) == "ccmorph" && len(os.Args) > 2 && os.Args[1] == "--internal" && os.Args[2] == "rc" {
		os.Args = append([]string{os.Args[0], "-test.run=^TestNativeHostsChild$", "--"}, os.Args[2:]...)
	}
}

func TestNativeHostsChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 >= len(os.Args) {
		return
	}
	args := os.Args[i+1:]
	if args[0] == "supervisor" {
		os.Exit(HostsMain(args[1:], "", os.Stdout, os.Stderr))
	}
	if args[0] != "rc" {
		t.Fatalf("unexpected command: %q", args)
	}
	paths, err := ResolveState(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	if slices.Contains(args, "--switch") {
		if args[1] == "xprof" && os.Getenv("TEST_XPROF_LANDS_ON_TERM") == "1" {
			fmt.Fprintln(os.Stdout, "waiting for TERM before landing xprof")
			<-signals
		}
		_, edge := agentproxy.SwitchEdge(paths.Edges)
		if edge != nil {
			pid, started := int(edge["pid"].(float64)), edge["started"].(string)
			held := HeldRecord{Edge: Some(pid), EdgeStarted: Some(started), Profiles: Some(ProfileIDs{args[1]: Some("test")})}
			if err := WriteStateRecord(agentproxy.HeldPath(agentproxy.BridgeDir(paths.StateRoot), pid), held, AtomicWriteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Fprintln(os.Stdout, "switch", strings.Join(args[1:], " "))
		if !slices.Contains(args, "--rehand") {
			if err := WriteInference(args[1], agentproxy.InferencePath(agentproxy.BridgeDir(paths.StateRoot))); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	if slices.Contains(args, "--edge") {
		serveNativeHostsChildEdge(t, paths, args)
	} else {
		fmt.Fprintln(os.Stdout, "host", strings.Join(args[slices.Index(args, "--")+1:], " "))
	}
	<-signals
}

func serveNativeHostsChildEdge(t *testing.T, paths StatePaths, args []string) {
	t.Helper()
	l := launcherTestListener(t)
	ca := filepath.Join(agentproxy.BridgeDir(paths.StateRoot), "edge-ca", "ca.pem")
	launcherWriteFile(t, ca, "test CA", PrivateFileMode)
	launch, err := ParseLauncherArgs(args[1:])
	if err != nil {
		t.Fatal(err)
	}
	tiers := make(TierMap)
	for _, pin := range launch.Tiers {
		tier, model, _ := strings.Cut(pin, "=")
		tiers[tier] = model
	}
	rec := EdgeRecord{PID: Some(os.Getpid()), Port: Some(l.Addr().(*net.TCPAddr).Port), CA: Some(ca), Route: Some(args[1]), Tiers: Some(tiers)}
	if err := WriteStateRecord(filepath.Join(paths.Edges, agentproxy.EdgeName(args[1])+".json"), rec, AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
		t.Fatal(err)
	}
}

func TestHostsMainAnchorsRelativeRootsAcrossFolderDir(t *testing.T) {
	for _, tc := range []struct {
		name, envKey, rel, wantSub string
	}{
		{"relative CCMORPH_HOME", "CCMORPH_HOME", "rel-home", "config"},
		{"relative CCMORPH_STATE_DIR", "CCMORPH_STATE_DIR", "rel-state", ""},
		{"relative XDG_CONFIG_HOME", "XDG_CONFIG_HOME", "rel-xdg", "ccmorph"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origWD, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			workDir := t.TempDir()
			hostDir := t.TempDir()
			if err := os.Chdir(workDir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWD) })
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}

			t.Setenv("CCMORPH_HOME", "")
			t.Setenv("CCMORPH_STATE_DIR", "")
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv(tc.envKey, tc.rel)

			var out bytes.Buffer
			if code := HostsMain([]string{"--help"}, "", &out, io.Discard); code != 0 {
				t.Fatalf("HostsMain(--help) = %d", code)
			}
			wantAnchored := filepath.Join(cwd, tc.rel)
			if got := os.Getenv(tc.envKey); got != wantAnchored {
				t.Fatalf("%s = %q, want %q", tc.envKey, got, wantAnchored)
			}

			// A child host spawned in hostDir inherits the anchored absolute env
			// and resolves the exact same state root instead of hostDir/<rel>.
			logPath := filepath.Join(t.TempDir(), "child.log")
			m := &managedRC{
				folder: hostDir,
				log:    logPath,
				args:   []string{"-c", `printf '%s' "$` + tc.envKey + `"`},
			}
			if err := m.spawn("/bin/sh", time.Now()); err != nil {
				t.Fatalf("spawn failed: %v", err)
			}
			<-m.done
			gotEnv, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotEnv) != wantAnchored {
				t.Fatalf("child in %s saw %s=%q, want %q", hostDir, tc.envKey, string(gotEnv), wantAnchored)
			}
			wantRoot := wantAnchored
			if tc.wantSub != "" {
				wantRoot = filepath.Join(wantAnchored, tc.wantSub)
			}
			st, err := ResolveState(os.Getenv)
			if err != nil {
				t.Fatalf("ResolveState: %v", err)
			}
			if st.StateRoot != wantRoot {
				t.Fatalf("StateRoot = %q, want %q", st.StateRoot, wantRoot)
			}
		})
	}
}
