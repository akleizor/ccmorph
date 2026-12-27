package rc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	fakeEdgeEnv    = "CCMORPH_TEST_FAKE_EDGE"
	fakeEdgeSecret = "sk-test-edge-route-key-secret"
)

func fakeEdgeWriteFile(path string, data []byte) {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// maybeRunFakeEdge runs the test binary as a deterministic compiled Go edge
// proxy child when CCMORPH_TEST_FAKE_EDGE=1 is set. Like the fake adapter it
// installs its signal handler before publishing readiness so macOS has no
// shell trap race.
func maybeRunFakeEdge() {
	if os.Getenv(fakeEdgeEnv) != "1" {
		return
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	ignoreTerm := os.Getenv("TEST_EDGE_IGNORE_TERM") == "1"

	port := 0
	caDir := ""
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--listen":
			if i+1 < len(os.Args) {
				_, rawPort, _ := strings.Cut(os.Args[i+1], ":")
				if p, err := strconv.Atoi(rawPort); err == nil {
					port = p
				}
				i++
			}
		case "--ca-dir":
			if i+1 < len(os.Args) {
				caDir = os.Args[i+1]
				i++
			}
		case "--legacy-ca":
			if i+1 < len(os.Args) {
				i++
			}
		}
	}

	recordDir := os.Getenv("TEST_EDGE_RECORD_DIR")
	if recordDir != "" {
		argsData, err := json.Marshal(os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fakeEdgeWriteFile(filepath.Join(recordDir, "args.json"), argsData)
		envMap := make(map[string]string)
		for _, entry := range os.Environ() {
			key, value, ok := strings.Cut(entry, "=")
			if !ok {
				continue
			}
			if strings.HasPrefix(key, "RC_") || strings.HasPrefix(key, "ANTHROPIC_") || key == "CCMORPH_MODEL_MAP" {
				envMap[key] = value
			}
		}
		envData, err := json.Marshal(envMap)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fakeEdgeWriteFile(filepath.Join(recordDir, "env.json"), envData)
		fakeEdgeWriteFile(filepath.Join(recordDir, "pid"), []byte(strconv.Itoa(os.Getpid())))
	}

	if os.Getenv("TEST_EDGE_KEY_CHECK") == "1" {
		for _, entry := range os.Environ() {
			if strings.Contains(entry, fakeEdgeSecret) {
				fmt.Fprintln(os.Stderr, "route key leaked into environment")
				os.Exit(4)
			}
		}
		if strings.Contains(strings.Join(os.Args, " "), fakeEdgeSecret) {
			fmt.Fprintln(os.Stderr, "route key leaked into argv")
			os.Exit(4)
		}
		keyFile := os.Getenv("RC_KEY_FILE")
		if keyFile == "" {
			fmt.Fprintln(os.Stderr, "RC_KEY_FILE missing")
			os.Exit(3)
		}
		info, err := os.Stat(keyFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if info.Mode().Perm() != 0o600 {
			fmt.Fprintf(os.Stderr, "route key mode = %o, want 600\n", info.Mode().Perm())
			os.Exit(3)
		}
		data, err := os.ReadFile(keyFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if string(data) != fakeEdgeSecret {
			fmt.Fprintln(os.Stderr, "route key content mismatch")
			os.Exit(3)
		}
		if os.Getenv("TEST_EDGE_KEEP_KEY") != "1" {
			if err := os.Remove(keyFile); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(3)
			}
		}
	}

	if caDir != "" && os.Getenv("TEST_EDGE_SKIP_CA") != "1" {
		if err := os.MkdirAll(caDir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.WriteFile(filepath.Join(caDir, "ca.pem"), []byte("fake-ca"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if logPath := os.Getenv("RC_LOG"); logPath != "" {
		if line := os.Getenv("TEST_EDGE_LOG_LINE"); line != "" {
			f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			_, err = fmt.Fprintln(f, line)
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
	if stderrText := os.Getenv("TEST_EDGE_STDERR"); stderrText != "" {
		_, _ = io.WriteString(os.Stderr, stderrText)
	}
	if codeText, ok := os.LookupEnv("TEST_EDGE_EXIT_CODE"); ok {
		code, err := strconv.Atoi(codeText)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(code)
	}

	waitForTerm := func() {
		for {
			<-sigCh
			if ignoreTerm {
				continue
			}
			if termFIFO := os.Getenv("TEST_EDGE_TERM_FIFO"); termFIFO != "" {
				if err := writeFIFOLine(termFIFO, "term"); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
			}
			os.Exit(0)
		}
	}
	notifyStarted := func() {
		if fifo := os.Getenv("TEST_EDGE_FIFO"); fifo != "" {
			if err := writeFIFOLine(fifo, "started"); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
	if os.Getenv("TEST_EDGE_NO_READY") == "1" {
		notifyStarted()
		waitForTerm()
	}
	readyLine := fmt.Sprintf("READY pid=%d port=%d", os.Getpid(), port)
	if override, ok := os.LookupEnv("TEST_EDGE_READY_LINE"); ok {
		readyLine = override
	}
	if os.Getenv("TEST_EDGE_PARTIAL_READY") == "1" {
		fmt.Fprint(os.Stdout, readyLine)
	} else {
		fmt.Fprintln(os.Stdout, readyLine)
	}
	notifyStarted()
	waitForTerm()
}

type edgeStartResult struct {
	proc *EdgeProcess
	err  error
}

func startEdgeAsync(sess *EdgeSession, req EdgeStartRequest) <-chan edgeStartResult {
	results := make(chan edgeStartResult, 1)
	go func() {
		p, err := sess.StartEdge(req)
		results <- edgeStartResult{proc: p, err: err}
	}()
	return results
}

func sendEdgeTick(t *testing.T, clock *adapterTestClock, results <-chan edgeStartResult, at time.Time) edgeStartResult {
	t.Helper()
	select {
	case <-clock.started:
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup never created its readiness ticker")
	}
	clock.SetNow(at)
	select {
	case clock.tick <- time.Time{}:
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup did not take the readiness tick")
	}
	select {
	case res := <-results:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup did not return after the readiness tick")
		return edgeStartResult{}
	}
}

type edgeTestFixture struct {
	bridge    string
	edges     string
	recordDir string
	started   *testFIFOSignal
	term      *testFIFOSignal
	clock     *adapterTestClock
}

func newEdgeTestFixture(t *testing.T) *edgeTestFixture {
	t.Helper()
	bridge := filepath.Join(t.TempDir(), "bridge")
	return &edgeTestFixture{
		bridge:    bridge,
		edges:     filepath.Join(bridge, "edges"),
		recordDir: t.TempDir(),
		started:   newTestFIFOSignal(t),
		term:      newTestFIFOSignal(t),
		clock:     newAdapterTestClock(),
	}
}

func (fx *edgeTestFixture) session(t *testing.T) *EdgeSession {
	t.Helper()
	return &EdgeSession{
		CorePath:        fakeAdapterExe(t),
		BridgeDir:       fx.bridge,
		EdgesDir:        fx.edges,
		ReadyTimeout:    EdgeStartTimeout,
		PollInterval:    EdgePollInterval,
		Now:             fx.clock.Now,
		Ticker:          fx.clock.Ticker,
		CleanupInterval: 5 * time.Millisecond,
		CleanupTries:    200,
		FreePort: func() (int, error) {
			return 49322, nil
		},
	}
}

func (fx *edgeTestFixture) env(extra map[string]string) map[string]string {
	env := map[string]string{
		"PATH":                           "/usr/bin:/bin",
		fakeEdgeEnv:                      "1",
		"TEST_EDGE_KEY_CHECK":            "1",
		"TEST_EDGE_FIFO":                 fx.started.path,
		"TEST_EDGE_TERM_FIFO":            fx.term.path,
		"TEST_EDGE_RECORD_DIR":           fx.recordDir,
		"CCMORPH_MODEL_MAP":              `{"base-only":"ignored"}`,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "sonnet-base",
		"ANTHROPIC_API_KEY":              fakeEdgeSecret,
		"ANTHROPIC_AUTH_TOKEN":           fakeEdgeSecret,
		"CLAUDE_CODE_OAUTH_TOKEN":        fakeEdgeSecret,
		"ANTHROPIC_BASE_URL":             "https://base-env-must-not-pass.test",
	}
	for key, value := range extra {
		env[key] = value
	}
	return env
}

func edgeTestRequest(env map[string]string) EdgeStartRequest {
	return EdgeStartRequest{
		Route: "gw",
		RouteEnv: map[string]string{
			"ANTHROPIC_API_KEY":                fakeEdgeSecret,
			"ANTHROPIC_BASE_URL":               "https://upstream.test/v1",
			"ANTHROPIC_SMALL_FAST_MODEL":       "fast-route",
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "1",
			"CCMORPH_MODEL_MAP":                `{"claude-sonnet":"mapped-sonnet"}`,
			"UNRELATED_SECRET":                 "do-not-write-this",
		},
		ParentStarted: "parent-start-token",
		Env:           env,
	}
}

type fakeEdgeSnapshot struct {
	args []string
	env  map[string]string
}

func readFakeEdgeSnapshot(t *testing.T, dir string) fakeEdgeSnapshot {
	t.Helper()
	argsData, err := os.ReadFile(filepath.Join(dir, "args.json"))
	if err != nil {
		t.Fatalf("read fake edge args: %v", err)
	}
	var args []string
	if err := json.Unmarshal(argsData, &args); err != nil {
		t.Fatalf("decode fake edge args: %v", err)
	}
	envData, err := os.ReadFile(filepath.Join(dir, "env.json"))
	if err != nil {
		t.Fatalf("read fake edge env: %v", err)
	}
	var env map[string]string
	if err := json.Unmarshal(envData, &env); err != nil {
		t.Fatalf("decode fake edge env: %v", err)
	}
	return fakeEdgeSnapshot{args: args, env: env}
}

func readFakeEdgePID(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatalf("read fake edge pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse fake edge pid: %v", err)
	}
	return pid
}

func edgeArgsContain(args []string, want ...string) bool {
	joined := "\x00" + strings.Join(args, "\x00") + "\x00"
	for _, item := range want {
		if !strings.Contains(joined, "\x00"+item+"\x00") {
			return false
		}
	}
	return true
}

func bridgeTempArtifacts(t *testing.T, bridge string) []string {
	t.Helper()
	entries, err := os.ReadDir(bridge)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read bridge: %v", err)
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "route-key.") || strings.HasPrefix(name, "proxy-ready.") {
			out = append(out, name)
		}
	}
	return out
}

func assertNoEdgeTempArtifacts(t *testing.T, bridge string) {
	t.Helper()
	if got := bridgeTempArtifacts(t, bridge); len(got) != 0 {
		t.Fatalf("bridge left per-launch artifacts: %v", got)
	}
}

func diagnosticMessage(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected diagnostic error, got nil")
	}
	var diag *DiagnosticError
	if !errors.As(err, &diag) {
		t.Fatalf("error %v is %T, want *DiagnosticError", err, err)
	}
	return diag.Message
}

func TestEdgeSessionFromRuntime(t *testing.T) {
	fixed := time.Unix(42, 0)
	var reported bytes.Buffer
	rt := &Runtime{
		CorePath:  "core-path",
		Stderr:    &reported,
		Now:       func() time.Time { return fixed },
		StateRoot: func() string { return "state-root" },
		EdgesRoot: func() string { return "edges-root" },
		LogRoot:   func() string { return "log-root" },
	}
	sess := NewEdgeSession(rt)
	wantBridge := newLogicalPath("state-root").join("profiles", ".rc-bridge").String()
	if sess.CorePath != "core-path" || sess.BridgeDir != wantBridge || sess.EdgesDir != "edges-root" || sess.LogRoot != "log-root" {
		t.Fatalf("NewEdgeSession fields = %+v", sess)
	}
	if sess.Now == nil || !sess.Now().Equal(fixed) {
		t.Fatal("NewEdgeSession Now not wired to runtime clock")
	}
	sess.Report("ccmorph-rc: test report")
	if reported.String() != "ccmorph-rc: test report\n" {
		t.Fatalf("NewEdgeSession Report wrote %q", reported.String())
	}
	if empty := NewEdgeSession(nil); empty.CorePath != "" || empty.BridgeDir != "" || empty.EdgesDir != "" || empty.LogRoot != "" || empty.Now != nil || empty.Report != nil {
		t.Fatalf("NewEdgeSession(nil) = %+v, want zero session", empty)
	}
}

func TestEdgeStartReadinessAndRecord(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(nil))
	req.TierOverrides = map[string]string{"sonnet": "override-sonnet"}
	req.ParentPID = os.Getpid()

	results := startEdgeAsync(sess, req)
	if got := fx.started.wait(t); got != "started\n" {
		t.Fatalf("startup signal = %q, want started", got)
	}
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})

	snap := readFakeEdgeSnapshot(t, fx.recordDir)
	childPID := readFakeEdgePID(t, fx.recordDir)
	if p.PID != childPID || p.Port <= 0 {
		t.Fatalf("process PID/port = %d/%d, fake pid %d", p.PID, p.Port, childPID)
	}
	caDir := filepath.Join(fx.bridge, "edge-ca")
	legacyCA := filepath.Join(fx.bridge, "mitm", "mitmproxy-ca.pem")
	if !edgeArgsContain(snap.args,
		"edge-proxy", "--listen", fmt.Sprintf("127.0.0.1:%d", p.Port),
		"--ca-dir", caDir, "--legacy-ca", legacyCA,
	) {
		t.Fatalf("edge argv = %q", snap.args)
	}
	if snap.env["RC_UPSTREAM"] != "https://upstream.test/v1" ||
		snap.env["RC_PARENT_PID"] != strconv.Itoa(os.Getpid()) ||
		snap.env["RC_PARENT_STARTED"] != "parent-start-token" ||
		snap.env["RC_INFERENCE"] != InferencePath(fx.bridge) ||
		snap.env["RC_ROUTE_PROFILE"] != "gw" {
		t.Fatalf("edge env snapshot = %+v", snap.env)
	}
	if _, ok := snap.env["RC_LOG"]; ok {
		t.Fatalf("RC_LOG present without debug: %+v", snap.env)
	}
	for _, stripped := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
		if _, ok := snap.env[stripped]; ok {
			t.Fatalf("edge env leaked backend %s: %+v", stripped, snap.env)
		}
	}
	var gotTiers map[string]string
	if err := json.Unmarshal([]byte(snap.env["RC_TIERS"]), &gotTiers); err != nil {
		t.Fatalf("RC_TIERS %q: %v", snap.env["RC_TIERS"], err)
	}
	wantTiers := map[string]string{"sonnet": "override-sonnet"}
	if len(gotTiers) != len(wantTiers) || gotTiers["sonnet"] != wantTiers["sonnet"] {
		t.Fatalf("RC_TIERS = %+v, want %+v", gotTiers, wantTiers)
	}
	var gotModelMap map[string]string
	if err := json.Unmarshal([]byte(snap.env["RC_MODEL_MAP"]), &gotModelMap); err != nil {
		t.Fatalf("RC_MODEL_MAP %q: %v", snap.env["RC_MODEL_MAP"], err)
	}
	if gotModelMap["claude-sonnet"] != "mapped-sonnet" {
		t.Fatalf("RC_MODEL_MAP = %+v", gotModelMap)
	}
	if snap.env["RC_KEY_FILE"] == "" || strings.Contains(snap.env["RC_KEY_FILE"], fakeEdgeSecret) {
		t.Fatalf("RC_KEY_FILE = %q", snap.env["RC_KEY_FILE"])
	}
	snapJSON, _ := json.Marshal(snap)
	if strings.Contains(string(snapJSON), fakeEdgeSecret) {
		t.Fatalf("route key leaked to child argv/env snapshot: %s", snapJSON)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(filepath.Join(caDir, "ca.pem")); err != nil {
		t.Fatalf("edge CA missing: %v", err)
	}

	info, err := os.Stat(p.RecordPath)
	if err != nil {
		t.Fatalf("stat edge record: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("edge record mode = %o, want 600", info.Mode().Perm())
	}
	recordData, err := os.ReadFile(p.RecordPath)
	if err != nil {
		t.Fatalf("read edge record: %v", err)
	}
	if strings.Contains(string(recordData), fakeEdgeSecret) ||
		strings.Contains(string(recordData), "UNRELATED_SECRET") ||
		strings.Contains(string(recordData), "do-not-write-this") {
		t.Fatalf("edge record leaked a credential or unrelated env: %s", recordData)
	}
	rec, err := DecodeEdgeRecord(recordData)
	if err != nil {
		t.Fatalf("decode edge record: %v", err)
	}
	if pid, _ := rec.PID.Get(); pid != p.PID {
		t.Fatalf("record pid = %d, want %d", pid, p.PID)
	}
	if started, _ := rec.Started.Get(); started == "" || started != p.Started {
		t.Fatalf("record started = %q, process token = %q", started, p.Started)
	}
	if now, ok := agentproxy.ProcStarted(p.PID); !ok || now != p.Started {
		t.Fatalf("ProcStarted(%d) = %q/%v, want %q", p.PID, now, ok, p.Started)
	}
	if port, _ := rec.Port.Get(); port != p.Port {
		t.Fatalf("record port = %d, want %d", port, p.Port)
	}
	if ca, _ := rec.CA.Get(); ca != filepath.Join(caDir, "ca.pem") {
		t.Fatalf("record ca = %q", ca)
	}
	if upstream, _ := rec.Upstream.Get(); upstream != "https://upstream.test/v1" {
		t.Fatalf("record upstream = %q", upstream)
	}
	if route, _ := rec.Route.Get(); route != "gw" {
		t.Fatalf("record route = %q", route)
	}
	routeEnv, _ := rec.RouteEnv.Get()
	if _, exists := routeEnv["ANTHROPIC_API_KEY"]; exists {
		t.Fatalf("record route_env contains key: %+v", routeEnv)
	}
	if _, exists := routeEnv["UNRELATED_SECRET"]; exists {
		t.Fatalf("record route_env contains unrelated value: %+v", routeEnv)
	}
	if routeEnv["ANTHROPIC_SMALL_FAST_MODEL"] != "fast-route" ||
		routeEnv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "1" {
		t.Fatalf("record route_env = %+v", routeEnv)
	}

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := fx.term.wait(t); got != "term\n" {
		t.Fatalf("term signal = %q, want term", got)
	}
	if proc.Probe(p.PID) != proc.Gone {
		t.Fatalf("edge pid %d still alive after Stop", p.PID)
	}
	if code := p.Wait(); code != 0 {
		t.Fatalf("edge exit code = %d, want 0", code)
	}
	if _, err := os.Stat(p.RecordPath); !os.IsNotExist(err) {
		t.Fatalf("edge record still exists after Stop: %v", err)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if err := p.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestEdgeStartUsesCommandSeam(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	sess.CorePath = filepath.Join(t.TempDir(), "not-a-real-core")
	var gotPort int
	var gotCADir, gotLegacy string
	exe := fakeAdapterExe(t)
	sess.Command = func(port int, caDir, legacyCA string) []string {
		gotPort, gotCADir, gotLegacy = port, caDir, legacyCA
		return []string{
			exe, "edge-proxy",
			"--listen", fmt.Sprintf("127.0.0.1:%d", port),
			"--ca-dir", caDir,
			"--legacy-ca", legacyCA,
		}
	}
	req := edgeTestRequest(fx.env(nil))
	req.Port = 49321
	req.Upstream = "https://seam-upstream.test"
	req.RouteModels = true
	req.RouteEnv["ANTHROPIC_DEFAULT_OPUS_MODEL"] = "route-opus"
	req.TierOverrides = map[string]string{"haiku": "override-haiku"}

	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge with command seam: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})
	if gotPort != 49321 || gotCADir != filepath.Join(fx.bridge, "edge-ca") ||
		gotLegacy != filepath.Join(fx.bridge, "mitm", "mitmproxy-ca.pem") {
		t.Fatalf("command seam args = %d %q %q", gotPort, gotCADir, gotLegacy)
	}
	snap := readFakeEdgeSnapshot(t, fx.recordDir)
	if snap.env["RC_UPSTREAM"] != "https://seam-upstream.test" {
		t.Fatalf("explicit upstream RC_UPSTREAM = %q", snap.env["RC_UPSTREAM"])
	}
	var seamTiers map[string]string
	if err := json.Unmarshal([]byte(snap.env["RC_TIERS"]), &seamTiers); err != nil {
		t.Fatalf("seam RC_TIERS %q: %v", snap.env["RC_TIERS"], err)
	}
	if seamTiers["opus"] != "route-opus" || seamTiers["haiku"] != "override-haiku" {
		t.Fatalf("seam RC_TIERS = %+v", seamTiers)
	}
	rec, err := ReadStateRecord[EdgeRecord](p.RecordPath)
	if err != nil {
		t.Fatalf("read seam record: %v", err)
	}
	tiers, _ := rec.Tiers.Get()
	if tiers["opus"] != "route-opus" || tiers["haiku"] != "override-haiku" {
		t.Fatalf("seam record tiers = %+v", tiers)
	}
	if p.Upstream != "https://seam-upstream.test" || p.Port != 49321 {
		t.Fatalf("process upstream/port = %q/%d", p.Upstream, p.Port)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestEdgeStartSelectsFreePort(t *testing.T) {
	for _, tc := range []struct {
		route string
		want  int
	}{
		{route: "gw", want: 47100},
		{route: "gw/eu", want: 47461},
		{route: "", want: 47100},
		{route: "GW", want: 47590},
	} {
		if got := EdgePort(tc.route); got != tc.want {
			t.Fatalf("EdgePort(%q) = %d, want %d", tc.route, got, tc.want)
		}
	}

	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	freeCalls := 0
	sess.FreePort = func() (int, error) {
		freeCalls++
		return 49350, nil
	}
	req := edgeTestRequest(fx.env(nil))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge free port: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})
	if freeCalls != 1 || p.Port != 49350 {
		t.Fatalf("free port calls/result = %d/%d, want 1/49350", freeCalls, p.Port)
	}
	snap := readFakeEdgeSnapshot(t, fx.recordDir)
	if !edgeArgsContain(snap.args, "--listen", fmt.Sprintf("127.0.0.1:%d", p.Port)) {
		t.Fatalf("argv = %q lacks free port %d", snap.args, p.Port)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestEdgeStartRejectsMissingRouteKey(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(nil))
	delete(req.RouteEnv, "ANTHROPIC_API_KEY")
	_, err := sess.StartEdge(req)
	msg := diagnosticMessage(t, err)
	if msg != "route profile 'gw' has no key" {
		t.Fatalf("message = %q", msg)
	}
	if _, err := os.Stat(fx.bridge); !os.IsNotExist(err) {
		t.Fatalf("bridge created before key validation: %v", err)
	}
}

func TestEdgeStartRejectsMissingRouteEndpoint(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(nil))
	delete(req.RouteEnv, "ANTHROPIC_BASE_URL")
	_, err := sess.StartEdge(req)
	msg := diagnosticMessage(t, err)
	if msg != "profile 'gw' has no endpoint" {
		t.Fatalf("message = %q", msg)
	}
	if _, err := os.Stat(fx.bridge); !os.IsNotExist(err) {
		t.Fatalf("bridge created before endpoint validation: %v", err)
	}

	req = edgeTestRequest(fx.env(nil))
	sess.CorePath = filepath.Join(t.TempDir(), "missing-core")
	_, err = sess.StartEdge(req)
	msg = diagnosticMessage(t, err)
	if !strings.Contains(msg, "not found: the edge proxy is part of ccmorph-core") {
		t.Fatalf("missing core message = %q", msg)
	}
}

func TestEdgeEarlyExitDiagnostics(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(map[string]string{
		"TEST_EDGE_STDERR":    "edge stderr first\nedge stderr second\n",
		"TEST_EDGE_LOG_LINE":  "edge debug log tail",
		"TEST_EDGE_EXIT_CODE": "7",
	}))
	req.Debug = true

	results := startEdgeAsync(sess, req)
	res := <-results
	msg := diagnosticMessage(t, res.err)
	if !strings.Contains(msg, "proxy exited during startup (rc=7)") ||
		!strings.Contains(msg, "edge stderr first") ||
		!strings.Contains(msg, "edge debug log tail") {
		t.Fatalf("early exit diagnostic = %q", msg)
	}
	if strings.Contains(msg, fakeEdgeSecret) {
		t.Fatalf("diagnostic leaked key: %q", msg)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on early exit: %v", err)
	}
	snap := readFakeEdgeSnapshot(t, fx.recordDir)
	if snap.env["RC_LOG"] != filepath.Join(fx.bridge, "debug.log") {
		t.Fatalf("RC_LOG = %q", snap.env["RC_LOG"])
	}
	keyPath := snap.env["RC_KEY_FILE"]
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("route key file %q lingered after early exit: %v", keyPath, err)
	}
}

func TestEdgeEarlyExitTailBounded(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	stderrText := "HEAD-MARKER-DROPPED\n" + strings.Repeat("x", edgeDiagnosticTailLimit+512) + "\nTAIL-MARKER-KEPT\n"
	req := edgeTestRequest(fx.env(map[string]string{
		"TEST_EDGE_STDERR":    stderrText,
		"TEST_EDGE_EXIT_CODE": "9",
	}))
	results := startEdgeAsync(sess, req)
	res := <-results
	msg := diagnosticMessage(t, res.err)
	if !strings.Contains(msg, "proxy exited during startup (rc=9)") ||
		!strings.Contains(msg, "TAIL-MARKER-KEPT") {
		t.Fatalf("early exit diagnostic = %q", msg)
	}
	if strings.Contains(msg, "HEAD-MARKER-DROPPED") {
		t.Fatalf("early exit diagnostic kept the unbounded head: %q", msg)
	}
	if strings.Contains(msg, fakeEdgeSecret) {
		t.Fatalf("diagnostic leaked key: %q", msg)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on early exit: %v", err)
	}
}

func TestEdgeReadinessRejectsWrongLine(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(map[string]string{
		"TEST_EDGE_READY_LINE": "READY pid=999 port=1234",
	}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	msg := diagnosticMessage(t, res.err)
	want := fmt.Sprintf("proxy said 'READY pid=999 port=1234', not that it serves port %d",
		func() int {
			var snap = readFakeEdgeSnapshot(t, fx.recordDir)
			for i, arg := range snap.args {
				if arg == "--listen" && i+1 < len(snap.args) {
					_, raw, _ := strings.Cut(snap.args[i+1], ":")
					port, _ := strconv.Atoi(raw)
					return port
				}
			}
			return 0
		}())
	if msg != want {
		t.Fatalf("wrong readiness message = %q, want %q", msg, want)
	}
	pid := readFakeEdgePID(t, fx.recordDir)
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("wrong-line edge pid %d still alive", pid)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on wrong ready line: %v", err)
	}
}

func TestEdgeStartupPartialReadinessWaits(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	sess.ReadyTimeout = 2 * time.Second
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_PARTIAL_READY": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	pid := readFakeEdgePID(t, fx.recordDir)
	select {
	case <-fx.clock.started:
	case res := <-results:
		t.Fatalf("StartEdge resolved before polling: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup never created its readiness ticker")
	}
	fx.clock.SetNow(fx.clock.Now().Add(time.Second))
	select {
	case fx.clock.tick <- time.Time{}:
	case res := <-results:
		t.Fatalf("partial READY line accepted as ready: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup did not take the readiness tick")
	}
	select {
	case res := <-results:
		t.Fatalf("startup ended on a partial READY line: %+v", res)
	case <-time.After(100 * time.Millisecond):
	}
	fx.clock.SetNow(fx.clock.Now().Add(time.Second))
	select {
	case fx.clock.tick <- time.Time{}:
	case res := <-results:
		t.Fatalf("startup ended before the timeout tick: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup did not take the timeout tick")
	}
	var res edgeStartResult
	select {
	case res = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("edge startup did not time out after a partial READY line")
	}
	if msg := diagnosticMessage(t, res.err); msg != "proxy did not start listening within 2s" {
		t.Fatalf("partial-ready timeout message = %q", msg)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("partial-ready edge pid %d still alive", pid)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on partial READY line: %v", err)
	}
}

func TestEdgeStartupTimeoutRollback(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	sess.ReadyTimeout = 3 * time.Second
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_NO_READY": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	pid := readFakeEdgePID(t, fx.recordDir)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(3*time.Second))
	msg := diagnosticMessage(t, res.err)
	if msg != "proxy did not start listening within 3s" {
		t.Fatalf("timeout message = %q", msg)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("timed-out edge pid %d still alive", pid)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on timeout: %v", err)
	}
}

func TestEdgeStartupMissingCARollback(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_SKIP_CA": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	pid := readFakeEdgePID(t, fx.recordDir)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	msg := diagnosticMessage(t, res.err)
	want := "proxy CA not generated at " + filepath.Join(fx.bridge, "edge-ca", "ca.pem")
	if msg != want {
		t.Fatalf("missing CA message = %q, want %q", msg, want)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("missing-CA edge pid %d still alive", pid)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on missing CA: %v", err)
	}
}

func TestEdgeStartupUnconsumedKeyRollback(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_KEEP_KEY": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	pid := readFakeEdgePID(t, fx.recordDir)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	msg := diagnosticMessage(t, res.err)
	if msg != "proxy did not consume the route key; refusing to continue" {
		t.Fatalf("unconsumed key message = %q", msg)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("unconsumed-key edge pid %d still alive", pid)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
	if _, err := os.Stat(fx.edges); !os.IsNotExist(err) {
		t.Fatalf("edges directory created on unconsumed key: %v", err)
	}
}

func TestEdgeStartupPreservesExistingRecordOnFailure(t *testing.T) {
	fx := newEdgeTestFixture(t)
	if err := os.MkdirAll(fx.edges, 0o700); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(fx.edges, agentproxy.EdgeName("gw")+".json")
	existing := EdgeRecord{
		PID:      Some(424242),
		Port:     Some(47999),
		CA:       Some("/existing/ca.pem"),
		Upstream: Some("https://existing.test"),
		Route:    Some("gw"),
		Started:  Some("existing-start"),
	}
	if err := WriteStateRecord(recordPath, existing, AtomicWriteOptions{Mode: 0o600}); err != nil {
		t.Fatalf("write existing edge record: %v", err)
	}
	before, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fx.bridge, 0o700); err != nil {
		t.Fatal(err)
	}
	userPath := filepath.Join(fx.bridge, "user-owned.txt")
	if err := os.WriteFile(userPath, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveHeld := filepath.Join(fx.bridge, fmt.Sprintf("held.%d.json", os.Getpid()))
	if err := os.WriteFile(liveHeld, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	sess := fx.session(t)
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_SKIP_CA": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	pid := readFakeEdgePID(t, fx.recordDir)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err == nil {
		t.Fatal("StartEdge succeeded without CA, want failure")
	}
	if proc.Probe(pid) != proc.Gone {
		t.Fatalf("failed edge pid %d still alive", pid)
	}
	after, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("existing edge record gone after failed start: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("existing edge record changed:\nbefore %s\nafter  %s", before, after)
	}
	data, err := os.ReadFile(userPath)
	if err != nil || string(data) != "keep me" {
		t.Fatalf("user-owned bridge state changed: %q err=%v", data, err)
	}
	if _, err := os.Stat(liveHeld); err != nil {
		t.Fatalf("live process artifact swept by failed start: %v", err)
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
}

func TestEdgeStopRetiresIdentityAndArtifacts(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	req := edgeTestRequest(fx.env(nil))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})

	userPath := filepath.Join(fx.bridge, "user-owned.txt")
	if err := os.WriteFile(userPath, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadPID := 2000000000
	if proc.Probe(deadPID) != proc.Gone {
		t.Skipf("dead pid probe %d unexpectedly not gone", deadPID)
	}
	deadFiles := []string{
		fmt.Sprintf("route-key.%d.tmp", deadPID),
		fmt.Sprintf("held.%d.json", deadPID),
		fmt.Sprintf("served.%d.json", deadPID),
		fmt.Sprintf("taken.%d.oldtag.profile.json", deadPID),
	}
	for _, name := range deadFiles {
		if err := os.WriteFile(filepath.Join(fx.bridge, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deadDir := filepath.Join(fx.bridge, fmt.Sprintf("held.%d.dir", deadPID))
	if err := os.MkdirAll(deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadDir, "nested"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	childHeld := filepath.Join(fx.bridge, fmt.Sprintf("held.%d.json", p.PID))
	if err := os.WriteFile(childHeld, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveHeld := filepath.Join(fx.bridge, fmt.Sprintf("held.%d.json", os.Getpid()))
	if err := os.WriteFile(liveHeld, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := EdgeRecord{
		PID:      Some(os.Getpid()),
		Started:  Some("replacement-start"),
		Route:    Some("gw"),
		Upstream: Some("https://replacement.test"),
	}
	if err := WriteStateRecord(p.RecordPath, replacement, AtomicWriteOptions{Mode: 0o600}); err != nil {
		t.Fatalf("write replacement record: %v", err)
	}
	replacementBefore, err := os.ReadFile(p.RecordPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	fx.term.wait(t)
	if proc.Probe(p.PID) != proc.Gone {
		t.Fatalf("edge pid %d still alive", p.PID)
	}
	if _, err := os.Stat(childHeld); !os.IsNotExist(err) {
		t.Fatalf("child held artifact still exists: %v", err)
	}
	for _, name := range deadFiles {
		if _, err := os.Stat(filepath.Join(fx.bridge, name)); !os.IsNotExist(err) {
			t.Fatalf("dead artifact %s still exists: %v", name, err)
		}
	}
	if _, err := os.Stat(deadDir); !os.IsNotExist(err) {
		t.Fatalf("dead artifact dir still exists: %v", err)
	}
	if data, err := os.ReadFile(userPath); err != nil || string(data) != "preserve" {
		t.Fatalf("user-owned file changed: %q err=%v", data, err)
	}
	if _, err := os.Stat(liveHeld); err != nil {
		t.Fatalf("live pid artifact was swept: %v", err)
	}
	replacementAfter, err := os.ReadFile(p.RecordPath)
	if err != nil {
		t.Fatalf("replacement record removed: %v", err)
	}
	if string(replacementAfter) != string(replacementBefore) {
		t.Fatalf("replacement record changed")
	}
	assertNoEdgeTempArtifacts(t, fx.bridge)
}

func TestEdgeStopRefusesPidReuse(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	token := "start-token-a"
	sess.ProcStarted = func(pid int) (string, bool) {
		return token, true
	}
	req := edgeTestRequest(fx.env(nil))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})
	if p.Started != "start-token-a" {
		t.Fatalf("captured token = %q", p.Started)
	}
	// A refused retirement must not remove the launch artifacts it owns: they
	// go only after the recorded process is proved gone.
	deadPID := 2000000000
	artifacts := []string{
		p.keyPath,
		p.readyPath,
		filepath.Join(fx.bridge, fmt.Sprintf("route-key.%d.tmp", deadPID)),
		filepath.Join(fx.bridge, fmt.Sprintf("held.%d.json", deadPID)),
		filepath.Join(fx.bridge, fmt.Sprintf("served.%d.json", deadPID)),
		filepath.Join(fx.bridge, fmt.Sprintf("taken.%d.oldtag.profile.json", deadPID)),
	}
	for _, artifact := range artifacts {
		if artifact == "" {
			t.Fatal("edge process has no per-launch artifact path")
		}
		if err := os.WriteFile(artifact, []byte("{}"), 0o600); err != nil {
			t.Fatalf("write launch artifact %s: %v", artifact, err)
		}
	}
	token = "start-token-b"
	err := p.Stop()
	msg := diagnosticMessage(t, err)
	if !strings.Contains(msg, "no longer the recorded process; refusing to signal it") {
		t.Fatalf("PID reuse refusal = %q", msg)
	}
	if proc.Probe(p.PID) != proc.Alive {
		t.Fatalf("reused-pid edge child %d was signalled", p.PID)
	}
	fx.term.none(t)
	if err := p.Stop(); err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("second Stop = %v, want stuck refusal %q", err, msg)
	}
	if _, err := os.Stat(p.RecordPath); err != nil {
		t.Fatalf("record removed despite reused-pid refusal: %v", err)
	}
	for _, artifact := range artifacts {
		if _, err := os.Stat(artifact); err != nil {
			t.Fatalf("launch artifact %s removed despite reused-pid refusal: %v", artifact, err)
		}
	}
	_ = syscall.Kill(p.PID, syscall.SIGKILL)
	if code := p.Wait(); code != -int(syscall.SIGKILL) {
		t.Fatalf("cleanup kill exit = %d, want -9", code)
	}
}

func TestEdgeCleanerRetireEscalatesToKill(t *testing.T) {
	fx := newEdgeTestFixture(t)
	sess := fx.session(t)
	sess.CleanupInterval = time.Millisecond
	sess.CleanupTries = 3
	req := edgeTestRequest(fx.env(map[string]string{"TEST_EDGE_IGNORE_TERM": "1"}))
	results := startEdgeAsync(sess, req)
	fx.started.wait(t)
	res := sendEdgeTick(t, fx.clock, results, fx.clock.Now().Add(EdgePollInterval))
	if res.err != nil {
		t.Fatalf("StartEdge: %v", res.err)
	}
	p := res.proc
	t.Cleanup(func() {
		if proc.Probe(p.PID) == proc.Alive {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
			p.Wait()
		}
	})
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop with TERM ignored: %v", err)
	}
	if proc.Probe(p.PID) != proc.Gone {
		t.Fatalf("TERM-ignoring edge pid %d still alive", p.PID)
	}
	if code := p.Wait(); code != -int(syscall.SIGKILL) {
		t.Fatalf("ignored-TERM exit code = %d, want -9", code)
	}
}
