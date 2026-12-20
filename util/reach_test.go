package util

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// noProxy clears every proxy variable for one test, so the operator's own
// HTTPS_PROXY cannot route a test's curl (#774).
func noProxy(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
}

// stubConnect answers connectProbe without a network for one test.
func stubConnect(t *testing.T, err error) *[]string {
	t.Helper()
	asked := &[]string{}
	saved := connectProbe
	connectProbe = func(host, port string) error {
		*asked = append(*asked, host+":"+port)
		return err
	}
	t.Cleanup(func() { connectProbe = saved })
	return asked
}

// GH-260: four transport failures were one timeout-flavoured sentence. Each
// cause is named in plain words with the host and port; only the no-answer
// sentence carries the private-network advice; anything else is left to the
// caller ("").
func TestWhyUnreachableNamesEachCauseInPlainWords(t *testing.T) {
	noProxy(t)
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	refusedErr := fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED)
	for _, c := range []struct {
		name, endpoint string
		exit           int
		complaint      string
		waited         time.Duration
		dial           error
		want           string
	}{
		{"a name that does not exist", "https://gw.example.internal", 6,
			"curl: (6) Could not resolve host: gw.example.internal", 0, nil,
			"name not found: gw.example.internal port 443"},
		{"an older curl's refused port", "http://127.0.0.1:9443", 7,
			"curl: (7) Failed to connect to 127.0.0.1 port 9443: Connection refused", 0, nil,
			"connection refused: 127.0.0.1 port 9443"},
		{"curl 8's refused port, told by a connect", "http://127.0.0.1:1", 7,
			"curl: (7) Failed to connect to 127.0.0.1 port 1 after 0 ms: Couldn't connect to server", 0, refusedErr,
			"connection refused: 127.0.0.1 port 1"},
		{"curl 8's unreachable network, told by a connect", "https://10.0.0.5", 7,
			"curl: (7) Failed to connect to 10.0.0.5 port 443 after 3 ms: Couldn't connect to server", 0,
			fmt.Errorf("dial tcp: %w", syscall.ENETUNREACH),
			"no answer from 10.0.0.5 port 443: there is no network route to it" + advice},
		{"curl 8's host with no route, told by a connect", "https://10.0.0.6", 7,
			"curl: (7) Failed to connect to 10.0.0.6 port 443 after 3 ms: Couldn't connect to server", 0,
			fmt.Errorf("dial tcp: %w", syscall.EHOSTUNREACH),
			"no answer from 10.0.0.6 port 443: there is no network route to it" + advice},
		{"an older curl's no route", "http://10.0.0.7:8080", 7,
			"curl: (7) Failed to connect to 10.0.0.7 port 8080: No route to host", 0, refusedErr,
			"no answer from 10.0.0.7 port 8080: there is no network route to it" + advice},
		{"a connect failure nothing explains", "http://unreachable.invalid", 7, "", 0,
			fmt.Errorf("dial tcp: lookup unreachable.invalid: no such host"),
			"no answer from unreachable.invalid port 80" + advice},
		{"plain HTTP on an HTTPS port", "https://127.0.0.1:18080", 35,
			"curl: (35) OpenSSL/3.0.13: error:0A00010B:SSL routines::wrong version number", 0, nil,
			"secure connection failed: 127.0.0.1 port 18080"},
		{"an untrusted certificate", "https://gw.example", 60,
			"curl: (60) SSL certificate problem: self-signed certificate", 0, nil,
			"secure connection failed: gw.example port 443"},
		{"a connect that timed out", "http://10.255.255.1:8080", 28,
			"curl: (28) Failed to connect to 10.255.255.1 port 8080 after 2003 ms: Timeout was reached", 0, nil,
			"no answer from 10.255.255.1 port 8080 after 2 seconds" + advice},
		{"a listing that never came", "https://gw.example", 28,
			"curl: (28) Operation timed out after 20001 milliseconds with 0 bytes received", 0, nil,
			"no answer from gw.example port 443 after 20 seconds" + advice},
		{"a timeout curl gave no count for", "https://gw.example", 28, "", 1400 * time.Millisecond, nil,
			"no answer from gw.example port 443 after 1 second" + advice},
		{"a request stopped at the bound", "https://gw.example", -1, "", 5 * time.Second, nil,
			"no answer from gw.example port 443 after 5 seconds" + advice},
		{"a password Go would read as a port", "http://alice:2024/ss@10.0.0.9:3128", 6, "", 0, nil,
			"name not found: 10.0.0.9 port 3128"},
		{"a URL with no host left to name", "http://alice:pa?ss@", 6, "", 0, nil, "name not found"},
		{"an HTTP error is not this function's", "https://gw.example", 22,
			"curl: (22) The requested URL returned error: 500", 0, nil, ""},
		{"an empty reply is not one of the four", "https://gw.example", 52, "curl: (52) Empty reply from server", 0, nil, ""},
		{"a bad URL is not one of the four", "htp://gw.example", 1, "curl: (1) Protocol \"htp\" not supported", 0, nil, ""},
		{"no exit status", "https://gw.example", 0, "", 0, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubConnect(t, c.dial)
			got := WhyUnreachable(c.endpoint, c.exit, c.complaint, c.waited)
			if got != c.want {
				t.Fatalf("WhyUnreachable = %q\nwant              %q", got, c.want)
			}
			if strings.Contains(got, "curl") || strings.Contains(got, "alice") || strings.Contains(got, "2024") {
				t.Fatalf("the sentence quotes curl or the URL's credential: %q", got)
			}
		})
	}
}

// GH-891: the launch's progress line promises "up to Ns", and a loaded
// scheduler can hold the probe's return well past that bound. The sentence may
// claim the promised bound plus the one-second WaitDelay, never the
// scheduler's own 26 seconds; the clamp is the cause of the wanted sentence.
func TestWhyUnreachableClampsItsClaimToThePromisedBound(t *testing.T) {
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	for _, c := range []struct {
		name, endpoint, complaint string
		exit                      int
		waited, claim             time.Duration
		want                      string
	}{
		{"a killed probe the scheduler held 26 s past its 5 s promise", "https://gw.example", "",
			-1, 26 * time.Second, 6 * time.Second,
			"no answer from gw.example port 443 after 6 seconds" + advice},
		{"a complaint counting 20 s against the launch probe's 5 s promise", "https://gw.example",
			"curl: (28) Operation timed out after 20001 milliseconds with 0 bytes received",
			28, 0, 6 * time.Second,
			"no answer from gw.example port 443 after 6 seconds" + advice},
		{"a wait inside the promise is stated as measured", "https://gw.example", "",
			-1, 4800 * time.Millisecond, 6 * time.Second,
			"no answer from gw.example port 443 after 5 seconds" + advice},
		{"a claim over the grace rounds down to it", "https://gw.example", "",
			-1, 6600 * time.Millisecond, 6 * time.Second,
			"no answer from gw.example port 443 after 6 seconds" + advice},
		{"a caller that promised no bound keeps curl's own count", "https://gw.example",
			"curl: (28) Operation timed out after 20001 milliseconds with 0 bytes received",
			28, 0, 0,
			"no answer from gw.example port 443 after 20 seconds" + advice},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := whyUnreachableWithin(c.endpoint, c.exit, c.complaint, c.waited, false, c.claim)
			if got != c.want {
				t.Fatalf("claim %q, want %q: the sentence must be clamped to the promised bound (%v) plus the 1 s WaitDelay, not state the scheduler's delay", got, c.want, c.claim)
			}
		})
	}
}

// The connect that tells curl 8's refused port from an unreachable network
// dials the redacted host and port, and only when curl's own words do not
// already say which.
func TestWhyUnreachableConnectsOnlyWhenCurlDoesNotSay(t *testing.T) {
	noProxy(t)
	asked := stubConnect(t, fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED))
	WhyUnreachable("http://alice:2024/ss@127.0.0.1:9", 7, "curl: (7) Failed to connect to 127.0.0.1 port 9 after 0 ms: Couldn't connect to server", 0)
	WhyUnreachable("http://127.0.0.1:9", 7, "curl: (7) Failed to connect to 127.0.0.1 port 9: Connection refused", 0)
	WhyUnreachable("http://127.0.0.1:9", 6, "", 0)
	WhyUnreachable("http://127.0.0.1:9", 7, "", 0) // a stub's bare exit 7
	if strings.Join(*asked, ",") != "127.0.0.1:9" {
		t.Fatalf("connects asked %v, want only the curl 8 case on the redacted host", *asked)
	}
	// Through a proxy, a direct connect tests a door curl never used.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")
	got := WhyUnreachable("http://127.0.0.1:9", 7, "curl: (7) Failed to connect to 127.0.0.1 port 3128 after 0 ms: Couldn't connect to server", 0)
	if len(*asked) != 1 || !strings.HasPrefix(got, "no answer from 127.0.0.1 port 9") {
		t.Fatalf("under a proxy: connects %v, sentence %q", *asked, got)
	}
}

// reachCurl puts a curl on PATH that logs its arguments and environment and
// then runs body.
func reachCurl(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"printf 'PROXY=%s\\n' \"${HTTPS_PROXY-<unset>}\" >> '" + dir + "/request'\n" +
		"for a do printf 'ARG=%s\\n' \"$a\"; done >> '" + dir + "/request'\n" +
		"cat >> '" + dir + "/request'\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

// reachCurlScript puts a curl on PATH whose script is exactly body: no argv
// recorder stands between the probe's start and the script's first action.
func reachCurlScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

// warmCurl pays a stub's first exec outside every probe bound (#875, #891):
// macOS validates a freshly written executable on first use, and a loaded
// machine can hold that scan past the probe's one-second progress bound, so a
// stub that answers at once would still be counted as silent. The warm run is
// isolated in an empty HOME and stdin, its output discarded, and its request
// record removed, so it cannot stand in for the call the test asserts on. Only
// stubs whose bodies exit on their own may be warmed: one that blocks would
// hold the test here.
func warmCurl(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(dir, "curl"))
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		// The warmed stubs exit 6, 7, 22 and so on by design; only a start
		// failure is the test's.
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("warm %s: %v", filepath.Join(dir, "curl"), err)
		}
	}
	os.Remove(filepath.Join(dir, "request"))
}

// lateStop forwards a timer fire after the injected delay. The unbuffered
// send must complete before we sample the delivery time, so the sample is an
// upper bound on when the probe took the fire, not the timer's scheduled time.
// The caller reads delivered after timing the probe, so a preempted forwarder
// cannot race the check or add its publication time to the measured return.
func lateStop(fire <-chan time.Time, stop func() bool, inject time.Duration) (<-chan time.Time, func() bool, <-chan time.Time) {
	forward := make(chan time.Time)
	quit := make(chan struct{})
	delivered := make(chan time.Time, 1)
	go func() {
		defer close(delivered)
		var firedAt time.Time
		select {
		case firedAt = <-fire:
		case <-quit:
			return
		}
		if inject > 0 {
			timer := time.NewTimer(inject)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-quit:
				return
			}
		}
		select {
		case forward <- firedAt:
			delivered <- time.Now()
		case <-quit:
		}
	}()
	return forward, func() bool {
		close(quit)
		return stop()
	}, delivered
}

