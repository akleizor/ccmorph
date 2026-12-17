package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
)

// hopFixture is the state a joined gateway session shows `ccmorph hop`: gw is
// the profile the session runs on, other is the profile its own
// env.CLAUDE_CONFIG_DIR points at — the override that makes the fallback answer
// wrong when the shared adapter's marker is missed (#1022).
func hopFixture(t *testing.T) (*launcher, string) {
	t.Helper()
	state, profiles := gatewayProfile(t, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k")
	if err := os.MkdirAll(filepath.Join(profiles, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "other.conf"),
		[]byte("type=apikey\nbase_url=https://other.test\napi_key=k"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "hop-session")
	t.Setenv("CCMORPH_RELAY_ID", strconv.Itoa(os.Getpid())+".0_000000.0")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(profiles, "other"))
	t.Setenv("CCMORPH_PROFILE", "")
	return &launcher{dir: state, profileDirs: profiles}, state
}

// startJoinedAdapterHold is this test binary under the name ccmorph-core
// running the core's route hold on a shared adapter's users file — the child
// AcquireAdapter spawns for a session that joined an adapter. The process is a
// child of this test, which stands in for the session's launcher.
func startJoinedAdapterHold(t *testing.T, users string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(users), 0o700); err != nil {
		t.Fatal(err)
	}
	core := coreCopy(t)
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(core, "util", "route-hold", users, "--exit-on-stdin-eof")
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS="+users)
	cmd.Stdin, cmd.Stdout = inR, readyW
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	inR.Close()
	readyW.Close()
	go cmd.Wait()
	t.Cleanup(func() {
		inW.Close()
		cmd.Process.Kill()
	})
	end, ok := t.Deadline()
	if !ok {
		end = time.Now().Add(10 * time.Minute)
	}
	readyR.SetReadDeadline(time.Now().Add(end.Sub(time.Now()) / 2))
	one := make([]byte, 1)
	if _, err := io.ReadFull(readyR, one); err != nil || one[0] != '1' {
		t.Fatalf("the session hold never landed: %v %q", err, one)
	}
	readyR.Close()
}

// hopRun runs one hop with stdout captured, as the Claude Code prompt would.
func hopRun(t *testing.T, l *launcher, args ...string) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	rc := l.hop(args)
	w.Close()
	os.Stdout = saved
	out, _ := io.ReadAll(r)
	r.Close()
	return rc, string(out)
}

// TestHopNamesAJoinedSessionsProfile is #1022: a session that joined a shared
// adapter has no adapter of its own, and its profile sets env.CLAUDE_CONFIG_DIR,
// so only the adapter's session hold can name the profile it runs on.
func TestHopNamesAJoinedSessionsProfile(t *testing.T) {
	l, state := hopFixture(t)
	users := util.AdapterBase(filepath.Join(state, "auth"), "gw", "0123456789abcdef") + ".users"
	startJoinedAdapterHold(t, users)

	// The no-profile answer marks the profile the session is on.
	rc, out := hopRun(t, l)
	if rc != 0 {
		t.Fatalf("hop with no profile: rc %d:\n%s", rc, out)
	}
	if !strings.Contains(out, "(now on gw)") {
		t.Fatalf("hop must mark the joined session's profile, got:\n%s", out)
	}
	if strings.Contains(out, "now on other") {
		t.Fatalf("the CLAUDE_CONFIG_DIR fallback must not name the profile, got:\n%s", out)
	}
}

// TestHopToAJoinedSessionsProfileChangesNothing is #257 against a joined shared
// adapter: hopping to the profile the session already runs on must answer
// `Already on` and end nothing — the guard the missing marker used to lose.
func TestHopToAJoinedSessionsProfileChangesNothing(t *testing.T) {
	l, state := hopFixture(t)
	users := util.AdapterBase(filepath.Join(state, "auth"), "gw", "0123456789abcdef") + ".users"
	startJoinedAdapterHold(t, users)

	rc, out := hopRun(t, l, "gw")
	if rc != 0 {
		t.Fatalf("hop to the current profile: rc %d:\n%s", rc, out)
	}
	if !strings.Contains(out, "Already on gw — nothing changed") {
		t.Fatalf("hop must answer that nothing changed, got:\n%s", out)
	}
	if left, _ := filepath.Glob(filepath.Join(state, ".reswitch.*")); len(left) != 0 {
		t.Fatalf("a hop that changes nothing must write no relay file: %v", left)
	}
}

