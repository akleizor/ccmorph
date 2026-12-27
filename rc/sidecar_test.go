package rc

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

func sidecarTestBridge(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "state", "profiles", ".rc-bridge")
}

func sidecarTestLedger(pid, edge int, upstream, started string) SidecarRecord {
	return SidecarRecord{
		PID:         Some(pid),
		Upstream:    Some(upstream),
		Edge:        Some(edge),
		EdgeStarted: Some(started),
	}
}

func sidecarWriteLedger(t *testing.T, bridge, profile string, rec SidecarRecord) {
	t.Helper()
	if err := WriteStateRecord(SidecarLedgerPath(bridge, profile), rec, AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
		t.Fatalf("write sidecar ledger: %v", err)
	}
}

func sidecarOwnerImage(pid, owner int, profile string) (string, []string, bool) {
	const core = "/opt/ccmorph/libexec/ccmorph-core"
	if pid <= 0 {
		return "", nil, false
	}
	return core, []string{core, "adapter", profile, "--auto", "--parent-pid", strconv.Itoa(owner)}, true
}

type sidecarSigCall struct {
	pid int
	sig syscall.Signal
}

func TestSidecarPathsPreserveProfileNames(t *testing.T) {
	bridge := filepath.Join("/state", "profiles", ".rc-bridge")
	if got, want := SidecarLedgerPath(bridge, "api_eu"), filepath.Join(bridge, "sidecar-api_eu.json"); got != want {
		t.Errorf("SidecarLedgerPath(api_eu) = %q, want %q", got, want)
	}
	if got, want := SidecarLockPath(bridge, "api_eu"), filepath.Join(bridge, ".sidecar-api_eu.lock"); got != want {
		t.Errorf("SidecarLockPath(api_eu) = %q, want %q", got, want)
	}
	if SidecarLedgerPath(bridge, "api_eu") == SidecarLedgerPath(bridge, "api__eu") {
		t.Error("api_eu and api__eu share a sidecar ledger path")
	}
	if SidecarLockPath(bridge, "api_eu") == SidecarLockPath(bridge, "api__eu") {
		t.Error("api_eu and api__eu share a sidecar lock path")
	}
	// Both sanitize to the same SafePart stem; the EdgeName digest must keep
	// them distinct and out of subdirectories.
	a, b := "team/a", "team-a"
	if SidecarLedgerPath(bridge, a) == SidecarLedgerPath(bridge, b) {
		t.Errorf("invalid routes %q and %q share a sidecar ledger path", a, b)
	}
	for _, route := range []string{a, b} {
		ledger := SidecarLedgerPath(bridge, route)
		lock := SidecarLockPath(bridge, route)
		if filepath.Base(ledger) != "sidecar-"+agentproxy.EdgeName(route)+".json" {
			t.Errorf("ledger %q does not use agentproxy.EdgeName(%q)", ledger, route)
		}
		if filepath.Base(lock) != ".sidecar-"+agentproxy.EdgeName(route)+".lock" {
			t.Errorf("lock %q does not use agentproxy.EdgeName(%q)", lock, route)
		}
		if strings.Contains(ledger, "team/a") || strings.Contains(lock, "team/a") {
			t.Errorf("route %q leaked a path separator into %q / %q", route, ledger, lock)
		}
	}
}

func TestSidecarFromRuntime(t *testing.T) {
	stateRoot := t.TempDir()
	rt := &Runtime{StateRoot: func() string { return stateRoot }}
	s := NewSidecar(rt)
	wantBridge := filepath.Join(stateRoot, "profiles", ".rc-bridge")
	if s.Bridge != wantBridge {
		t.Errorf("NewSidecar bridge = %q, want %q", s.Bridge, wantBridge)
	}
	if s.Session == nil {
		t.Error("NewSidecar session is nil")
	}
	if s.Session.StateRoot != stateRoot {
		t.Errorf("NewSidecar session state root = %q, want %q", s.Session.StateRoot, stateRoot)
	}
	if nilSidecar := NewSidecar(nil); nilSidecar.Bridge != "" || nilSidecar.Session == nil {
		t.Errorf("NewSidecar(nil) = %+v, want empty bridge with a session", nilSidecar)
	}
}

func TestSidecarReusesOwnedLiveAdapter(t *testing.T) {
	bridge := sidecarTestBridge(t)
	const (
		profile = "work"
		owner   = 4242
		started = "darwin:1700000000.123456"
		oldPID  = 5151
	)
	upstream := "http://127.0.0.1:43111"
	sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, upstream, started))

	starts := 0
	var signals []sidecarSigCall
	s := &Sidecar{
		Bridge: bridge,
		Process: ProcessMatch{
			Started: func(pid int) (string, bool) {
				if pid == owner {
					return started, true
				}
				return "", false
			},
			Image: func(pid int) (string, []string, bool) {
				if pid == oldPID {
					return sidecarOwnerImage(pid, owner, profile)
				}
				return "", nil, false
			},
		},
		Start: func(profile string, owner int) (AdapterURL, error) {
			starts++
			return AdapterURL{}, errors.New("adapter must not start when the owned one is live")
		},
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sidecarSigCall{pid, sig})
			return nil
		},
		Listening: func(u string) bool { return u == upstream },
	}
	got, err := s.Ensure(profile, owner, started)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got.URL != upstream || got.PID != oldPID {
		t.Errorf("Ensure = %+v, want URL %q PID %d", got, upstream, oldPID)
	}
	if starts != 0 {
		t.Errorf("started %d adapters, want 0 on reuse", starts)
	}
	if len(signals) != 0 {
		t.Errorf("signalled %v, want none on reuse", signals)
	}
}

