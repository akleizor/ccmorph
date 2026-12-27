package rc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

type testFIFOSignal struct {
	path   string
	events chan string
}

func newTestFIFOSignal(t *testing.T) *testFIFOSignal {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signal.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
	sig := &testFIFOSignal{path: path, events: make(chan string, 1)}
	go func() {
		f, err := os.OpenFile(path, os.O_RDONLY, 0)
		if err != nil {
			sig.events <- "open error: " + err.Error()
			return
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			sig.events <- "read error: " + err.Error()
			return
		}
		sig.events <- string(data)
	}()
	return sig
}

func (s *testFIFOSignal) wait(t *testing.T) string {
	t.Helper()
	select {
	case got := <-s.events:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for FIFO signal %s", s.path)
		return ""
	}
}

func (s *testFIFOSignal) none(t *testing.T) {
	t.Helper()
	select {
	case got := <-s.events:
		t.Fatalf("unexpected FIFO signal %q on %s", got, s.path)
	default:
	}
}

func writeAdapterTestCore(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "core")
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatalf("write fake core %s: %v", path, err)
	}
	return path
}

const fakeAdapterEnv = "CCMORPH_TEST_FAKE_ADAPTER"

func writeFIFOLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintln(f, line)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// maybeRunFakeAdapter runs the test binary as a deterministic fake adapter
// child when CCMORPH_TEST_FAKE_ADAPTER=1 is set. Registering signal.Notify
// before emitting readiness avoids macOS /bin/sh (bash 3.2) trap/wait races
// when SIGTERM arrives around readiness publication or during wait.
func maybeRunFakeAdapter() {
	if os.Getenv(fakeAdapterEnv) != "1" {
		return
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)

	if path := os.Getenv("TEST_ARGS_FILE"); path != "" {
		var b strings.Builder
		for _, arg := range os.Args[1:] {
			b.WriteString(arg)
			b.WriteByte('\n')
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if path := os.Getenv("TEST_STDIN_FILE"); path != "" {
		probe := "notty"
		if util.IsTerminal(int(os.Stdin.Fd())) {
			probe = "tty"
		}
		if err := os.WriteFile(path, []byte(probe), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if line := os.Getenv("TEST_STDERR_LINE"); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
	if line := os.Getenv("TEST_STDOUT_LINE"); line != "" {
		fmt.Fprintln(os.Stdout, line)
	}
	if fifo := os.Getenv("TEST_SIGNAL_FIFO"); fifo != "" {
		text := os.Getenv("TEST_SIGNAL_TEXT")
		if text == "" {
			text = "ready"
		}
		if err := writeFIFOLine(fifo, text); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if termFIFO := os.Getenv("TEST_TERM_FIFO"); termFIFO != "" {
		<-sigCh
		if err := writeFIFOLine(termFIFO, "term"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func fakeAdapterExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return exe
}

type adapterTestClock struct {
	mu      sync.Mutex
	now     time.Time
	tick    chan time.Time
	started chan struct{}
}

func newAdapterTestClock() *adapterTestClock {
	return &adapterTestClock{
		now:     time.Unix(1000, 0),
		tick:    make(chan time.Time),
		started: make(chan struct{}),
	}
}

func (c *adapterTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *adapterTestClock) SetNow(at time.Time) {
	c.mu.Lock()
	c.now = at
	c.mu.Unlock()
}

func (c *adapterTestClock) Ticker(time.Duration) (<-chan time.Time, func()) {
	close(c.started)
	return c.tick, func() {}
}

type adapterStartResult struct {
	url AdapterURL
	err error
}

func (c *adapterTestClock) sendTick(t *testing.T, results <-chan adapterStartResult, at time.Time) adapterStartResult {
	t.Helper()
	select {
	case <-c.started:
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("adapter startup never created its readiness ticker")
	}
	c.SetNow(at)
	select {
	case c.tick <- time.Time{}:
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("adapter startup did not take the readiness tick")
	}
	select {
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("adapter startup did not return after the readiness tick")
		return adapterStartResult{}
	}
}

func startAdapterAsync(sess *AdapterSession, route string, parentPID int, env map[string]string) <-chan adapterStartResult {
	results := make(chan adapterStartResult, 1)
	go func() {
		url, err := sess.StartAdapter(route, parentPID, env)
		results <- adapterStartResult{url: url, err: err}
	}()
	return results
}

func adapterWaitResult(t *testing.T, results <-chan adapterStartResult, seconds int) adapterStartResult {
	t.Helper()
	select {
	case res := <-results:
		return res
	case <-time.After(time.Duration(seconds) * time.Second):
		t.Fatal("adapter startup did not return")
		return adapterStartResult{}
	}
}

func TestAdapterParseReadiness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		line    string
		kind    AdapterReadinessKind
		port    int
		reason  string
		wantErr bool
	}{
		{name: "port", line: "PORT=4242", kind: AdapterReadinessPort, port: 4242},
		{name: "port trimmed", line: "PORT= 80 ", kind: AdapterReadinessPort, port: 80},
		{name: "port plus", line: "PORT=+8080", kind: AdapterReadinessPort, port: 8080},
		{name: "port zero", line: "PORT=0", wantErr: true},
		{name: "port high", line: "PORT=65536", wantErr: true},
		{name: "port negative", line: "PORT=-1", wantErr: true},
		{name: "port empty", line: "PORT=", wantErr: true},
		{name: "port text", line: "PORT=abc", wantErr: true},
		{name: "exit", line: "EXIT=no route for work", kind: AdapterReadinessExit, reason: "no route for work"},
		{name: "exit empty", line: "EXIT=", kind: AdapterReadinessExit},
		{name: "empty", line: "", kind: AdapterReadinessNone},
		{name: "other", line: "hello", kind: AdapterReadinessNone},
		{name: "prefix only", line: "PORT", kind: AdapterReadinessNone},
		{name: "leading space", line: " PORT=80", kind: AdapterReadinessNone},
		{name: "exit with space", line: " EXIT=no", kind: AdapterReadinessNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAdapterReadiness(tc.line)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseAdapterReadiness(%q) error = nil, want error", tc.line)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAdapterReadiness(%q): %v", tc.line, err)
			}
			if got.Kind != tc.kind || got.Port != tc.port || got.Reason != tc.reason {
				t.Fatalf("ParseAdapterReadiness(%q) = %+v, want kind %v port %d reason %q",
					tc.line, got, tc.kind, tc.port, tc.reason)
			}
		})
	}
}

func TestAdapterSessionFromRuntime(t *testing.T) {
	fixed := time.Unix(42, 0)
	var reported bytes.Buffer
	rt := &Runtime{
		CorePath:  "core-path",
		Stderr:    &reported,
		Now:       func() time.Time { return fixed },
		StateRoot: func() string { return "state-root" },
		LogRoot:   func() string { return "log-root" },
	}
	sess := NewAdapterSession(rt)
	if sess.CorePath != "core-path" || sess.StateRoot != "state-root" || sess.LogRoot != "log-root" {
		t.Fatalf("NewAdapterSession fields = %+v", sess)
	}
	if sess.Now == nil || !sess.Now().Equal(fixed) {
		t.Fatalf("NewAdapterSession Now not wired to runtime clock")
	}
	sess.Report("ccmorph-rc: test report")
	if reported.String() != "ccmorph-rc: test report\n" {
		t.Fatalf("NewAdapterSession Report wrote %q", reported.String())
	}
	if empty := NewAdapterSession(nil); empty.CorePath != "" || empty.StateRoot != "" || empty.LogRoot != "" || empty.Now != nil || empty.Report != nil {
		t.Fatalf("NewAdapterSession(nil) = %+v, want zero session", empty)
	}
	fallback := &AdapterSession{StateRoot: "state-root"}
	wantLogs := newLogicalPath("state-root").join("profiles", ".rc-bridge", "logs").String()
	if got := fallback.logRoot(); got != wantLogs {
		t.Fatalf("fallback logRoot = %q, want %q", got, wantLogs)
	}
}

func TestAdapterReadiness(t *testing.T) {
	for _, tc := range []struct {
		name      string
		route     string
		conf      string
		wantArgs  []string
		wantModel bool
	}{
		{
			name:  "with model and parent pid",
			route: "work",
			conf:  "type=sub\nemail=dev@example.com\nmodel=claude-test[1m]\n",
			wantArgs: []string{
				"adapter", "work", "--auto", "--parent-pid", "4321", "--model", "claude-test[1m]",
			},
		},
		{
			name:  "without model",
			route: "plain",
			conf:  "type=sub\nemail=dev@example.com\n",
			wantArgs: []string{
				"adapter", "plain", "--auto", "--parent-pid", "4321",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateRoot := t.TempDir()
			writeTestFile(t, filepath.Join(stateRoot, tc.route+".conf"), tc.conf)
			logRoot := filepath.Join(t.TempDir(), "logs")
			tempDir := t.TempDir()
			argsFile := filepath.Join(t.TempDir(), "args")
			stdinFile := filepath.Join(t.TempDir(), "stdin")
			readySig := newTestFIFOSignal(t)
			termSig := newTestFIFOSignal(t)
			env := map[string]string{
				fakeAdapterEnv:     "1",
				"TEST_ARGS_FILE":   argsFile,
				"TEST_STDIN_FILE":  stdinFile,
				"TEST_STDERR_LINE": "adapter stderr line",
				"TEST_STDOUT_LINE": "PORT=4242",
				"TEST_SIGNAL_FIFO": readySig.path,
				"TEST_SIGNAL_TEXT": "ready",
				"TEST_TERM_FIFO":   termSig.path,
			}
			core := fakeAdapterExe(t)
			clock := newAdapterTestClock()
			sess := &AdapterSession{
				CorePath:  core,
				StateRoot: stateRoot,
				LogRoot:   logRoot,
				TempDir:   tempDir,
				Now:       clock.Now,
				Ticker:    clock.Ticker,
			}
			results := startAdapterAsync(sess, tc.route, 4321, env)
			if got := readySig.wait(t); strings.TrimSpace(got) != "ready" {
				t.Fatalf("fake child readiness signal = %q", got)
			}
			res := clock.sendTick(t, results, time.Unix(1000, 0).Add(time.Second))
			if res.err != nil {
				t.Fatalf("StartAdapter: %v", res.err)
			}
			if res.url.URL != "http://127.0.0.1:4242" || res.url.PID <= 0 {
				t.Fatalf("AdapterURL = %+v", res.url)
			}
			t.Cleanup(func() {
				_ = syscall.Kill(res.url.PID, syscall.SIGTERM)
				_ = termSig.wait(t)
			})
			if err := syscall.Kill(res.url.PID, 0); err != nil {
				t.Fatalf("adapter pid %d is not alive: %v", res.url.PID, err)
			}

			data, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read args file: %v", err)
			}
			gotArgs := pySplitLines(string(data))
			if strings.Join(gotArgs, "\n") != strings.Join(tc.wantArgs, "\n") {
				t.Fatalf("adapter argv = %q, want %q", gotArgs, tc.wantArgs)
			}
			stdin, err := os.ReadFile(stdinFile)
			if err != nil {
				t.Fatalf("read stdin probe: %v", err)
			}
			if string(stdin) != "notty" {
				t.Fatalf("adapter stdin was a tty: %q", stdin)
			}

			logPath := filepath.Join(logRoot, "adapter-"+tc.route+".log")
			logData, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read adapter log %s: %v", logPath, err)
			}
			if !strings.Contains(string(logData), "adapter stderr line") {
				t.Fatalf("adapter log = %q, want child stderr", logData)
			}
			logInfo, err := os.Stat(logPath)
			if err != nil {
				t.Fatalf("stat adapter log: %v", err)
			}
			if logInfo.Mode().Perm() != 0o600 {
				t.Fatalf("adapter log mode = %#o, want 0600", logInfo.Mode().Perm())
			}
			logDirInfo, err := os.Stat(logRoot)
			if err != nil {
				t.Fatalf("stat adapter log dir: %v", err)
			}
			if logDirInfo.Mode().Perm() != 0o700 {
				t.Fatalf("adapter log dir mode = %#o, want 0700", logDirInfo.Mode().Perm())
			}
			entries, err := os.ReadDir(tempDir)
			if err != nil {
				t.Fatalf("read readiness temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("readiness temp files left behind: %v", entries)
			}
		})
	}
}

func TestAdapterExplicitExit(t *testing.T) {
	termSig := newTestFIFOSignal(t)
	readySig := newTestFIFOSignal(t)
	env := map[string]string{
		fakeAdapterEnv:     "1",
		"TEST_STDOUT_LINE": "EXIT=no route for work",
		"TEST_SIGNAL_FIFO": readySig.path,
		"TEST_SIGNAL_TEXT": "ready",
		"TEST_TERM_FIFO":   termSig.path,
	}
	core := fakeAdapterExe(t)
	tempDir := t.TempDir()
	clock := newAdapterTestClock()
	sess := &AdapterSession{
		CorePath:  core,
		StateRoot: t.TempDir(),
		LogRoot:   filepath.Join(t.TempDir(), "logs"),
		TempDir:   tempDir,
		Now:       clock.Now,
		Ticker:    clock.Ticker,
	}
	results := startAdapterAsync(sess, "work", 4321, env)
	if got := readySig.wait(t); strings.TrimSpace(got) != "ready" {
		t.Fatalf("fake child readiness signal = %q", got)
	}
	res := clock.sendTick(t, results, time.Unix(1000, 0).Add(time.Second))
	if res.err == nil || !strings.Contains(res.err.Error(), "adapter declined: no route for work") {
		t.Fatalf("StartAdapter error = %v, want declined refusal", res.err)
	}
	if res.url != (AdapterURL{}) {
		t.Fatalf("declined URL = %+v, want zero", res.url)
	}
	if got := termSig.wait(t); strings.TrimSpace(got) != "term" {
		t.Fatalf("termination signal = %q, want term", got)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("read readiness temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("readiness temp files left behind: %v", entries)
	}
}

func TestAdapterMissingOutput(t *testing.T) {
	for _, code := range []int{0, 3} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			core := writeAdapterTestCore(t, fmt.Sprintf("exit %d", code))
			tempDir := t.TempDir()
			clock := newAdapterTestClock()
			sess := &AdapterSession{
				CorePath:  core,
				StateRoot: t.TempDir(),
				LogRoot:   filepath.Join(t.TempDir(), "logs"),
				TempDir:   tempDir,
				Now:       clock.Now,
				Ticker:    clock.Ticker,
			}
			results := startAdapterAsync(sess, "work", 4321, map[string]string{})
			res := adapterWaitResult(t, results, 5)
			want := fmt.Sprintf("adapter exited without a port (rc=%d)", code)
			if res.err == nil || !strings.Contains(res.err.Error(), want) {
				t.Fatalf("StartAdapter error = %v, want %q", res.err, want)
			}
			entries, err := os.ReadDir(tempDir)
			if err != nil {
				t.Fatalf("read readiness temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("readiness temp files left behind: %v", entries)
			}
		})
	}
}