// holdReachTimers takes the clock out of a test about what the probe says, not
// when (#891): the progress tick never comes, and the stop waits 20 s, which
// only ends a stub that never exits. The bound tests keep the real timers and
// own their timing: the doctor's-bound test pins progress between 0.9 s and
// 2 s, the silent-gateway test the stop.
func holdReachTimers(t *testing.T) {
	t.Helper()
	tick, stop := reachProgressTick, reachStop
	t.Cleanup(func() { reachProgressTick, reachStop = tick, stop })
	reachProgressTick = func(*time.Timer) <-chan time.Time { return nil }
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		s := time.NewTimer(20 * time.Second)
		return s.C, s.Stop
	}
}

// GH-260: a gateway that never answers gets a progress line after the
// progress bound and a give-up at the bound, and the verdict says it waited.
func TestReachListingPrintsProgressAndGivesUpOnASilentGateway(t *testing.T) {
	reachCurl(t, "exec sleep 30")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	said := 0
	start := time.Now()
	r := ReachListing("http://10.255.255.1:8080", "k", "", nil, func() { said++ })
	took := time.Since(start)
	if said != 1 {
		t.Fatalf("progress ran %d times, want once", said)
	}
	if took < 700*time.Millisecond || took > 3*time.Second {
		t.Fatalf("gave up after %v, want the 0.8s bound", took)
	}
	if !r.Waited || !strings.HasPrefix(r.Why, "no answer from 10.255.255.1 port 8080 after 1 second") ||
		!strings.Contains(r.Why, "private network") {
		t.Fatalf("verdict %+v, want a waited no-answer naming the host and port", r)
	}
}

// GH-1021: two seconds of connect silence is not yet the silence a launch may
// end a turn on — the probe's five-second promise has a second dial in it. A
// gateway that answers the retry has not lost the turn; one silent through
// both gets a verdict that counts the whole probe, never curl's count of its
// last dial alone. The retry takes the rest of the bound whole, so the two
// dials together still stay inside the promise the progress line made.
// GH-1256: the whole-probe count is read from a clock the test scripts at the
// reachStart/reachStop seams, so two real child spawns under a loaded
// scheduler cannot move the sentence — only the probe's own seams can.
func TestReachListingDialsAgainWithinItsBoundAfterOneConnectTimeout(t *testing.T) {
	count := `n=$(cat "$REACH_DIALS" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$REACH_DIALS"`
	silence := `printf '%s\n' 'curl: (28) Failed to connect to 127.0.0.1 port 9 after 2003 ms: Timeout was reached' >&2; exit 28`
	bounds := func(request string) (out [][2]string) {
		lines := strings.Split(request, "\n")
		for i, line := range lines {
			if (line == "ARG=--connect-timeout" || line == "ARG=--max-time") && i+1 < len(lines) {
				out = append(out, [2]string{strings.TrimPrefix(line, "ARG="), strings.TrimPrefix(lines[i+1], "ARG=")})
			}
		}
		return out
	}
	for _, c := range []struct{ name, body, want string }{
		{"a retry that answers", count + "\nif [ \"$n\" = 1 ]; then " + silence + "\nfi\nprintf '{\"data\":[]}'", ""},
		{"a retry silent too", count + "\n" + silence, "no answer from 127.0.0.1 port 9 after 4 seconds " + PrivateNetworkAdvice},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The product's own bounds, cleared so an exported knob cannot
			// stand in for the 5 s promise this test reads (#902).
			t.Setenv("CCMORPH_REACH_PROGRESS", "")
			t.Setenv("CCMORPH_REACH_BOUND", "")
			dials := filepath.Join(t.TempDir(), "dials")
			t.Setenv("REACH_DIALS", dials)
			dir := reachCurl(t, c.body)
			warmCurl(t, dir)
			os.Remove(dials) // the warm run is not one of the probe's dials
			// GH-1256: the stub answers at once, but the probe's whole wait is
			// the test's to script. Each seam advances the clock by one fixed
			// leg — the first dial's run and stop, then the retry's — so the
			// sentence is four seconds however long the scheduler holds the
			// two real spawns. The retry is left with 2.75 s of the 4.75 s
			// deadline, one window used whole.
			savedStart, savedStop := reachStart, reachStop
			t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
			clock := time.Unix(0, 0)
			starts, stops := 0, 0
			reachStart = func(cmd *exec.Cmd) error {
				starts++
				if starts == 1 {
					clock = clock.Add(time.Second)
				} else {
					clock = clock.Add(1500 * time.Millisecond)
				}
				return savedStart(cmd)
			}
			reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
				stops++
				if stops == 1 {
					clock = clock.Add(time.Second)
				} else {
					clock = clock.Add(500 * time.Millisecond)
				}
				return nil, func() bool { return true } // the stub exits; no real timer races it
			}
			start := time.Now()
			r := reachListing("http://127.0.0.1:9", "k", "", nil, nil, func() time.Time { return clock })
			if took := time.Since(start); took > 5*time.Second+reachWaitDelay {
				t.Fatalf("the probe took %v, past the bound plus the reap grace it promises", took)
			}
			asked, err := os.ReadFile(dials)
			if err != nil {
				t.Fatalf("the probe made no dials of its own: %v (verdict %+v)", err, r)
			}
			if n := strings.TrimSpace(string(asked)); n != "2" {
				t.Fatalf("the probe dialed %s times, want the connect timeout answered by a second dial: verdict %+v", n, r)
			}
			request, _ := os.ReadFile(filepath.Join(dir, "request"))
			b := bounds(string(request))
			if len(b) != 4 {
				t.Fatalf("dial bounds %v, want two dials each naming connect and total", b)
			}
			if b[0] != [2]string{"--connect-timeout", "2"} || b[1] != [2]string{"--max-time", "5"} {
				t.Fatalf("the first dial's bounds are %v, want doctor's 2 s inside the 5 s bound", b[:2])
			}
			if b[2][1] != b[3][1] {
				t.Fatalf("the retry's bounds are %v, want one window: the rest of the bound, used whole", b[2:])
			}
			if left, err := strconv.ParseFloat(b[2][1], 64); err != nil || left <= 0 || left >= 5 {
				t.Fatalf("the retry's window is %q, want the rest of the 5 s bound: %v", b[2][1], err)
			}
			if c.want == "" {
				if r != (Reach{}) {
					t.Fatalf("got %+v, want nothing to say about a gateway that answered the retry", r)
				}
				return
			}
			if strings.Contains(r.Why, "after 2 seconds") {
				t.Fatalf("sentence %q is curl's count of one dial, not the probe's scripted wait", r.Why)
			}
			if !r.Waited || r.Why != c.want {
				t.Fatalf("got %+v, want the whole probe's waited no-answer %q, not curl's count of one dial", r, c.want)
			}
		})
	}
}

// GH-1021: a gateway silent through both dials is one wait, and the sentence
// counts the probe's whole wait — never curl's count of one dial, which is
// what made a route down for two seconds read as "after 2 seconds" and ended
// the turn. The stub takes two seconds per dial, so the second dial's own curl
// count says 2003 ms too; only the probe's clock can say the truth.
func TestReachListingSilentThroughBothDialsSpeaksForTheWholeProbe(t *testing.T) {
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	t.Setenv("CCMORPH_REACH_BOUND", "")
	dir := reachCurlScript(t, `sleep "${REACH_NAP:-2}"
printf '%s\n' 'curl: (28) Failed to connect to 127.0.0.1 port 9 after 2003 ms: Timeout was reached' >&2
exit 28`)
	t.Setenv("REACH_NAP", "0")
	warmCurl(t, dir)
	t.Setenv("REACH_NAP", "2")
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	dials := 0
	reachStart = func(cmd *exec.Cmd) error {
		dials++
		return saved(cmd)
	}
	r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil)
	if dials != 2 {
		t.Fatalf("the probe dialed %d times, want the connect timeout answered once: verdict %+v", dials, r)
	}
	if !r.Waited {
		t.Fatalf("got %+v, want a waited verdict: nothing answered either dial", r)
	}
	if !regexp.MustCompile(` after [3-6] seconds`).MatchString(r.Why) {
		t.Fatalf("sentence %q does not count the whole probe's wait", r.Why)
	}
	if strings.Contains(r.Why, "after 2 seconds") {
		t.Fatalf("sentence %q is one dial's count, the gateway-down sentence this issue removes", r.Why)
	}
}

// GH-1021 (gate finding, round 3): the retry window is one rule read from the
// deadline alone, with no held-start credit to start a dial past it and no
// second read of the clock to hand curl a negative bound. The default bound
// dials again whenever any time is left; a shortened bound — the test knob —
// keeps today's no-retry under a second.
func TestReachRetryWindow(t *testing.T) {
	for _, c := range []struct {
		name        string
		left, bound time.Duration
		want        time.Duration
	}{
		{"default bound, 2.75 s left", 2750 * time.Millisecond, 5 * time.Second, 2750 * time.Millisecond},
		{"default bound, 850 ms left after a held start", 850 * time.Millisecond, 5 * time.Second, 850 * time.Millisecond},
		{"default bound, 1 ms left", time.Millisecond, 5 * time.Second, time.Millisecond},
		{"default bound, nothing left", 0, 5 * time.Second, 0},
		{"default bound, a quarter second past the deadline", -250 * time.Millisecond, 5 * time.Second, 0},
		{"default bound, seconds past the deadline", -3 * time.Second, 5 * time.Second, 0},
		{"shortened bound, 2 s left", 2 * time.Second, 3 * time.Second, 2 * time.Second},
		{"shortened bound, exactly 1 s left", time.Second, 3 * time.Second, time.Second},
		{"shortened bound, 999 ms left", 999 * time.Millisecond, 3 * time.Second, 0},
		{"shortened bound, 850 ms left", 850 * time.Millisecond, 3 * time.Second, 0},
		{"shortened bound, past the deadline", -time.Millisecond, 3 * time.Second, 0},
		{"a very short bound, 500 ms left", 500 * time.Millisecond, 800 * time.Millisecond, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := reachRetryWindow(c.left, c.bound); got != c.want {
				t.Fatalf("reachRetryWindow(%v, %v) = %v, want %v", c.left, c.bound, got, c.want)
			}
		})
	}
}