// TestHopToAnotherProfileFromAJoinedSessionIsNotAlreadyOn is the other side of
// #257: the marker must not over-block. A hop to another profile proceeds to
// its normal path — here there is no Claude Code process under the relay to end,
// so it answers with that error and rc 1, never "Already on" (#1022).
func TestHopToAnotherProfileFromAJoinedSessionIsNotAlreadyOn(t *testing.T) {
	l, state := hopFixture(t)
	users := util.AdapterBase(filepath.Join(state, "auth"), "gw", "0123456789abcdef") + ".users"
	startJoinedAdapterHold(t, users)

	rc, out := hopRun(t, l, "other")
	if strings.Contains(out, "Already on") {
		t.Fatalf("a hop to another profile must not answer Already on, got:\n%s", out)
	}
	if rc != 1 {
		t.Fatalf("hop to another profile must take its normal path (rc 1, no process to end): rc %d:\n%s", rc, out)
	}
}

// TestHopWithoutAHoldFallsBackToTheConfigDir pins the old path unchanged: a
// session with no adapter hold still takes its profile from CLAUDE_CONFIG_DIR.
func TestHopWithoutAHoldFallsBackToTheConfigDir(t *testing.T) {
	l, _ := hopFixture(t)

	rc, out := hopRun(t, l)
	if rc != 0 {
		t.Fatalf("hop with no profile: rc %d:\n%s", rc, out)
	}
	if !strings.Contains(out, "(now on other)") {
		t.Fatalf("a session with no hold must fall back to CLAUDE_CONFIG_DIR, got:\n%s", out)
	}
}

func TestHopInAPrivateViewMarksTheProfileFromCCMORPH_PROFILE(t *testing.T) {
	l, _ := hopFixture(t)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "ccmorph-private.x", "gw"))
	t.Setenv("CCMORPH_PROFILE", "gw")

	rc, out := hopRun(t, l)
	if rc != 0 || !strings.Contains(out, "(now on gw): other") {
		t.Fatalf("hop must mark the private session's profile and list only other profiles: rc=%d output=%q", rc, out)
	}
}