func TestAdapterTimeout(t *testing.T) {
	termSig := newTestFIFOSignal(t)
	readySig := newTestFIFOSignal(t)
	env := map[string]string{
		fakeAdapterEnv:     "1",
		"TEST_SIGNAL_FIFO": readySig.path,
		"TEST_SIGNAL_TEXT": "started",
		"TEST_TERM_FIFO":   termSig.path,
	}
	core := fakeAdapterExe(t)
	tempDir := t.TempDir()
	clock := newAdapterTestClock()
	sess := &AdapterSession{
		CorePath:  core,
		StateRoot: t.TempDir(),
		LogRoot:   filepath.Join(t.TempDir(), "logs"),
		TempDir:   tempDir,
		Now:       clock.Now,
		Ticker:    clock.Ticker,
	}
	results := startAdapterAsync(sess, "work", 4321, env)
	if got := readySig.wait(t); strings.TrimSpace(got) != "started" {
		t.Fatalf("fake child started signal = %q", got)
	}
	res := clock.sendTick(t, results, time.Unix(1000, 0).Add(AdapterStartTimeout))
	if res.err == nil || !strings.Contains(res.err.Error(), "adapter did not become ready within 120s") {
		t.Fatalf("StartAdapter error = %v, want 120s timeout", res.err)
	}
	if res.url != (AdapterURL{}) {
		t.Fatalf("timed-out URL = %+v, want zero", res.url)
	}
	if got := termSig.wait(t); strings.TrimSpace(got) != "term" {
		t.Fatalf("termination signal = %q, want term", got)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("read readiness temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("readiness temp files left behind: %v", entries)
	}
}

func TestAdapterFailedStartup(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-core")
	nonExec := filepath.Join(t.TempDir(), "nonexec-core")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatalf("write non-executable core: %v", err)
	}
	for _, tc := range []struct {
		name string
		core string
	}{
		{name: "missing executable", core: missing},
		{name: "non-executable file", core: nonExec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			sess := &AdapterSession{
				CorePath:  tc.core,
				StateRoot: t.TempDir(),
				LogRoot:   filepath.Join(t.TempDir(), "logs"),
				TempDir:   tempDir,
			}
			url, err := sess.StartAdapter("work", 4321, map[string]string{})
			if err == nil || !strings.Contains(err.Error(), "adapter start failed") {
				t.Fatalf("StartAdapter error = %v, want startup failure", err)
			}
			if url != (AdapterURL{}) {
				t.Fatalf("failed startup URL = %+v, want zero", url)
			}
			entries, err := os.ReadDir(tempDir)
			if err != nil {
				t.Fatalf("read readiness temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("readiness temp files left behind: %v", entries)
			}
		})
	}
}

