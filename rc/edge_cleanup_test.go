package rc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestEdgeCleanerRefusesPidReuse(t *testing.T) {
	var signals []syscall.Signal
	cleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) {
			if pid == 4242 {
				return "new-start", true
			}
			return "", false
		},
		Probe: func(pid int) proc.State { return proc.Alive },
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sig)
			return nil
		},
		Sleep: func(time.Duration) {},
	}
	err := cleaner.Retire(4242, "old-start")
	msg := diagnosticMessage(t, err)
	if !strings.Contains(msg, "no longer the recorded process; refusing to signal it") {
		t.Fatalf("reused pid refusal = %q", msg)
	}
	if len(signals) != 0 {
		t.Fatalf("signals sent for reused pid: %v", signals)
	}
	if err := cleaner.Retire(4242, ""); err == nil || !strings.Contains(err.Error(), "no recorded start token") {
		t.Fatalf("empty token refusal = %v", err)
	}
	if err := cleaner.Retire(0, "tok"); err == nil {
		t.Fatal("Retire(0) error = nil, want invalid pid")
	}
	if len(signals) != 0 {
		t.Fatalf("signals sent for invalid identity: %v", signals)
	}
}

func TestEdgeCleanerUnknownIdentityAndProbe(t *testing.T) {
	var signals []syscall.Signal
	cleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) { return "", false },
		Probe:       func(pid int) proc.State { return proc.Unknown },
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sig)
			return nil
		},
		Sleep: func(time.Duration) {},
	}
	err := cleaner.Retire(4242, "tok")
	msg := diagnosticMessage(t, err)
	if !strings.Contains(msg, "cannot verify edge pid 4242 start token; refusing to signal it") {
		t.Fatalf("unknown refusal = %q", msg)
	}
	if len(signals) != 0 {
		t.Fatalf("signals sent for unknown probe: %v", signals)
	}
	if cleaner.gone(4242, "tok") {
		t.Fatal("unknown probe treated as gone")
	}

	goneCleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) { return "", false },
		Probe:       func(pid int) proc.State { return proc.Gone },
		Signal: func(pid int, sig syscall.Signal) error {
			signals = append(signals, sig)
			return nil
		},
	}
	if err := goneCleaner.Retire(4243, "tok"); err != nil {
		t.Fatalf("Retire gone pid: %v", err)
	}
	if !goneCleaner.gone(4243, "tok") {
		t.Fatal("gone pid not reported gone")
	}
	if len(signals) != 0 {
		t.Fatalf("signals sent for gone pid: %v", signals)
	}

	if got := EdgeGone(os.Getpid(), "definitely-not-this-start"); !got {
		t.Fatal("EdgeGone(live pid, wrong token) = false, want true")
	}
	if !EdgeGone(0, "tok") {
		t.Fatal("EdgeGone(invalid pid) = false, want true")
	}
	if token, ok := agentproxy.ProcStarted(os.Getpid()); ok {
		if EdgeGone(os.Getpid(), token) {
			t.Fatal("EdgeGone(live pid, matching token) = true, want false")
		}
	}

	// Matching token: TERM retires the process and the poll observes gone.
	termStates := map[int]proc.State{5001: proc.Alive}
	termTokens := map[int]string{5001: "tok"}
	var termSignals []syscall.Signal
	termSleeps := 0
	termCleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) {
			tok, ok := termTokens[pid]
			return tok, ok
		},
		Probe: func(pid int) proc.State { return termStates[pid] },
		Signal: func(pid int, sig syscall.Signal) error {
			termSignals = append(termSignals, sig)
			if sig == syscall.SIGTERM {
				termStates[pid] = proc.Gone
				delete(termTokens, pid)
			}
			return nil
		},
		PollInterval: time.Millisecond,
		Tries:        2,
		Sleep:        func(time.Duration) { termSleeps++ },
	}
	if err := termCleaner.Retire(5001, "tok"); err != nil {
		t.Fatalf("Retire TERM: %v", err)
	}
	if len(termSignals) != 1 || termSignals[0] != syscall.SIGTERM {
		t.Fatalf("TERM signals = %v", termSignals)
	}
	if termSleeps > 2 {
		t.Fatalf("TERM poll sleeps = %d, want 1..2", termSleeps)
	}

	// TERM ignored: identity is rechecked before KILL escalation.
	killStates := map[int]proc.State{5002: proc.Alive}
	killTokens := map[int]string{5002: "tok"}
	var killSignals []syscall.Signal
	killCleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) {
			tok, ok := killTokens[pid]
			return tok, ok
		},
		Probe: func(pid int) proc.State { return killStates[pid] },
		Signal: func(pid int, sig syscall.Signal) error {
			killSignals = append(killSignals, sig)
			if sig == syscall.SIGKILL {
				killStates[pid] = proc.Gone
				delete(killTokens, pid)
			}
			return nil
		},
		PollInterval: time.Millisecond,
		Tries:        2,
		Sleep:        func(time.Duration) {},
	}
	if err := killCleaner.Retire(5002, "tok"); err != nil {
		t.Fatalf("Retire KILL: %v", err)
	}
	if len(killSignals) != 2 || killSignals[0] != syscall.SIGTERM || killSignals[1] != syscall.SIGKILL {
		t.Fatalf("escalation signals = %v, want [TERM KILL]", killSignals)
	}

	// TERM and KILL both ignored: the cleaner refuses rather than report success.
	stubbornStates := map[int]proc.State{5003: proc.Alive}
	stubbornTokens := map[int]string{5003: "tok"}
	var stubbornSignals []syscall.Signal
	stubborn := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) {
			tok, ok := stubbornTokens[pid]
			return tok, ok
		},
		Probe: func(pid int) proc.State { return stubbornStates[pid] },
		Signal: func(pid int, sig syscall.Signal) error {
			stubbornSignals = append(stubbornSignals, sig)
			return nil
		},
		PollInterval: time.Millisecond,
		Tries:        1,
		Sleep:        func(time.Duration) {},
	}
	err = stubborn.Retire(5003, "tok")
	msg = diagnosticMessage(t, err)
	if !strings.Contains(msg, "edge 5003 will not exit; refusing to continue") {
		t.Fatalf("stubborn refusal = %q", msg)
	}
	if len(stubbornSignals) != 2 || stubbornSignals[0] != syscall.SIGTERM || stubbornSignals[1] != syscall.SIGKILL {
		t.Fatalf("stubborn signals = %v", stubbornSignals)
	}

	// A signal error leaves the probe to decide rather than masking a live
	// process; the refusal still wins when the probe says alive.
	errorSignals := 0
	errorCleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) { return "tok", true },
		Probe:       func(pid int) proc.State { return proc.Alive },
		Signal: func(pid int, sig syscall.Signal) error {
			errorSignals++
			return syscall.EPERM
		},
		PollInterval: time.Millisecond,
		Tries:        1,
		Sleep:        func(time.Duration) {},
	}
	err = errorCleaner.Retire(5004, "tok")
	msg = diagnosticMessage(t, err)
	if !strings.Contains(msg, "edge 5004 will not exit; refusing to continue") {
		t.Fatalf("signal-error refusal = %q", msg)
	}
	if errorSignals != 2 {
		t.Fatalf("signal-error attempts = %d, want 2", errorSignals)
	}

	esrchSignals := 0
	esrchCleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) { return "tok", true },
		Probe:       func(pid int) proc.State { return proc.Alive },
		Signal: func(pid int, sig syscall.Signal) error {
			esrchSignals++
			return syscall.ESRCH
		},
		PollInterval: time.Millisecond,
		Tries:        1,
		Sleep:        func(time.Duration) {},
	}
	if err := esrchCleaner.Retire(5005, "tok"); err != nil {
		t.Fatalf("ESRCH retire = %v, want nil", err)
	}
	if esrchSignals != 1 {
		t.Fatalf("ESRCH signal attempts = %d, want 1", esrchSignals)
	}
}

func writeEdgeCleanupFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestEdgeCleanerSweepsOrphansAndHandoffs(t *testing.T) {
	bridge := filepath.Join(t.TempDir(), "bridge")
	if err := os.MkdirAll(bridge, 0o700); err != nil {
		t.Fatal(err)
	}
	tokens := map[int]string{
		5001: "live-token",
		5002: "new-token",
		6002: "live-start",
		6004: "now-token",
		6006: "now-token",
	}
	states := map[int]proc.State{
		5001: proc.Alive,
		5002: proc.Alive,
		5003: proc.Gone,
		5004: proc.Unknown,
		6001: proc.Gone,
		6002: proc.Alive,
		6003: proc.Unknown,
		6004: proc.Alive,
		6005: proc.Alive,
		6006: proc.Alive,
	}
	cleaner := &EdgeCleaner{
		ProcStarted: func(pid int) (string, bool) {
			tok, ok := tokens[pid]
			return tok, ok
		},
		Probe: func(pid int) proc.State {
			if state, ok := states[pid]; ok {
				return state
			}
			return proc.Gone
		},
		Signal: func(pid int, sig syscall.Signal) error {
			t.Errorf("sweep signalled pid %d with %v", pid, sig)
			return nil
		},
	}

	writeHandoff := func(name string, rec HandoffRecord) {
		t.Helper()
		if err := WriteHandoffRecord(filepath.Join(bridge, name), rec, AtomicWriteOptions{}); err != nil {
			t.Fatalf("write handoff %s: %v", name, err)
		}
	}
	writeHandoff("switch-live.json", HandoffRecord{Edge: Some(5001), EdgeStarted: Some("live-token")})
	writeHandoff("switch-reused.json", HandoffRecord{Edge: Some(5002), EdgeStarted: Some("old-token")})
	writeHandoff("switch-gone.json", HandoffRecord{Edge: Some(5003), EdgeStarted: Some("gone-token")})
	writeHandoff("switch-unknown.json", HandoffRecord{Edge: Some(5004), EdgeStarted: Some("unknown-token")})
	writeHandoff("switch-noedge.json", HandoffRecord{Key: Some("secret-must-not-matter")})
	writeHandoff("switch-missingstarted.json", HandoffRecord{Edge: Some(5001)})
	writeHandoff("switch-zero.json", HandoffRecord{Edge: Some(0), EdgeStarted: Some("x")})
	writeHandoff("switch-negative.json", HandoffRecord{Edge: Some(-1), EdgeStarted: Some("x")})
	writeEdgeCleanupFile(t, filepath.Join(bridge, "switch-bad.json"), []byte("not json"))
	huge := make([]byte, MaxRecordBytes+1)
	for i := range huge {
		huge[i] = '{'
	}
	writeEdgeCleanupFile(t, filepath.Join(bridge, "switch-huge.json"), huge)
	writeEdgeCleanupFile(t, filepath.Join(bridge, "switch-user.txt"), []byte("user"))
	writeEdgeCleanupFile(t, filepath.Join(bridge, "other-user.json"), []byte("{}"))

	deadFiles := []string{
		"route-key.6001.tmp",
		"addon.6001.tmp",
		"held.6001.json",
		"served.6001.json",
		"taken.6001.oldtag.profile.json",
		"proxy-ready.6001.tmp",
		"route-key.0.orphan",
	}
	for _, name := range deadFiles {
		writeEdgeCleanupFile(t, filepath.Join(bridge, name), []byte("{}"))
	}
	deadDir := filepath.Join(bridge, "held.6001.dir")
	if err := os.MkdirAll(deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeEdgeCleanupFile(t, filepath.Join(deadDir, "nested"), []byte("x"))

	currentTag := agentproxy.StartTag("live-start")
	nowTag := agentproxy.StartTag("now-token")
	keptFiles := []string{
		"route-key.6002.tmp",
		"held.6004.json",
		"route-key.6003.tmp",
		"held.6003.json",
		fmt.Sprintf("taken.6002.%s.profile.json", currentTag),
		"taken.6002.unknown.profile.json",
		"taken.6005.unknown.profile.json",
		fmt.Sprintf("taken.6006.%s.profile.json", nowTag),
		"route-key.6004.keep",
		"addon.notapid.tmp",
		"route-key.",
		"notes.txt",
	}
	for _, name := range keptFiles {
		writeEdgeCleanupFile(t, filepath.Join(bridge, name), []byte("{}"))
	}
	writeEdgeCleanupFile(t, filepath.Join(bridge, "taken.6004.oldtag.profile.json"), []byte("{}"))

	if err := cleaner.SweepOrphans(bridge); err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}

	kept := []string{
		"switch-live.json",
		"switch-unknown.json",
		"switch-user.txt",
		"other-user.json",
	}
	kept = append(kept, keptFiles...)
	for _, name := range kept {
		if _, err := os.Stat(filepath.Join(bridge, name)); err != nil {
			t.Fatalf("kept artifact %s was swept: %v", name, err)
		}
	}
	removed := []string{
		"switch-reused.json",
		"switch-gone.json",
		"switch-noedge.json",
		"switch-missingstarted.json",
		"switch-zero.json",
		"switch-negative.json",
		"switch-bad.json",
		"switch-huge.json",
		"taken.6004.oldtag.profile.json",
	}
	removed = append(removed, deadFiles...)
	for _, name := range removed {
		if _, err := os.Stat(filepath.Join(bridge, name)); !os.IsNotExist(err) {
			t.Fatalf("orphaned artifact %s still exists: %v", name, err)
		}
	}
	if _, err := os.Stat(deadDir); !os.IsNotExist(err) {
		t.Fatalf("orphaned artifact directory still exists: %v", err)
	}

	if err := cleaner.SweepOrphans(""); err == nil {
		t.Fatal("SweepOrphans empty bridge error = nil")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := cleaner.SweepOrphans(missing); err != nil {
		t.Fatalf("SweepOrphans missing bridge: %v", err)
	}
}