func TestSidecarReplacesAdapterNotBelongingToCurrentEdge(t *testing.T) {
	const (
		profile = "work"
		owner   = 4242
		started = "12000000-0000-0000-0000-000000000000:12345"
		oldEdge = 4343
		oldPID  = 5151
		newPID  = 6262
	)
	oldUpstream := "http://127.0.0.1:43111"
	newUpstream := "http://127.0.0.1:43112"
	cases := []struct {
		name  string
		rec   func() SidecarRecord
		owned int
	}{
		{
			name: "ledger edge pid differs",
			rec: func() SidecarRecord {
				return sidecarTestLedger(oldPID, oldEdge, oldUpstream, started)
			},
			owned: oldEdge,
		},
		{
			name: "ledger edge start token differs",
			rec: func() SidecarRecord {
				return sidecarTestLedger(oldPID, owner, oldUpstream, "darwin:1700000000.111111")
			},
			owned: owner,
		},
		{
			name: "ledger edge start token missing",
			rec: func() SidecarRecord {
				r := sidecarTestLedger(oldPID, owner, oldUpstream, started)
				r.EdgeStarted = Null[string]()
				return r
			},
			owned: owner,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := sidecarTestBridge(t)
			sidecarWriteLedger(t, bridge, profile, tc.rec())
			starts := 0
			var signals []sidecarSigCall
			s := &Sidecar{
				Bridge: bridge,
				Process: ProcessMatch{
					Started: func(pid int) (string, bool) {
						if pid == owner {
							return started, true
						}
						return "", false
					},
					Image: func(pid int) (string, []string, bool) {
						if pid == oldPID {
							return sidecarOwnerImage(pid, tc.owned, profile)
						}
						return "", nil, false
					},
					Probe: func(int) proc.State { return proc.Gone },
				},
				Start: func(profile string, owner int) (AdapterURL, error) {
					starts++
					return AdapterURL{URL: newUpstream, PID: newPID}, nil
				},
				Signal: func(pid int, sig syscall.Signal) error {
					signals = append(signals, sidecarSigCall{pid, sig})
					return nil
				},
				Sleep:       func(time.Duration) {},
				RetireTries: 1,
				Listening:   func(string) bool { return true },
			}
			got, err := s.Ensure(profile, owner, started)
			if err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if got.URL != newUpstream || got.PID != newPID {
				t.Errorf("Ensure = %+v, want replacement %s pid %d", got, newUpstream, newPID)
			}
			if starts != 1 {
				t.Errorf("started %d adapters, want 1 replacement", starts)
			}
			want := []sidecarSigCall{{oldPID, syscall.SIGTERM}}
			if len(signals) != 1 || signals[0] != want[0] {
				t.Errorf("signals = %v, want %v", signals, want)
			}
		})
	}
}

