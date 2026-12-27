package rc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	// RouteWatcherPollInterval is the default delay between owner liveness
	// checks in the detached route lifetime watcher, matching the add-on's
	// two-second sleep.
	RouteWatcherPollInterval = 2 * time.Second

	routeWatcherBash = "/bin/bash"

	// routeWatcherScript runs detached after a launcher execs into Claude. It
	// waits until its owner PID is gone and then execs the core's _route_stop
	// for the handle the route handed back.
	routeWatcherScript = `while kill -0 "$3" 2>/dev/null; do sleep "$4"; done; exec -a ccmorph "$1" _route_stop "$2"`
)

// RouteWatcher starts detached route-lifetime watchers. While handle is
// non-empty it waits for ownerPID to exit, then runs
// `<CorePath> _route_stop <handle>` in its place so cleanup outlives the
// launcher's exec and remains bound to the process that owned the route.
type RouteWatcher struct {
	CorePath     string
	BashPath     string
	PollInterval time.Duration
	Env          []string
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
	scriptArgs := []string{
		"-c", routeWatcherScript,
		"ccmorph-rc",
		w.CorePath,
		handle,
		strconv.Itoa(ownerPID),
		strconv.FormatFloat(poll.Seconds(), 'f', -1, 64),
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
// ownerPID and handle, matching the add-on's retire_route_with helper.
func RetireRouteWith(corePath string, ownerPID int, handle string) error {
	return (&RouteWatcher{CorePath: corePath}).Retire(ownerPID, handle)
}