// TestHopInANativeSessionIgnoresASubagentsAdapter is #1022's second half: the
// session launcher's router acquires shared adapters for subagent picks, and
// that hold is a child of the same launcher. It must never answer for the
// profile the session itself runs on — here a native session on `native` whose
// subagent joined another launcher's gw adapter still answers `Already on
// native — nothing changed` (#257).
func TestHopInANativeSessionIgnoresASubagentsAdapter(t *testing.T) {
	state, profiles := gatewayProfile(t, "native", "type=apikey\nbase_url=https://api.anthropic.com\napi_key=k")
	conf := filepath.Join(state, "gw.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.test\napi_key=k"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	core := filepath.Join(bin, "ccmorph-core")
	if err := os.WriteFile(core, []byte("#!/bin/sh\n[ \"$1\" = util ] || exit 3\nexport CCMORPH_TEST_HOLD_USERS=1\nexec "+shellQuote(coreCopy(t))+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(state, "auth")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	// The running adapter another launcher started: the subagent joins it.
	base := util.AdapterBase(auth, "gw", util.AdapterKey("gw", "m", conf, core))
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	adapter := exec.Command("/bin/sh", "-c", "read line", "adapter-fixture", "--shared", base)
	adapter.Stdin = pr
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	pr.Close()
	t.Cleanup(func() {
		pw.Close()
		adapter.Wait()
	})
	f, err := os.OpenFile(base+".users", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base, []byte(strconv.Itoa(adapter.Process.Pid)+" 31337"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles, libexec: bin}
	h := &agentHop{targets: map[string]*target{}}
	dst, err := h.resolver(l)(agentproxy.Pick{Word: "gw", Model: "m"})
	if err != nil || dst.Base == nil || dst.Base.Port() != "31337" {
		t.Fatalf("the router did not join the running adapter: %v (%v)", dst.Base, err)
	}
	defer func() {
		for _, a := range h.adapters {
			a.Release()
		}
	}()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "native-session")
	t.Setenv("CCMORPH_RELAY_ID", strconv.Itoa(os.Getpid())+".0")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(profiles, "native"))
	t.Setenv("CCMORPH_PROFILE", "")

	rc, out := hopRun(t, l, "native")
	if rc != 0 || !strings.Contains(out, "Already on native — nothing changed") {
		t.Fatalf("hop must ignore the joined subagent adapter: rc=%d output=%q", rc, out)
	}
}

// hopGateRun runs one hop's pre-cutover check on the conf fields hop reads for
// that target, with everything it prints captured. It is the check alone: the
// question, its route and its words, without a live session to end.
func hopGateRun(t *testing.T, l *launcher, name string) (bool, string) {
	t.Helper()
	f, ok := l.read(name)
	if !ok {
		t.Fatalf("hop could not read the target's conf")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	passed := l.hopCheck(name, f)
	w.Close()
	os.Stderr = saved
	out, _ := io.ReadAll(r)
	r.Close()
	return passed, string(out)
}

// hideRouteEnv pins every proxy key the test's own environment could carry: a
// proxy the test runner happens to use is not the route under test, and would
// otherwise decide the answer (gate rule 3, the environment a test probes).
func hideRouteEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "CCMORPH_UPSTREAM_PROXY", "CCMORPH_EDGE_ROUTE_ENV"} {
		t.Setenv(name, "")
	}
}

// TestHopGatewayWaitsForTheDestinationsOwnAnswer checks that the session a hop is
// about to end cannot be un-ended, so a gateway target is asked the launch's own
// request before anything moves, and only an HTTP status the endpoint sent counts
// as an answer. Which status decides it is the launch's own rule — a key rejection
// and a proxy refusal refuse, any other answer is reachability — and every
// refusal keeps the session, says so once, and names the one command that checks
// the route. Silence, an answer that never completed, and a request that never
// started are all unconfirmed, and end nothing.
func TestHopGatewayWaitsForTheDestinationsOwnAnswer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_REACH_BOUND", "1")
	hideRouteEnv(t)
	const progress = "ccmorph: Checking 'gwto' gateway (up to 1s); Ctrl-C to cancel.\n"
	for _, c := range []struct {
		name    string
		answer  util.GatewayVerdict
		want    bool
		says    []string
		silent  bool // the wait said nothing: the answer came at once
		ordered bool // the progress line came before the refusal
	}{
		{"an endpoint that answers", util.GatewayVerdict{Code: 200}, true, nil, true, false},
		{"an endpoint that answers with an error page", util.GatewayVerdict{Code: 404}, true, nil, true, false},
		{"a key the endpoint rejects", util.GatewayVerdict{Code: 401}, false,
			[]string{"not switching to 'gwto': the endpoint rejected the API key (HTTP 401)"}, true, false},
		{"a key the endpoint forbids", util.GatewayVerdict{Code: 403}, false,
			[]string{"not switching to 'gwto': the endpoint rejected the API key (HTTP 403)"}, true, false},
		{"a proxy that refuses", util.GatewayVerdict{Code: 407}, false,
			[]string{"not switching to 'gwto': the proxy in front of the endpoint refused the request (HTTP 407)"}, true, false},
		{"an endpoint that never answers", util.GatewayVerdict{Why: "no answer from 10.0.0.5 port 8080 after 1 second " +
			util.PrivateNetworkAdvice, Waited: true}, false,
			[]string{"not switching to 'gwto': could not reach 'http://10.0.0.5:8080' — no answer from 10.0.0.5 port 8080",
				"  This session keeps running.", "  Check the route: ccmorph doctor gwto"}, false, true},
		{"an answer that never started", util.GatewayVerdict{}, false,
			[]string{"not switching to 'gwto': could not confirm reachability: the endpoint http://10.0.0.5:8080 did not answer the probe",
				"  This session keeps running.", "  Check the route: ccmorph doctor gwto"}, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			state, profiles := gatewayProfile(t, "gwto", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=gate-key-1119-a")
			l := &launcher{dir: state, profileDirs: profiles}
			saved := reachGatewayStatus
			asked := 0
			reachGatewayStatus = func(base, key, via string, strip []string, prog func()) util.GatewayVerdict {
				asked++
				if c.answer.Waited {
					prog() // the way a route still thinking does, once, inside the bound
				}
				return c.answer
			}
			t.Cleanup(func() { reachGatewayStatus = saved })
			passed, out := hopGateRun(t, l, "gwto")
			if asked != 1 {
				t.Fatalf("the destination was asked %d time(s), want once:\n%s", asked, out)
			}
			if passed != c.want {
				t.Fatalf("check passed=%v, want %v:\n%s", passed, c.want, out)
			}
			for _, want := range c.says {
				if !strings.Contains(out, want) {
					t.Fatalf("want %q in:\n%s", want, out)
				}
			}
			if n := strings.Count(out, "This session keeps running."); n > 1 {
				t.Fatalf("survival said %d time(s), want at most once:\n%s", n, out)
			}
			if n := strings.Count(out, "Check the route"); n > 1 {
				t.Fatalf("the route check named %d time(s), want at most once:\n%s", n, out)
			}
			if strings.Contains(out, "Switching") {
				t.Fatalf("a hop that did not confirm the route announced a switch:\n%s", out)
			}
			if c.ordered {
				if !strings.Contains(out, progress) {
					t.Fatalf("a wait that outlived the progress bound said nothing:\n%s", out)
				}
				if strings.Index(out, progress) > strings.Index(out, "not switching to") {
					t.Fatalf("the wait must be announced before the refusal:\n%s", out)
				}
			} else if strings.Contains(out, "Checking") {
				t.Fatalf("an answer that came at once was announced as a wait:\n%s", out)
			}
			if left, _ := filepath.Glob(filepath.Join(state, ".reswitch.*")); len(left) != 0 {
				t.Fatalf("a check that did not confirm the route queued a switch: %v", left)
			}
		})
	}
}

