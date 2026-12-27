package rc

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	edgeCleanupPollInterval = 100 * time.Millisecond
	edgeCleanupTries        = 50
)

// EdgeCleaner retires an identity-verified edge proxy and sweeps owned bridge
// artifacts. Its ProcStarted, Probe, Signal, Sleep and timing fields are
// injectable seams so identity checks and TERM-to-KILL escalation are
// deterministic in tests.
type EdgeCleaner struct {
	ProcStarted  func(pid int) (string, bool)
	Probe        func(pid int) proc.State
	Signal       func(pid int, sig syscall.Signal) error
	PollInterval time.Duration
	Tries        int
	Sleep        func(time.Duration)
}

// NewEdgeCleaner returns an EdgeCleaner wired to the real process identity,
// probe and signal primitives.
func NewEdgeCleaner() *EdgeCleaner {
	return &EdgeCleaner{}
}

func (c *EdgeCleaner) procStarted(pid int) (string, bool) {
	if c != nil && c.ProcStarted != nil {
		return c.ProcStarted(pid)
	}
	return agentproxy.ProcStarted(pid)
}

func (c *EdgeCleaner) probe(pid int) proc.State {
	if c != nil && c.Probe != nil {
		return c.Probe(pid)
	}
	return proc.Probe(pid)
}

func (c *EdgeCleaner) signal(pid int, sig syscall.Signal) error {
	if c != nil && c.Signal != nil {
		return c.Signal(pid, sig)
	}
	return syscall.Kill(pid, sig)
}

func (c *EdgeCleaner) pollInterval() time.Duration {
	if c != nil && c.PollInterval > 0 {
		return c.PollInterval
	}
	return edgeCleanupPollInterval
}

func (c *EdgeCleaner) tries() int {
	if c != nil && c.Tries > 0 {
		return c.Tries
	}
	return edgeCleanupTries
}

func (c *EdgeCleaner) sleep(interval time.Duration) {
	if c != nil && c.Sleep != nil {
		c.Sleep(interval)
		return
	}
	time.Sleep(interval)
}

// EdgeGone reports proof that the edge process started at pid is gone: the
// process at pid started at another moment, or no process holds the pid. An
// unreadable start token with an alive or unknown probe proves nothing and
// keeps the artifact.
func EdgeGone(pid int, started string) bool {
	return NewEdgeCleaner().gone(pid, started)
}

func (c *EdgeCleaner) gone(pid int, started string) bool {
	if now, ok := c.procStarted(pid); ok {
		return now != started
	}
	return c.probe(pid) == proc.Gone
}

// verifyInitialRetire refuses when the process at pid is not provably the
// recorded edge: a changed token is a reused PID, and an unreadable token on a
// live or unknown process proves nothing. Only a proven-gone pid is accepted
// without verification.
func (c *EdgeCleaner) verifyInitialRetire(pid int, started string) error {
	if now, ok := c.procStarted(pid); ok {
		if now != started {
			return &DiagnosticError{
				Program: ProgramLauncher,
				Message: fmt.Sprintf("edge pid %d is no longer the recorded process; refusing to signal it", pid),
			}
		}
		return nil
	}
	if c.probe(pid) == proc.Gone {
		return nil
	}
	return &DiagnosticError{
		Program: ProgramLauncher,
		Message: fmt.Sprintf("cannot verify edge pid %d start token; refusing to signal it", pid),
	}
}

// verifyEscalation rechecks identity before TERM escalates to KILL. A changed
// token means the recorded process exited and the pid was reused, so it is
// safe to stop escalation; an unreadable token on a live or unknown process
// still refuses.
func (c *EdgeCleaner) verifyEscalation(pid int, started string) (bool, error) {
	if now, ok := c.procStarted(pid); ok {
		if now != started {
			return false, nil
		}
		return true, nil
	}
	if c.probe(pid) == proc.Gone {
		return false, nil
	}
	return false, &DiagnosticError{
		Program: ProgramLauncher,
		Message: fmt.Sprintf("cannot verify edge pid %d start token; refusing to signal it", pid),
	}
}

