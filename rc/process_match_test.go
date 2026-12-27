package rc

import (
	"os"
	"strconv"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestAdapterOwnershipMatchesExecutableAndArgv(t *testing.T) {
	const (
		profile = "work"
		edge    = 4242
		core    = "/opt/ccmorph/libexec/ccmorph-core"
	)
	edgeArg := strconv.Itoa(edge)
	cases := []struct {
		name    string
		exe     string
		argv    []string
		profile string
		edge    int
		want    bool
	}{
		{
			name:    "adapter command and parent pid",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--auto", "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    true,
		},
		{
			name:    "model flag before parent pid",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--model", "claude", "--auto", "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    true,
		},
		{
			name:    "argv0 basename on darwin procargs",
			exe:     core,
			argv:    []string{"ccmorph-core", "adapter", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    true,
		},
		{
			name:    "wrong executable",
			exe:     "/usr/bin/python3",
			argv:    []string{core, "adapter", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "argv0 not ccmorph-core",
			exe:     core,
			argv:    []string{"/usr/bin/python3", "adapter", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "lookalike executable name",
			exe:     "/opt/ccmorph/libexec/ccmorph-core-helper",
			argv:    []string{core, "adapter", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "wrong subcommand",
			exe:     core,
			argv:    []string{core, "util", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "wrong profile operand",
			exe:     core,
			argv:    []string{core, "adapter", "other", "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "profile and edge words elsewhere are no proof",
			exe:     core,
			argv:    []string{core, "adapter", "different-profile", "--model", profile, "--parent-pid", "777"},
			profile: profile,
			edge:    777,
			want:    false,
		},
		{
			name:    "missing parent pid",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--auto"},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "parent pid flag without value",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--parent-pid"},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "parent pid names another edge",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--parent-pid", "4243"},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "first parent pid flag decides",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--parent-pid", "4243", "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "later duplicate cannot override matching first",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--parent-pid", edgeArg, "--parent-pid", "4243"},
			profile: profile,
			edge:    edge,
			want:    true,
		},
		{
			name:    "short argv",
			exe:     core,
			argv:    []string{core, "adapter"},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "empty argv",
			exe:     core,
			argv:    nil,
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "empty executable",
			exe:     "",
			argv:    []string{core, "adapter", profile, "--parent-pid", edgeArg},
			profile: profile,
			edge:    edge,
			want:    false,
		},
		{
			name:    "empty profile operand requested",
			exe:     core,
			argv:    []string{core, "adapter", profile, "--parent-pid", edgeArg},
			profile: "",
			edge:    edge,
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AdapterMatchesImage(tc.exe, tc.argv, tc.profile, tc.edge); got != tc.want {
				t.Errorf("AdapterMatchesImage(%q, %q, %q, %d) = %v, want %v",
					tc.exe, tc.argv, tc.profile, tc.edge, got, tc.want)
			}
		})
	}
}

func TestAdapterOwnershipAdapterOwns(t *testing.T) {
	const (
		profile = "work"
		edge    = 4242
		core    = "/opt/ccmorph/libexec/ccmorph-core"
	)
	coreArgv := []string{core, "adapter", profile, "--parent-pid", strconv.Itoa(edge)}

	t.Run("owned process", func(t *testing.T) {
		m := ProcessMatch{Image: func(pid int) (string, []string, bool) {
			return core, coreArgv, true
		}}
		if !m.AdapterOwns(100, profile, edge) {
			t.Error("owned adapter was not recognized")
		}
	})
	t.Run("unreadable process", func(t *testing.T) {
		m := ProcessMatch{Image: func(pid int) (string, []string, bool) {
			return core, coreArgv, false
		}}
		if m.AdapterOwns(100, profile, edge) {
			t.Error("unreadable process was treated as owned")
		}
	})
	t.Run("unrelated process", func(t *testing.T) {
		m := ProcessMatch{Image: func(pid int) (string, []string, bool) {
			return "/usr/bin/python3", []string{"python3", "app.py"}, true
		}}
		if m.AdapterOwns(100, profile, edge) {
			t.Error("unrelated process was treated as owned")
		}
	})
	t.Run("spoofed argv words", func(t *testing.T) {
		m := ProcessMatch{Image: func(pid int) (string, []string, bool) {
			return core, []string{core, "adapter", "other", "--model", profile, "--parent-pid", strconv.Itoa(edge)}, true
		}}
		if m.AdapterOwns(100, profile, edge) {
			t.Error("spoofed argv was treated as owned")
		}
	})
	t.Run("non-positive pid never looked up", func(t *testing.T) {
		looked := false
		m := ProcessMatch{Image: func(pid int) (string, []string, bool) {
			looked = true
			return core, coreArgv, true
		}}
		for _, pid := range []int{0, -1} {
			if m.AdapterOwns(pid, profile, edge) {
				t.Errorf("AdapterOwns(%d) = true, want false", pid)
			}
		}
		if looked {
			t.Error("non-positive pid reached the image lookup")
		}
	})
}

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
