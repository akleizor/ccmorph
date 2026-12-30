package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/util/paths"
)

func testLauncher(t *testing.T) *launcher {
	t.Helper()
	dir := t.TempDir()
	return &launcher{
		dir:         dir,
		profileDirs: filepath.Join(dir, "profiles"),
		cache:       cacheState{confReads: map[string]*confMemo{}, storeReads: map[string]*storeMemo{}},
	}
}

func capturePrepareOutput(t *testing.T, f func() int) (stdout, stderr string, rc int) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	rc = f()
	os.Stdout, os.Stderr = oldOut, oldErr
	outW.Close()
	errW.Close()
	ob, err := io.ReadAll(outR)
	if err != nil {
		t.Fatal(err)
	}
	eb, err := io.ReadAll(errR)
	if err != nil {
		t.Fatal(err)
	}
	outR.Close()
	errR.Close()
	return string(ob), string(eb), rc
}

func withPrepareBounds(t *testing.T, timeout, grace time.Duration) {
	t.Helper()
	origTimeout, origGrace := prepareTimeout, prepareGrace
	prepareTimeout, prepareGrace = timeout, grace
	t.Cleanup(func() { prepareTimeout, prepareGrace = origTimeout, origGrace })
}

// prepareHookBlock is how long the blocking hook stays in its sleep before
// exiting on its own. It must stay well clear of every test's prepare
// timeout: when the block ends near the deadline, the hook races its own
// timeout, exits 0, and the launch continues as a success instead of being
// refused (#1999).
const prepareHookBlock = 30 * time.Second

// prepareRefusalOverhead bounds how long after the armed deadline killing the
// hook's process group and returning the refusal may take. It keeps the
// pre-#1999 1.6s budget: the deadline arms after the hook's started marker, so
// shell startup no longer consumes this margin.
const prepareRefusalOverhead = 1600 * time.Millisecond

func prepareHookSleepCmd() string {
	return "sleep " + strconv.Itoa(int(prepareHookBlock/time.Second))
}

func blockingPrepareHook(shellPID, childPID, started string) string {
	return prepareHookSleepCmd() + " & echo $! > " + paths.ShellSingleQuote(childPID) +
		"; echo $$ > " + paths.ShellSingleQuote(shellPID) +
		"; touch " + paths.ShellSingleQuote(started) + "; wait"
}

// prepareDeadlineArm records when the test-armed prepare deadline started
// counting; zero until the helper sees the hook's started marker.
type prepareDeadlineArm struct {
	at atomic.Int64
}

func (a *prepareDeadlineArm) since() (time.Duration, bool) {
	ns := a.at.Load()
	if ns == 0 {
		return 0, false
	}
	return time.Since(time.Unix(0, ns)), true
}

// withPrepareDeadlineAfterStart replaces prepareContext so the prepare timeout
// starts only after the hook writes its started marker. Shell startup can
// therefore take arbitrarily long on a loaded runner without the deadline
// firing before the hook exists, while the hook still gets the full timeout
// and is killed with its process group (#1999).
func withPrepareDeadlineAfterStart(t *testing.T, started string) *prepareDeadlineArm {
	t.Helper()
	orig := prepareContext
	arm := &prepareDeadlineArm{}
	prepareContext = func(parent context.Context, timeout time.Duration) (context.Context, context.CancelCauseFunc) {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithCancelCause(parent)
		go func() {
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
			arm.at.Store(time.Now().UnixNano())
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
				cancel(context.DeadlineExceeded)
			}
		}()
		return ctx, cancel
	}
	t.Cleanup(func() { prepareContext = orig })
	return arm
}

func readHookPID(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("blocking hook never started (missing %s): %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid hook pid %q in %s: %v", raw, path, err)
	}
	return pid
}

