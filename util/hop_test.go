package util

import (
	"os"
	"os/exec"
	"testing"
)

// A hop asks two questions of one machine — the profile this session runs on
// and the Claude Code process to end — moments apart, and one read of the
// process table answers both: walking every process once each is the whole
// machine paid for twice. A helper that reads its own table again shows up as
// a second walk.
func TestOneHopReadsTheProcessTableOnce(t *testing.T) {
	orig := sysctlTable
	walks := 0
	sysctlTable = func() (map[int]psRow, bool) { walks++; return orig() }
	t.Cleanup(func() { sysctlTable = orig })

	tab := ProcessTable()
	_ = SessionAdapter(tab, os.Getppid())
	_ = HopTarget(tab, os.Getppid(), os.Getpid())
	if walks != 1 {
		t.Fatalf("one hop read the process table %d times, want 1", walks)
	}
}

func TestHopTargetIsTheFirstNonShellBelowTheRelay(t *testing.T) {
	t.Parallel()
	// relay 100 -> zsh 101 (forwarder) -> claude 102 -> zsh 103 (command shell) -> zsh 104 ($$)
	tab := map[int]psRow{
		101: {ppid: 100, comm: "/bin/zsh"},
		102: {ppid: 101, comm: "/opt/bin/claude"},
		103: {ppid: 102, comm: "-zsh"},
		104: {ppid: 103, comm: "zsh"},
	}
	if got := HopTarget(tab, 100, 104); got != 102 {
		t.Fatalf("got %d, want 102", got)
	}
	if got := HopTarget(tab, 999, 104); got != 0 {
		t.Fatalf("an unrelated relay must find nothing, got %d", got)
	}
	tab[101] = psRow{ppid: 100, comm: "node"}
	if got := HopTarget(tab, 100, 104); got != 101 {
		t.Fatalf("nearest the relay wins, got %d", got)
	}
}

func TestHopTargetSkipsTheCoreLauncher(t *testing.T) {
	t.Parallel()
	// The Go launcher runs claude as its child, so the process between the relay
	// and Claude Code is the core itself: relay 200 -> core 201 -> claude 202 ->
	// zsh 203 (command shell) -> zsh 204 ($$). Ending the core forwards TERM to
	// claude as a signal the launch sent, which discards the queued switch.
	tab := map[int]psRow{
		201: {ppid: 200, comm: "/Users/u/.config/ccmorph/libexec/ccmorph-core"},
		202: {ppid: 201, comm: "/opt/bin/claude"},
		203: {ppid: 202, comm: "zsh"},
		204: {ppid: 203, comm: "-zsh"},
	}
	if got := HopTarget(tab, 200, 204); got != 202 {
		t.Fatalf("the hop must end claude (202), not the core launcher, got %d", got)
	}
	tab[202] = psRow{ppid: 201, comm: "claude"}
	if got := HopTarget(tab, 200, 204); got != 202 {
		t.Fatalf("a bare comm name must be found too, got %d", got)
	}
	// The launcher running under its public `ccmorph` name is skipped identically.
	tab[201] = psRow{ppid: 200, comm: "/Users/u/.config/ccmorph/bin/ccmorph"}
	if got := HopTarget(tab, 200, 204); got != 202 {
		t.Fatalf("a ccmorph-named launcher must be skipped too, got %d", got)
	}
	tab[201] = psRow{ppid: 200, comm: "ccmorph"}
	if got := HopTarget(tab, 200, 204); got != 202 {
		t.Fatalf("a bare ccmorph comm must be skipped too, got %d", got)
	}
	// A core with nothing but shells below it has no Claude Code to end.
	tab[202] = psRow{ppid: 201, comm: "sh"}
	if got := HopTarget(tab, 200, 204); got != 0 {
		t.Fatalf("shells below the core are not a hop target, got %d", got)
	}
}

// TestSessionAdapterFindsA covers the three shapes a session's adapter takes:
// spawned (the adapter is still the launcher's child), reparented away (its
// --parent-pid is the only witness left), and a joined shared adapter, which is
// found through the session hold the joiner spawned (#1022).
func TestSessionAdapterFindsAReparentedAdapter(t *testing.T) {
	// util adapter-start exits once the adapter is ready, so the running adapter
	// is reparented to launchd: its --parent-pid argument is the only witness left.
	tab := map[int]psRow{
		50: {ppid: 1, args: "/x/libexec/ccmorph-core adapter gw --auto --model m --parent-pid 100"},
		51: {ppid: 300, args: "/x/libexec/ccmorph-core adapter sub --auto"},
		52: {ppid: 1, args: "/x/libexec/ccmorph-core adapter eq --auto --parent-pid=200"},
		53: {ppid: 1, args: "/x/libexec/ccmorph-core adapter near --auto --parent-pid 1000"},
		54: {ppid: 1, args: "/bin/other --parent-pid 100"},
	}
	for _, c := range []struct {
		launcher int
		want     string
	}{
		{100, "gw"},
		{200, "eq"},
		{300, "sub"}, // spawned: still the launcher's child
		{10, ""},
		{400, ""},
	} {
		if got := SessionAdapter(tab, c.launcher); got != c.want {
			t.Fatalf("launcher %d: got %q, want %q", c.launcher, got, c.want)
		}
	}
}

func TestSessionAdapterFindsAReparentedProcessInTheRealTable(t *testing.T) {
	// adapter-start exits at readiness, so a running adapter's ppid is not the
	// launcher's: only its --parent-pid argument can name it. A real process with
	// that argv, read back through the real process table, whose parent is this
	// test and not the launcher it names.
	const launcher = 424242
	cmd := exec.Command("/bin/sleep", "30")
	cmd.Args = []string{"/x/libexec/ccmorph-core adapter gw --auto --parent-pid 424242", "30"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	tab := processTable()
	r, ok := tab[cmd.Process.Pid]
	if !ok || r.ppid == launcher {
		t.Fatalf("the process must be in the table under a parent that is not the launcher, got %+v", r)
	}
	if got := SessionAdapter(tab, launcher); got != "gw" {
		t.Fatalf("a reparented adapter must be found by its --parent-pid, got %q (row %+v)", got, r)
	}
}

func TestAdapterProfileReadsInterpreterHostArgv(t *testing.T) {
	for _, c := range []struct {
		name string
		argv []string
		want string
		ok   bool
	}{
		{"interpreter-hosted core", []string{"/usr/bin/python3.13", "/opt/bin/ccmorph-core", "adapter", "demo", "--auto"}, "demo", true},
		{"interpreter-hosted legacy", []string{"/opt/python", "/opt/bin/ccmorph-adapter", "demo"}, "demo", true},
		{"native core", []string{"/opt/bin/ccmorph-core", "adapter", "demo"}, "demo", true},
		{"another program", []string{"/usr/bin/python3.13", "/opt/bin/other", "adapter", "demo"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := adapterProfile(c.argv)
			if got != c.want || ok != c.ok {
				t.Fatalf("got %q %v, want %q %v", got, ok, c.want, c.ok)
			}
		})
	}
}