func (c *EdgeCleaner) waitGone(pid int, started string) bool {
	if c.gone(pid, started) {
		return true
	}
	tries := c.tries()
	interval := c.pollInterval()
	for i := 0; i < tries; i++ {
		c.sleep(interval)
		if c.gone(pid, started) {
			return true
		}
	}
	return c.gone(pid, started)
}

// Retire stops the edge identified by pid and started, sending TERM then KILL
// only after confirming the token matches the process now at pid. A missing or
// unreadable token, an unknown probe, or a token that differs refuses rather
// than signalling an unrelated reused PID.
func (c *EdgeCleaner) Retire(pid int, started string) error {
	if pid <= 0 {
		return fmt.Errorf("rc: invalid edge pid %d", pid)
	}
	if started == "" {
		return &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("edge %d has no recorded start token; refusing to signal it", pid),
		}
	}
	if err := c.verifyInitialRetire(pid, started); err != nil {
		return err
	}
	if c.gone(pid, started) {
		return nil
	}
	if err := c.signal(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		// Other signal failures leave the probe below to decide.
	}
	if c.waitGone(pid, started) {
		return nil
	}
	verified, err := c.verifyEscalation(pid, started)
	if err != nil {
		return err
	}
	if !verified {
		return nil
	}
	if err := c.signal(pid, syscall.SIGKILL); err != nil && errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if c.waitGone(pid, started) {
		return nil
	}
	return &DiagnosticError{
		Program: ProgramLauncher,
		Message: fmt.Sprintf("edge %d will not exit; refusing to continue", pid),
	}
}

// SweepOrphans removes switch handoffs and per-launch files whose writing
// process is proved gone. Files of live processes, unknown probes and current
// taker tags are kept.
func (c *EdgeCleaner) SweepOrphans(bridge string) error {
	if bridge == "" {
		return errors.New("rc: empty edge bridge directory")
	}
	if _, err := os.Stat(bridge); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := c.sweepHandoffs(bridge); err != nil {
		return err
	}
	entries, err := os.ReadDir(bridge)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	prefixes := []string{"route-key.", "addon.", "held.", "served.", "taken.", "proxy-ready."}
	for _, entry := range entries {
		name := entry.Name()
		matched := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(name, prefix) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		parts := strings.Split(name, ".")
		if len(parts) < 2 || !allDecimalDigits(parts[1]) {
			continue
		}
		pid, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		path := newLogicalPath(bridge).join(name).String()
		if strings.HasPrefix(name, "taken.") && c.takerReplaced(parts, pid) {
			_ = os.Remove(path)
			continue
		}
		if c.probe(pid) != proc.Gone {
			continue
		}
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			_ = os.RemoveAll(path)
		} else {
			_ = os.Remove(path)
		}
	}
	return nil
}

func (c *EdgeCleaner) takerReplaced(parts []string, pid int) bool {
	if len(parts) < 5 || parts[2] == "unknown" {
		return false
	}
	now, ok := c.procStarted(pid)
	return ok && agentproxy.StartTag(now) != parts[2]
}

func (c *EdgeCleaner) sweepHandoffs(bridge string) error {
	release, err := SwitchLock(bridge)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer release()
	entries, err := os.ReadDir(bridge)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "switch-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := newLogicalPath(bridge).join(name).String()
		data, err := ReadRecordBytes(path, MaxRecordBytes)
		if err != nil {
			var tooLarge *RecordTooLargeError
			if errors.As(err, &tooLarge) {
				_ = os.Remove(path)
			}
			continue
		}
		rec, err := DecodeHandoffRecord(data)
		if err != nil {
			_ = os.Remove(path)
			continue
		}
		edge, ok := rec.Edge.Get()
		if !ok || edge <= 0 {
			_ = os.Remove(path)
			continue
		}
		if !rec.EdgeStarted.Set {
			_ = os.Remove(path)
			continue
		}
		started, _ := rec.EdgeStarted.Get()
		if !c.gone(edge, started) {
			continue
		}
		_ = os.Remove(path)
	}
	return nil
}