// TestHopGatewayAsksTheTargetsOwnRoute checks that the route
// is the target profile's own — its endpoint, its stored key, its
// env.CCMORPH_UPSTREAM_PROXY — never the shell's knob, which belongs to the
// profile the session is leaving; and inside the Remote Control edge the request
// sheds the edge's proxy keys, the way the target's own launch does.
func TestHopGatewayAsksTheTargetsOwnRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	hideRouteEnv(t)
	for _, c := range []struct {
		name  string
		conf  string
		shell string
		edge  string
		proxy string // HTTPS_PROXY, which only the edge sheds
		via   string
		strip string
	}{
		{"the profile's proxy, not the shell's",
			"type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=gate-key-1119-a\nenv.CCMORPH_UPSTREAM_PROXY=http://127.0.0.1:3128",
			"http://127.0.0.1:3999", "", "", "http://127.0.0.1:3128", ""},
		{"no proxy of the shell's becomes one",
			"type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=gate-key-1119-a",
			"http://127.0.0.1:3999", "", "", "", ""},
		{"a loopback endpoint is asked like any other",
			"type=apikey\nbase_url=http://127.0.0.1:9\napi_key=gate-key-1119-a",
			"", "", "", "", ""},
		{"inside the edge, its proxy keys are shed",
			"type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=gate-key-1119-a\nenv.CCMORPH_UPSTREAM_PROXY=http://127.0.0.1:3128",
			"", "HTTPS_PROXY", "http://127.0.0.1:8123", "http://127.0.0.1:3128", strings.Join(edgeEnv, ",")},
	} {
		t.Run(c.name, func(t *testing.T) {
			hideRouteEnv(t)
			state, profiles := gatewayProfile(t, "gwroute", c.conf)
			l := &launcher{dir: state, profileDirs: profiles}
			t.Setenv("CCMORPH_UPSTREAM_PROXY", c.shell)
			t.Setenv("CCMORPH_EDGE_ROUTE_ENV", c.edge)
			t.Setenv("HTTPS_PROXY", c.proxy)
			saved := reachGatewayStatus
			var got []string
			reachGatewayStatus = func(base, key, via string, strip []string, prog func()) util.GatewayVerdict {
				got = append(got, base+" "+key+" "+via+" ["+strings.Join(strip, ",")+"]")
				return util.GatewayVerdict{Code: 200}
			}
			t.Cleanup(func() { reachGatewayStatus = saved })
			passed, out := hopGateRun(t, l, "gwroute")
			want := strings.Split(c.conf, "\n")[1][len("base_url="):] + " gate-key-1119-a " + c.via + " [" + c.strip + "]"
			if len(got) != 1 || got[0] != want {
				t.Fatalf("asked %v, want [%q]:\n%s", got, want, out)
			}
			if !passed {
				t.Fatalf("an endpoint that answers must let the hop through:\n%s", out)
			}
		})
	}
}

