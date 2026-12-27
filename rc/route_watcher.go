package rc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	// RouteWatcherPollInterval is the default delay between owner liveness
	// checks in the detached route lifetime watcher, matching the add-on's
	// two-second sleep.
	RouteWatcherPollInterval = 2 * time.Second

	routeWatcherBash = "/bin/bash"

	// routeWatcherIdentityScript runs detached after a launcher execs into
	// Claude. On each poll it confirms both that the owner PID is alive and
	// that its kernel start token still matches the original owner (which
	// execve preserves, while PID reuse changes). As soon as the owner exits
	// or a different process reuses its PID, the watcher execs _route_stop.
	routeWatcherIdentityScript = `while kill -0 "$3" 2>/dev/null; do cur=$("$1" util rc-proc-started "$3" 2>/dev/null) || break; [ "$cur" = "$5" ] || break; sleep "$4"; done; exec -a ccmorph "$1" _route_stop "$2"`

	// routeWatcherPIDScript is the fallback when the OS exposes no exact
	// process start token for a live owner.
	routeWatcherPIDScript = `while kill -0 "$3" 2>/dev/null; do sleep "$4"; done; exec -a ccmorph "$1" _route_stop "$2"`

	// routeWatcherStopNowScript runs when the owner had already exited before
	// Retire was called, avoiding any race with a later process reusing the PID.
	routeWatcherStopNowScript = `exec -a ccmorph "$1" _route_stop "$2"`
)

// RouteWatcher starts detached route-lifetime watchers. While handle is
// non-empty it waits for ownerPID (matching its captured kernel start token so
// PID reuse cannot hold a route open) to exit, then runs
// `<CorePath> _route_stop <handle>` in its place so cleanup outlives the
// launcher's exec and remains bound to the process that owned the route.
type RouteWatcher struct {
	CorePath     string
	BashPath     string
	PollInterval time.Duration
	Env          []string
	// OwnerStarted pins the owner's kernel start token (agentproxy.ProcStarted)
	// when the caller already recorded it (such as --switch reading an edge
	// record). When empty, Retire reads the live owner's start token before
	// launching the watcher.
	OwnerStarted string
	// ProcStarted overrides agentproxy.ProcStarted for tests.
	ProcStarted func(int) (string, bool)
}

// Retire starts the detached watcher for ownerPID and handle. An empty handle
// is a no-op; a non-positive owner PID is refused so the watcher can never
// observe an unrelated process group. The watcher is in its own session with
// stdin, stdout and stderr on /dev/null, so it neither dies with the launcher
// nor holds the launcher's output pipes.
func (w *RouteWatcher) Retire(ownerPID int, handle string) error {
	if handle == "" {
		return nil
	}
	if ownerPID <= 0 {
		return fmt.Errorf("route watcher: owner pid must be positive, got %d", ownerPID)
	}
	if w == nil {
		return errors.New("route watcher: nil watcher")
	}
	if w.CorePath == "" {
		return errors.New("route watcher: empty core path")
	}
	bash := w.BashPath
	if bash == "" {
		bash = routeWatcherBash
	}
	poll := w.PollInterval
	if poll <= 0 {
		poll = RouteWatcherPollInterval
	}

	expectedStart := w.OwnerStarted
	skipWait := false
	if expectedStart == "" {
		lookup := w.ProcStarted
		if lookup == nil {
			lookup = agentproxy.ProcStarted
		}
		if started, ok := lookup(ownerPID); ok && started != "" {
			expectedStart = started
		} else if proc.Probe(ownerPID) == proc.Gone {
			skipWait = true
		}
	}

	var scriptArgs []string
	switch {
	case skipWait:
		scriptArgs = []string{
			"-c", routeWatcherStopNowScript,
			"ccmorph-rc",
			w.CorePath,
			handle,
		}
	case expectedStart != "":
		scriptArgs = []string{
			"-c", routeWatcherIdentityScript,
			"ccmorph-rc",
			w.CorePath,
			handle,
			strconv.Itoa(ownerPID),
			strconv.FormatFloat(poll.Seconds(), 'f', -1, 64),
			expectedStart,
		}
	default:
		scriptArgs = []string{
			"-c", routeWatcherPIDScript,
			"ccmorph-rc",
			w.CorePath,
			handle,
			strconv.Itoa(ownerPID),
			strconv.FormatFloat(poll.Seconds(), 'f', -1, 64),
		}
	}
	cmd := exec.Command(bash, scriptArgs...)
	if w.Env != nil {
		cmd.Env = w.Env
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("route watcher: %w", err)
	}
	defer devNull.Close()
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("route watcher start: %w", err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

// RetireRouteWith starts the default detached route-lifetime watcher for
// ownerPID and handle, matching the add-on's retire_route_with helper while
// binding cleanup to the owner's kernel start identity.
func RetireRouteWith(corePath string, ownerPID int, handle string) error {
	return (&RouteWatcher{CorePath: corePath}).Retire(ownerPID, handle)
}

// RetireRouteWithStart starts a detached route-lifetime watcher bound to a
// caller-supplied owner start token (for example a live edge record's started
// field).
func RetireRouteWithStart(corePath string, ownerPID int, ownerStarted, handle string) error {
	return (&RouteWatcher{CorePath: corePath, OwnerStarted: ownerStarted}).Retire(ownerPID, handle)
}