func TestAdapterMalformedReadiness(t *testing.T) {
	termSig := newTestFIFOSignal(t)
	readySig := newTestFIFOSignal(t)
	env := map[string]string{
		fakeAdapterEnv:     "1",
		"TEST_STDOUT_LINE": "PORT=not-a-port",
		"TEST_SIGNAL_FIFO": readySig.path,
		"TEST_SIGNAL_TEXT": "ready",
		"TEST_TERM_FIFO":   termSig.path,
	}
	core := fakeAdapterExe(t)
	tempDir := t.TempDir()
	clock := newAdapterTestClock()
	sess := &AdapterSession{
		CorePath:  core,
		StateRoot: t.TempDir(),
		LogRoot:   filepath.Join(t.TempDir(), "logs"),
		TempDir:   tempDir,
		Now:       clock.Now,
		Ticker:    clock.Ticker,
	}
	results := startAdapterAsync(sess, "work", 4321, env)
	if got := readySig.wait(t); strings.TrimSpace(got) != "ready" {
		t.Fatalf("fake child readiness signal = %q", got)
	}
	res := clock.sendTick(t, results, time.Unix(1000, 0).Add(time.Second))
	if res.err == nil || !strings.Contains(res.err.Error(), "invalid adapter readiness port") {
		t.Fatalf("StartAdapter error = %v, want malformed port refusal", res.err)
	}
	if got := termSig.wait(t); strings.TrimSpace(got) != "term" {
		t.Fatalf("termination signal = %q, want term", got)
	}
}