// reachDialFlags reads a curl argv's two bounds, so a test can see the window
// a dial was really given, not only that a dial happened.
func reachDialFlags(t *testing.T, args []string) (connect, total float64) {
	t.Helper()
	found := map[string]float64{}
	for i, a := range args {
		if (a == "--connect-timeout" || a == "--max-time") && i+1 < len(args) {
			n, err := strconv.ParseFloat(args[i+1], 64)
			if err != nil {
				t.Fatalf("curl bound %s %q is not a number: %v", a, args[i+1], err)
			}
			found[a] = n
		}
	}
	connect, okC := found["--connect-timeout"]
	total, okT := found["--max-time"]
	if !okC || !okT {
		t.Fatalf("curl argv names no connect and total bound: %q", args)
	}
	return connect, total
}

// GH-1021 (gate finding, round 3): the retry window is decided once from the
// probe's shared deadline, and a deadline that has passed ends the question.
// A 4.9 s held start is past the 4.75 s stop; the first dial's connect timeout
// then has nothing left to spend, so there is no second dial at all — the
// previous rule credited the held start and started dial 2 past the deadline,
// handing curl negative timeouts. No dial ever starts with a non-positive
// bound, and the first dial's silence still ends the launch as it should.
func TestReachListingStartsNoDialPastTheProbesDeadline(t *testing.T) {
	holdReachTimers(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	t.Setenv("CCMORPH_REACH_BOUND", "")
	dir := reachCurlScript(t, `printf '%s\n' 'curl: (28) Failed to connect to 127.0.0.1 port 9 after 2003 ms: Timeout was reached' >&2; exit 28`)
	warmCurl(t, dir)
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	type bounds struct{ connect, total float64 }
	var seen []bounds
	dials := 0
	reachStart = func(cmd *exec.Cmd) error {
		dials++
		c, m := reachDialFlags(t, cmd.Args)
		seen = append(seen, bounds{c, m})
		if dials == 1 {
			time.Sleep(4900 * time.Millisecond) // the scheduler held the start past the 4.75 s stop
		}
		return saved(cmd)
	}
	r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil)
	if dials != 1 {
		t.Fatalf("the probe dialed %d times, want one: the deadline had passed when the first dial ended", dials)
	}
	for i, b := range seen {
		if b.connect <= 0 || b.total <= 0 {
			t.Fatalf("dial %d was given connect %v and total %v: no dial may start with a non-positive bound", i+1, b.connect, b.total)
		}
	}
	if !r.Waited {
		t.Fatalf("got %+v, want the first dial's waited verdict: nothing answered before the deadline", r)
	}
}

// GH-1021 / GH-1011: retry flags use the exact remainder at the decision,
// not the remainder at either timer arm. Advance the probe's clock at the
// seams so a real child can report a connect timeout without racing a timer.
// The first stop was already sampled when the 50 ms preemption happens;
// another 10 ms passes after the retry flags were chosen, before its stop.
func TestReachListingRetryKeepsTheBudgetASchedulerHeldStartLeft(t *testing.T) {
	for _, preempt := range []time.Duration{0, 50 * time.Millisecond} {
		t.Run(preempt.String(), func(t *testing.T) {
			t.Setenv("CCMORPH_REACH_PROGRESS", "")
			t.Setenv("CCMORPH_REACH_BOUND", "")
			t.Setenv("REACH_DIAL", "")
			warmCurl(t, reachCurlScript(t, `if [ "$REACH_DIAL" = 1 ]; then
    printf '%s\n' 'curl: (28) Failed to connect to 127.0.0.1 port 9 after 1000 ms: Timeout was reached' >&2
    exit 28
fi
printf '{"data":[]}'`))
			savedStart, savedStop := reachStart, reachStop
			t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
			const held, silence, retrySetup = time.Second, time.Second, 10 * time.Millisecond
			const stopAt = 4750 * time.Millisecond // default 5 s less a twentieth
			clock := time.Unix(0, 0)
			type bounds struct{ connect, total float64 }
			var seen []bounds
			var armed []time.Duration
			reachStart = func(cmd *exec.Cmd) error {
				c, m := reachDialFlags(t, cmd.Args)
				seen = append(seen, bounds{c, m})
				cmd.Env = append(cmd.Environ(), "REACH_DIAL="+strconv.Itoa(len(seen)))
				if len(seen) == 1 {
					clock = clock.Add(held)
				} else {
					clock = clock.Add(retrySetup)
				}
				return savedStart(cmd)
			}
			reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
				armed = append(armed, d)
				if len(armed) == 1 {
					clock = clock.Add(preempt + silence)
				}
				return nil, func() bool { return true } // the stub exits; no real timer races it
			}
			r := reachListing("http://127.0.0.1:9", "k", "", nil, nil, func() time.Time { return clock })
			if len(seen) != 2 {
				t.Fatalf("the probe dialed %d times, want the retry while time remains (verdict %+v)", len(seen), r)
			}
			want := stopAt - held - preempt - silence
			if b := seen[1]; b.connect != want.Seconds() || b.total != want.Seconds() {
				t.Fatalf("retry flags: connect %v s, total %v s; want exactly %v left at the decision", b.connect, b.total, want)
			}
			if len(armed) != 2 || armed[0] != stopAt-held || armed[1] != want-retrySetup {
				t.Fatalf("stop arms %v, want [%v %v] from the same deadline", armed, stopAt-held, want-retrySetup)
			}
			if r != (Reach{}) {
				t.Fatalf("got %+v, want no verdict: the retry answered", r)
			}
		})
	}
}

// GH-1021 (gate finding): headers the gateway had written are an answer no
// matter which timeout ended curl. curl writes the response headers the moment
// they arrive (-D -) and can then exit 28 on its own — low speed, or its own
// --max-time beating the probe's stop — while its count of the body says zero
// bytes. The probe had already read the gateway's status line; only a stop it
// sent itself used to believe the answer.
func TestReachListingCountsCapturedHeadersAsAnAnswerWhicheverTimeoutEndsCurl(t *testing.T) {
	warmCurl(t, reachCurl(t, `printf 'HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n'; printf '%s\n' 'curl: (28) Operation too slow. Less than 1 bytes/sec transferred the last 1 seconds' >&2; exit 28`))
	if r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil); r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say: the gateway had answered with its status line, curl just left before the body", r)
	}
}

// GH-935: the stop is the call's deadline, but a starved scheduler can hold
// cmd.Start into it: the request then gets less than half its window, or none
// at all. Main killed it anyway and named a reachable gateway dead — a loaded
// run measured a 136 ms start against a 142 ms window, the stop firing with
// 38 ms of curl's own run and no answer. A request the scheduler never let run
// is not evidence of silence: the probe returns no verdict and the launch goes
// on. The call's deadline still holds: the probe returns at the stop plus the
// reap grace. GH-984: counting that promise from the call charged the probe
// for the scheduler's held start — reach.go arms the stop only after
// reachStart returns, so a start held past the deadline leaves the probe
// unable to act before the deadline it is then blamed for; on the loaded
// macOS run that reported it, the fresh stub's first-use exec scan (#875)
// sits in exactly that held leg. Measured on Linux under package-parallel
// load: the probe's own post-stop leg is 0-20 ms, and injecting a start
// delay past the deadline turns the old from-call limit red while the probe
// behaved — the macOS overrun's breakdown is that modeled shape, not a
// measurement taken there. What the probe still owes, checked without a
// scheduler fudge: it arms the stop from the call's deadline, not a fresh
// window — after a start held `held`, the stop can be armed for no more than
// the deadline less that hold, and every term is the probe's own clock.
// GH-1011: the guard GH-984 landed added the test's `startedAt` to the
// probe's `armedFor` and compared the sum with a literal stopAt — two
// clocks — so the scheduler delay between the test's start and the probe's
// own went straight into the sum and reddened both arms under load. The
// injected pre-call preemption below reproduces that failure on d87c0d94
// and cannot move the one-clock guard. GH-1100: a late timer delivery can
// spend the fixed return grace before the probe can even send Kill. Inject
// that delay through reachStop and start the grace no earlier than delivery.
// The arm still has to use the original deadline, and a stub left alive after
// the stop still exceeds the grace.
func TestReachListingDoesNotBlameAGatewayForAStarvedStart(t *testing.T) {
	for _, held := range []time.Duration{700 * time.Millisecond, 1200 * time.Millisecond} {
		for _, c := range []struct {
			name    string
			preempt time.Duration
			inject  time.Duration
		}{
			{"a start the scheduler held", 0, 0},
			{"a pre-call preemption", 50 * time.Millisecond, 0},
			{"a stop whose fire arrived late", 0, 1200 * time.Millisecond},
		} {
			t.Run(held.String()+"/"+c.name, func(t *testing.T) {
				reachCurl(t, "exec sleep 30")
				t.Setenv("CCMORPH_REACH_PROGRESS", "0.02")
				t.Setenv("CCMORPH_REACH_BOUND", "1")
				stopAt := time.Second - time.Second/20 // the stop: the 1 s bound less its twentieth, from the probe's own start
				savedStart, savedStop := reachStart, reachStop
				t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
				start := time.Now()
				entered := false
				var enteredAt time.Duration // when the start seam was first entered
				var startedAt time.Duration // when the scheduler let the last start complete
				var armedFor time.Duration  // how long the probe armed the stop for
				var deliveries []<-chan time.Time
				reachStart = func(cmd *exec.Cmd) error {
					if !entered {
						entered, enteredAt = true, time.Since(start)
					}
					time.Sleep(held) // the scheduler held the start into the bound
					err := cmd.Start()
					startedAt = time.Since(start)
					return err
				}
				reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
					armedFor = d
					fire, stop := savedStop(d)
					forward, cancel, delivered := lateStop(fire, stop, c.inject)
					deliveries = append(deliveries, delivered)
					return forward, cancel
				}
				time.Sleep(c.preempt) // the scheduler's hole between the caller's clock and the probe's own start
				r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil)
				took := time.Since(start)
				// One clock, the probe's own: the seam was entered only after
				// the probe captured its start, so the held start is the only
				// part of the window the stop may still arm.
				if len(deliveries) != 1 {
					t.Fatalf("the probe armed %d stops, want one for the silent dial", len(deliveries))
				}
				if armedFor > stopAt-held {
					t.Fatalf("the stop was armed for %v after a start held %v: the deadline leaves only %v, never a fresh %v window — a held start is scheduler time, not a fresh window",
						armedFor, held, stopAt-held, stopAt)
				}
				deadline := enteredAt + stopAt // the stop, at latest: the probe's start precedes the seam's entry
				if held > stopAt && startedAt <= deadline {
					t.Fatalf("the held start completed at %v, before the stop can be due at %v: this case must run with the stop already due", startedAt, deadline)
				}
				deliveredAt, ok := <-deliveries[0]
				if !ok {
					t.Fatalf("the probe returned after %v without taking its stop from the seam", took)
				}
				if limit := max(deadline, startedAt, deliveredAt.Sub(start)) + reachWaitDelay; took > limit {
					t.Fatalf("returned after %v, past %v (stop delivered by %v plus reap grace)", took, limit, deliveredAt.Sub(start))
				}
				if r != (Reach{}) {
					t.Fatalf("got %+v, want nothing to say: the request never got half its window", r)
				}
			})
		}
	}
}