func TestSidecarOverlappingSwitchesCreateOneAdapter(t *testing.T) {
	bridge := sidecarTestBridge(t)
	const (
		profile = "work"
		owner   = 9000
		started = "12000000-0000-0000-0000-000000000000:12345"
		newPID  = 6001
	)
	const newURL = "http://127.0.0.1:45001"

	var mu sync.Mutex
	starts := 0
	lockHeldAtStart := false
	lockErr := ""
	inStart := make(chan struct{})
	release := make(chan struct{})

	s := &Sidecar{
		Bridge: bridge,
		Process: ProcessMatch{
			Started: func(pid int) (string, bool) {
				if pid == owner {
					return started, true
				}
				return "", false
			},
			Image: func(pid int) (string, []string, bool) {
				if pid == newPID {
					return sidecarOwnerImage(pid, owner, profile)
				}
				return "", nil, false
			},
		},
		Start: func(profile string, owner int) (AdapterURL, error) {
			mu.Lock()
			starts++
			call := starts
			mu.Unlock()
			if call == 1 {
				lockPath := SidecarLockPath(bridge, profile)
				f, err := os.OpenFile(lockPath, os.O_WRONLY, 0)
				if err != nil {
					mu.Lock()
					lockErr = err.Error()
					mu.Unlock()
				} else {
					ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
					if ferr == nil {
						_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					}
					_ = f.Close()
					mu.Lock()
					lockHeldAtStart = errors.Is(ferr, syscall.EWOULDBLOCK) || errors.Is(ferr, syscall.EAGAIN)
					if !lockHeldAtStart {
						lockErr = fmt.Sprintf("flock LOCK_NB: %v", ferr)
					}
					mu.Unlock()
				}
				close(inStart)
				<-release
			}
			return AdapterURL{URL: newURL, PID: newPID}, nil
		},
		Signal: func(pid int, sig syscall.Signal) error {
			return fmt.Errorf("unexpected signal %v to %d", sig, pid)
		},
		Listening: func(u string) bool { return u == newURL },
	}

	type result struct {
		got AdapterURL
		err error
	}
	first := make(chan result, 1)
	go func() {
		got, err := s.Ensure(profile, owner, started)
		first <- result{got, err}
	}()
	<-inStart
	second := make(chan result, 1)
	entered := make(chan struct{})
	go func() {
		close(entered)
		got, err := s.Ensure(profile, owner, started)
		second <- result{got, err}
	}()
	<-entered
	close(release)

	r1, r2 := <-first, <-second
	for i, r := range []result{r1, r2} {
		if r.err != nil {
			t.Fatalf("Ensure call %d: %v", i+1, r.err)
		}
		if r.got.URL != newURL || r.got.PID != newPID {
			t.Errorf("Ensure call %d = %+v, want %s pid %d", i+1, r.got, newURL, newPID)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if starts != 1 {
		t.Errorf("overlapping switches started %d adapters, want 1", starts)
	}
	if !lockHeldAtStart {
		t.Errorf("sidecar lock was not held during adapter start: %s", lockErr)
	}
}

func TestSidecarRechecksEdgeAfterLock(t *testing.T) {
	bridge := sidecarTestBridge(t)
	const (
		profile = "work"
		owner   = 4242
		oldTok  = "darwin:1700000000.123456"
		newTok  = "darwin:1700000100.654321"
	)
	starts := 0
	s := &Sidecar{
		Bridge: bridge,
		Process: ProcessMatch{
			Started: func(pid int) (string, bool) {
				if pid == owner {
					return newTok, true
				}
				return "", false
			},
		},
		Start: func(profile string, owner int) (AdapterURL, error) {
			starts++
			return AdapterURL{URL: "http://127.0.0.1:45000", PID: 7000}, nil
		},
		Signal: func(pid int, sig syscall.Signal) error {
			return fmt.Errorf("unexpected signal %v to %d", sig, pid)
		},
	}
	got, err := s.Ensure(profile, owner, oldTok)
	if err == nil {
		t.Fatalf("Ensure succeeded with replaced edge: %+v", got)
	}
	if !strings.Contains(err.Error(), "was replaced while this switch waited") || !strings.Contains(err.Error(), "issue #595") {
		t.Errorf("Ensure error = %q, want replaced-edge refusal", err)
	}
	if starts != 0 {
		t.Errorf("started %d adapters after edge replacement, want 0", starts)
	}
	if _, err := os.ReadFile(SidecarLedgerPath(bridge, profile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ledger after refused switch: %v, want not exist", err)
	}
}

func TestSidecarStaleLedgerNeverSignalsUnrelated(t *testing.T) {
	const (
		profile = "work"
		owner   = 4242
		started = "darwin:1700000000.123456"
		oldPID  = 5151
		newPID  = 6161
	)
	oldUpstream := "http://127.0.0.1:43111"
	newUpstream := "http://127.0.0.1:43112"
	core := "/opt/ccmorph/libexec/ccmorph-core"
	cases := []struct {
		name  string
		image func(int) (string, []string, bool)
	}{
		{
			name: "unrelated process",
			image: func(pid int) (string, []string, bool) {
				return "/usr/bin/python3", []string{"python3", "server.py"}, true
			},
		},
		{
			name: "spoofed profile and edge words",
			image: func(pid int) (string, []string, bool) {
				return core, []string{core, "adapter", "different-profile", "--model", profile, "--parent-pid", strconv.Itoa(owner)}, true
			},
		},
		{
			name: "wrong parent pid",
			image: func(pid int) (string, []string, bool) {
				return core, []string{core, "adapter", profile, "--parent-pid", "9999"}, true
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := sidecarTestBridge(t)
			sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, oldUpstream, started))
			starts := 0
			var signals []sidecarSigCall
			s := &Sidecar{
				Bridge: bridge,
				Process: ProcessMatch{
					Started: func(pid int) (string, bool) {
						if pid == owner {
							return started, true
						}
						return "", false
					},
					Image: tc.image,
					Probe: func(pid int) proc.State {
						return proc.Alive
					},
				},
				Start: func(profile string, owner int) (AdapterURL, error) {
					starts++
					return AdapterURL{URL: newUpstream, PID: newPID}, nil
				},
				Signal: func(pid int, sig syscall.Signal) error {
					signals = append(signals, sidecarSigCall{pid, sig})
					return nil
				},
				Sleep:       func(time.Duration) {},
				RetireTries: 1,
				Listening:   func(string) bool { return true },
			}
			got, err := s.Ensure(profile, owner, started)
			if err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if got.URL != newUpstream || got.PID != newPID {
				t.Errorf("Ensure = %+v, want replacement %s pid %d", got, newUpstream, newPID)
			}
			if len(signals) != 0 {
				t.Errorf("stale ledger signalled unrelated process: %v", signals)
			}
			if starts != 1 {
				t.Errorf("started %d adapters, want 1 replacement", starts)
			}
			rec, err := ReadStateRecord[SidecarRecord](SidecarLedgerPath(bridge, profile))
			if err != nil {
				t.Fatalf("read ledger after replacement: %v", err)
			}
			if pid, ok := rec.PID.Get(); !ok || pid != newPID {
				t.Errorf("ledger pid = %d, %v; want %d", pid, ok, newPID)
			}
			if upstream, ok := rec.Upstream.Get(); !ok || upstream != newUpstream {
				t.Errorf("ledger upstream = %q, %v; want %q", upstream, ok, newUpstream)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		probe proc.State
	}{
		{name: "alive", probe: proc.Alive},
		{name: "unknown liveness", probe: proc.Unknown},
	} {
		t.Run("unreadable image with "+tc.name+" probe refuses replacement", func(t *testing.T) {
			bridge := sidecarTestBridge(t)
			sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, oldUpstream, started))
			starts := 0
			var signals []sidecarSigCall
			s := &Sidecar{
				Bridge: bridge,
				Process: ProcessMatch{
					Started: func(pid int) (string, bool) {
						if pid == owner {
							return started, true
						}
						return "", false
					},
					Image: func(pid int) (string, []string, bool) {
						return "", nil, false
					},
					Probe: func(int) proc.State { return tc.probe },
				},
				Start: func(profile string, owner int) (AdapterURL, error) {
					starts++
					return AdapterURL{URL: newUpstream, PID: newPID}, nil
				},
				Signal: func(pid int, sig syscall.Signal) error {
					signals = append(signals, sidecarSigCall{pid, sig})
					return nil
				},
				Sleep:       func(time.Duration) {},
				RetireTries: 1,
				Listening:   func(string) bool { return false },
			}
			got, err := s.Ensure(profile, owner, started)
			if err == nil {
				t.Fatalf("Ensure succeeded with unreadable old adapter ownership: %+v", got)
			}
			if !strings.Contains(err.Error(), "ownership cannot be confirmed") || !strings.Contains(err.Error(), "treating it as still live") {
				t.Errorf("Ensure error = %q, want uncertain-ownership refusal", err)
			}
			if starts != 0 {
				t.Errorf("started %d adapters while old ownership was unknown, want 0", starts)
			}
			if len(signals) != 0 {
				t.Errorf("signalled %v without ownership proof, want none", signals)
			}
			rec, rerr := ReadStateRecord[SidecarRecord](SidecarLedgerPath(bridge, profile))
			if rerr != nil {
				t.Fatalf("read unchanged ledger: %v", rerr)
			}
			if pid, ok := rec.PID.Get(); !ok || pid != oldPID {
				t.Errorf("ledger pid = %d, %v; want unchanged %d", pid, ok, oldPID)
			}
		})
	}

	t.Run("unreadable image with gone probe allows replacement", func(t *testing.T) {
		bridge := sidecarTestBridge(t)
		sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, oldUpstream, started))
		starts := 0
		var signals []sidecarSigCall
		s := &Sidecar{
			Bridge: bridge,
			Process: ProcessMatch{
				Started: func(pid int) (string, bool) {
					if pid == owner {
						return started, true
					}
					return "", false
				},
				Image: func(pid int) (string, []string, bool) {
					return "", nil, false
				},
				Probe: func(int) proc.State { return proc.Gone },
			},
			Start: func(profile string, owner int) (AdapterURL, error) {
				starts++
				return AdapterURL{URL: newUpstream, PID: newPID}, nil
			},
			Signal: func(pid int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{pid, sig})
				return nil
			},
			Sleep:       func(time.Duration) {},
			RetireTries: 1,
			Listening:   func(string) bool { return false },
		}
		got, err := s.Ensure(profile, owner, started)
		if err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if got.URL != newUpstream || got.PID != newPID {
			t.Errorf("Ensure = %+v, want replacement %s pid %d", got, newUpstream, newPID)
		}
		if starts != 1 {
			t.Errorf("started %d adapters, want 1 replacement after Gone probe", starts)
		}
		if len(signals) != 0 {
			t.Errorf("signalled %v for a gone process, want none", signals)
		}
	})

	for _, tc := range []struct {
		name       string
		rec        SidecarRecord
		probe      proc.State
		wantErr    bool
		wantStarts int
	}{
		{
			name:       "ledger pid with zero edge and alive probe",
			rec:        sidecarTestLedger(oldPID, 0, oldUpstream, started),
			probe:      proc.Alive,
			wantErr:    true,
			wantStarts: 0,
		},
		{
			name:       "ledger pid with zero edge and gone probe",
			rec:        sidecarTestLedger(oldPID, 0, oldUpstream, started),
			probe:      proc.Gone,
			wantErr:    false,
			wantStarts: 1,
		},
		{
			name: "ledger pid with omitted edge and alive probe",
			rec: SidecarRecord{
				PID:         Some(oldPID),
				Upstream:    Some(oldUpstream),
				EdgeStarted: Some(started),
			},
			probe:      proc.Alive,
			wantErr:    true,
			wantStarts: 0,
		},
		{
			name: "ledger pid with null edge and alive probe",
			rec: SidecarRecord{
				PID:         Some(oldPID),
				Edge:        Null[int](),
				Upstream:    Some(oldUpstream),
				EdgeStarted: Some(started),
			},
			probe:      proc.Alive,
			wantErr:    true,
			wantStarts: 0,
		},
		{
			name: "ledger pid with null edge and gone probe",
			rec: SidecarRecord{
				PID:         Some(oldPID),
				Edge:        Null[int](),
				Upstream:    Some(oldUpstream),
				EdgeStarted: Some(started),
			},
			probe:      proc.Gone,
			wantErr:    false,
			wantStarts: 1,
		},
		{
			name: "ledger pid with omitted upstream and alive probe",
			rec: SidecarRecord{
				PID:         Some(oldPID),
				Edge:        Null[int](),
				EdgeStarted: Some(started),
			},
			probe:      proc.Alive,
			wantErr:    true,
			wantStarts: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := sidecarTestBridge(t)
			sidecarWriteLedger(t, bridge, profile, tc.rec)
			starts := 0
			var signals []sidecarSigCall
			s := &Sidecar{
				Bridge: bridge,
				Process: ProcessMatch{
					Started: func(pid int) (string, bool) {
						if pid == owner {
							return started, true
						}
						return "", false
					},
					Image: func(pid int) (string, []string, bool) {
						return sidecarOwnerImage(pid, owner, profile)
					},
					Probe: func(int) proc.State { return tc.probe },
				},
				Start: func(profile string, owner int) (AdapterURL, error) {
					starts++
					return AdapterURL{URL: newUpstream, PID: newPID}, nil
				},
				Signal: func(pid int, sig syscall.Signal) error {
					signals = append(signals, sidecarSigCall{pid, sig})
					return nil
				},
				Sleep:       func(time.Duration) {},
				RetireTries: 1,
				Listening:   func(string) bool { return false },
			}
			got, err := s.Ensure(profile, owner, started)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Ensure succeeded with unproven ledger edge: %+v", got)
				}
				if !strings.Contains(err.Error(), "ownership cannot be confirmed") {
					t.Errorf("Ensure error = %q, want uncertain-ownership refusal", err)
				}
			} else if err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if starts != tc.wantStarts {
				t.Errorf("started %d adapters, want %d", starts, tc.wantStarts)
			}
			if len(signals) != 0 {
				t.Errorf("signalled %v without a valid edge identity, want none", signals)
			}
		})
	}

	t.Run("corrupt ledger", func(t *testing.T) {
		bridge := sidecarTestBridge(t)
		ledger := SidecarLedgerPath(bridge, profile)
		if err := os.MkdirAll(filepath.Dir(ledger), PrivateDirMode); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ledger, []byte("{not json"), PrivateFileMode); err != nil {
			t.Fatal(err)
		}
		var signals []sidecarSigCall
		s := &Sidecar{
			Bridge: bridge,
			Process: ProcessMatch{
				Started: func(pid int) (string, bool) {
					if pid == owner {
						return started, true
					}
					return "", false
				},
				Image: func(pid int) (string, []string, bool) {
					return sidecarOwnerImage(pid, owner, profile)
				},
				Probe: func(int) proc.State { return proc.Alive },
			},
			Start: func(profile string, owner int) (AdapterURL, error) {
				return AdapterURL{URL: newUpstream, PID: newPID}, nil
			},
			Signal: func(pid int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{pid, sig})
				return nil
			},
		}
		got, err := s.Ensure(profile, owner, started)
		if err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if got.PID != newPID || len(signals) != 0 {
			t.Errorf("Ensure = %+v signals %v, want replacement with no signal", got, signals)
		}
	})
}