// The key Claude Code was told to refuse stops a hop before any request, as it
// stops a launch: the destination is never asked, so nothing about the
// route is spent on a target that could not start anyway.
func TestHopGatewayAsksNothingWithARefusedKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	hideRouteEnv(t)
	key := "gate-key-1119-refused-abcdefghij"
	state, profiles := gatewayProfile(t, "gwrefused", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key="+key)
	os.WriteFile(filepath.Join(profiles, "gwrefused", ".claude.json"),
		[]byte(`{"customApiKeyResponses":{"approved":[],"rejected":["`+key[len(key)-20:]+`"]}}`), 0o600)
	l := &launcher{dir: state, profileDirs: profiles}
	saved := reachGatewayStatus
	asked := 0
	reachGatewayStatus = func(base, key, via string, strip []string, prog func()) util.GatewayVerdict {
		asked++
		return util.GatewayVerdict{Code: 200}
	}
	t.Cleanup(func() { reachGatewayStatus = saved })
	passed, out := hopGateRun(t, l, "gwrefused")
	if passed || asked != 0 {
		t.Fatalf("a refused key must end the check before any request (asked %d):\n%s", asked, out)
	}
	if !strings.Contains(out, "This session keeps running.") || strings.Contains(out, "doctor") {
		t.Fatalf("a refused key names login, not doctor, and keeps the session:\n%s", out)
	}
}

// TestHopGatewaySendsItsCredentialsOnCurlStdin runs the gate over the real
// transport: the key and the profile's proxy, password included, travel on
// curl's stdin configuration and never in its argument vector, and an
// endpoint that answers nothing says so in words that carry neither.
func TestHopGatewaySendsItsCredentialsOnCurlStdin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	hideRouteEnv(t)
	key := "zzhopgate" + "key9k"
	pw := "zzhopgate" + "pw4t"
	urlUserinfo := "zzendpoint:" + "zzendpointpw7k"
	log := filepath.Join(t.TempDir(), "requests")
	conf := "type=apikey\nbase_url=http://" + urlUserinfo + "@10.0.0.5:8080\napi_key=" + key +
		"\nenv.CCMORPH_UPSTREAM_PROXY=http://zzuser:" + pw + "@127.0.0.1:3128"

	launchCurl(t, "{ printf 'ARGS %s\\n' \"$*\"; cat; printf '.\\n'; } >> '"+log+"'\n"+
		"printf 'HTTP/1.1 200 OK\\r\\n\\r\\n'\nexit 0")
	state, profiles := gatewayProfile(t, "gwcurl", conf)
	l := &launcher{dir: state, profileDirs: profiles}
	passed, out := hopGateRun(t, l, "gwcurl")
	if !passed {
		t.Fatalf("an endpoint that answers a completed header block must let the hop through:\n%s", out)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the destination was asked nothing:\n%s", out)
	}
	got := string(b)
	if !strings.Contains(got, "proxy = \"http://zzuser:"+pw+"@127.0.0.1:3128\"") ||
		!strings.Contains(got, "x-api-key: "+key) ||
		!strings.Contains(got, "url = \"http://"+urlUserinfo+"@10.0.0.5:8080/v1/models?limit=1000\"") {
		t.Fatal("the key, proxy and credential-bearing URL must reach curl on its stdin")
	}
	canaries := []string{key, pw, "zzuser", "zzendpoint", "zzendpointpw7k"}
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "ARGS ") {
			continue
		}
		for _, canary := range canaries {
			if strings.Contains(line, canary) {
				t.Fatal("a credential reached curl's argv")
			}
		}
	}

	// The same route, silent: the refusal names the redacted host and carries
	// neither the key nor the proxy's credential.
	launchCurl(t, "exec sleep 30")
	t.Setenv("CCMORPH_REACH_BOUND", "0.6")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	state, profiles = gatewayProfile(t, "gwcurl", conf)
	l = &launcher{dir: state, profileDirs: profiles}
	passed, out = hopGateRun(t, l, "gwcurl")
	if passed {
		t.Fatalf("an endpoint that answers nothing must not be switched onto:\n%s", out)
	}
	if !strings.Contains(out, "no answer from 10.0.0.5 port 8080") {
		t.Fatalf("the refusal must name the cause:\n%s", out)
	}
	for _, leak := range canaries {
		if strings.Contains(out, leak) {
			t.Fatalf("the refusal carried %q:\n%s", leak, out)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(state, ".reswitch.*")); len(left) != 0 {
		t.Fatalf("a silent destination queued a switch: %v", left)
	}

	// The stub is warmed before the probe: macOS validates a freshly written
	// executable on first use, and a scan held past the 0.2 s progress bound
	// would announce this instant failure as a wait.
	warmCurl(t, launchCurl(t, "printf '%s\\n' 'curl: (6) Could not resolve host' >&2; exit 6"))
	passed, out = hopGateRun(t, l, "gwcurl")
	if passed || strings.Contains(out, "Checking") ||
		!strings.Contains(out, "name not found: 10.0.0.5 port 8080") ||
		!strings.Contains(out, "This session keeps running.") || !strings.Contains(out, "ccmorph doctor gwcurl") {
		t.Fatalf("instant DNS failure must refuse without progress (a progress line here means the stub's first exec outlasted the 0.2 s bound: warm it):\n%s", out)
	}
	for _, leak := range canaries {
		if strings.Contains(out, leak) {
			t.Fatal("the DNS failure carried a credential")
		}
	}
}