// GH-935 (gate finding): the call's deadline still holds. A silent gateway
// behind a start the scheduler held 2 s against a 2.5 s bound is not named
// late: the probe returns at main's deadline — 2.375 s from the probe's own
// start plus the reap grace — never after a fresh bound counted from curl's
// own start. Less than half the window is left, so it has no evidence and
// says nothing. GH-1011: the return is bounded the way the starved-start
// sibling above bounds it — the later of the stop and the held start's
// completion, plus the reap grace — instead of the from-call bound alone,
// which charged cmd.Start()'s own scheduling to the call. The stop is bounded
// on this test's clock by the seam's entry plus the deadline, because the
// probe captured its own start before the seam was entered.
func TestReachListingKeepsTheCallsDeadlineForASilentGatewayBehindASlowStart(t *testing.T) {
	reachCurl(t, "exec sleep 30")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.1")
	t.Setenv("CCMORPH_REACH_BOUND", "2.5")
	stopAt := 2500*time.Millisecond - 2500*time.Millisecond/20 // the stop: the 2.5 s bound less its twentieth, from the probe's own start
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	const held = 2 * time.Second
	start := time.Now()
	var enteredAt, startedAt time.Duration // the seam's entry and the held start's completion
	reachStart = func(cmd *exec.Cmd) error {
		enteredAt = time.Since(start)
		time.Sleep(held) // the scheduler held the start, but not past the bound
		err := cmd.Start()
		startedAt = time.Since(start)
		return err
	}
	r := ReachListing("http://10.255.255.1:8080", "k", "", nil, nil)
	took := time.Since(start)
	deadline := enteredAt + stopAt // the stop, at latest: the probe's start precedes the seam's entry
	limit := deadline
	if startedAt > limit {
		limit = startedAt // the stop cannot fire before the held start completes
	}
	if limit += reachWaitDelay; took > limit {
		t.Fatalf("returned after %v, past the later of the stop (%v: the seam's entry plus the call's deadline) and the held start (%v) plus the %v wait delay", took, deadline, startedAt, reachWaitDelay)
	}
	if r != (Reach{}) {
		t.Fatalf("got %+v, want no verdict: less than half the window was left", r)
	}
}

// An instant failure is named at once, with no progress line, and is not a
// wait the launch must end on. What is under test is what the probe says, not
// when its timers fire, so they are held (holdReachTimers): a loaded machine
// can start even a warm stub past the one-second progress bound, and the probe
// would then truthfully report a wait the answer never caused (#891).
func TestReachListingNamesAnInstantFailureWithoutProgress(t *testing.T) {
	noProxy(t)
	stubConnect(t, nil)
	// The product's own one-second bound: a stub that exits at once must beat
	// it, and a shorter one only raced a loaded machine's fork (#902). Cleared,
	// so a bound the caller's environment exports cannot stand in for it.
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	for _, c := range []struct{ name, body, want string }{
		{"refused", "printf '%s\\n' 'curl: (7) Failed to connect to 127.0.0.1 port 9: Connection refused' >&2; exit 7",
			"connection refused: 127.0.0.1 port 9"},
		{"name not found", "printf '%s\\n' 'curl: (6) Could not resolve host: 127.0.0.1' >&2; exit 6",
			"name not found: 127.0.0.1 port 9"},
		{"secure connection", "exit 35", "secure connection failed: 127.0.0.1 port 9"},
		{"an older curl's certificate name mismatch", "exit 51", "secure connection failed: 127.0.0.1 port 9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			warmCurl(t, reachCurl(t, c.body))
			holdReachTimers(t)
			said := 0
			r := ReachListing("http://127.0.0.1:9", "k", "", nil, func() { said++ })
			if said != 0 || r.Waited || r.Why != c.want {
				t.Fatalf("got %+v with %d progress lines, want %q at once", r, said, c.want)
			}
		})
	}
}

// Any HTTP answer is an answer, and a failure none of the four causes names is
// left to the launch's own words: the probe says nothing about either. Each
// stub is warm before the probe, so an exec delay cannot become the answer
// this test reads (#891).
func TestReachListingStepsAsideForAnAnswer(t *testing.T) {
	for _, c := range []struct{ name, body string }{
		{"a listing", `printf '{"data":[]}'`},
		{"a rejected key", "printf '%s\\n' 'curl: (22) The requested URL returned error: 401' >&2; exit 22"},
		{"an error status in other words", "printf '%s\\n' 'curl: (56) The requested URL returned error: 403' >&2; exit 56"},
		{"curl -f's error with no words", "exit 22"},
		{"a failure the four do not name", "exit 1"},
		{"a slow answer cut at the bound", "printf '%s\\n' 'curl: (28) Operation timed out after 5001 milliseconds with 1200 out of 9000 bytes received' >&2; exit 28"},
	} {
		t.Run(c.name, func(t *testing.T) {
			warmCurl(t, reachCurl(t, c.body))
			if r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil); r != (Reach{}) {
				t.Fatalf("got %+v, want nothing to say", r)
			}
		})
	}
}

// The probe's patience is doctor's: the same connect and total bounds as
// ProbeListing's request, a progress line after one second, the key only on
// curl's stdin, and the edge's proxy dropped when asked.
func TestReachListingAsksWithDoctorsBoundsAndKeepsTheKeyOffArgv(t *testing.T) {
	if reachProgressAfter() != time.Second || reachBound() != 5*time.Second || ReachBoundSeconds() != 5 {
		t.Fatalf("defaults %v/%v, want 1s progress and doctor's 5s", reachProgressAfter(), reachBound())
	}
	bounds := func(request string) string {
		var out []string
		lines := strings.Split(request, "\n")
		for i, line := range lines {
			if (line == "ARG=--connect-timeout" || line == "ARG=--max-time") && i+1 < len(lines) {
				out = append(out, line, lines[i+1])
			}
		}
		return strings.Join(out, " ")
	}
	dir := reachCurl(t, "exit 7")
	warmCurl(t, dir)
	stubConnect(t, nil)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47999")
	ProbeListing("http://127.0.0.1:9", "sk-reach-260")
	doctor, _ := os.ReadFile(filepath.Join(dir, "request"))
	os.Remove(filepath.Join(dir, "request"))
	ReachListing("http://127.0.0.1:9", "sk-reach-260", "", []string{"HTTPS_PROXY"}, nil)
	reach, _ := os.ReadFile(filepath.Join(dir, "request"))
	if bounds(string(reach)) != bounds(string(doctor)) || bounds(string(reach)) == "" {
		t.Fatalf("reach bounds %q, doctor's %q", bounds(string(reach)), bounds(string(doctor)))
	}
	if strings.Contains(strings.Join(argLines(string(reach)), "\n"), "sk-reach-260") || !strings.Contains(string(reach), "sk-reach-260") {
		t.Fatalf("the key must travel on stdin only:\n%s", reach)
	}
	if !strings.Contains(string(reach), "PROXY=<unset>") {
		t.Fatalf("the stripped proxy reached curl:\n%s", reach)
	}
}

func argLines(request string) []string {
	var out []string
	for _, line := range strings.Split(request, "\n") {
		if strings.HasPrefix(line, "ARG=") {
			out = append(out, line)
		}
	}
	return out
}

// doctor's and models' requests name the cause the same way; an answered or
// refused-status request names none.
func TestProbeAndModelsAnswersNameTheCause(t *testing.T) {
	noProxy(t)
	stubConnect(t, nil)
	fakeCurl(t, "", 7, "curl: (7) Failed to connect to 127.0.0.1 port 9: Connection refused")
	if _, code, why := ProbeListingWhy("http://127.0.0.1:9", "k"); code != "000" || why != "connection refused: 127.0.0.1 port 9" {
		t.Fatalf("ProbeListingWhy = %q, %q", code, why)
	}
	if _, status, why, ok := ModelsAnswerWhy("http://127.0.0.1:9", "k"); ok || status != 0 || why != "connection refused: 127.0.0.1 port 9" {
		t.Fatalf("ModelsAnswerWhy = %d, %q, %v", status, why, ok)
	}
	fakeCurl(t, "", 22, "curl: (22) The requested URL returned error: 401")
	if _, status, why, _ := ModelsAnswerWhy("http://127.0.0.1:9", "k"); status != 401 || why != "" {
		t.Fatalf("a refused status is an answer: %d, %q", status, why)
	}
	fakeCurl(t, catalogue, 0)
	if _, _, why, ok := ModelsAnswerWhy("http://127.0.0.1:9", "k"); !ok || why != "" {
		t.Fatalf("a served listing names no cause: %q, %v", why, ok)
	}
}

// GH-260: the probe admits a session, so it takes the session's route: the
// profile's explicit CCMORPH_UPSTREAM_PROXY when it names one (on curl's stdin,
// since it may carry a password), even when an inherited NO_PROXY exemption
// lists the gateway; a loopback gateway always dials direct; empty or unusable,
// the environment's own resolution stands, NO_PROXY exemptions included.
func TestReachListingTakesTheProfilesProxyRoute(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	for _, c := range []struct {
		name, base, via, noProxy, want, absent string
	}{
		{"the profile's proxy", "http://10.0.0.5:8080", "http://bridge:s3cr3t@127.0.0.1:3128", "",
			"proxy = \"http://bridge:s3cr3t@127.0.0.1:3128\"\nnoproxy = \"\"", `noproxy = "*"`},
		{"the profile's proxy overrides a NO_PROXY host", "http://10.0.0.5:8080", "http://127.0.0.1:3128", "10.0.0.5",
			"proxy = \"http://127.0.0.1:3128\"\nnoproxy = \"\"", `noproxy = "*"`},
		{"the profile's proxy overrides a NO_PROXY CIDR", "http://10.0.0.5:8080", "http://127.0.0.1:3128", "10.0.0.0/8",
			"proxy = \"http://127.0.0.1:3128\"\nnoproxy = \"\"", `noproxy = "*"`},
		{"a gateway NO_PROXY exempts without a knob", "http://10.0.0.5:8080", "", "10.0.0.5",
			`noproxy = "*"`, "\nproxy = "},
		{"a loopback gateway", "http://127.0.0.1:9", "http://127.0.0.1:3128", "",
			`noproxy = "*"`, "\nproxy = "},
		{"no knob", "http://10.0.0.5:8080", "", "", "", "proxy"},
		{"an unusable knob", "http://10.0.0.5:8080", "not a url", "", "", "proxy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("NO_PROXY", c.noProxy)
			dir := reachCurl(t, "exit 0")
			warmCurl(t, dir)
			ReachListing(c.base, "k", c.via, nil, nil)
			request, _ := os.ReadFile(filepath.Join(dir, "request"))
			if c.want != "" && !strings.Contains(string(request), c.want+"\n") {
				t.Fatalf("want %q on curl's stdin:\n%s", c.want, request)
			}
			if strings.Contains(string(request), c.absent) {
				t.Fatalf("%q must not be asked for:\n%s", c.absent, request)
			}
			if strings.Contains(strings.Join(argLines(string(request)), "\n"), "3128") {
				t.Fatalf("the proxy must not reach curl's argv:\n%s", request)
			}
		})
	}
	// Through the profile's proxy, a direct connect would test a door curl never used.
	asked := stubConnect(t, fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED))
	warmCurl(t, reachCurl(t, `printf '%s\n' "curl: (7) Failed to connect to 127.0.0.1 port 3128 after 0 ms: Couldn't connect to server" >&2; exit 7`))
	r := ReachListing("http://10.0.0.5:8080", "k", "http://127.0.0.1:3128", nil, nil)
	if len(*asked) != 0 || !strings.HasPrefix(r.Why, "no answer from 10.0.0.5 port 8080") {
		t.Fatalf("through the profile's proxy: connects %v, verdict %+v", *asked, r)
	}
}