func TestSidecarWrongUpstreamHostNeverProvesLiveness(t *testing.T) {
	const goodHostPort = "127.0.0.1:43117"
	var dialed []string
	dial := func(network, address string, _ time.Duration) (net.Conn, error) {
		dialed = append(dialed, network+" "+address)
		if network == "tcp" && address == goodHostPort {
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		}
		return nil, errors.New("refused")
	}
	goodURL := "http://" + goodHostPort
	wrongURL := "http://127.0.0.2:43117"
	if !upstreamListening(goodURL, dial) {
		t.Errorf("upstreamListening(%q) = false, want true for the live host:port", goodURL)
	}
	if upstreamListening(wrongURL, dial) {
		t.Errorf("upstreamListening(%q) = true, want false for a different host", wrongURL)
	}
	if len(dialed) != 2 || dialed[0] != "tcp "+goodHostPort || dialed[1] != "tcp 127.0.0.2:43117" {
		t.Errorf("dialed %v, want the exact host and port the URL names", dialed)
	}
	for _, bad := range []string{"http://127.0.0.1", "not a url", "http://127.0.0.1:0"} {
		dialed = nil
		if upstreamListening(bad, dial) {
			t.Errorf("upstreamListening(%q) = true, want false", bad)
		}
		if len(dialed) != 0 {
			t.Errorf("upstreamListening(%q) dialed %v, want no connection attempt", bad, dialed)
		}
	}
	// Exercise the real dialer too where the host permits loopback binding.
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Cleanup(func() { _ = ln.Close() })
		port := ln.Addr().(*net.TCPAddr).Port
		live := fmt.Sprintf("http://127.0.0.1:%d", port)
		wrong := fmt.Sprintf("http://127.0.0.2:%d", port)
		if !UpstreamListening(live) {
			t.Errorf("UpstreamListening(%q) = false, want true for the live listener", live)
		}
		if UpstreamListening(wrong) {
			t.Errorf("UpstreamListening(%q) = true, want false for a different host", wrong)
		}
	}

	const (
		profile = "work"
		owner   = 4242
		started = "darwin:1700000000.123456"
		oldPID  = 5151
		newPID  = 7171
	)
	newURL := "http://127.0.0.1:43119"
	bridge := sidecarTestBridge(t)
	sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, wrongURL, started))
	starts := 0
	var signals []sidecarSigCall
	s := &Sidecar{
		Bridge: bridge,
		Process: ProcessMatch{
			Started: func(pid int) (string, bool) {
				if pid == owner {
					return started, true
				}
				return "", false
			},
			Image: func(pid int) (string, []string, bool) {
				if pid == oldPID {
					return sidecarOwnerImage(pid, owner, profile)
				}
				return "", nil, false
			},
			Probe: func(int) proc.State { return proc.Gone },
		},
		Start: func(profile string, owner int) (AdapterURL, error) {
			starts++
			return AdapterURL{URL: newURL, PID: newPID}, nil
		},
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sidecarSigCall{pid, sig})
			return nil
		},
		Sleep:       func(time.Duration) {},
		RetireTries: 1,
	}
	got, err := s.Ensure(profile, owner, started)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got.URL != newURL || got.PID != newPID {
		t.Errorf("Ensure = %+v, want replacement url %q pid %d", got, newURL, newPID)
	}
	if starts != 1 {
		t.Errorf("started %d adapters, want 1 after wrong-host ledger", starts)
	}
	if len(signals) != 1 || signals[0].pid != oldPID || signals[0].sig != syscall.SIGTERM {
		t.Errorf("signals = %v, want one SIGTERM to %d", signals, oldPID)
	}
}