func TestAdapterNonReadinessLineIgnored(t *testing.T) {
	termSig := newTestFIFOSignal(t)
	readySig := newTestFIFOSignal(t)
	env := map[string]string{
		fakeAdapterEnv:     "1",
		"TEST_STDOUT_LINE": "hello",
		"TEST_SIGNAL_FIFO": readySig.path,
		"TEST_SIGNAL_TEXT": "started",
		"TEST_TERM_FIFO":   termSig.path,
	}
	core := fakeAdapterExe(t)
	clock := newAdapterTestClock()
	sess := &AdapterSession{
		CorePath:  core,
		StateRoot: t.TempDir(),
		LogRoot:   filepath.Join(t.TempDir(), "logs"),
		TempDir:   t.TempDir(),
		Now:       clock.Now,
		Ticker:    clock.Ticker,
	}
	results := startAdapterAsync(sess, "work", 4321, env)
	if got := readySig.wait(t); strings.TrimSpace(got) != "started" {
		t.Fatalf("fake child started signal = %q", got)
	}
	select {
	case <-clock.started:
	case res := <-results:
		t.Fatalf("startup returned before polling: %v", res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("adapter startup never created its readiness ticker")
	}
	clock.SetNow(time.Unix(1000, 0).Add(time.Second))
	select {
	case clock.tick <- time.Time{}:
	case res := <-results:
		t.Fatalf("non-readiness line was not ignored: %v", res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup loop did not take the first poll")
	}
	clock.SetNow(time.Unix(1000, 0).Add(AdapterStartTimeout))
	var res adapterStartResult
	select {
	case clock.tick <- time.Time{}:
		res = adapterWaitResult(t, results, 5)
	case res = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("startup loop did not take the timeout poll")
	}
	if res.err == nil || !strings.Contains(res.err.Error(), "adapter did not become ready within 120s") {
		t.Fatalf("StartAdapter error = %v, want timeout after ignored line", res.err)
	}
	if got := termSig.wait(t); strings.TrimSpace(got) != "term" {
		t.Fatalf("termination signal = %q, want term", got)
	}
}

func TestAdapterPipeHygiene(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ADAPTER_PIPE") != "" {
		return
	}
	pidFile := filepath.Join(t.TempDir(), "adapter.pid")
	core := writeAdapterTestCore(t, `printf '%s\n' "$$" > "$ADAPTER_PID_FILE"
printf 'PORT=4567\n'
exec /bin/sleep 300`)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAdapterPipeHygieneDriver$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_ADAPTER_PIPE=1",
		"ADAPTER_PID_FILE="+pidFile,
		"ADAPTER_TEST_CORE="+core,
		"ADAPTER_TEST_STATE="+t.TempDir(),
		"ADAPTER_TEST_LOGS="+filepath.Join(t.TempDir(), "logs"),
		"ADAPTER_TEST_TMP="+t.TempDir(),
	)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("adapter kept the invoking command's output pipe open: stdout=%q stderr=%q", out.String(), errb.String())
	}
	if err != nil {
		t.Fatalf("driver failed: %v stdout=%q stderr=%q", err, out.String(), errb.String())
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read adapter pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("adapter pid file = %q, err %v", data, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGTERM) })
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("adapter pid %d must outlive the invoking command: %v", pid, err)
	}
}