// GH-260 (gate finding): every curl exit that means a TLS connection could not
// be made or trusted is "secure connection failed" with the host and port, an
// older curl's 51 for a certificate name mismatch among them, and none of them
// blames a network. 80 (a TLS shutdown that failed) comes after an answer and
// is left to the caller.
func TestWhyUnreachableNamesEveryTLSFailureAsSecure(t *testing.T) {
	for _, exit := range []int{35, 51, 53, 54, 58, 59, 60, 66, 77, 82, 83, 90, 91, 98} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			got := WhyUnreachable("https://gw.example", exit, fmt.Sprintf("curl: (%d) SSL: no alternative certificate subject name matches target hostname", exit), 0)
			if got != "secure connection failed: gw.example port 443" {
				t.Fatalf("exit %d: WhyUnreachable = %q", exit, got)
			}
		})
	}
	if got := WhyUnreachable("https://gw.example", 80, "curl: (80) Failed to shut down the SSL connection", 0); got != "" {
		t.Fatalf("exit 80 comes after an answer: WhyUnreachable = %q, want \"\"", got)
	}
}

// GH-260 (gate finding): whether curl went through a proxy is read from the
// door its complaint names, never guessed from proxy variables. NO_PROXY, an
// upper-case HTTP_PROXY curl ignores for http://, or a proxy for the other
// scheme leaves curl knocking on the gateway's own door: a refused port is then
// "connection refused". curl dials a proxy even for a loopback gateway, and a
// proxy's door says nothing about the gateway: an older curl's "Connection
// refused" or "No route to host" from the proxy is not the gateway's, and no
// direct connect is made.
func TestWhyUnreachableReadsWhichDoorCurlKnockedOn(t *testing.T) {
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	curl8 := func(host, port string) string {
		return "curl: (7) Failed to connect to " + host + " port " + port + " after 0 ms: Couldn't connect to server"
	}
	for _, c := range []struct {
		name, endpoint, complaint string
		env                       []string // NAME=value pairs
		wantAsked, want           string
	}{
		{"NO_PROXY exempts the gateway", "https://127.0.0.1:9", curl8("127.0.0.1", "9"),
			[]string{"HTTPS_PROXY=http://127.0.0.1:3128", "NO_PROXY=127.0.0.1"},
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"no_proxy in lower case", "https://127.0.0.1:9", curl8("127.0.0.1", "9"),
			[]string{"https_proxy=http://127.0.0.1:3128", "no_proxy=127.0.0.1"},
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"an upper-case HTTP_PROXY curl ignores for http://", "http://127.0.0.1:9", curl8("127.0.0.1", "9"),
			[]string{"HTTP_PROXY=http://127.0.0.1:3128"},
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"a proxy for the other scheme", "https://127.0.0.1:9", curl8("127.0.0.1", "9"),
			[]string{"http_proxy=http://127.0.0.1:3128"},
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"a host curl spells as typed", "http://GW.example:9", curl8("GW.example", "9"), nil,
			"gw.example:9", "connection refused: gw.example port 9"},
		{"an IPv6 gateway", "http://[::1]:9", curl8("::1", "9"), nil,
			"::1:9", "connection refused: ::1 port 9"},
		{"a proxy on the gateway's own host", "http://127.0.0.1:9", curl8("127.0.0.1", "3128"),
			[]string{"http_proxy=http://127.0.0.1:3128"},
			"", "no answer from 127.0.0.1 port 9" + advice},
		{"a loopback gateway curl still proxies", "http://localhost:9", curl8("127.0.0.1", "3128"),
			[]string{"http_proxy=http://127.0.0.1:3128"},
			"", "no answer from localhost port 9" + advice},
		{"an older curl's refused proxy", "https://gw.example",
			"curl: (7) Failed to connect to proxy.corp port 3128: Connection refused",
			[]string{"HTTPS_PROXY=http://proxy.corp:3128"},
			"", "no answer from gw.example port 443" + advice},
		{"an older curl's proxy with no route", "https://gw.example",
			"curl: (7) Failed to connect to proxy.corp port 3128: No route to host",
			[]string{"HTTPS_PROXY=http://proxy.corp:3128"},
			"", "no answer from gw.example port 443" + advice},
		{"curl 8's words naming no door", "http://127.0.0.1:9", "curl: (7) Couldn't connect to server", nil,
			"", "no answer from 127.0.0.1 port 9" + advice},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
				t.Setenv(k, "")
			}
			for _, kv := range c.env {
				k, v, _ := strings.Cut(kv, "=")
				t.Setenv(k, v)
			}
			asked := stubConnect(t, fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED))
			got := WhyUnreachable(c.endpoint, 7, c.complaint, 0)
			if strings.Join(*asked, ",") != c.wantAsked || got != c.want {
				t.Fatalf("connects %v, sentence %q\nwant connects [%s], sentence %q", *asked, got, c.wantAsked, c.want)
			}
		})
	}
}

// GH-260: curl has worded one connect failure four ways, and each is read. The
// words are curl's own source: "Couldn't connect to server" up to 8.8, "Could
// not" from 8.9; the gateway named even through a proxy, "via NAME", in 8.16 to
// 8.20; "H:P" and "over proxy NAME" from 8.21. A refused port is "connection
// refused" in all of them, and a proxy's door is never called the gateway's.
func TestWhyUnreachableReadsEveryCurlWording(t *testing.T) {
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	refusedErr := fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED)
	for _, c := range []struct {
		name, endpoint, complaint string
		dial                      error
		wantAsked, want           string
	}{
		{"8.8 refused", "http://127.0.0.1:9", "Failed to connect to 127.0.0.1 port 9 after 0 ms: Couldn't connect to server", refusedErr,
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"8.9 to 8.20 refused", "http://127.0.0.1:9", "Failed to connect to 127.0.0.1 port 9 after 0 ms: Could not connect to server", refusedErr,
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"8.21 refused", "http://127.0.0.1:9", "Failed to connect to 127.0.0.1:9 after 0 ms: Could not connect to server", refusedErr,
			"127.0.0.1:9", "connection refused: 127.0.0.1 port 9"},
		{"8.21 refused, a host name in another case", "http://GW.example", "Failed to connect to GW.example:80 after 0 ms: Could not connect to server", refusedErr,
			"gw.example:80", "connection refused: gw.example port 80"},
		{"8.21 refused, IPv6", "http://[::1]:9", "Failed to connect to ::1:9 after 0 ms: Could not connect to server", refusedErr,
			"::1:9", "connection refused: ::1 port 9"},
		{"8.21 refused, IPv6 in brackets", "http://[::1]:9", "Failed to connect to [::1]:9 after 0 ms: Could not connect to server", refusedErr,
			"::1:9", "connection refused: ::1 port 9"},
		{"8.9 no route", "http://10.0.0.5", "Failed to connect to 10.0.0.5 port 80 after 3 ms: Could not connect to server",
			fmt.Errorf("dial tcp: %w", syscall.EHOSTUNREACH),
			"10.0.0.5:80", "no answer from 10.0.0.5 port 80: there is no network route to it" + advice},
		{"8.21 no route", "http://10.0.0.5", "Failed to connect to 10.0.0.5:80 after 3 ms: Could not connect to server",
			fmt.Errorf("dial tcp: %w", syscall.ENETUNREACH),
			"10.0.0.5:80", "no answer from 10.0.0.5 port 80: there is no network route to it" + advice},
		{"8.9 to 8.15 proxy refused", "https://gw.example", "Failed to connect to proxy.corp port 3128 after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from gw.example port 443" + advice},
		{"8.16 to 8.20 proxy refused", "https://gw.example", "Failed to connect to gw.example port 443 via proxy.corp after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from gw.example port 443" + advice},
		{"8.21 proxy refused", "https://gw.example", "Failed to connect to gw.example:443 over proxy proxy.corp after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from gw.example port 443" + advice},
		{"8.21 proxy refused on the gateway's own host and port", "http://127.0.0.1:9", "Failed to connect to 127.0.0.1:9 over proxy 127.0.0.1 after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from 127.0.0.1 port 9" + advice},
		{"8.21 another peer", "https://gw.example", "Failed to connect to gw.example:443 via 10.0.0.9:8443 after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from gw.example port 443" + advice},
		{"8.21 another port", "https://gw.example", "Failed to connect to gw.example:8443 after 0 ms: Could not connect to server", refusedErr,
			"", "no answer from gw.example port 443" + advice},
	} {
		t.Run(c.name, func(t *testing.T) {
			noProxy(t)
			asked := stubConnect(t, c.dial)
			got := WhyUnreachable(c.endpoint, 7, "curl: (7) "+c.complaint, 0)
			if strings.Join(*asked, ",") != c.wantAsked || got != c.want {
				t.Fatalf("connects %v, sentence %q\nwant connects [%s], sentence %q", *asked, got, c.wantAsked, c.want)
			}
		})
	}
}

// GH-260 (gate finding): CCMORPH_REACH_PROGRESS and CCMORPH_REACH_BOUND can
// shorten the probe's patience for a test, never stretch it past the 1 s
// progress line and doctor's 5 s, and the progress line never advertises more.
func TestReachBoundsOnlyShorten(t *testing.T) {
	for _, c := range []struct {
		progress, bound string
		wantProgress    time.Duration
		wantBound       time.Duration
		wantSeconds     int
	}{
		{"", "", time.Second, 5 * time.Second, 5},
		{"2.1", "5.1", time.Second, 5 * time.Second, 5},
		{"60", "3600", time.Second, 5 * time.Second, 5},
		{"0.2", "0.8", 200 * time.Millisecond, 800 * time.Millisecond, 1},
		{"0.5", "2.5", 500 * time.Millisecond, 2500 * time.Millisecond, 3},
		{"soon", "-1", time.Second, 5 * time.Second, 5},
		{"0", "0", time.Second, 5 * time.Second, 5},
	} {
		t.Run(c.progress+"/"+c.bound, func(t *testing.T) {
			t.Setenv("CCMORPH_REACH_PROGRESS", c.progress)
			t.Setenv("CCMORPH_REACH_BOUND", c.bound)
			if reachProgressAfter() != c.wantProgress || reachBound() != c.wantBound || ReachBoundSeconds() != c.wantSeconds {
				t.Fatalf("got %v / %v / %ds, want %v / %v / %ds", reachProgressAfter(), reachBound(), ReachBoundSeconds(),
					c.wantProgress, c.wantBound, c.wantSeconds)
			}
		})
	}
}