func TestSidecarRetiresUnresponsiveAdapterAndAbortsReplacement(t *testing.T) {
	const (
		profile = "work"
		owner   = 4242
		started = "darwin:1700000000.123456"
		oldPID  = 5151
	)
	upstream := "http://127.0.0.1:43111"
	for _, tc := range []struct {
		name  string
		probe proc.State
	}{
		{name: "alive", probe: proc.Alive},
		{name: "unknown", probe: proc.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := sidecarTestBridge(t)
			sidecarWriteLedger(t, bridge, profile, sidecarTestLedger(oldPID, owner, upstream, started))
			starts := 0
			var signals []sidecarSigCall
			s := &Sidecar{
				Bridge: bridge,
				Process: ProcessMatch{
					Started: func(pid int) (string, bool) {
						if pid == owner {
							return started, true
						}
						return "", false
					},
					Image: func(pid int) (string, []string, bool) {
						if pid == oldPID {
							return sidecarOwnerImage(pid, owner, profile)
						}
						return "", nil, false
					},
					Probe: func(int) proc.State { return tc.probe },
				},
				Start: func(profile string, owner int) (AdapterURL, error) {
					starts++
					return AdapterURL{URL: "http://127.0.0.1:45099", PID: 8001}, nil
				},
				Signal: func(pid int, sig syscall.Signal) error {
					signals = append(signals, sidecarSigCall{pid, sig})
					return nil
				},
				Sleep:       func(time.Duration) {},
				RetireTries: 2,
				Listening:   func(string) bool { return false },
			}
			got, err := s.Ensure(profile, owner, started)
			if err == nil {
				t.Fatalf("Ensure succeeded after retirement refusal: %+v", got)
			}
			if !strings.Contains(err.Error(), "will not exit") || !strings.Contains(err.Error(), "refused rather than doubled") {
				t.Errorf("Ensure error = %q, want refusal to double", err)
			}
			if starts != 0 {
				t.Errorf("started %d adapters after retirement refusal, want 0", starts)
			}
			want := []sidecarSigCall{{oldPID, syscall.SIGTERM}, {oldPID, syscall.SIGKILL}}
			if len(signals) != len(want) || signals[0] != want[0] || signals[1] != want[1] {
				t.Errorf("signals = %v, want %v", signals, want)
			}
		})
	}
}