func TestAdapterPipeHygieneDriver(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ADAPTER_PIPE") == "" {
		return
	}
	sess := &AdapterSession{
		CorePath:     os.Getenv("ADAPTER_TEST_CORE"),
		StateRoot:    os.Getenv("ADAPTER_TEST_STATE"),
		LogRoot:      os.Getenv("ADAPTER_TEST_LOGS"),
		TempDir:      os.Getenv("ADAPTER_TEST_TMP"),
		ReadyTimeout: 2 * time.Second,
		PollInterval: 5 * time.Millisecond,
	}
	url, err := sess.StartAdapter("work", os.Getpid(), nil)
	if err != nil {
		t.Fatalf("StartAdapter: %v", err)
	}
	fmt.Fprintf(os.Stdout, "URL=%s PID=%d\n", url.URL, url.PID)
}

func TestProviderDirectEndpoint(t *testing.T) {
	stateRoot := t.TempDir()
	writeTestFile(t, filepath.Join(stateRoot, "prov.conf"), "type=provider\nprovider=plaindemo\nmodel=claude-plain\n")
	writeTestFile(t, filepath.Join(stateRoot, "sub.conf"), "type=sub\nemail=dev@example.com\n")
	const endpoint = "https://api.example.test/anthropic"
	var reported []string
	sess := &AdapterSession{
		StateRoot: stateRoot,
		CorePath:  filepath.Join(t.TempDir(), "missing-adapter"),
		Report: func(line string) {
			reported = append(reported, line)
		},
	}
	routeEnv := map[string]string{"ANTHROPIC_BASE_URL": endpoint}

	gotEndpoint, direct, err := sess.ProviderEndpoint("prov", routeEnv)
	if err != nil {
		t.Fatalf("ProviderEndpoint(prov): %v", err)
	}
	if gotEndpoint != endpoint || !direct {
		t.Fatalf("ProviderEndpoint(prov) = (%q, %v), want (%q, true)", gotEndpoint, direct, endpoint)
	}
	up, err := sess.Upstream("prov", routeEnv, 4321, map[string]string{})
	if err != nil {
		t.Fatalf("Upstream(prov): %v", err)
	}
	if up.URL != endpoint || !up.Direct || up.PID != 0 {
		t.Fatalf("Upstream(prov) = %+v, want direct endpoint without adapter", up)
	}

	gotEndpoint, direct, err = sess.ProviderEndpoint("sub", routeEnv)
	if err != nil {
		t.Fatalf("ProviderEndpoint(sub): %v", err)
	}
	if gotEndpoint != "" || direct {
		t.Fatalf("ProviderEndpoint(sub) = (%q, %v), want empty non-direct", gotEndpoint, direct)
	}
	// A non-provider route must fall through to adapter startup; the missing
	// adapter path proves the provider shortcut was not taken.
	if _, err := sess.Upstream("sub", routeEnv, 4321, map[string]string{}); err == nil || !strings.Contains(err.Error(), "adapter start failed") {
		t.Fatalf("Upstream(sub) error = %v, want adapter start failure", err)
	}
	if len(reported) != 0 {
		t.Fatalf("valid profiles reported errors: %q", reported)
	}
}