// GH-260 (gate finding): with the knobs asking for more than the contract and
// a curl that ignores its own --max-time, the progress line still comes after
// the product's one second and within two, and the probe has returned,
// curl stopped and reaped, within doctor's five counted from the call. Start
// and the reap are the scheduler's, so the wall-clock promise the test holds
// is the bound plus curl's one-second WaitDelay (6 s), and the verdict may
// claim no more than that (#891).
func TestReachListingReturnsWithinDoctorsBoundWhenCurlIgnoresItsOwn(t *testing.T) {
	reachCurl(t, "exec sleep 30")
	t.Setenv("CCMORPH_REACH_PROGRESS", "2.1")
	t.Setenv("CCMORPH_REACH_BOUND", "5.1")
	start := time.Now()
	var progressAt time.Duration
	said := 0
	r := ReachListing("http://10.255.255.1:8080", "k", "", nil, func() { said++; progressAt = time.Since(start) })
	took := time.Since(start)
	// Progress is a Go timer set right after Start and capped at one second (TestReachBoundsOnlyShorten); the extra second covers Start's fork/exec, not the stub's script. Main's 0.9-2 s window held at load 135-248 (#891).
	if said != 1 || progressAt < 900*time.Millisecond || progressAt > 2*time.Second {
		t.Fatalf("progress ran %d time(s), at %v of %v; want once, between 0.9 s and 2 s", said, progressAt, took)
	}
	if took > 5*time.Second+reachWaitDelay {
		t.Fatalf("gave up after %v, past doctor's 5 s bound plus curl's %v wait delay", took, reachWaitDelay)
	}
	if !r.Waited || !strings.HasPrefix(r.Why, "no answer from 10.255.255.1 port 8080 after ") ||
		(!strings.Contains(r.Why, "after 5 seconds") && !strings.Contains(r.Why, "after 6 seconds")) {
		t.Fatalf("verdict %+v, want a waited no-answer claiming no more than 5 s plus the %v wait delay", r, reachWaitDelay)
	}
}

// A shortened bound is kept the same way: the probe returns within it and its
// WaitDelay. The bound counts from the call, so curl's start and reap are the
// scheduler's: 2.5 s keeps the stop at 2.375 s and allows one more second for
// the reap, still well inside the 5 s default it shortened (#891).
func TestReachListingReturnsBeforeAShortenedBound(t *testing.T) {
	reachCurl(t, "exec sleep 30")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "2.5")
	start := time.Now()
	r := ReachListing("http://10.255.255.1:8080", "k", "", nil, nil)
	if took, limit := time.Since(start), 2500*time.Millisecond+reachWaitDelay; took > limit || !r.Waited {
		t.Fatalf("returned after %v with %+v, want a waited verdict within the 2.5 s bound plus the %v wait delay", took, r, reachWaitDelay)
	}
}

// GH-260 (gate finding): with real curl, which holds a short body back until
// the transfer ends, a gateway that has sent its status line is answering:
// headers alone, or headers and the start of the listing, then nothing until
// the probe stops curl, is not "no answer" and carries no private-network
// advice. A gateway that accepts the connection and sends nothing is silence.
// The stop is doctor's full 4.75 s, not 760 ms: real curl's own start is the
// scheduler's, and a start measured near 0.8 s at load 274 left the old stop
// before the request existed, counting a healthy answer as silence (#891).
func TestReachListingWithRealCurlCountsAnyResponseAsAnAnswer(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl on PATH")
	}
	noProxy(t)
	t.Setenv("NO_PROXY", "*")
	t.Setenv("CURL_HOME", t.TempDir()) // no operator .curlrc
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "5")
	for _, c := range []struct {
		name, body string
		headers    bool
		answered   bool
	}{
		{"the status line and headers, then nothing", "", true, true},
		{"the start of the listing, then nothing", `{"data":[`, true, true},
		{"a connection that never answers", "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.headers {
					w.Header().Set("Content-Length", "11")
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, c.body)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done() // held until the probe stops curl
			}))
			defer srv.Close()
			r := ReachListing(srv.URL, "k", "", nil, nil)
			if c.answered && r != (Reach{}) {
				t.Fatalf("got %+v, want nothing to say about a gateway that answered", r)
			}
			if !c.answered && (!r.Waited || !strings.HasPrefix(r.Why, "no answer from 127.0.0.1 port ")) {
				t.Fatalf("got %+v, want a waited no-answer", r)
			}
		})
	}
}

// A listing still arriving when the probe stops curl is a slow answer, not
// silence: the launch goes on and the listing's own wait judges it. What is
// under test is what the probe reads from a curl it stopped, not when it stops
// it (the bound tests above own that), so the stop is the stub's readiness, not
// a clock: the stub writes its answer as its first action, then marks the file
// with a shell builtin, and only then does the test's reachStop fire. A cold
// exec, a slow helper or a start the scheduler delays for seconds can no longer
// land the stop before the byte (#875, #891).
func TestReachListingCountsAListingCutShortAsAnAnswer(t *testing.T) {
	answered := filepath.Join(t.TempDir(), "answered")
	t.Setenv("REACH_ANSWERED", answered)
	reachCurlScript(t, `printf '{"data":['; : > "$REACH_ANSWERED"; exec sleep 30`)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	stops := 0
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		stops++
		fire, quit := make(chan time.Time, 1), make(chan struct{})
		go func() {
			// 20 s only ends a stub that never runs; a passing run waits for the mark.
			for giveUp := time.After(20 * time.Second); ; {
				if _, err := os.Stat(answered); err == nil {
					fire <- time.Now()
					return
				}
				select {
				case <-quit:
					return
				case <-giveUp:
					fire <- time.Now()
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		return fire, func() bool { close(quit); return true }
	}
	r := ReachListing("http://10.255.255.1:8080", "k", "", nil, nil)
	if _, err := os.Stat(answered); err != nil || stops != 1 {
		t.Fatalf("the stub never marked its answer (%v) or the probe asked for %d stops, want one: verdict %+v", err, stops, r)
	}
	if r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say about a gateway that was answering", r)
	}
}

// GH-947: a probe the scheduler holds across its stop must read the exit the
// child has already given, not kill nothing and call it silence. On a loaded
// machine the stop fires while the probe process was not running, the child has
// long since exited with its answer, and the old verdict turned a healthy route
// into the gateway-down class (75). The stub here exits 1 -- a failure the probe
// steps aside for -- only after the test sends an explicit token through the
// FIFO, and a grandchild holds the probe's pipes open so cmd.Wait cannot deliver
// that exit before the stop: the select sees the stop first, exactly as a
// descheduled probe does. The exit it then reads must not become "no answer".
func TestReachListingKeepsAnAnswerThatArrivedBeforeTheStop(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "exit")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// Opening the read end blocks until the test opens the write end, and the
	// stub exits only after reading the token through it; the shell then forks
	// a holder of the probe's stdout and stderr and exits, closing its own read
	// end. sleep outlives the one-second WaitDelay so the exit the probe
	// eventually reads is ErrWaitDelay, never before the stop.
	reachCurlScript(t, `
		exec 3<"$REACH_EXIT_FIFO"
		IFS= read -r token <&3
		( exec 3<&-; exec sleep 2 ) &
		exit 1
	`)
	t.Setenv("REACH_EXIT_FIFO", fifo)
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	const giveUp = 20 * time.Second
	// A write end opened without blocking fails with ENXIO exactly while no
	// reader holds the FIFO: the stub's own read end tells whether it is gone.
	reader := func() bool {
		f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			if !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("open %s: %v", fifo, err)
			}
			return false
		}
		f.Close()
		return true
	}
	waitFor := func(want bool, doing string) {
		t.Helper()
		for deadline := time.Now().Add(giveUp); ; {
			if reader() == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the stub never %s", doing)
			}
			time.Sleep(time.Millisecond)
		}
	}
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		// The first write end that opens is kept: opening it is what lets the
		// stub's read end complete, and only the token written through it lets
		// the stub exit. A probe that opened and closed a writer would release
		// the stub before the token, and a slow stop would then find no reader
		// (the #947 review's flake).
		var writer *os.File
		for deadline := time.Now().Add(giveUp); ; {
			f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				writer = f
				break
			}
			if !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("open %s: %v", fifo, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("the stub never opened its read end")
			}
			time.Sleep(time.Millisecond)
		}
		if _, err := writer.Write([]byte("go\n")); err != nil {
			t.Fatalf("write %s: %v", fifo, err)
		}
		writer.Close()
		waitFor(false, "exited")
		fire := make(chan time.Time, 1)
		fire <- time.Now()
		return fire, func() bool { return true }
	}
	if r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil); r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say about a command that answered before the stop", r)
	}
}

