package rc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// AdapterStartTimeout is the default readiness deadline for an RC adapter
	// launch, matching the add-on's 120-second bound.
	AdapterStartTimeout = 120 * time.Second

	// AdapterPollInterval is the default interval between readiness file reads.
	AdapterPollInterval = 100 * time.Millisecond
)

// AdapterReadinessKind classifies the first line an adapter writes to its
// readiness file.
type AdapterReadinessKind int

const (
	// AdapterReadinessNone means the first line is neither a port nor a refusal;
	// the add-on ignores it while the adapter is alive.
	AdapterReadinessNone AdapterReadinessKind = iota
	// AdapterReadinessPort means the adapter reported PORT=<port>.
	AdapterReadinessPort
	// AdapterReadinessExit means the adapter refused with EXIT=<reason>.
	AdapterReadinessExit
)

// AdapterReadiness is the parsed first readiness line. Kind says whether the
// line is a port report, an explicit refusal, or ignored; Port and Reason are
// meaningful for AdapterReadinessPort and AdapterReadinessExit respectively.
type AdapterReadiness struct {
	Kind   AdapterReadinessKind
	Port   int
	Reason string
}

// ParseAdapterReadiness parses one readiness line the way start_adapter reads
// the first line of its temp file: PORT=<int> reports a ready loopback port
// and EXIT=<reason> is an explicit refusal. Any other line is ignored. A
// malformed or out-of-range PORT is an error rather than a ready URL.
func ParseAdapterReadiness(line string) (AdapterReadiness, error) {
	switch {
	case strings.HasPrefix(line, "PORT="):
		raw := strings.TrimSpace(line[len("PORT="):])
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return AdapterReadiness{}, fmt.Errorf("invalid adapter readiness port %q", raw)
		}
		return AdapterReadiness{Kind: AdapterReadinessPort, Port: port}, nil
	case strings.HasPrefix(line, "EXIT="):
		return AdapterReadiness{Kind: AdapterReadinessExit, Reason: line[len("EXIT="):]}, nil
	default:
		return AdapterReadiness{Kind: AdapterReadinessNone}, nil
	}
}

// AdapterURL is a ready adapter's loopback gateway URL and the PID that owns
// it. The PID lets callers record or retire the exact adapter process.
type AdapterURL struct {
	URL string
	PID int
}

func (u AdapterURL) String() string { return u.URL }

// AdapterUpstream is the upstream selected for a route: either a provider's
// direct endpoint (Direct true, PID zero) or a freshly started adapter.
type AdapterUpstream struct {
	URL    string
	PID    int
	Direct bool
}

// AdapterSession is the per-invocation adapter startup state for RC. It owns
// its clock, ticker, profile lookup reporting and paths, so the package keeps
// no mutable globals and tests can drive readiness deadlines deterministically.
type AdapterSession struct {
	CorePath  string
	StateRoot string
	LogRoot   string
	TempDir   string

	ReadyTimeout time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Ticker       func(time.Duration) (<-chan time.Time, func())
	Report       func(string)
}

// NewAdapterSession creates an AdapterSession bound to rt's resolved core,
// state, log and clock dependencies. A nil Runtime produces an unconfigured
// session suitable for tests that inject the fields directly.
func NewAdapterSession(rt *Runtime) *AdapterSession {
	s := &AdapterSession{}
	if rt == nil {
		return s
	}
	s.CorePath = rt.CorePath
	if rt.StateRoot != nil {
		s.StateRoot = rt.StateRoot()
	}
	if rt.LogRoot != nil {
		s.LogRoot = rt.LogRoot()
	}
	if rt.Now != nil {
		s.Now = rt.Now
	}
	if rt.Stderr != nil {
		stderr := rt.Stderr
		s.Report = func(line string) {
			fmt.Fprintln(stderr, line)
		}
	}
	return s
}

func (s *AdapterSession) logRoot() string {
	if s.LogRoot != "" {
		return s.LogRoot
	}
	if s.StateRoot == "" {
		return ""
	}
	return newLogicalPath(s.StateRoot).join("profiles", ".rc-bridge", "logs").String()
}

func (s *AdapterSession) readyTimeout() time.Duration {
	if s.ReadyTimeout > 0 {
		return s.ReadyTimeout
	}
	return AdapterStartTimeout
}

func (s *AdapterSession) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return AdapterPollInterval
}

func (s *AdapterSession) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *AdapterSession) ticker(interval time.Duration) (<-chan time.Time, func()) {
	if s.Ticker != nil {
		return s.Ticker(interval)
	}
	tick := time.NewTicker(interval)
	return tick.C, tick.Stop
}

// ProviderEndpoint returns the route's own Anthropic endpoint when it is a
// provider profile. A provider needs no adapter because its bridge already
// speaks the Anthropic API; a missing or empty route endpoint is refused.
// Every other profile reports direct=false so callers fall through to adapter
// startup.
func (s *AdapterSession) ProviderEndpoint(route string, routeEnv map[string]string) (endpoint string, direct bool, err error) {
	if s == nil {
		return "", false, errors.New("rc: nil adapter session")
	}
	p := LookupProfile(s.StateRoot, route, s.Report)
	if p.Type != "provider" {
		return "", false, nil
	}
	endpoint = routeEnv["ANTHROPIC_BASE_URL"]
	if endpoint == "" {
		return "", true, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("profile '%s' has no endpoint", route),
		}
	}
	return endpoint, true, nil
}