func TestSidecarRollsBackNewAdapterOnRecordWriteFailure(t *testing.T) {
	bridge := sidecarTestBridge(t)
	const (
		profile = "work"
		owner   = 4242
		started = "darwin:1700000000.123456"
		newPID  = 7007
	)
	newURL := "http://127.0.0.1:45002"
	ledger := SidecarLedgerPath(bridge, profile)
	if err := os.MkdirAll(filepath.Dir(ledger), PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ledger, PrivateDirMode); err != nil {
		t.Fatalf("make ledger path a directory: %v", err)
	}
	starts := 0
	var signals []sidecarSigCall
	s := &Sidecar{
		Bridge: bridge,
		Process: ProcessMatch{
			Started: func(pid int) (string, bool) {
				if pid == owner {
					return started, true
				}
				return "", false
			},
			Image: func(pid int) (string, []string, bool) {
				if pid == newPID {
					return sidecarOwnerImage(pid, owner, profile)
				}
				return "", nil, false
			},
			Probe: func(int) proc.State { return proc.Gone },
		},
		Start: func(profile string, owner int) (AdapterURL, error) {
			starts++
			return AdapterURL{URL: newURL, PID: newPID}, nil
		},
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sidecarSigCall{pid, sig})
			return nil
		},
		Sleep:       func(time.Duration) {},
		RetireTries: 1,
	}
	got, err := s.Ensure(profile, owner, started)
	if err == nil {
		t.Fatalf("Ensure succeeded despite ledger write failure: %+v", got)
	}
	if !strings.Contains(err.Error(), "sidecar record not written") || !strings.Contains(err.Error(), "its new adapter was stopped, not left unrecorded") {
		t.Errorf("Ensure error = %q, want rollback refusal", err)
	}
	if got != (AdapterURL{}) {
		t.Errorf("Ensure result = %+v, want zero on rollback", got)
	}
	if starts != 1 {
		t.Errorf("started %d adapters, want 1 before rollback", starts)
	}
	want := []sidecarSigCall{{newPID, syscall.SIGTERM}}
	if len(signals) != 1 || signals[0] != want[0] {
		t.Errorf("signals = %v, want %v", signals, want)
	}
}