func waitPIDGone(pid int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertHookStopped(t *testing.T, shellPID, childPID int) {
	t.Helper()
	t.Cleanup(func() {
		_ = syscall.Kill(-shellPID, syscall.SIGKILL)
		_ = syscall.Kill(shellPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})
	if !waitPIDGone(shellPID, time.Second) {
		t.Errorf("blocking hook shell pid %d survived the timeout", shellPID)
	}
	if !waitPIDGone(childPID, time.Second) {
		t.Errorf("blocking hook child pid %d survived the timeout", childPID)
	}
}

func TestPrepareCmdTimeoutRefusesActivationAndLaunch(t *testing.T) {
	const (
		timeout = 400 * time.Millisecond
		grace   = 100 * time.Millisecond
		secret  = "canary-prepare-token"
	)
	if timeout >= prepareHookBlock {
		t.Fatalf("timeout %v must stay well under the hook's %v block, or the hook outruns the deadline and the launch succeeds", timeout, prepareHookBlock)
	}

	hookWithSecret := func(shellPID, childPID, started string) string {
		return "HOOK_ACCESS_TOKEN=" + secret + "; " + blockingPrepareHook(shellPID, childPID, started)
	}
	assertRefusalHidesHook := func(t *testing.T, where, text, hook string) {
		t.Helper()
		for _, leak := range []string{hook, secret, "sh -c", prepareHookSleepCmd()} {
			if strings.Contains(text, leak) {
				t.Errorf("%s disclosed the prepare_cmd body (%q):\n%s", where, leak, text)
			}
		}
	}

	t.Run("activation", func(t *testing.T) {
		withPrepareBounds(t, timeout, grace)
		l := testLauncher(t)
		l.logPath = filepath.Join(l.dir, "launch.log")
		if err := os.WriteFile(filepath.Join(l.dir, "active"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		shellPIDFile := filepath.Join(l.dir, "shell.pid")
		childPIDFile := filepath.Join(l.dir, "child.pid")
		started := filepath.Join(l.dir, "started")
		hook := hookWithSecret(shellPIDFile, childPIDFile, started)
		conf := strings.Join([]string{
			"type=sub",
			"email=a",
			"prepare_cmd=" + hook,
			"",
		}, "\n")
		if err := os.WriteFile(filepath.Join(l.dir, "stuck.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}

		arm := withPrepareDeadlineAfterStart(t, started)
		stdout, stderr, rc := capturePrepareOutput(t, func() int {
			return l.verbs().use([]string{"stuck"})
		})
		elapsed, armed := arm.since()
		if !armed {
			t.Fatalf("activation prepare deadline was never armed: the hook never wrote its started marker")
		}
		if elapsed >= timeout+prepareRefusalOverhead {
			t.Errorf("activation took %v after the deadline was armed, want a refusal bounded by the %v deadline", elapsed, timeout)
		}
		if rc == 0 {
			t.Errorf("activation returned 0 after prepare_cmd timeout; want a nonzero refusal")
		}
		if _, err := os.Stat(started); err != nil {
			t.Fatalf("blocking hook never wrote its started marker: %v", err)
		}
		shellPID := readHookPID(t, shellPIDFile)
		childPID := readHookPID(t, childPIDFile)
		for _, want := range []string{
			"prepare_cmd for 'stuck' timed out after " + timeout.String(),
			"Fix or remove prepare_cmd in " + l.conf("stuck"),
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("activation stderr missing %q:\n%s", want, stderr)
			}
		}
		assertRefusalHidesHook(t, "activation stderr", stderr, hook)
		if logData, err := os.ReadFile(l.logPath); err != nil {
			t.Errorf("activation refusal was not logged at %s: %v", l.logPath, err)
		} else {
			if !strings.Contains(string(logData), "prepare_cmd for 'stuck' timed out") {
				t.Errorf("launch log missing the timeout refusal:\n%s", logData)
			}
			assertRefusalHidesHook(t, "launch log", string(logData), hook)
		}
		if stdout != "" {
			t.Errorf("activation wrote to stdout during prepare_cmd timeout: %q", stdout)
		}
		active, err := os.ReadFile(filepath.Join(l.dir, "active"))
		if err != nil || string(active) != "keep\n" {
			t.Errorf("active changed to %q (%v) after prepare_cmd timeout, want %q", active, err, "keep\n")
		}
		assertHookStopped(t, shellPID, childPID)
	})

	t.Run("session launch", func(t *testing.T) {
		withPrepareBounds(t, timeout, grace)
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		shellPIDFile := filepath.Join(dir, "shell.pid")
		childPIDFile := filepath.Join(dir, "child.pid")
		started := filepath.Join(dir, "started")
		hook := hookWithSecret(shellPIDFile, childPIDFile, started)

		bin := t.TempDir()
		claudeLog := filepath.Join(bin, "claude.called")
		claudeStub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + paths.ShellSingleQuote(claudeLog) + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(claudeStub), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

		asked := 0
		savedReach := reachListing
		reachListing = func(ctx context.Context, base, key, via string, strip []string, progress func()) ops.Reach {
			asked++
			return ops.Reach{Why: "no answer", Waited: true}
		}
		t.Cleanup(func() { reachListing = savedReach })

		conf := strings.Join([]string{
			"type=apikey",
			"base_url=http://127.0.0.1:9",
			"api_key=k",
			"prepare_cmd=" + hook,
			"",
		}, "\n")
		state, profiles := gatewayProfile(t, "stuckgw", conf)
		libexec, calls := coreCalls(t)

		arm := withPrepareDeadlineAfterStart(t, started)
		var stderr string
		stdout, _, rc := capturePrepareOutput(t, func() int {
			var gotRC int
			gotRC, stderr = launchAs(t, false, state, profiles, libexec, "stuckgw", nil)
			return gotRC
		})
		elapsed, armed := arm.since()
		if !armed {
			t.Fatalf("session launch prepare deadline was never armed: the hook never wrote its started marker")
		}
		if elapsed >= timeout+prepareRefusalOverhead {
			t.Errorf("session launch took %v after the deadline was armed, want a refusal bounded by the %v deadline", elapsed, timeout)
		}
		if rc == 0 {
			t.Errorf("session launch returned 0 after prepare_cmd timeout; want a nonzero refusal")
		}
		if _, err := os.Stat(started); err != nil {
			t.Fatalf("blocking hook never wrote its started marker: %v", err)
		}
		shellPID := readHookPID(t, shellPIDFile)
		childPID := readHookPID(t, childPIDFile)
		for _, want := range []string{
			"prepare_cmd for 'stuckgw' timed out after " + timeout.String(),
			"Fix or remove prepare_cmd in " + filepath.Join(state, "stuckgw.conf"),
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("session launch stderr missing %q:\n%s", want, stderr)
			}
		}
		assertRefusalHidesHook(t, "session launch stderr", stderr, hook)
		if stdout != "" {
			t.Errorf("session launch wrote to stdout during prepare_cmd timeout: %q", stdout)
		}
		if asked != 0 {
			t.Errorf("session launch asked the gateway %d time(s) after prepare_cmd timed out", asked)
		}
		if _, err := os.Stat(claudeLog); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Claude was launched after prepare_cmd timed out (stat %s: %v)", claudeLog, err)
		}
		if adapterStarted(calls()) {
			t.Errorf("the adapter started after prepare_cmd timed out:\n%s", calls())
		}
		assertHookStopped(t, shellPID, childPID)
	})
}

// TestPrepareTimeoutDeadlineStartsAfterHookStarted pins the startup
// synchronization from #1999: a hook whose startup takes longer than the whole
// prepare timeout still writes its marker and is killed, because the deadline
// does not arm until that marker exists. Without the synchronization the 20ms
// deadline fires during the 100ms startup and the marker is missing.
func TestPrepareTimeoutDeadlineStartsAfterHookStarted(t *testing.T) {
	const (
		timeout    = 20 * time.Millisecond
		grace      = 100 * time.Millisecond
		startDelay = 0.1
	)
	withPrepareBounds(t, timeout, grace)
	l := testLauncher(t)
	shellPIDFile := filepath.Join(l.dir, "shell.pid")
	childPIDFile := filepath.Join(l.dir, "child.pid")
	started := filepath.Join(l.dir, "started")
	hook := "sleep " + strconv.FormatFloat(startDelay, 'f', -1, 64) + "; " +
		blockingPrepareHook(shellPIDFile, childPIDFile, started)
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=" + hook,
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "stuck.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	arm := withPrepareDeadlineAfterStart(t, started)
	_, stderr, rc := capturePrepareOutput(t, func() int {
		return l.verbs().use([]string{"stuck"})
	})
	elapsed, armed := arm.since()
	if !armed {
		t.Fatalf("prepare timeout never armed: the hook's started marker is missing:\n%s", stderr)
	}
	if elapsed >= timeout+prepareRefusalOverhead {
		t.Errorf("prepare refusal took %v after the deadline was armed, want a refusal bounded by the %v deadline", elapsed, timeout)
	}
	if rc == 0 {
		t.Errorf("use returned 0 after prepare_cmd timeout; want a nonzero refusal")
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("blocking hook never wrote its started marker: %v", err)
	}
	shellPID := readHookPID(t, shellPIDFile)
	childPID := readHookPID(t, childPIDFile)
	assertHookStopped(t, shellPID, childPID)
	if !strings.Contains(stderr, "prepare_cmd for 'stuck' timed out after "+timeout.String()) {
		t.Errorf("stderr missing timeout refusal:\n%s", stderr)
	}
}

func TestPrepareCmdKeepsStdoutCleanAndSuccessStillWorks(t *testing.T) {
	l := testLauncher(t)
	marker := filepath.Join(l.dir, "ran")
	hook := "echo hook-noise; printf '%s' \"$CCMORPH_PROFILE\" > " + paths.ShellSingleQuote(marker)
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=" + hook,
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "local.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, rc := capturePrepareOutput(t, func() int {
		return l.verbs().use([]string{"local"})
	})
	if rc != 0 {
		t.Fatalf("use returned %d, want 0; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stdout, "Default set") || strings.Contains(stdout, "hook-noise") {
		t.Errorf("activation stdout must stay clean of hook output, got %q", stdout)
	}
	if !strings.Contains(stderr, "hook-noise") {
		t.Errorf("activation stderr missing hook output: %q", stderr)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "local" {
		t.Errorf("marker = %q (%v), want \"local\"", got, err)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	var plan *launchPlan
	stdout, stderr, rc = capturePrepareOutput(t, func() int {
		var gotRC int
		plan, gotRC = l.controller().resolveLaunch("local", false, false, nil)
		return gotRC
	})
	if rc != 0 || plan == nil {
		t.Fatalf("session launch resolve returned plan=%v rc=%d, want a plan and 0; stderr:\n%s", plan, rc, stderr)
	}
	if stdout != "" {
		t.Errorf("session launch wrote hook output to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "hook-noise") {
		t.Errorf("session launch stderr missing hook output: %q", stderr)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "local" {
		t.Errorf("session launch marker = %q (%v), want \"local\"", got, err)
	}
}

func TestUseRunsPrepareCmdWithProfileEnvAndAbortsOnFailure(t *testing.T) {
	l := testLauncher(t)
	marker := filepath.Join(l.dir, "ran")
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=printf '%s' \"$CCMORPH_PROFILE\" > '" + marker + "'",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "local.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := l.verbs().use([]string{"local"}); rc != 0 {
		t.Fatalf("use returned %d, want 0", rc)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "local" {
		t.Fatalf("marker = %q (%v), want \"local\"", got, err)
	}
	active, err := os.ReadFile(filepath.Join(l.dir, "active"))
	if err != nil || strings.TrimSpace(string(active)) != "local" {
		t.Fatalf("active = %q (%v), want \"local\"", active, err)
	}

	failConf := strings.Join([]string{
		"type=sub",
		"email=b",
		"prepare_cmd=exit 7",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "broken.conf"), []byte(failConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := l.verbs().use([]string{"broken"}); rc == 0 {
		t.Fatal("use succeeded despite failing prepare_cmd")
	}
	// Failing prepare_cmd must not overwrite the previously active profile.
	active, _ = os.ReadFile(filepath.Join(l.dir, "active"))
	if strings.TrimSpace(string(active)) != "local" {
		t.Fatalf("active changed to %q after failed prepare_cmd", active)
	}
}

func TestResolveLaunchSkipsPrepareCmdWhenNoSessionOpens(t *testing.T) {
	l := testLauncher(t)
	marker := filepath.Join(l.dir, "ran")
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=touch '" + marker + "'",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "local.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rc := l.controller().resolveLaunch("local", false, false, []string{"--version"}); rc != 0 {
		t.Fatalf("resolveLaunch(--version) returned %d, want 0", rc)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("prepare_cmd ran for --version (no session opened)")
	}
	if plan, rc := l.controller().resolveLaunch("local", false, false, nil); plan == nil || rc != 0 {
		t.Fatalf("resolveLaunch(session) returned plan=%v rc=%d", plan, rc)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("prepare_cmd did not run when opening a session: %v", err)
	}
}
