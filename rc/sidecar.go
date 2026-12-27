package rc

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	// SidecarRetireTries is how many times each of SIGTERM and SIGKILL is
	// followed by a liveness probe before retirement refuses, matching the
	// add-on's 50-try wait (issue #595).
	SidecarRetireTries = 50

	// SidecarPollInterval is the delay between retirement probes.
	SidecarPollInterval = 100 * time.Millisecond

	// SidecarListenTimeout bounds the connection probe of an upstream URL.
	SidecarListenTimeout = time.Second
)

// SidecarLedgerPath returns the profile's sidecar ledger path under bridge.
// The file-name part is agentproxy.EdgeName so a valid profile name is kept
// whole and no two distinct routes collide.
func SidecarLedgerPath(bridge, profile string) string {
	return newLogicalPath(bridge).join("sidecar-" + agentproxy.EdgeName(profile) + ".json").String()
}

// SidecarLockPath returns the per-profile sidecar lock path under bridge,
// named by the same edge_name rule as SidecarLedgerPath.
func SidecarLockPath(bridge, profile string) string {
	return newLogicalPath(bridge).join(".sidecar-" + agentproxy.EdgeName(profile) + ".lock").String()
}

// UpstreamListening reports whether the host and port the upstream URL itself
// names accept a TCP connection. It never substitutes this machine's loopback
// for a URL naming another host (issue #899), and a URL with no port to ask
// is not alive.
func UpstreamListening(upstream string) bool {
	return upstreamListening(upstream, net.DialTimeout)
}

type upstreamDialFunc func(network, address string, timeout time.Duration) (net.Conn, error)