// claudeAuthStub puts a fake claude first on PATH whose `auth status` runs
// body, the way doctor's and hop's sign-in check ask Claude Code.
func claudeAuthStub(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestHopCheckAsksClaudeAuthStatusForAnAccountTarget pins a hop's question of a
// Claude account destination: doctor's own bounded `claude auth status` check,
// in doctor's own words. Signed out, no sign-in state and a status that never
// answers all refuse before anything ends; a live sign-in passes. The timeout
// keeps doctor's wording (10 seconds) whatever bound the test shortened.
func TestHopCheckAsksClaudeAuthStatusForAnAccountTarget(t *testing.T) {
	for _, c := range []struct {
		name     string
		body     string
		timeout  bool
		wantPass bool
		want     string
	}{
		{
			name: "signed out refuses",
			body: `printf '%s\n' '{"loggedIn": false, "authMethod": "none"}'; exit 1`,
			want: "not switching to 'subacct': credentials: not signed in — sign in again: ccmorph login subacct",
		},
		{
			name:     "signed in passes",
			body:     `printf '%s\n' '{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}'`,
			wantPass: true,
		},
		{
			name:    "status that never answers refuses",
			body:    "exec sleep 30",
			timeout: true,
			want:    "not switching to 'subacct': credentials: cannot tell (claude auth status did not answer within 10 seconds)",
		},
		{
			name: "status with no sign-in state refuses",
			body: "exit 0",
			want: "not switching to 'subacct': credentials: cannot tell (claude auth status reported no sign-in state)",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			hideRouteEnv(t)
			claudeAuthStub(t, c.body)
			if c.timeout {
				old := authStatusDeadline
				authStatusDeadline = 100 * time.Millisecond
				t.Cleanup(func() { authStatusDeadline = old })
			}
			state, profiles := gatewayProfile(t, "subacct", "type=sub\nemail=a@b.c")
			l := &launcher{dir: state, profileDirs: profiles, backend: profile.BackendEnv}
			passed, out := hopGateRun(t, l, "subacct")
			if passed != c.wantPass {
				t.Fatalf("hop check passed=%v, want %v:\n%s", passed, c.wantPass, out)
			}
			if c.wantPass {
				if out != "" {
					t.Fatalf("a passing hop check must say nothing:\n%s", out)
				}
				return
			}
			for _, want := range []string{c.want, "  This session keeps running."} {
				if !strings.Contains(out, want) {
					t.Fatalf("want %q in:\n%s", want, out)
				}
			}
			if strings.Contains(out, "doctor") {
				t.Fatalf("a credential refusal must name login, not doctor:\n%s", out)
			}
			if n := strings.Count(out, "This session keeps running."); n != 1 {
				t.Fatalf("survival said %d time(s), want once:\n%s", n, out)
			}
			if left, _ := filepath.Glob(filepath.Join(state, ".reswitch.*")); len(left) != 0 {
				t.Fatalf("a refused check queued a switch: %v", left)
			}
		})
	}
}