// GH-1010: a stop that kills curl while a copier still holds bytes curl wrote
// leaves the sinks without them. The probe read those empty sinks as silence
// and named a healthy gateway dead — the false refusal. The reap grace must
// treat evidence a copier could not deliver as incomplete and withhold the
// verdict, as the starved-start leg does. The stalled sink holds every write
// until past the reap grace and then reports it written without forwarding it,
// the way os/exec discards unread pipe bytes when the reap closes its pipes;
// a surviving child also holds the pipes open, so the copier cannot finish on
// EOF while the grace runs. REVIEW.md kind 24: a diagnostics path degrades
// instead of dying on evidence it may not have.
func TestReachListingWithholdsAVerdictForBytesTheReapNeverDelivered(t *testing.T) {
	for _, c := range []struct {
		name string
		body string
	}{
		{"an answer the sink never saw", `printf 'HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n'`},
		{"a refusal complaint the sink never saw", `printf '%s\n' 'curl: (7) Failed to connect to 127.0.0.1 port 9: Connection refused' >&2`},
	} {
		t.Run(c.name, func(t *testing.T) {
			answered := filepath.Join(t.TempDir(), "answered")
			holder := filepath.Join(t.TempDir(), "holder")
			t.Setenv("REACH_ANSWERED", answered)
			t.Setenv("REACH_HOLDER", holder)
			reachCurlScript(t, c.body+`
				: > "$REACH_ANSWERED"
				( exec sleep 5 ) &
				echo $! > "$REACH_HOLDER"
				exec sleep 30
			`)
			t.Setenv("CCMORPH_REACH_PROGRESS", "")
			t.Setenv("CCMORPH_REACH_BOUND", "")
			release := make(chan struct{})
			var once sync.Once
			letGo := func() { once.Do(func() { close(release) }) }
			t.Cleanup(func() {
				letGo()
				killHolder(holder)
			})
			savedStart, savedStop := reachStart, reachStop
			t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
			reachStart = func(cmd *exec.Cmd) error {
				cmd.Stdout = &stalledSink{release: release}
				cmd.Stderr = &stalledSink{release: release}
				return savedStart(cmd)
			}
			reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
				fire, quit := make(chan time.Time, 1), make(chan struct{})
				go func() {
					for giveUp := time.After(20 * time.Second); ; {
						if _, err := os.Stat(answered); err == nil {
							fire <- time.Now()
							// The unfixed probe's Wait blocks in the stalled
							// copier until it lets go; free it past the reap
							// grace so that probe reaches its verdict and shows
							// the false refusal.
							timer := time.NewTimer(reachWaitDelay + 300*time.Millisecond)
							defer timer.Stop()
							select {
							case <-timer.C:
								letGo()
							case <-quit:
							}
							return
						}
						select {
						case <-quit:
							return
						case <-giveUp:
							fire <- time.Now()
							return
						case <-time.After(5 * time.Millisecond):
						}
					}
				}()
				return fire, func() bool { close(quit); return true }
			}
			r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil)
			if r != (Reach{}) {
				t.Fatalf("got %+v, want no verdict: the reaped pipe may have dropped bytes the probe never got", r)
			}
		})
	}
}

// stalledSink is a copier's destination that holds every write until release
// closes and then reports the bytes written without forwarding them: what a
// pipe closed under the reap does to bytes curl wrote that the sink never saw.
type stalledSink struct {
	release <-chan struct{}
}

func (s *stalledSink) Write(p []byte) (int, error) {
	<-s.release
	return len(p), nil
}

// killHolder ends the stub's surviving child once a test is done with it, so
// the probe's Wait goroutine and the child do not outlive the test.
func killHolder(holder string) {
	b, err := os.ReadFile(holder)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// hammerSink writes one byte into w until the test ends: a copier still
// writing when the verdict takes its snapshot (REVIEW.md kind 24: a
// diagnostics path degrades, never dies).
func hammerSink(t *testing.T, w io.Writer) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				w.Write([]byte("x"))
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// TestReachSinksOrderCopierWritesWithVerdictReads pins the sinks' locks: a
// copier still writing when the verdict reads its sink must not race the read
// or panic the complaint builder (REVIEW.md kind 24). Run under -race: without
// the mutexes the copier's Write and the verdict's read share no ordering.
func TestReachSinksOrderCopierWritesWithVerdictReads(t *testing.T) {
	t.Run("the complaint the verdict reads", func(t *testing.T) {
		warmCurl(t, reachCurl(t, `printf '%s\n' 'curl: (6) Could not resolve host: 127.0.0.1' >&2; exit 6`))
		holdReachTimers(t)
		saved := reachStart
		t.Cleanup(func() { reachStart = saved })
		reachStart = func(cmd *exec.Cmd) error {
			hammerSink(t, cmd.Stderr)
			return saved(cmd)
		}
		r := ReachListing("http://127.0.0.1:9", "k", "", nil, nil)
		if r.Why != "name not found: 127.0.0.1 port 9" {
			t.Fatalf("got %+v, want the verdict with the complaint's own words in hand", r)
		}
	})
	t.Run("the status a grace withhold reads", func(t *testing.T) {
		noProxy(t)
		answered := filepath.Join(t.TempDir(), "answered")
		holder := filepath.Join(t.TempDir(), "holder")
		t.Setenv("REACH_ANSWERED", answered)
		t.Setenv("REACH_HOLDER", holder)
		reachCurlScript(t, `printf 'HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n'`+
			`; : > "$REACH_ANSWERED"; ( exec sleep 5 ) & echo $! > "$REACH_HOLDER"; exec sleep 30`)
		t.Cleanup(func() { killHolder(holder) })
		t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
		t.Setenv("CCMORPH_REACH_BOUND", "1")
		stopWhenAnswered(t, answered)
		saved := reachStart
		t.Cleanup(func() { reachStart = saved })
		reachStart = func(cmd *exec.Cmd) error {
			sink := cmd.Stdout
			start, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				select {
				case <-start:
					for {
						select {
						case <-stop:
							return
						default:
							sink.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
							time.Sleep(100 * time.Microsecond)
						}
					}
				case <-stop:
				}
			}()
			t.Cleanup(func() { close(stop); <-done })
			var once sync.Once
			var tail []byte
			cmd.Stdout = writerFunc(func(p []byte) (int, error) {
				n, err := sink.Write(p)
				tail = append(tail, p...)
				if len(tail) > 4 {
					tail = tail[len(tail)-4:]
				}
				if string(tail) == "\r\n\r\n" {
					once.Do(func() { close(start) })
				}
				return n, err
			})
			return saved(cmd)
		}
		v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil)
		if v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the 200 in hand across the reap grace", v)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A strict probe whose completed status block already reached the sink keeps
// that status when the reap grace runs out over pipes a surviving child still
// holds: incomplete I/O withholds an adverse verdict, never an answer already
// in hand.
func TestReachGatewayStatusKeepsAStatusTheReapGraceCouldNotUnseat(t *testing.T) {
	noProxy(t)
	answered := filepath.Join(t.TempDir(), "answered")
	holder := filepath.Join(t.TempDir(), "holder")
	t.Setenv("REACH_ANSWERED", answered)
	t.Setenv("REACH_HOLDER", holder)
	reachCurlScript(t, `printf 'HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n'`+
		`; : > "$REACH_ANSWERED"; ( exec sleep 5 ) & echo $! > "$REACH_HOLDER"; exec sleep 30`)
	t.Cleanup(func() { killHolder(holder) })
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "1")
	stopWhenAnswered(t, answered)
	v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil)
	if v != (GatewayVerdict{Code: 200}) {
		t.Fatalf("verdict %+v, want the 200 whose headers arrived before the reap cut the pipe", v)
	}
}

// A hop ends a live session on this verdict, so the strict question
// reads only what the endpoint itself sent — the status line of a header block
// the gateway finished. The body is discarded, so a transfer that stalls after
// the headers keeps the status the endpoint already gave: here the stub writes
// its headers, marks the file that is the test's stop, and then hangs, and the
// status must survive being cut short.
func TestReachGatewayStatusKeepsTheFinalStatusOfAStoppedTransfer(t *testing.T) {
	noProxy(t)
	answered := filepath.Join(t.TempDir(), "answered")
	t.Setenv("REACH_ANSWERED", answered)
	reachCurlScript(t, `printf 'HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n'`+
		`; : > "$REACH_ANSWERED"; exec sleep 30`)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	stopWhenAnswered(t, answered)
	v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil)
	if v != (GatewayVerdict{Code: 200}) {
		t.Fatalf("verdict %+v, want the 200 whose headers arrived before the stop", v)
	}
}