func TestProviderMissingEndpoint(t *testing.T) {
	stateRoot := t.TempDir()
	writeTestFile(t, filepath.Join(stateRoot, "prov.conf"), "type=provider\nprovider=plaindemo\n")
	sess := &AdapterSession{
		StateRoot: stateRoot,
		CorePath:  filepath.Join(t.TempDir(), "missing-adapter"),
	}
	for _, routeEnv := range []map[string]string{
		nil,
		{"ANTHROPIC_BASE_URL": ""},
	} {
		endpoint, direct, err := sess.ProviderEndpoint("prov", routeEnv)
		if err == nil || !strings.Contains(err.Error(), "profile 'prov' has no endpoint") {
			t.Fatalf("ProviderEndpoint(prov, %v) error = %v, want missing endpoint refusal", routeEnv, err)
		}
		if endpoint != "" || !direct {
			t.Fatalf("ProviderEndpoint(prov, %v) = (%q, %v), want empty direct", routeEnv, endpoint, direct)
		}
		up, err := sess.Upstream("prov", routeEnv, 4321, map[string]string{})
		if err == nil || !strings.Contains(err.Error(), "profile 'prov' has no endpoint") {
			t.Fatalf("Upstream(prov, %v) error = %v, want missing endpoint refusal", routeEnv, err)
		}
		if up.URL != "" || up.PID != 0 || !up.Direct {
			t.Fatalf("Upstream(prov, %v) = %+v, want empty direct upstream", routeEnv, up)
		}
	}
}