func upstreamListening(upstream string, dial upstreamDialFunc) bool {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return false
	}
	conn, err := dial("tcp", net.JoinHostPort(host, port), SidecarListenTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Sidecar keeps one adapter serving a profile beside an edge. Ensure reuses the
// ledger's adapter while it is owned, belongs to this edge process and
// answers; otherwise it retires the old owned adapter, confirmed gone, starts
// exactly one replacement, and records it under a per-profile lock. A record
// that cannot be written stops the new adapter rather than leaving it
// unrecorded.
type Sidecar struct {
	// Bridge is the RC bridge state directory holding sidecar ledgers and
	// locks.
	Bridge string
	// Session starts adapters when Start is nil.
	Session *AdapterSession
	// Env is passed to Session.StartAdapter.
	Env map[string]string

	// Process validates ownership, start tokens and liveness. Its zero value
	// reads the live system.
	Process ProcessMatch

	// Start overrides adapter startup for tests.
	Start func(profile string, owner int) (AdapterURL, error)
	// Signal overrides syscall.Kill for retirement.
	Signal func(pid int, sig syscall.Signal) error
	// Sleep overrides time.Sleep between retirement probes.
	Sleep func(time.Duration)
	// PollInterval overrides SidecarPollInterval when positive.
	PollInterval time.Duration
	// RetireTries overrides SidecarRetireTries when positive.
	RetireTries int
	// Listening overrides UpstreamListening for reuse checks.
	Listening func(upstream string) bool
}

// NewSidecar builds a Sidecar bound to rt's state root and adapter session. A
// nil Runtime produces an unconfigured Sidecar.
func NewSidecar(rt *Runtime) *Sidecar {
	s := &Sidecar{Session: NewAdapterSession(rt)}
	if rt != nil && rt.StateRoot != nil {
		s.Bridge = newLogicalPath(rt.StateRoot()).join("profiles", ".rc-bridge").String()
	}
	return s
}

func (s *Sidecar) sleep(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (s *Sidecar) listening(upstream string) bool {
	if s.Listening != nil {
		return s.Listening(upstream)
	}
	return UpstreamListening(upstream)
}

func (s *Sidecar) start(profile string, owner int) (AdapterURL, error) {
	if s.Start != nil {
		return s.Start(profile, owner)
	}
	if s.Session == nil {
		return AdapterURL{}, errors.New("rc sidecar: nil adapter session")
	}
	return s.Session.StartAdapter(profile, owner, s.Env)
}

func ownershipUncertainError(pid int) error {
	return fmt.Errorf("sidecar adapter %d ownership cannot be confirmed; treating it as still live and refusing to double it", pid)
}

// Retire stops pid and confirms it is gone: SIGTERM then SIGKILL, each polled
// up to RetireTries times. Ownership is proved again immediately before every
// signal, so a PID reused by an unrelated process is never signalled. An
// unreadable process image is uncertain ownership: it is not signalled and, if
// still alive, retirement refuses rather than letting the caller double it.
// Unknown liveness keeps waiting; only a Gone probe proves retirement. A
// process that will not exit is an error so the caller refuses to double the
// adapter rather than leaving both serving (issue #595).
func (s *Sidecar) Retire(pid int, profile string, edge int) error {
	if s == nil {
		return errors.New("rc sidecar: nil sidecar")
	}
	if pid <= 0 {
		return fmt.Errorf("rc sidecar: refusing to retire pid %d", pid)
	}
	if profile == "" {
		return errors.New("rc sidecar: refusing to retire without a profile")
	}
	if edge <= 0 {
		return fmt.Errorf("rc sidecar: refusing to retire pid %d without an edge", pid)
	}
	tries := s.RetireTries
	if tries <= 0 {
		tries = SidecarRetireTries
	}
	poll := s.PollInterval
	if poll <= 0 {
		poll = SidecarPollInterval
	}
	pinnedStart := ""
	pinnedStartKnown := false
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		startBefore, startBeforeOK := s.Process.StartedAt(pid)
		if pinnedStartKnown && (!startBeforeOK || startBefore != pinnedStart) {
			// The original adapter left (and another process may have reused pid).
			return nil
		}
		var bound boundProcess
		if s.Signal == nil {
			var berr error
			bound, berr = openBoundProcess(pid)
			if errors.Is(berr, syscall.ESRCH) {
				return nil
			}
			if berr != nil {
				return ownershipUncertainError(pid)
			}
		}
		ownership := s.Process.Ownership(pid, profile, edge)
		startAfter, startAfterOK := s.Process.StartedAt(pid)
		if ownership == OwnershipOwned {
			switch {
			case pinnedStartKnown && (!startAfterOK || startAfter != pinnedStart):
				bound.close()
				return nil
			case startBeforeOK && (!startAfterOK || startAfter != startBefore):
				bound.close()
				if s.Process.ProbeState(pid) == proc.Gone {
					return nil
				}
				return ownershipUncertainError(pid)
			case startAfterOK && startAfter != "":
				pinnedStart = startAfter
				pinnedStartKnown = true
			}
		}
		switch ownership {
		case OwnershipOwned:
		case OwnershipUnrelated:
			bound.close()
			return nil
		case OwnershipUnknown:
			bound.close()
			if s.Process.ProbeState(pid) == proc.Gone {
				return nil
			}
			return ownershipUncertainError(pid)
		default:
			bound.close()
			return ownershipUncertainError(pid)
		}
		var err error
		if s.Signal != nil {
			err = s.Signal(pid, sig)
		} else {
			err = bound.signal(sig)
		}
		bound.close()
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		// Other signal errors are ignored: the probe below decides.
		for i := 0; i < tries; i++ {
			if s.Process.ProbeState(pid) == proc.Gone {
				return nil
			}
			if pinnedStartKnown {
				if cur, ok := s.Process.StartedAt(pid); ok && cur != "" && cur != pinnedStart {
					return nil
				}
			}
			s.sleep(poll)
		}
	}
	return fmt.Errorf("sidecar adapter %d will not exit; the switch is refused rather than doubled (issue #595)", pid)
}

type sidecarLedgerEntry struct {
	pid          int
	edge         int
	upstream     string
	edgeStarted  string
	hasPID       bool
	hasEdge      bool
	hasUpstream  bool
	hasEdgeStart bool
}

func readSidecarLedger(path string) sidecarLedgerEntry {
	entry := sidecarLedgerEntry{pid: -1, edge: -1}
	rec, err := ReadStateRecord[SidecarRecord](path)
	if err != nil {
		return entry
	}
	// Preserve any recorded PID even when edge or upstream is omitted or null
	// so Ensure evaluates ownership on the live PID instead of discarding it to
	// -1 and doubling an adapter whose ledger was partially written or corrupt.
	if p, ok := rec.PID.Get(); ok {
		entry.pid = p
		entry.hasPID = true
	}
	if e, ok := rec.Edge.Get(); ok {
		entry.edge = e
		entry.hasEdge = true
	}
	if u, ok := rec.Upstream.Get(); ok {
		entry.upstream = u
		entry.hasUpstream = true
	}
	if was, ok := rec.EdgeStarted.Get(); ok {
		entry.edgeStarted = was
		entry.hasEdgeStart = true
	}
	return entry
}

// Ensure returns the (adapter URL, PID) of the one adapter serving profile
// beside ownerPID, whose kernel start token is ownerStarted. Under the
// profile's lock it rechecks that the edge identity is still live, reuses the
// ledger's adapter while it is owned, belongs to this edge and answers,
// otherwise retires the old owned adapter and starts exactly one replacement,
// records it, and rolls the new adapter back if the record cannot be written.
func (s *Sidecar) Ensure(profile string, ownerPID int, ownerStarted string) (AdapterURL, error) {
	if s == nil {
		return AdapterURL{}, errors.New("rc sidecar: nil sidecar")
	}
	if profile == "" {
		return AdapterURL{}, errors.New("rc sidecar: empty profile")
	}
	if s.Bridge == "" {
		return AdapterURL{}, errors.New("rc sidecar: empty bridge directory")
	}
	if ownerPID <= 0 {
		return AdapterURL{}, fmt.Errorf("rc sidecar: owner pid must be positive, got %d", ownerPID)
	}
	ledger := SidecarLedgerPath(s.Bridge, profile)
	lockPath := SidecarLockPath(s.Bridge, profile)
	lock, err := openFlock(lockPath)
	if err != nil {
		return AdapterURL{}, fmt.Errorf("rc sidecar: lock %s: %w", lockPath, err)
	}
	defer releaseFlock(lock)

	if !s.Process.EdgeIdentity(ownerPID, ownerStarted) {
		return AdapterURL{}, fmt.Errorf("edge %d was replaced while this switch waited; nothing was changed -- run `ccmorph-rc %s --switch` again to hand %s to the edge live now (issue #595)", ownerPID, profile, profile)
	}

	old := readSidecarLedger(ledger)
	oldOwnership := s.Process.Ownership(old.pid, profile, old.edge)
	if oldOwnership == OwnershipUnknown && s.Process.ProbeState(old.pid) != proc.Gone {
		return AdapterURL{}, ownershipUncertainError(old.pid)
	}
	ownsOld := oldOwnership == OwnershipOwned
	if old.hasPID && old.pid > 0 && old.hasEdge && old.edge == ownerPID && old.hasUpstream && old.hasEdgeStart && old.edgeStarted == ownerStarted && ownsOld && s.listening(old.upstream) {
		return AdapterURL{URL: old.upstream, PID: old.pid}, nil
	}
	if ownsOld {
		if err := s.Retire(old.pid, profile, old.edge); err != nil {
			return AdapterURL{}, err
		}
	}

	started, err := s.start(profile, ownerPID)
	if err != nil {
		return AdapterURL{}, err
	}
	pidField := Null[int]()
	if started.PID > 0 {
		pidField = Some(started.PID)
	}
	rec := SidecarRecord{
		PID:         pidField,
		Upstream:    Some(started.URL),
		Edge:        Some(ownerPID),
		EdgeStarted: Some(ownerStarted),
	}
	if err := WriteStateRecord(ledger, rec, AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
		if started.PID > 0 {
			if rerr := s.Retire(started.PID, profile, ownerPID); rerr != nil {
				return AdapterURL{}, fmt.Errorf("sidecar record not written (%v); new adapter %d could not be stopped: %w", err, started.PID, rerr)
			}
		}
		return AdapterURL{}, fmt.Errorf("sidecar record not written (%v); its new adapter was stopped, not left unrecorded", err)
	}
	return started, nil
}
