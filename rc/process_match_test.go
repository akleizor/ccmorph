package rc

import (
	"os"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestAdapterOwnershipEdgeStartToken(t *testing.T) {
	const (
		pid   = 4242
		token = "darwin:1700000000.123456"
	)
	cases := []struct {
		name    string
		pid     int
		started string
		current string
		ok      bool
		want    bool
	}{
		{name: "matching token", pid: pid, started: token, current: token, ok: true, want: true},
		{name: "reused pid has another token", pid: pid, started: token, current: "darwin:1700000001.000001", ok: true, want: false},
		{name: "unreadable token", pid: pid, started: token, current: "", ok: false, want: false},
		{name: "unreadable token matching text", pid: pid, started: token, current: token, ok: false, want: false},
		{name: "lookup returns empty", pid: pid, started: token, current: "", ok: true, want: false},
		{name: "empty expected token", pid: pid, started: "", current: token, ok: true, want: false},
		{name: "non-positive pid", pid: 0, started: token, current: token, ok: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			looked := false
			m := ProcessMatch{Started: func(got int) (string, bool) {
				looked = true
				if got != pid {
					t.Errorf("Started(%d), want %d", got, pid)
				}
				return tc.current, tc.ok
			}}
			if got := m.EdgeIdentity(tc.pid, tc.started); got != tc.want {
				t.Errorf("EdgeIdentity(%d, %q) = %v, want %v", tc.pid, tc.started, got, tc.want)
			}
			if tc.started == "" && looked {
				t.Error("empty expected token reached the lookup")
			}
		})
	}

	t.Run("defaults reject impossible pids", func(t *testing.T) {
		var m ProcessMatch
		if _, _, ok := m.ImageOf(0); ok {
			t.Error("ImageOf(0) returned ok")
		}
		if _, ok := m.StartedAt(0); ok {
			t.Error("StartedAt(0) returned ok")
		}
		if got := m.ProbeState(0); got != proc.Gone {
			t.Errorf("ProbeState(0) = %v, want Gone", got)
		}
	})
	t.Run("default start token reads live process", func(t *testing.T) {
		tok, ok := agentproxy.ProcStarted(os.Getpid())
		if !ok {
			t.Skip("OS exposes no kernel start token for the test process")
		}
		if !(ProcessMatch{}).EdgeIdentity(os.Getpid(), tok) {
			t.Error("zero ProcessMatch did not recognize the current process start token")
		}
	})
}