func TestRetireTerminatesThenEscalatesToKill(t *testing.T) {
	const (
		pid     = 5151
		profile = "work"
		edge    = 4242
	)
	ownedImage := func(pid int) (string, []string, bool) {
		return sidecarOwnerImage(pid, edge, profile)
	}

	t.Run("gone after term", func(t *testing.T) {
		probes := 0
		var signals []sidecarSigCall
		var sleeps []time.Duration
		s := &Sidecar{
			Process: ProcessMatch{Image: ownedImage, Probe: func(int) proc.State {
				probes++
				return proc.Gone
			}},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:       func(d time.Duration) { sleeps = append(sleeps, d) },
			RetireTries: 3,
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if len(signals) != 1 || signals[0] != (sidecarSigCall{pid, syscall.SIGTERM}) {
			t.Errorf("signals = %v, want one SIGTERM", signals)
		}
		if probes != 1 || len(sleeps) != 0 {
			t.Errorf("probes = %d sleeps = %v, want 1 probe and no sleep", probes, sleeps)
		}
	})

	t.Run("escalates to kill", func(t *testing.T) {
		sequence := []proc.State{proc.Alive, proc.Alive, proc.Gone}
		probes := 0
		var signals []sidecarSigCall
		var sleeps []time.Duration
		poll := 7 * time.Millisecond
		s := &Sidecar{
			Process: ProcessMatch{Image: ownedImage, Probe: func(int) proc.State {
				state := sequence[probes]
				probes++
				return state
			}},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:        func(d time.Duration) { sleeps = append(sleeps, d) },
			RetireTries:  2,
			PollInterval: poll,
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		wantSignals := []sidecarSigCall{{pid, syscall.SIGTERM}, {pid, syscall.SIGKILL}}
		if len(signals) != 2 || signals[0] != wantSignals[0] || signals[1] != wantSignals[1] {
			t.Errorf("signals = %v, want %v", signals, wantSignals)
		}
		if probes != 3 {
			t.Errorf("probes = %d, want 3", probes)
		}
		if len(sleeps) != 2 || sleeps[0] != poll || sleeps[1] != poll {
			t.Errorf("sleeps = %v, want two %v waits between TERM probes", sleeps, poll)
		}
	})

	t.Run("unknown keeps waiting and refuses", func(t *testing.T) {
		probes := 0
		var signals []sidecarSigCall
		var sleeps []time.Duration
		s := &Sidecar{
			Process: ProcessMatch{Image: ownedImage, Probe: func(int) proc.State {
				probes++
				return proc.Unknown
			}},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:        func(d time.Duration) { sleeps = append(sleeps, d) },
			RetireTries:  2,
			PollInterval: 3 * time.Millisecond,
		}
		err := s.Retire(pid, profile, edge)
		if err == nil {
			t.Fatal("Retire succeeded while probe answered Unknown")
		}
		if !strings.Contains(err.Error(), "will not exit") || !strings.Contains(err.Error(), "issue #595") {
			t.Errorf("Retire error = %q, want refusal", err)
		}
		wantSignals := []sidecarSigCall{{pid, syscall.SIGTERM}, {pid, syscall.SIGKILL}}
		if len(signals) != 2 || signals[0] != wantSignals[0] || signals[1] != wantSignals[1] {
			t.Errorf("signals = %v, want %v", signals, wantSignals)
		}
		if probes != 4 || len(sleeps) != 4 {
			t.Errorf("probes = %d sleeps = %d, want 4 each", probes, len(sleeps))
		}
	})

	t.Run("esrch means already gone", func(t *testing.T) {
		probes := 0
		s := &Sidecar{
			Process: ProcessMatch{Image: ownedImage, Probe: func(int) proc.State {
				probes++
				return proc.Gone
			}},
			Signal: func(int, syscall.Signal) error { return syscall.ESRCH },
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if probes != 0 {
			t.Errorf("probes = %d, want 0 after ESRCH", probes)
		}
	})

	t.Run("other signal error probes on", func(t *testing.T) {
		probes := 0
		s := &Sidecar{
			Process: ProcessMatch{Image: ownedImage, Probe: func(int) proc.State {
				probes++
				return proc.Gone
			}},
			Signal: func(int, syscall.Signal) error { return syscall.EPERM },
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if probes != 1 {
			t.Errorf("probes = %d, want 1 after EPERM", probes)
		}
	})

	t.Run("unrelated process is never signalled", func(t *testing.T) {
		probes := 0
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(int) (string, []string, bool) {
					return "/usr/bin/python3", []string{"python3", "server.py"}, true
				},
				Probe: func(int) proc.State {
					probes++
					return proc.Alive
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if len(signals) != 0 {
			t.Errorf("signals = %v, want none for unrelated process", signals)
		}
		if probes != 0 {
			t.Errorf("probes = %d, want 0 after proving unrelated", probes)
		}
	})

	t.Run("ownership rechecked before kill", func(t *testing.T) {
		calls := 0
		probes := 0
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(gotPID int) (string, []string, bool) {
					calls++
					if calls == 1 {
						return sidecarOwnerImage(gotPID, edge, profile)
					}
					return "/usr/bin/python3", []string{"python3", "server.py"}, true
				},
				Probe: func(int) proc.State {
					probes++
					return proc.Alive
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:       func(time.Duration) {},
			RetireTries: 1,
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		want := []sidecarSigCall{{pid, syscall.SIGTERM}}
		if len(signals) != 1 || signals[0] != want[0] {
			t.Errorf("signals = %v, want only %v", signals, want)
		}
		if calls != 2 {
			t.Errorf("ownership lookups = %d, want 2 (before TERM and KILL)", calls)
		}
		if probes != 1 {
			t.Errorf("probes = %d, want 1", probes)
		}
	})

	t.Run("unreadable ownership before kill refuses", func(t *testing.T) {
		calls := 0
		probes := 0
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(gotPID int) (string, []string, bool) {
					calls++
					if calls == 1 {
						return sidecarOwnerImage(gotPID, edge, profile)
					}
					return "", nil, false
				},
				Probe: func(int) proc.State {
					probes++
					return proc.Alive
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:       func(time.Duration) {},
			RetireTries: 1,
		}
		err := s.Retire(pid, profile, edge)
		if err == nil {
			t.Fatal("Retire succeeded with unreadable ownership before KILL")
		}
		if !strings.Contains(err.Error(), "ownership cannot be confirmed") || !strings.Contains(err.Error(), "treating it as still live") {
			t.Errorf("Retire error = %q, want uncertain-ownership refusal", err)
		}
		want := []sidecarSigCall{{pid, syscall.SIGTERM}}
		if len(signals) != 1 || signals[0] != want[0] {
			t.Errorf("signals = %v, want only %v", signals, want)
		}
		if calls != 2 {
			t.Errorf("ownership lookups = %d, want 2", calls)
		}
		if probes != 2 {
			t.Errorf("probes = %d, want 2", probes)
		}
	})

	t.Run("unreadable ownership with live probe refuses without signal", func(t *testing.T) {
		probes := 0
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(int) (string, []string, bool) { return "", nil, false },
				Probe: func(int) proc.State {
					probes++
					return proc.Alive
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
		}
		err := s.Retire(pid, profile, edge)
		if err == nil {
			t.Fatal("Retire succeeded with unreadable ownership and Alive probe")
		}
		if !strings.Contains(err.Error(), "ownership cannot be confirmed") {
			t.Errorf("Retire error = %q, want uncertain-ownership refusal", err)
		}
		if len(signals) != 0 {
			t.Errorf("signals = %v, want none without ownership proof", signals)
		}
		if probes != 1 {
			t.Errorf("probes = %d, want 1", probes)
		}
	})

	t.Run("unreadable ownership with gone probe needs no signal", func(t *testing.T) {
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(int) (string, []string, bool) { return "", nil, false },
				Probe: func(int) proc.State { return proc.Gone },
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if len(signals) != 0 {
			t.Errorf("signals = %v, want none for gone process", signals)
		}
	})

	t.Run("start token change after term treats pid as reused without kill", func(t *testing.T) {
		const (
			oldTok = "darwin:1700000000.111111"
			newTok = "darwin:1700000099.222222"
		)
		signalled := false
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: ownedImage,
				Probe: func(int) proc.State { return proc.Alive },
				Started: func(int) (string, bool) {
					if signalled {
						return newTok, true
					}
					return oldTok, true
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signalled = true
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
			Sleep:       func(time.Duration) {},
			RetireTries: 2,
		}
		if err := s.Retire(pid, profile, edge); err != nil {
			t.Fatalf("Retire: %v", err)
		}
		want := []sidecarSigCall{{pid, syscall.SIGTERM}}
		if len(signals) != 1 || signals[0] != want[0] {
			t.Errorf("signals = %v, want only %v when PID was reused after TERM", signals, want)
		}
	})

	t.Run("start token change across ownership check refuses without signal", func(t *testing.T) {
		const (
			oldTok = "darwin:1700000000.111111"
			newTok = "darwin:1700000099.222222"
		)
		checked := false
		var signals []sidecarSigCall
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(gotPID int) (string, []string, bool) {
					checked = true
					return sidecarOwnerImage(gotPID, edge, profile)
				},
				Probe: func(int) proc.State { return proc.Alive },
				Started: func(int) (string, bool) {
					if checked {
						return newTok, true
					}
					return oldTok, true
				},
			},
			Signal: func(gotPID int, sig syscall.Signal) error {
				signals = append(signals, sidecarSigCall{gotPID, sig})
				return nil
			},
		}
		err := s.Retire(pid, profile, edge)
		if err == nil {
			t.Fatal("Retire succeeded despite start token changing across ownership check")
		}
		if !strings.Contains(err.Error(), "ownership cannot be confirmed") {
			t.Errorf("Retire error = %q, want uncertain-ownership refusal", err)
		}
		if len(signals) != 0 {
			t.Errorf("signals = %v, want none when start token changed across ownership check", signals)
		}
	})

	t.Run("invalid identity refused", func(t *testing.T) {
		looked := false
		s := &Sidecar{
			Process: ProcessMatch{
				Image: func(int) (string, []string, bool) {
					looked = true
					return sidecarOwnerImage(pid, edge, profile)
				},
				Probe: func(int) proc.State {
					looked = true
					return proc.Gone
				},
			},
			Signal: func(int, syscall.Signal) error {
				looked = true
				return nil
			},
		}
		for _, tc := range []struct {
			pid     int
			profile string
			edge    int
		}{
			{pid: 0, profile: profile, edge: edge},
			{pid: -5, profile: profile, edge: edge},
			{pid: pid, profile: "", edge: edge},
			{pid: pid, profile: profile, edge: 0},
			{pid: pid, profile: profile, edge: -1},
		} {
			if err := s.Retire(tc.pid, tc.profile, tc.edge); err == nil {
				t.Errorf("Retire(%d, %q, %d) = nil, want error", tc.pid, tc.profile, tc.edge)
			}
		}
		if looked {
			t.Error("invalid identity reached image lookup, probe, or signal")
		}
	})

	t.Run("nil sidecar", func(t *testing.T) {
		var s *Sidecar
		if err := s.Retire(pid, profile, edge); err == nil {
			t.Error("nil Sidecar.Retire returned nil")
		}
	})
}