// TestHopChild is the hop process the fake Claude below starts: the real hop
// runs in a child of the stand-in Claude Code, under this test's relay pid, as
// `! ccmorph hop` runs from Claude's prompt. Run on its own it does nothing.
func TestHopChild(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_HOP_CHILD") != "1" {
		return
	}
	if s := os.Getenv("CCMORPH_TEST_HOP_AUTH_DEADLINE"); s != "" {
		if d, err := time.ParseDuration(s); err == nil {
			authStatusDeadline = d
		}
	}
	out, err := os.Create(os.Getenv("CCMORPH_TEST_HOP_OUT"))
	if err != nil {
		os.Exit(2)
	}
	errOut, err := os.Create(os.Getenv("CCMORPH_TEST_HOP_ERR"))
	if err != nil {
		os.Exit(2)
	}
	os.Stdout, os.Stderr = out, errOut
	l := &launcher{
		dir:         os.Getenv("CCMORPH_TEST_HOP_STATE"),
		profileDirs: os.Getenv("CCMORPH_TEST_HOP_PROFILES"),
		backend:     profile.BackendEnv,
	}
	os.Exit(l.hop(strings.Fields(os.Getenv("CCMORPH_TEST_HOP_ARGS"))))
}

// TestHopFakeClaude stands in for Claude Code in the full-hop tests: a
// non-shell process under the test (the relay) that runs hop in a child of its
// own and reports whether hop ended it with SIGTERM. Run on its own it does
// nothing.
func TestHopFakeClaude(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_HOP_FAKE_CLAUDE") != "1" {
		return
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	child := exec.Command(os.Args[0], "-test.run=^TestHopChild$")
	child.Env = append(os.Environ(), "CCMORPH_TEST_HOP_CHILD=1")
	rc := 0
	if err := child.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		rc = ee.ExitCode()
	}
	ended := false
	if rc == 0 {
		// A hop that succeeded ends Claude Code before it exits; wait for the
		// signal so its delivery is observed, not raced with the exit. The
		// guard only ends a hop that returned 0 without signalling.
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-term:
			ended = true
		case <-timer.C:
			fmt.Fprintln(os.Stderr, "hop returned 0 without ending the stand-in Claude")
			os.Exit(3)
		}
		timer.Stop()
	} else {
		select {
		case <-term:
			ended = true
		default:
		}
	}
	if ended {
		_ = os.WriteFile(os.Getenv("CCMORPH_TEST_HOP_ENDED"), []byte("ended"), 0o600)
	}
	fmt.Printf("rc=%d ended=%t\n", rc, ended)
	os.Exit(0)
}