// Upstream selects the route's upstream: a provider route dials its own
// endpoint without starting an adapter, and every other route starts the
// detached adapter with env.
func (s *AdapterSession) Upstream(route string, routeEnv map[string]string, parentPID int, env map[string]string) (AdapterUpstream, error) {
	endpoint, direct, err := s.ProviderEndpoint(route, routeEnv)
	if err != nil {
		return AdapterUpstream{Direct: direct}, err
	}
	if direct {
		return AdapterUpstream{URL: endpoint, Direct: true}, nil
	}
	adapter, err := s.StartAdapter(route, parentPID, env)
	if err != nil {
		return AdapterUpstream{}, err
	}
	return AdapterUpstream{URL: adapter.URL, PID: adapter.PID}, nil
}

// StartAdapter starts the route's adapter detached from this process and waits
// for its readiness first line. It matches the add-on's adapter startup:
// profile model passed as --model when non-empty, parent PID passed as
// --parent-pid, stdin on /dev/null, stdout on a private temp readiness file,
// stderr appended to <LogRoot>/adapter-<route>.log, and the child in a new
// session so it outlives the launcher. The readiness file is always removed.
func (s *AdapterSession) StartAdapter(route string, parentPID int, env map[string]string) (AdapterURL, error) {
	if s == nil {
		return AdapterURL{}, errors.New("rc: nil adapter session")
	}
	if s.CorePath == "" {
		return AdapterURL{}, errors.New("rc: empty adapter executable path")
	}
	ready, err := os.CreateTemp(s.TempDir, "ccmorph-rc-ready.")
	if err != nil {
		return AdapterURL{}, fmt.Errorf("create adapter readiness file: %w", err)
	}
	readyPath := ready.Name()
	defer os.Remove(readyPath)
	defer ready.Close()

	profile := LookupProfile(s.StateRoot, route, s.Report)
	logDir := s.logRoot()
	if logDir == "" {
		return AdapterURL{}, errors.New("rc: empty adapter log directory")
	}
	if err := os.MkdirAll(logDir, PrivateDirMode); err != nil {
		return AdapterURL{}, fmt.Errorf("create adapter log directory: %w", err)
	}
	logPath := newLogicalPath(logDir).join("adapter-" + route + ".log").String()
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, PrivateFileMode)
	if err != nil {
		return AdapterURL{}, fmt.Errorf("open adapter log: %w", err)
	}
	defer logFile.Close()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return AdapterURL{}, fmt.Errorf("open adapter stdin device: %w", err)
	}
	defer devNull.Close()

	argv := []string{"adapter", route, "--auto", "--parent-pid", strconv.Itoa(parentPID)}
	if profile.Model != "" {
		argv = append(argv, "--model", profile.Model)
	}
	cmd := exec.Command(s.CorePath, argv...)
	if env != nil {
		cmd.Env = envMapToSlice(env)
	}
	cmd.Stdin = devNull
	cmd.Stdout = ready
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	startErr := cmd.Start()
	// The child has its own descriptors; close the parent's copies before
	// waiting so no pipe or temp handle is held longer than necessary.
	_ = devNull.Close()
	_ = logFile.Close()
	_ = ready.Close()
	if startErr != nil {
		return AdapterURL{}, fmt.Errorf("adapter start failed: %w", startErr)
	}

	exited := make(chan int, 1)
	go func() {
		exited <- adapterExitCode(cmd.Wait())
	}()

	start := s.now()
	tick, stopTick := s.ticker(s.pollInterval())
	defer stopTick()
	timeout := s.readyTimeout()

	handleReadyLine := func(line string) (AdapterURL, bool, error) {
		parsed, parseErr := ParseAdapterReadiness(line)
		if parseErr != nil {
			return AdapterURL{}, true, fmt.Errorf("adapter readiness: %w", parseErr)
		}
		switch parsed.Kind {
		case AdapterReadinessPort:
			return AdapterURL{
				URL: "http://127.0.0.1:" + strconv.Itoa(parsed.Port),
				PID: cmd.Process.Pid,
			}, true, nil
		case AdapterReadinessExit:
			return AdapterURL{}, true, &DiagnosticError{
				Program: ProgramLauncher,
				Message: "adapter declined: " + parsed.Reason,
			}
		default:
			return AdapterURL{}, false, nil
		}
	}

	for {
		line := readAdapterFirstLine(readyPath)
		url, handled, readyErr := handleReadyLine(line)
		if handled {
			if readyErr != nil {
				terminateAdapterProcess(cmd.Process)
			}
			return url, readyErr
		}
		select {
		case code := <-exited:
			line = readAdapterFirstLine(readyPath)
			url, handled, readyErr = handleReadyLine(line)
			if handled {
				return url, readyErr
			}
			return AdapterURL{}, &DiagnosticError{
				Program: ProgramLauncher,
				Message: fmt.Sprintf("adapter exited without a port (rc=%d)", code),
			}
		case <-tick:
		}
		if s.now().Sub(start) >= timeout {
			terminateAdapterProcess(cmd.Process)
			return AdapterURL{}, adapterTimeoutError(timeout)
		}
	}
}

func terminateAdapterProcess(proc *os.Process) {
	if proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
}

func adapterTimeoutError(timeout time.Duration) error {
	message := fmt.Sprintf("adapter did not become ready within %s", timeout)
	if timeout%time.Second == 0 {
		message = fmt.Sprintf("adapter did not become ready within %ds", int(timeout/time.Second))
	}
	return &DiagnosticError{Program: ProgramLauncher, Message: message}
}

func adapterExitCode(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return -int(ws.Signal())
			}
			return ws.ExitStatus()
		}
		return exitErr.ExitCode()
	}
	return -1
}

func readAdapterFirstLine(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := pySplitLines(string(data))
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}