// stopWhenAnswered makes the probe's stop a readiness mark, not a clock: the
// stub above answers as its first action, and the stop fires the moment that
// mark exists, so a cold exec or a starved start cannot land the kill first.
// The 20 s give-up only ends a stub that never runs.
func stopWhenAnswered(t *testing.T, answered string) {
	t.Helper()
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		fire, quit := make(chan time.Time, 1), make(chan struct{})
		go func() {
			for giveUp := time.After(20 * time.Second); ; {
				if _, err := os.Stat(answered); err == nil {
					fire <- time.Now()
					return
				}
				select {
				case <-quit:
					return
				case <-giveUp:
					fire <- time.Now()
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		return fire, func() bool { close(quit); return true }
	}
}

// The statuses a strict verdict reads: a block the gateway completed is its own
// word, whatever curl then did. A 404 answers the reachability question without
// saying anything about which models the route serves, and a proxy's 407 is the
// credential verdict a hop must not switch past.
func TestReachGatewayStatusReadsTheFinalStatusOfACompletedBlock(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	for _, c := range []struct{ name, status, body string }{
		{"a plain answer", "200", `printf 'HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n{"data":[]}'`},
		{"a rejected key", "401", `printf 'HTTP/1.1 401 Unauthorized\r\n\r\n'; exit 22`},
		{"a forbidden key", "403", `printf 'HTTP/1.1 403 Forbidden\r\n\r\n'; exit 22`},
		{"no such path", "404", `printf 'HTTP/1.1 404 Not Found\r\n\r\n'; exit 22`},
		{"a proxy that wants auth", "407", `printf 'HTTP/1.1 407 Proxy Authentication Required\r\n\r\n'; exit 22`},
		{"an informational block, then the answer", "200",
			`printf 'HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\n\r\n'`},
		{"an older curl's bare-LF block", "200", `printf 'HTTP/1.0 200 OK\n\n'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := reachCurlScript(t, c.body)
			warmCurl(t, dir)
			want, _ := strconv.Atoi(c.status)
			if v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil); v != (GatewayVerdict{Code: want}) {
				t.Fatalf("verdict %+v, want status %s and nothing else", v, c.status)
			}
		})
	}
}

func TestReachGatewayStatusRequiresATunnelThroughAForwardProxy(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	for _, status := range []int{http.StatusForbidden, http.StatusProxyAuthRequired, http.StatusBadGateway, http.StatusGatewayTimeout} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			noProxy(t)
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			t.Setenv("HOME", t.TempDir())
			method := make(chan string, 1)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method <- r.Method
				w.WriteHeader(status)
			}))
			defer proxy.Close()

			for _, profileProxy := range []bool{true, false} {
				via := proxy.URL
				if !profileProxy {
					t.Setenv("http_proxy", proxy.URL)
					via = ""
				}
				v := ReachGatewayStatus("http://gateway.invalid", "k", via, nil, nil)
				select {
				case got := <-method:
					if got != http.MethodConnect || v.Code != 0 {
						t.Errorf("proxy got %s; verdict %+v; want CONNECT and no destination status", got, v)
					}
				default:
					t.Fatal("curl never contacted the proxy")
				}
			}
		})
	}
}

func TestReachGatewayStatusReadsAResponseInsideTheTunnel(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	noProxy(t)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HOME", t.TempDir())
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, pipe, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(pipe, "HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := pipe.Flush(); err != nil {
			t.Error(err)
			return
		}
		req, err := http.ReadRequest(pipe.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		defer req.Body.Close()
		if req.URL.Path != "/v1/models" {
			t.Errorf("tunneled request path = %q, want /v1/models", req.URL.Path)
		}
		fmt.Fprint(pipe, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
		if err := pipe.Flush(); err != nil {
			t.Error(err)
		}
	}))
	defer proxy.Close()
	if v := ReachGatewayStatus("http://gateway.invalid", "k", proxy.URL, nil, nil); v.Code != 404 {
		t.Fatalf("verdict %+v, want the tunneled response, not CONNECT's 200", v)
	}
	// An inherited NO_PROXY exemption for the upstream must not make real curl
	// bypass the profile's explicit proxy: noproxy = "" in the config clears it.
	t.Setenv("NO_PROXY", "gateway.invalid")
	if v := ReachGatewayStatus("http://gateway.invalid", "k", proxy.URL, nil, nil); v.Code != 404 {
		t.Fatalf("with NO_PROXY listing the upstream: verdict %+v, want the tunneled response", v)
	}
}

func TestReachGatewayStatusStreamsLargeHeaderBlocks(t *testing.T) {
	noProxy(t)
	for _, complete := range []bool{true, false} {
		t.Run(strconv.FormatBool(complete), func(t *testing.T) {
			body := `printf 'HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\n'` + "\n" +
				`awk 'BEGIN {for (i=0; i<90; i++) printf "X-Padding: %1000s\r\n", "x"}'`
			want := 0
			if complete {
				body += "\nprintf '\\r\\n'"
				want = 200
			}
			dir := reachCurlScript(t, body)
			warmCurl(t, dir)
			if v := ReachGatewayStatus("http://gateway.invalid", "k", "", nil, nil); v.Code != want {
				t.Fatalf("large header block (complete=%v): verdict %+v, want status %d", complete, v, want)
			}
		})
	}
}

// Everything else is unconfirmed, not answered: curl leaving 0 on nothing, a
// status it complained about with no block in hand, bytes that are no header
// block, a status line still in transit, an informational reply with no final
// one, and a probe that never started. A launch may go on beside each of these;
// a hop must not end a session onto one of them.
func TestReachGatewayStatusCallsAnythingElseUnconfirmed(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	for _, c := range []struct{ name, body string }{
		{"nothing at all", `exit 0`},
		{"bytes that are no header block", `printf 'gone wrong'; exit 0`},
		{"a status line still in transit", `printf 'HTTP/1.1 200 OK'; exit 0`},
		{"only an informational reply", `printf 'HTTP/1.1 100 Continue\r\n\r\n'; exit 0`},
		{"an error status curl failed with no block",
			`printf '%s\n' 'curl: (22) The requested URL returned error: 404' >&2; exit 22`},
		{"a body with no headers", `printf '{"data":[]}'; exit 0`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := reachCurlScript(t, c.body)
			warmCurl(t, dir)
			if v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil); v != (GatewayVerdict{}) {
				t.Fatalf("verdict %+v, want an unconfirmed route: no status, no cause", v)
			}
		})
	}
}

// A probe the scheduler never started says nothing about the route: the strict
// verdict leaves it unconfirmed rather than naming the gateway dead, and the
// plain launch's question keeps going on beside it.
func TestReachGatewayStatusLeavesAProbeThatNeverStartedUnconfirmed(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	reachCurlScript(t, `printf 'HTTP/1.1 200 OK\r\n\r\n'`)
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	reachStart = func(*exec.Cmd) error { return errors.New("no fork left") }
	if v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil); v != (GatewayVerdict{}) {
		t.Fatalf("verdict %+v, want an unconfirmed route", v)
	}
}

// The strict question is the launch's own: doctor's bounds, one progress line,
// the named cause of silence, the profile's proxy on curl's stdin with the key,
// the gateway's exemption kept, and neither secret on the command line.
func TestReachGatewayStatusAsksTheDestinationTheLaunchAsks(t *testing.T) {
	noProxy(t)
	// The exemptions are part of the route the question must take, so they are
	// pinned too: an operator's own NO_PROXY would exempt the test's host.
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	dir := reachCurl(t, "exec sleep 30")
	said := 0
	start := time.Now()
	v := ReachGatewayStatus("http://10.0.0.5:8080", "sk-strict-1119-canary", "http://user:pw@127.0.0.1:3128", nil, func() { said++ })
	if v.Code != 0 || !v.Waited || !strings.HasPrefix(v.Why, "no answer from 10.0.0.5 port 8080 after 1 second") {
		t.Fatalf("verdict %+v, want the waited no-answer the launch's question gives", v)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the strict question ran %v, past the 0.8s bound", took)
	}
	if said != 1 {
		t.Fatalf("progress ran %d times, want once", said)
	}
	b, err := os.ReadFile(filepath.Join(dir, "request"))
	if err != nil {
		t.Fatalf("read the request record: %v", err)
	}
	request := string(b)
	for _, arg := range []string{"ARG=-D\nARG=-\n", "ARG=--suppress-connect-headers\n", "ARG=-o\nARG=" + os.DevNull + "\n"} {
		if !strings.Contains(request, arg) {
			t.Fatalf("strict probe is missing %q", arg)
		}
	}
	if !strings.Contains(request, `proxy = "http://user:pw@127.0.0.1:3128"`) {
		t.Fatalf("the strict question did not take the profile's proxy route:\n%s", request)
	}
	if !strings.Contains(request, `x-api-key: sk-strict-1119-canary`) {
		t.Fatalf("the strict question sent no key:\n%s", request)
	}
	for _, secret := range []string{"sk-strict-1119-canary", "pw@"} {
		if argLineHas(request, secret) {
			t.Fatalf("the strict question put %q on curl's command line:\n%s", secret, request)
		}
	}
	t.Run("an inherited NO_PROXY exemption does not bypass the profile's proxy", func(t *testing.T) {
		t.Setenv("NO_PROXY", "10.0.0.5")
		dir := reachCurl(t, "printf 'HTTP/1.1 200 OK\r\n\r\n'")
		warmCurl(t, dir)
		if v := ReachGatewayStatus("http://10.0.0.5:8080", "k", "http://127.0.0.1:3128", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the proxied answer", v)
		}
		b, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil || !strings.Contains(string(b), `proxy = "http://127.0.0.1:3128"`) ||
			!strings.Contains(string(b), `noproxy = ""`) || strings.Contains(string(b), `noproxy = "*"`) {
			t.Fatalf("the inherited exemption bypassed the profile's proxy:\n%s %v", b, err)
		}
	})
	t.Run("without a profile proxy an exempt gateway is dialed direct", func(t *testing.T) {
		t.Setenv("NO_PROXY", "10.0.0.5")
		dir := reachCurl(t, "printf 'HTTP/1.1 200 OK\r\n\r\n'")
		warmCurl(t, dir)
		if v := ReachGatewayStatus("http://10.0.0.5:8080", "k", "", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the exempt gateway's own answer", v)
		}
		b, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil || !strings.Contains(string(b), `noproxy = "*"`) || strings.Contains(string(b), "\nproxy = ") {
			t.Fatalf("the exempt gateway was not dialed directly:\n%s %v", b, err)
		}
	})
	t.Run("a stripped edge proxy is not carried", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:31337")
		dir := reachCurl(t, "printf 'HTTP/1.1 200 OK\r\n\r\n'")
		warmCurl(t, dir)
		if v := ReachGatewayStatus("http://10.0.0.5:8080", "k", "", []string{"HTTPS_PROXY"}, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the answer of a request the edge proxy was stripped from", v)
		}
		b, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil || !strings.Contains(string(b), "PROXY=<unset>") {
			t.Fatalf("the edge's proxy rode along:\n%s %v", b, err)
		}
	})
}

// argLineHas is whether one of curl's recorded argv lines carries s: the
// stdin config and the recorded PROXY= line are the probe's own channels, and a
// secret on an ARG= line is the leak.
func argLineHas(request, s string) bool {
	for _, line := range strings.Split(request, "\n") {
		if strings.HasPrefix(line, "ARG=") && strings.Contains(line, s) {
			return true
		}
	}
	return false
}

// TestReachProbesBypassAmbientProxyForLoopback pins #1290: with via empty and
// all six proxy env vars pointing at a hostile proxy, both plain ReachListing
// and strict ReachGatewayStatus dial a loopback bridge directly (0 proxy hits,
// key never leaves for the proxy) and a direct strict dial drops --proxytunnel.
func TestReachProbesBypassAmbientProxyForLoopback(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl on PATH")
	}
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()

	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "profile-canary-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[{"id":"gemini-4-carbon-low","object":"model"}]}`))
	}))
	defer bridge.Close()

	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("CURL_HOME", t.TempDir())
	t.Setenv("CCMORPH_REACH_BOUND", "5")

	t.Run("plain ReachListing", func(t *testing.T) {
		proxyHits.Store(0)
		if r := ReachListing(bridge.URL, "profile-canary-key", "", nil, nil); r != (Reach{}) {
			t.Fatalf("ReachListing against loopback bridge under hostile ambient proxy = %+v, want empty (answered)", r)
		}
		if hits := proxyHits.Load(); hits != 0 {
			t.Fatalf("ambient proxy received %d request(s) meant for loopback bridge (leaking profile key)", hits)
		}
	})

	t.Run("strict ReachGatewayStatus", func(t *testing.T) {
		proxyHits.Store(0)
		if v := ReachGatewayStatus(bridge.URL, "profile-canary-key", "", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("ReachGatewayStatus against loopback bridge under hostile ambient proxy = %+v, want Code 200", v)
		}
		if hits := proxyHits.Load(); hits != 0 {
			t.Fatalf("ambient proxy received %d request(s) meant for loopback bridge (leaking profile key)", hits)
		}
	})

	t.Run("direct strict dial drops --proxytunnel while proxied keeps it", func(t *testing.T) {
		dir := reachCurl(t, "printf 'HTTP/1.1 200 OK\r\n\r\n'")
		warmCurl(t, dir)
		if v := ReachGatewayStatus("http://127.0.0.1:4100", "k", "", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("direct loopback strict status = %+v, want Code 200", v)
		}
		b, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil {
			t.Fatal(err)
		}
		req := string(b)
		if !strings.Contains(req, `noproxy = "*"`) || !strings.Contains(req, "ARG=--noproxy\nARG=*\n") {
			t.Fatalf("loopback strict probe missing noproxy bypass:\n%s", req)
		}
		if argLineHas(req, "--proxytunnel") {
			t.Fatalf("direct loopback strict probe must not emit --proxytunnel:\n%s", req)
		}

		os.Remove(filepath.Join(dir, "request"))
		if v := ReachGatewayStatus("https://gw.example.invalid", "k", "http://127.0.0.1:3128", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("proxied strict status = %+v, want Code 200", v)
		}
		b, err = os.ReadFile(filepath.Join(dir, "request"))
		if err != nil {
			t.Fatal(err)
		}
		if !argLineHas(string(b), "--proxytunnel") {
			t.Fatalf("proxied strict probe must keep --proxytunnel:\n%s", b)
		}
	})
}