// hopUnderFakeClaude runs one `ccmorph hop` under a fake Claude Code process
// under this test (the relay), and reports hop's exit status, its output, and
// whether hop sent the fake Claude SIGTERM.
func hopUnderFakeClaude(t *testing.T, state, profiles string, args ...string) (rc int, stdout, stderr string, ended bool) {
	t.Helper()
	dir := t.TempDir()
	outPath, errPath := filepath.Join(dir, "hop.out"), filepath.Join(dir, "hop.err")
	endedPath := filepath.Join(dir, "ended")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "hop-session")
	t.Setenv("CCMORPH_RELAY_ID", strconv.Itoa(os.Getpid())+".0_000000.0")
	t.Setenv("CCMORPH_PROFILE", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "cfg"))
	cmd := exec.Command(os.Args[0], "-test.run=^TestHopFakeClaude$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_HOP_FAKE_CLAUDE=1",
		"CCMORPH_TEST_HOP_STATE="+state,
		"CCMORPH_TEST_HOP_PROFILES="+profiles,
		"CCMORPH_TEST_HOP_ARGS="+strings.Join(args, " "),
		"CCMORPH_TEST_HOP_OUT="+outPath,
		"CCMORPH_TEST_HOP_ERR="+errPath,
		"CCMORPH_TEST_HOP_ENDED="+endedPath,
	)
	var receipt strings.Builder
	cmd.Stdout, cmd.Stderr = &receipt, &receipt
	if err := cmd.Run(); err != nil {
		t.Fatalf("fake Claude: %v: %s", err, receipt.String())
	}
	line := strings.TrimSpace(receipt.String())
	if i := strings.LastIndex(line, "rc="); i >= 0 {
		line = line[i:]
	}
	if _, err := fmt.Sscanf(line, "rc=%d ended=%t", &rc, &ended); err != nil {
		t.Fatalf("fake Claude receipt %q: %v", receipt.String(), err)
	}
	b, _ := os.ReadFile(outPath)
	c, _ := os.ReadFile(errPath)
	return rc, string(b), string(c), ended
}

// TestHopClaudeAccountSignInBeforeEndingTheSession drives the whole hop path
// against a fake Claude Code process under the test's relay: a signed-out
// account target is refused with doctor's login fix before any relay file is
// written or the running process signalled, a status that never answers is
// refused in doctor's cannot-tell words, and a signed-in target still queues
// the switch and ends the old process.
func TestHopClaudeAccountSignInBeforeEndingTheSession(t *testing.T) {
	for _, c := range []struct {
		name       string
		body       string
		timeout    bool
		wantRC     int
		wantQueued bool
		wantEnded  bool
		wants      []string
	}{
		{
			name:   "signed out refuses",
			body:   `printf '%s\n' '{"loggedIn": false, "authMethod": "none"}'; exit 1`,
			wantRC: 1,
			wants: []string{
				"not switching to 'subacct': credentials: not signed in — sign in again: ccmorph login subacct",
				"This session keeps running.",
			},
		},
		{
			name:       "signed in queues",
			body:       `printf '%s\n' '{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}'`,
			wantRC:     0,
			wantQueued: true,
			wantEnded:  true,
			wants:      []string{"Switching → subacct"},
		},
		{
			name:    "timeout refuses",
			body:    "exec sleep 30",
			timeout: true,
			wantRC:  1,
			wants: []string{
				"not switching to 'subacct': credentials: cannot tell (claude auth status did not answer within 10 seconds)",
				"This session keeps running.",
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			hideRouteEnv(t)
			claudeAuthStub(t, c.body)
			if c.timeout {
				old := authStatusDeadline
				authStatusDeadline = 100 * time.Millisecond
				t.Cleanup(func() { authStatusDeadline = old })
				t.Setenv("CCMORPH_TEST_HOP_AUTH_DEADLINE", "100ms")
			}
			state, profiles := gatewayProfile(t, "subacct", "type=sub\nemail=a@b.c")
			// The target is not the session's current profile, so the hop must
			// pass its pre-close check rather than answer "Already on".
			rc, out, errOut, ended := hopUnderFakeClaude(t, state, profiles, "subacct")
			if rc != c.wantRC {
				t.Fatalf("hop rc=%d, want %d\nstdout:\n%s\nstderr:\n%s", rc, c.wantRC, out, errOut)
			}
			all := out + errOut
			for _, want := range c.wants {
				if !strings.Contains(all, want) {
					t.Fatalf("want %q in:\n%s", want, all)
				}
			}
			files, _ := filepath.Glob(filepath.Join(state, ".reswitch.*"))
			if c.wantQueued {
				if len(files) != 1 {
					t.Fatalf("queued switches = %v, want one:\n%s", files, all)
				}
				if got, _ := os.ReadFile(files[0]); string(got) != "profile=subacct\nsession=hop-session\n" {
					t.Fatalf("relay file = %q", got)
				}
			} else if len(files) != 0 {
				t.Fatalf("refused hop queued a switch: %v\n%s", files, all)
			}
			if ended != c.wantEnded {
				t.Fatalf("hop ended the old Claude=%v, want %v\n%s", ended, c.wantEnded, all)
			}
		})
	}
}
