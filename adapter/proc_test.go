package adapter

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

type testChild struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func start(cmd *exec.Cmd) (*testChild, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &testChild{cmd: cmd, done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

func TestTrackedChildAliveMatchesIdentity(t *testing.T) {
	pid := os.Getpid()
	started, ok := pidstate.StartToken(pid)
	if !ok || started == "" {
		t.Skip("process start token unavailable")
	}
	for _, tc := range []struct {
		name    string
		started string
		want    bool
	}{
		{"original", started, true},
		{"reused-pid", started + "-stale", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := trackedChild{pid: pid, started: tc.started}
			if got := c.alive(); got != tc.want {
				t.Errorf("alive() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTetherStopsOnlyTheRegisteredIdentity(t *testing.T) {
	startChild := func(cmd *exec.Cmd) *testChild {
		t.Helper()
		p, err := start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.cmd.Process.Kill(); <-p.done })
		return p
	}
	registered := startChild(exec.Command("/bin/sleep", "30"))
	pid := registered.cmd.Process.Pid
	started, ok := pidstate.StartToken(pid)
	if !ok || started == "" {
		t.Skip("process start token unavailable")
	}

	// Keep the recycled PID alive until EOF. A clean exit proves it survived
	// both signals, unlike a liveness probe that could also see a zombie.
	cmd := exec.Command("/bin/cat")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	recycled := startChild(cmd)
	recycledPID := cmd.Process.Pid
	recycledStart, ok := pidstate.StartToken(recycledPID)
	if !ok || recycledStart == "" {
		t.Fatal("start token unavailable for second child")
	}
	input := fmt.Sprintf("%d %s\n%d %s-stale\n", pid, started, recycledPID, recycledStart)
	if code := tetherFrom([]string{"0", ""}, strings.NewReader(input)); code != 0 {
		t.Fatalf("Tether returned %d", code)
	}

	_ = stdin.Close()
	<-recycled.done
	if !cmd.ProcessState.Success() {
		t.Errorf("tether signaled the recycled PID: %v", cmd.ProcessState)
	}
	select {
	case <-registered.done:
		if got := registered.cmd.ProcessState.Sys().(syscall.WaitStatus).Signal(); got != syscall.SIGTERM {
			t.Errorf("registered child exit signal = %v, want SIGTERM", got)
		}
	case <-time.After(stopGrace):
		t.Fatal("tether did not stop the registered child")
	}
}

// GH-513: the stock adapter serves the shim in-process, so shim.Main — where
// closed-day compaction used to start — never runs. Starting the shim the
// default way (no hooks binary) must still compact a closed day in the
// background.
func TestStartShimCompactsClosedDaysGH513(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "ccmorph", "usage")
	day := time.Now().UTC().AddDate(0, 0, -3).Format("2006-01-02")
	folder := filepath.Join(dir, day)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	row := `{"timestamp":"` + day + `T10:00:00Z","usage":{"cost":1}}`
	if err := os.WriteFile(filepath.Join(folder, "row.json"), []byte(row), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := startShim(shim.Options{Port: 0, Target: "http://127.0.0.1:1"},
		map[string]string{"CCMORPH_MASK": "0", "CCMORPH_QUIRKS": "off"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.shutdown)

	archive := filepath.Join(dir, day+".jsonl")
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, archiveErr := os.Stat(archive)
		_, folderErr := os.Stat(folder)
		if archiveErr == nil && os.IsNotExist(folderErr) {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the in-process shim did not compact the closed day into %s", archive)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rows, err := paths.ReadUsageArchive(archive)
	if err != nil || len(rows) != 1 || string(rows[0].Data) != row {
		t.Fatalf("the compacted row: %v %v", rows, err)
	}
}

// GH-773: the profile conf names no upstream proxy, but the launcher's shell
// exported CCMORPH_UPSTREAM_PROXY. The probes and the translator read the
// profile conf alone; a shim that falls back to the process env routes the
// session through a proxy they never saw -- GH-580's split, mirrored.
func TestShimTakesTheUpstreamProxyFromTheProfileConfAlone(t *testing.T) { // GH-773
	t.Setenv("CCMORPH_UPSTREAM_PROXY", "http://shell.invalid:3128")
	profile := map[string]string{} // the profile conf names no knob

	getenv := shimGetenv(profile)
	if got := getenv("CCMORPH_UPSTREAM_PROXY"); got != "" {
		t.Fatalf("the shim read CCMORPH_UPSTREAM_PROXY from the process env, not the profile conf: %q "+
			"(fix: answer CCMORPH_UPSTREAM_PROXY from the adapter's profile env map alone, adapter/proc.go)", got)
	}
	probe, shim := freshRoute(t, "", "http://shell.invalid:3128")
	if probe != "direct" || shim != "direct" {
		t.Fatalf("with the profile conf silent and the shell exporting the knob, the probe routed %s and the shim %s; "+
			"want both direct -- the shim read CCMORPH_UPSTREAM_PROXY from the process env, not the profile conf (GH-773)",
			probe, shim)
	}

	// A knob the profile conf does name still reaches the shim.
	profile["CCMORPH_UPSTREAM_PROXY"] = "http://bridge.invalid:3128"
	if got := shimGetenv(profile)("CCMORPH_UPSTREAM_PROXY"); got != "http://bridge.invalid:3128" {
		t.Fatalf("the profile conf's own knob does not reach the shim: %q", got)
	}
	probe, shim = freshRoute(t, "http://bridge.invalid:3128", "http://shell.invalid:3128")
	want := "proxy:http://bridge.invalid:3128"
	if probe != want || shim != want {
		t.Fatalf("with the profile conf naming %s, the probe routed %s and the shim %s; want both %s",
			profile["CCMORPH_UPSTREAM_PROXY"], probe, shim, want)
	}
	// Every other setting keeps the process env fallback the shim always had.
	t.Setenv("CCMORPH_STALL_TIMEOUT", "7")
	if got := shimGetenv(map[string]string{})("CCMORPH_STALL_TIMEOUT"); got != "7" {
		t.Fatalf("the shim lost the process env fallback for CCMORPH_STALL_TIMEOUT: %q", got)
	}
}

// TestShimRouteChild answers, in a fresh process with no ambient proxy, what
// route the probe and the shim take for the profile knob its environment
// carries (none when CCMORPH_TEST_PROFILE_KNOB is unset) while
// CCMORPH_UPSTREAM_PROXY is the launcher's shell export. Run on its own it
// does nothing.
func TestShimRouteChild(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ROUTE_CHILD") != "1" {
		return
	}
	profile := map[string]string{}
	if v, ok := os.LookupEnv("CCMORPH_TEST_PROFILE_KNOB"); ok {
		profile["CCMORPH_UPSTREAM_PROXY"] = v
	}
	req, err := http.NewRequest("POST", "https://gateway.lan/v1/messages", nil)
	if err != nil {
		fmt.Printf("ccmorph-adapter-route: bad request: %v\n", err)
		return
	}
	route := func(knob string) string {
		u, err := netroute.Proxy(netroute.Parse(knob), req)
		switch {
		case err != nil:
			return "error:" + err.Error()
		case u == nil:
			return "direct"
		default:
			return "proxy:" + u.String()
		}
	}
	fmt.Printf("ccmorph-adapter-route: probe=%s shim=%s\n",
		route(profile["CCMORPH_UPSTREAM_PROXY"]), route(shimGetenv(profile)("CCMORPH_UPSTREAM_PROXY")))
}

// freshRoute asks a fresh test binary -- whose http.ProxyFromEnvironment cache
// has read no proxy of its own -- what routes the probe and the shim take. The
// process-wide cache is why this cannot be asked in-process: a test that ran
// earlier may have primed it with an ambient proxy, and t.Setenv cannot undo
// that (GH-773 review).
func freshRoute(t *testing.T, profile, shellProxy string) (probe, shim string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestShimRouteChild$")
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
			"CCMORPH_UPSTREAM_PROXY", "CCMORPH_TEST_PROFILE_KNOB", "CCMORPH_TEST_ROUTE_CHILD":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CCMORPH_TEST_ROUTE_CHILD=1", "CCMORPH_UPSTREAM_PROXY="+shellProxy)
	if profile != "" {
		env = append(env, "CCMORPH_TEST_PROFILE_KNOB="+profile)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the route child failed: %v (output %q)", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		rest, ok := strings.CutPrefix(line, "ccmorph-adapter-route: ")
		if !ok {
			continue
		}
		var p, s string
		if _, err := fmt.Sscanf(rest, "probe=%s shim=%s", &p, &s); err != nil {
			t.Fatalf("the route child answered %q: %v", rest, err)
		}
		return p, s
	}
	t.Fatalf("the route child printed no answer: %q", out)
	return "", ""
}

// GH-773: the spawned shim inherits the adapter's environment; a routing knob
// the profile conf never named must not ride into it, while the profile's own
// spelling still must.
func TestSpawnedShimEnvDropsAnInheritedUpstreamProxy(t *testing.T) { // GH-773
	t.Setenv("CCMORPH_UPSTREAM_PROXY", "http://shell.invalid:3128")
	for _, kv := range environWith(map[string]string{"CCMORPH_MASK": "0"}) {
		if v, ok := strings.CutPrefix(kv, "CCMORPH_UPSTREAM_PROXY="); ok {
			t.Fatalf("the spawned shim inherited CCMORPH_UPSTREAM_PROXY=%q from the launcher's shell, "+
				"but the profile conf named none and the probes and the translator ignore it (GH-773)", v)
		}
	}
	profile := "http://bridge.invalid:3128"
	got, found := "", 0
	for _, kv := range environWith(map[string]string{"CCMORPH_UPSTREAM_PROXY": profile}) {
		if v, ok := strings.CutPrefix(kv, "CCMORPH_UPSTREAM_PROXY="); ok {
			got, found = v, found+1
		}
	}
	if found != 1 || got != profile {
		t.Fatalf("the spawned shim's env carries CCMORPH_UPSTREAM_PROXY %d time(s), last %q; "+
			"want the profile conf's one spelling %q", found, got, profile)
	}
}
