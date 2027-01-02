package ops

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/cli/store"
)

type fakeTunnelRefused struct{ code int }

func (e *fakeTunnelRefused) Error() string {
	return fmt.Sprintf("proxy CONNECT refused: HTTP %d", e.code)
}
func (e *fakeTunnelRefused) TunnelRefused() bool { return true }

// noProxy clears every proxy variable for one test, so the operator's own
// HTTPS_PROXY cannot route a test's request (#774).
func noProxy(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

// errDial is a transport-shaped error carrying a syscall cause the way Go's
// net package wraps one.
func errDial(cause error) error { return fmt.Errorf("dial tcp: %w", cause) }

// GH-260: four transport failures were one timeout-flavoured sentence. Each
// cause is named in plain words with the host and port; only the no-answer
// sentence carries the private-network advice; anything else is left to the
// caller ("").
func TestWhyUnreachableNamesEachCauseInPlainWords(t *testing.T) {
	t.Parallel()
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	certErr := &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}
	hostErr := x509.HostnameError{Certificate: &x509.Certificate{}, Host: "gw.example"}
	authErr := x509.UnknownAuthorityError{Cert: &x509.Certificate{}}
	recErr := tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}
	for _, c := range []struct {
		name, endpoint string
		err            error
		waited         time.Duration
		want           string
	}{
		{"a name that does not exist", "https://gw.example.internal",
			&net.DNSError{Err: "no such host", Name: "gw.example.internal", IsNotFound: true}, 0,
			"name not found: gw.example.internal port 443"},
		{"a refused port", "http://127.0.0.1:9443", errDial(syscall.ECONNREFUSED), 0,
			"connection refused: 127.0.0.1 port 9443"},
		{"an unreachable network", "https://10.0.0.5", errDial(syscall.ENETUNREACH), 0,
			"no answer from 10.0.0.5 port 443: there is no network route to it" + advice},
		{"a host with no route", "https://10.0.0.6", errDial(syscall.EHOSTUNREACH), 0,
			"no answer from 10.0.0.6 port 443: there is no network route to it" + advice},
		{"plain HTTP on an HTTPS port", "https://127.0.0.1:18080", recErr, 0,
			"secure connection failed: 127.0.0.1 port 18080"},
		{"an untrusted certificate", "https://gw.example", certErr, 0,
			"secure connection failed: gw.example port 443"},
		{"a certificate name mismatch", "https://gw.example", hostErr, 0,
			"secure connection failed: gw.example port 443"},
		{"an unknown authority", "https://gw.example", authErr, 0,
			"secure connection failed: gw.example port 443"},
		{"a TLS alert", "https://gw.example", tls.AlertError(70), 0,
			"secure connection failed: gw.example port 443"},
		{"a connect that timed out", "http://10.255.255.1:8080", &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, 0,
			"no answer from 10.255.255.1 port 8080 after 1 second" + advice},
		{"a listing that never came", "https://gw.example", context.DeadlineExceeded, 20 * time.Second,
			"no answer from gw.example port 443 after 20 seconds" + advice},
		{"a timeout with no wait recorded", "https://gw.example", context.DeadlineExceeded, 1400 * time.Millisecond,
			"no answer from gw.example port 443 after 1 second" + advice},
		{"a password Go would read as a port", "http://alice:2024/ss@10.0.0.9:3128",
			&net.DNSError{Err: "no such host", Name: "10.0.0.9", IsNotFound: true}, 0,
			"name not found: 10.0.0.9 port 3128"},
		{"a URL with no host left to name", "http://alice:pa?ss@",
			&net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}, 0, "name not found"},
		{"an error it cannot name", "https://gw.example", errors.New("some other failure"), 0, ""},
		{"no error", "https://gw.example", nil, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := WhyUnreachable(c.endpoint, c.err, c.waited)
			if got != c.want {
				t.Fatalf("WhyUnreachable = %q\nwant              %q", got, c.want)
			}
			if strings.Contains(got, "alice") || strings.Contains(got, "2024") {
				t.Fatalf("the sentence quotes the URL's credential: %q", got)
			}
		})
	}
}

// GH-891: the launch's progress line promises "up to Ns", and a loaded
// scheduler can hold the probe's return well past that bound. The sentence may
// claim the promised bound plus the one-second grace, never the scheduler's own
// 26 seconds; the clamp is the cause of the wanted sentence.
func TestWhyUnreachableClampsItsClaimToThePromisedBound(t *testing.T) {
	t.Parallel()
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	for _, c := range []struct {
		name, endpoint string
		waited, claim  time.Duration
		want           string
	}{
		{"a probe the scheduler held 26 s past its 5 s promise", "https://gw.example",
			26 * time.Second, 6 * time.Second,
			"no answer from gw.example port 443 after 6 seconds" + advice},
		{"a wait inside the promise is stated as measured", "https://gw.example",
			4800 * time.Millisecond, 6 * time.Second,
			"no answer from gw.example port 443 after 5 seconds" + advice},
		{"a claim over the grace rounds down to it", "https://gw.example",
			6600 * time.Millisecond, 6 * time.Second,
			"no answer from gw.example port 443 after 6 seconds" + advice},
		{"a caller that promised no bound states the measured wait", "https://gw.example",
			20 * time.Second, 0,
			"no answer from gw.example port 443 after 20 seconds" + advice},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := whyUnreachableWithin(c.endpoint, context.DeadlineExceeded, c.waited, false, c.claim)
			if got != c.want {
				t.Fatalf("claim %q, want %q: the sentence must be clamped to the promised bound (%v) plus the 1 s grace, not state the scheduler's delay", got, c.want, c.claim)
			}
		})
	}
}

// holdReachTimers takes the clock out of a test about what the probe says, not
// when (#891): the progress tick never comes, and the stop waits 20 s, which
// only ends a request that never returns. The bound tests keep the real timers
// and own their timing: the doctor's-bound test pins progress between 0.9 s and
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

// hangingServer answers every request by sending its status and headers, then
// holding the connection open until the client goes away.
func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// silentServer accepts the connection and sends nothing until the client goes.
func silentServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// GH-260: a gateway that never answers gets a progress line after the
// progress bound and a give-up at the bound, and the verdict says it waited.
func TestReachListingPrintsProgressAndGivesUpOnASilentGateway(t *testing.T) {
	noProxy(t)
	srv := silentServer(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	said := 0
	start := time.Now()
	r := ReachListing(context.Background(), srv.URL, "k", "", nil, func() { said++ })
	took := time.Since(start)
	if said != 1 {
		t.Fatalf("progress ran %d times, want once", said)
	}
	if took < 700*time.Millisecond || took > 3*time.Second {
		t.Fatalf("gave up after %v, want the 0.8s bound", took)
	}
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if !r.Waited || !strings.HasPrefix(r.Why, "no answer from 127.0.0.1 port "+port+" after 1 second") ||
		!strings.Contains(r.Why, "private network") {
		t.Fatalf("verdict %+v, want a waited no-answer naming the host and port", r)
	}
}

// GH-1021: two seconds of connect silence is not yet the silence a launch may
// end a turn on — the probe's five-second promise has a second dial in it. A
// gateway that answers the retry has not lost the turn; one silent through
// both gets a verdict that counts the whole probe. The retry takes the rest of
// the bound whole, so the two dials together still stay inside the promise the
// progress line made. The probe's clock is scripted at the reachStart/reachStop
// seams so a loaded scheduler cannot move the sentence (#1256).
func TestReachListingDialsAgainWithinItsBoundAfterOneConnectTimeout(t *testing.T) {
	noProxy(t)
	closed := closedLoopbackURL(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(closed, "http://"))
	for _, c := range []struct {
		name       string
		firstFails bool
		want       string
	}{
		{"a retry that answers", true, ""},
		{"a retry silent too", false, "no answer from 127.0.0.1 port " + port + " after 4 seconds " + PrivateNetworkAdvice},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CCMORPH_REACH_PROGRESS", "")
			t.Setenv("CCMORPH_REACH_BOUND", "")
			savedStart, savedStop := reachStart, reachStop
			t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
			clock := time.Unix(0, 0)
			starts, stops := 0, 0
			var bounds [][2]time.Duration
			reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
				starts++
				bounds = append(bounds, [2]time.Duration{nr.Connect, nr.Window})
				if starts == 1 {
					clock = clock.Add(time.Second)
				} else {
					clock = clock.Add(1500 * time.Millisecond)
				}
				ch := make(chan store.NativeResp, 1)
				if starts == 1 || !c.firstFails {
					ch <- store.NativeResp{Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, ConnectTimed: true}
				} else {
					ch <- store.NativeResp{Answered: true, Status: 200, Body: []byte(`{"data":[]}`)}
				}
				return ch
			}
			reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
				stops++
				if stops == 1 {
					clock = clock.Add(time.Second)
				} else {
					clock = clock.Add(500 * time.Millisecond)
				}
				return nil, func() bool { return true }
			}
			r := reachListing(context.Background(), closed, "k", "", nil, nil, func() time.Time { return clock })
			if starts != 2 {
				t.Fatalf("the probe dialed %d times, want the connect timeout answered by a second dial: verdict %+v", starts, r)
			}
			if len(bounds) != 2 || bounds[0] != [2]time.Duration{2 * time.Second, 5 * time.Second} {
				t.Fatalf("dial bounds %v, want doctor's 2 s connect inside the 5 s bound", bounds)
			}
			if bounds[1][0] != bounds[1][1] || bounds[1][0] <= 0 || bounds[1][0] >= 5*time.Second {
				t.Fatalf("the retry's bounds are %v, want one window: the rest of the bound, used whole", bounds[1])
			}
			if c.want == "" {
				if r != (Reach{}) {
					t.Fatalf("got %+v, want nothing to say about a gateway that answered the retry", r)
				}
				return
			}
			if !r.Waited || r.Why != c.want {
				t.Fatalf("got %+v, want the whole probe's waited no-answer %q", r, c.want)
			}
		})
	}
}

// GH-1021: a gateway silent through both dials is one wait, and the sentence
// counts the probe's whole wait, never one dial's.
func TestReachListingSilentThroughBothDialsSpeaksForTheWholeProbe(t *testing.T) {
	noProxy(t)
	closed := closedLoopbackURL(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(closed, "http://"))
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	t.Setenv("CCMORPH_REACH_BOUND", "")
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	dials := 0
	reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
		dials++
		time.Sleep(time.Second)
		ch := make(chan store.NativeResp, 1)
		ch <- store.NativeResp{Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, ConnectTimed: true}
		return ch
	}
	r := ReachListing(context.Background(), closed, "k", "", nil, nil)
	if dials != 2 {
		t.Fatalf("the probe dialed %d times, want the connect timeout answered once: verdict %+v", dials, r)
	}
	if !r.Waited {
		t.Fatalf("got %+v, want a waited verdict: nothing answered either dial", r)
	}
	if !regexp.MustCompile(` after [2-4] seconds`).MatchString(r.Why) || !strings.Contains(r.Why, "port "+port) {
		t.Fatalf("sentence %q does not count the whole probe's wait", r.Why)
	}
	if strings.Contains(r.Why, "after 1 second") {
		t.Fatalf("sentence %q is one dial's count, the gateway-down sentence this issue removes", r.Why)
	}
}

// GH-1021 (gate finding, round 3): the retry window is one rule read from the
// deadline alone, with no held-start credit to start a dial past it and no
// second read of the clock to hand curl a negative bound. The default bound
// dials again whenever any time is left; a shortened bound — the test knob —
// keeps today's no-retry under a second.
func TestReachRetryWindow(t *testing.T) {
	t.Parallel()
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

// GH-1021 (gate finding, round 3): the retry window is decided once from the
// probe's shared deadline, and a deadline that has passed ends the question.
// A 4.9 s held start is past the 4.75 s stop; the first dial's connect timeout
// then has nothing left to spend, so there is no second dial at all. No dial
// ever starts with a non-positive bound, and the first dial's silence still
// ends the launch as it should.
func TestReachListingStartsNoDialPastTheProbesDeadline(t *testing.T) {
	noProxy(t)
	holdReachTimers(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	t.Setenv("CCMORPH_REACH_BOUND", "1")
	closed := closedLoopbackURL(t)
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	type bounds struct{ connect, total time.Duration }
	var seen []bounds
	dials := 0
	reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
		dials++
		seen = append(seen, bounds{nr.Connect, nr.Window})
		if dials == 1 {
			time.Sleep(1100 * time.Millisecond) // the scheduler held the start past the 0.95 s stop
		}
		ch := make(chan store.NativeResp, 1)
		ch <- store.NativeResp{Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, ConnectTimed: true}
		return ch
	}
	r := ReachListing(context.Background(), closed, "k", "", nil, nil)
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

// GH-1021 / GH-1011: retry bounds use the exact remainder at the decision, not
// the remainder at either timer arm. Advance the probe's clock at the seams so
// the scheduler cannot move the sentence.
func TestReachListingRetryKeepsTheBudgetASchedulerHeldStartLeft(t *testing.T) {
	noProxy(t)
	for _, preempt := range []time.Duration{0, 50 * time.Millisecond} {
		t.Run(preempt.String(), func(t *testing.T) {
			t.Setenv("CCMORPH_REACH_PROGRESS", "")
			t.Setenv("CCMORPH_REACH_BOUND", "")
			closed := closedLoopbackURL(t)
			savedStart, savedStop := reachStart, reachStop
			t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
			const held, silence, retrySetup = time.Second, time.Second, 10 * time.Millisecond
			const stopAt = 4750 * time.Millisecond // default 5 s less a twentieth
			clock := time.Unix(0, 0)
			type bounds struct{ connect, total time.Duration }
			var seen []bounds
			var armed []time.Duration
			reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
				seen = append(seen, bounds{nr.Connect, nr.Window})
				ch := make(chan store.NativeResp, 1)
				if len(seen) == 1 {
					clock = clock.Add(held)
					ch <- store.NativeResp{Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, ConnectTimed: true}
				} else {
					clock = clock.Add(retrySetup)
					ch <- store.NativeResp{Answered: true, Status: 200, Body: []byte(`{"data":[]}`)}
				}
				return ch
			}
			reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
				armed = append(armed, d)
				if len(armed) == 1 {
					clock = clock.Add(preempt + silence)
				}
				return nil, func() bool { return true }
			}
			r := reachListing(context.Background(), closed, "k", "", nil, nil, func() time.Time { return clock })
			if len(seen) != 2 {
				t.Fatalf("the probe dialed %d times, want the retry while time remains (verdict %+v)", len(seen), r)
			}
			want := stopAt - held - preempt - silence
			if b := seen[1]; b.connect != want || b.total != want {
				t.Fatalf("retry bounds: connect %v, total %v; want exactly %v left at the decision", b.connect, b.total, want)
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
// matter what ended the transfer. A response whose status line arrived before
// the body stalls is the gateway's own word.
func TestReachListingCountsCapturedHeadersAsAnAnswerWhicheverTimeoutEndsCurl(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.2")
	srv := hangingServer(t)
	if r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil); r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say: the gateway had answered with its status line before the body stalled", r)
	}
}

// GH-935: the stop is the call's deadline, but a starved scheduler can hold the
// request's start into it: the request then gets less than half its window, or
// none at all. A request the scheduler never let run is not evidence of
// silence: the probe returns no verdict and the launch goes on. The call's
// deadline still holds: the probe returns at the stop plus the grace.
func TestReachListingDoesNotBlameAGatewayForAStarvedStart(t *testing.T) {
	noProxy(t)
	for _, held := range []time.Duration{160 * time.Millisecond, 280 * time.Millisecond} {
		for _, c := range []struct {
			name    string
			preempt time.Duration
			inject  time.Duration
		}{
			{"a start the scheduler held", 0, 0},
			{"a pre-call preemption", 15 * time.Millisecond, 0},
			{"a stop whose fire arrived late", 0, 280 * time.Millisecond},
		} {
			t.Run(held.String()+"/"+c.name, func(t *testing.T) {
				srv := silentServer(t)
				t.Setenv("CCMORPH_REACH_PROGRESS", "0.02")
				t.Setenv("CCMORPH_REACH_BOUND", "0.24")
				stopAt := 240*time.Millisecond - 240*time.Millisecond/20
				savedStart, savedStop := reachStart, reachStop
				t.Cleanup(func() { reachStart, reachStop = savedStart, savedStop })
				start := time.Now()
				entered := false
				var enteredAt time.Duration
				var startedAt time.Duration
				var armedFor time.Duration
				var deliveries []<-chan time.Time
				reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
					if !entered {
						entered, enteredAt = true, time.Since(start)
					}
					time.Sleep(held)
					startedAt = time.Since(start)
					ch := make(chan store.NativeResp, 1)
					go func() {
						<-ctx.Done()
						ch <- store.NativeResp{Err: ctx.Err()}
					}()
					return ch
				}
				_ = savedStart
				reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
					armedFor = d
					fire, stop := savedStop(d)
					forward, cancel, delivered := lateStop(fire, stop, c.inject)
					deliveries = append(deliveries, delivered)
					return forward, cancel
				}
				time.Sleep(c.preempt)
				r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil)
				took := time.Since(start)
				if len(deliveries) != 1 {
					t.Fatalf("the probe armed %d stops, want one for the silent dial", len(deliveries))
				}
				if armedFor > stopAt-held {
					t.Fatalf("the stop was armed for %v after a start held %v: the deadline leaves only %v, never a fresh %v window",
						armedFor, held, stopAt-held, stopAt)
				}
				deadline := enteredAt + stopAt
				if held > stopAt && startedAt <= deadline {
					t.Fatalf("the held start completed at %v, before the stop can be due at %v: this case must run with the stop already due", startedAt, deadline)
				}
				deliveredAt, ok := <-deliveries[0]
				if !ok {
					t.Fatalf("the probe returned after %v without taking its stop from the seam", took)
				}
				if limit := max(deadline, startedAt, deliveredAt.Sub(start)) + reachGrace; took > limit {
					t.Fatalf("returned after %v, past %v (stop delivered by %v plus grace)", took, limit, deliveredAt.Sub(start))
				}
				if r != (Reach{}) {
					t.Fatalf("got %+v, want nothing to say: the request never got half its window", r)
				}
			})
		}
	}
}

// GH-935 (gate finding): the call's deadline still holds. A silent gateway
// behind a start the scheduler held 800 ms against a 1 s bound is not named
// late: the probe returns at the deadline plus the grace. Less than half the
// window is left, so it has no evidence and says nothing.
func TestReachListingKeepsTheCallsDeadlineForASilentGatewayBehindASlowStart(t *testing.T) {
	noProxy(t)
	srv := silentServer(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.1")
	t.Setenv("CCMORPH_REACH_BOUND", "1")
	stopAt := 1000*time.Millisecond - 1000*time.Millisecond/20
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	const held = 800 * time.Millisecond
	start := time.Now()
	var enteredAt, startedAt time.Duration
	reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
		enteredAt = time.Since(start)
		time.Sleep(held)
		startedAt = time.Since(start)
		ch := make(chan store.NativeResp, 1)
		go func() {
			<-ctx.Done()
			ch <- store.NativeResp{Err: ctx.Err()}
		}()
		return ch
	}
	_ = saved
	r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil)
	took := time.Since(start)
	deadline := enteredAt + stopAt
	limit := deadline
	if startedAt > limit {
		limit = startedAt
	}
	if limit += reachGrace; took > limit {
		t.Fatalf("returned after %v, past the later of the stop (%v) and the held start (%v) plus the %v grace", took, deadline, startedAt, reachGrace)
	}
	if r != (Reach{}) {
		t.Fatalf("got %+v, want no verdict: less than half the window was left", r)
	}
}

// An instant failure is named at once, with no progress line, and is not a
// wait the launch must end on. What is under test is what the probe says, not
// when its timers fire, so they are held (holdReachTimers).
func TestReachListingNamesAnInstantFailureWithoutProgress(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "")
	closed := closedLoopbackURL(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(closed, "http://"))
	// A TLS server with a certificate this test does not trust: the probe's
	// secure request fails the certificate check.
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("CURL_CA_BUNDLE", "")
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tlsSrv.Close)
	for _, c := range []struct{ name, base, want string }{
		{"refused", closed, "connection refused: 127.0.0.1 port " + port},
		{"secure connection", tlsSrv.URL, "secure connection failed: 127.0.0.1 port " + strings.TrimPrefix(tlsSrv.URL, "https://127.0.0.1:")},
	} {
		t.Run(c.name, func(t *testing.T) {
			holdReachTimers(t)
			said := 0
			r := ReachListing(context.Background(), c.base, "k", "", nil, func() { said++ })
			if said != 0 || r.Waited || r.Why != c.want {
				t.Fatalf("got %+v with %d progress lines, want %q at once", r, said, c.want)
			}
		})
	}
}

// Any HTTP answer is an answer, and a failure none of the four causes names is
// left to the launch's own words: the probe says nothing about either.
func TestReachListingStepsAsideForAnAnswer(t *testing.T) {
	noProxy(t)
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{
		{"a listing", 200, `{"data":[]}`},
		{"a rejected key", 401, ""},
		{"an error status in other words", 403, ""},
		{"an empty 204", 204, ""},
		{"an error status no cause names", 404, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			t.Cleanup(srv.Close)
			if r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil); r != (Reach{}) {
				t.Fatalf("got %+v, want nothing to say", r)
			}
		})
	}
}

// The probe's patience is doctor's: the same connect and total bounds as
// ProbeListing's request, a progress line after one second, the key in-process
// and never on a command line, and the edge's proxy dropped when asked.
func TestReachListingAsksWithDoctorsBoundsAndKeepsTheKeyOffArgv(t *testing.T) {
	noProxy(t)
	if reachProgressAfter() != time.Second || reachBound() != 5*time.Second || ReachBoundSeconds() != 5 {
		t.Fatalf("defaults %v/%v, want 1s progress and doctor's 5s", reachProgressAfter(), reachBound())
	}
	closed := closedLoopbackURL(t)
	var seen []store.NativeReq
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
		seen = append(seen, nr)
		return saved(ctx, nr)
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47999")
	ProbeListing(closed, "sk-reach-260")
	if len(seen) != 0 {
		t.Fatalf("ProbeListing must not go through the reach seam")
	}
	ReachListing(context.Background(), closed, "sk-reach-260", "", []string{"HTTPS_PROXY"}, nil)
	if len(seen) != 1 {
		t.Fatalf("the reach probe ran %d dials, want one", len(seen))
	}
	nr := seen[0]
	if nr.Connect != 2*time.Second || nr.Window != 5*time.Second {
		t.Fatalf("reach bounds connect=%v window=%v, want doctor's 2 s / 5 s", nr.Connect, nr.Window)
	}
	joined := nr.URL
	for _, h := range nr.Headers {
		joined += "\n" + h[0] + ": " + h[1]
	}
	if strings.Contains(nr.URL, "sk-reach-260") {
		t.Fatalf("the key must not ride in the URL: %s", nr.URL)
	}
	if !strings.Contains(joined, "x-api-key: sk-reach-260") || !strings.Contains(joined, "Authorization: Bearer sk-reach-260") ||
		!strings.Contains(joined, "anthropic-version: 2023-06-01") {
		t.Fatalf("the probe request lacks the key or anthropic-version headers:\n%s", joined)
	}
	if len(nr.Strip) != 1 || nr.Strip[0] != "HTTPS_PROXY" {
		t.Fatalf("strip = %v, want the edge's HTTPS_PROXY dropped", nr.Strip)
	}
}

// doctor's and models' requests name the cause the same way; an answered or
// refused-status request names none.
func TestProbeAndModelsAnswersNameTheCause(t *testing.T) {
	noProxy(t)
	closed := closedLoopbackURL(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(closed, "http://"))
	want := "connection refused: 127.0.0.1 port " + port
	if _, code, why := ProbeListingWhy(closed, "k"); code != "000" || why != want {
		t.Fatalf("ProbeListingWhy = %q, %q", code, why)
	}
	if _, status, why, ok := ModelsAnswerWhy(closed, "k"); ok || status != 0 || why != want {
		t.Fatalf("ModelsAnswerWhy = %d, %q, %v", status, why, ok)
	}
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	t.Cleanup(refused.Close)
	if _, status, why, _ := ModelsAnswerWhy(refused.URL, "k"); status != 401 || why != "" {
		t.Fatalf("a refused status is an answer: %d, %q", status, why)
	}
	served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, catalogue)
	}))
	t.Cleanup(served.Close)
	if _, _, why, ok := ModelsAnswerWhy(served.URL, "k"); !ok || why != "" {
		t.Fatalf("a served listing names no cause: %q, %v", why, ok)
	}
}

// GH-260: the probe admits a session, so it takes the session's route: the
// profile's explicit CCMORPH_UPSTREAM_PROXY when it names one, even when an
// inherited NO_PROXY exemption lists the gateway; a loopback gateway always
// dials direct; empty or unusable, the environment's own resolution stands,
// NO_PROXY exemptions included.
func TestReachListingTakesTheProfilesProxyRoute(t *testing.T) {
	for _, c := range []struct {
		name, base, noProxy string
		useVia              bool
		wantProxied         bool
	}{
		{"the profile's proxy", "http://gateway.invalid:8080", "", true, true},
		{"the profile's proxy overrides a NO_PROXY host", "http://gateway.invalid:8080", "gateway.invalid", true, true},
		{"the profile's proxy overrides a NO_PROXY CIDR", "http://10.0.0.5:8080", "10.0.0.0/8", true, true},
		{"a gateway NO_PROXY exempts without a knob", "http://gateway.invalid:8080", "gateway.invalid", false, false},
		{"a loopback gateway", "http://127.0.0.1:9", "", true, false},
		{"no knob", "http://gateway.invalid:8080", "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			noProxy(t)
			t.Setenv("NO_PROXY", c.noProxy)
			p := newStubProxy(t, nil)
			via := ""
			if c.useVia {
				via = p.URL
			}
			ReachListing(context.Background(), c.base, "k", via, nil, nil)
			if got := p.Hits() > 0; got != c.wantProxied {
				t.Fatalf("proxy hits %d, want proxied=%v", p.Hits(), c.wantProxied)
			}
			for _, r := range p.Requests() {
				if strings.Contains(r.header.Get("x-api-key"), "k") && strings.Contains(r.url, "?") {
					continue
				}
			}
			if c.wantProxied {
				reqs := p.Requests()
				if len(reqs) == 0 || !strings.Contains(reqs[0].url, "/v1/models") {
					t.Fatalf("the proxy saw %v, want the gateway request", reqs)
				}
				if reqs[0].header.Get("x-api-key") != "k" || reqs[0].header.Get("Authorization") != "Bearer k" {
					t.Fatalf("the proxied request lost its key headers: %v", reqs[0].header)
				}
			}
		})
	}
	// Through the profile's proxy, a refused proxy port is not the gateway's door.
	t.Run("a refused profile proxy is no answer about the gateway", func(t *testing.T) {
		noProxy(t)
		closedProxy := closedLoopbackURL(t)
		r := ReachListing(context.Background(), "http://10.0.0.5:8080", "k", closedProxy, nil, nil)
		if !strings.HasPrefix(r.Why, "no answer from 10.0.0.5 port 8080") {
			t.Fatalf("through the profile's proxy: verdict %+v, want a no-answer naming the gateway", r)
		}
	})
	t.Run("ProbeListingWhyVia and LaunchListing honour via over NO_PROXY", func(t *testing.T) {
		noProxy(t)
		p := newStubProxy(t, func(*http.Request) stubReply {
			return stubReply{status: 200, body: catalogue}
		})
		t.Setenv("NO_PROXY", "10.0.0.0/8")
		body, code, why := ProbeListingWhyVia("http://10.0.0.5:8080", "k", p.URL, nil)
		if code != "200" || why != "" || !strings.Contains(body, "served-target") {
			t.Fatalf("ProbeListingWhyVia = (%q, %q, %q), want 200 catalogue via proxy", code, why, body)
		}
		lbody, ok := LaunchListing("http://10.0.0.5:8080", "k", p.URL, nil, 2)
		if !ok || !strings.Contains(lbody, "served-target") {
			t.Fatalf("LaunchListing = (%v, %q), want catalogue via proxy", ok, lbody)
		}
		if p.Hits() != 2 {
			t.Fatalf("proxy hits = %d, want 2 (ProbeListingWhyVia + LaunchListing)", p.Hits())
		}
	})
}

// GH-260 (gate finding): a TLS connection that could not be made or trusted is
// "secure connection failed" with the host and port, and never blames a
// network.
func TestWhyUnreachableNamesEveryTLSFailureAsSecure(t *testing.T) {
	t.Parallel()
	leaf, _ := testLeafCert(t)
	for _, c := range []struct {
		name string
		err  error
	}{
		{"certificate verification", &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}},
		{"hostname mismatch", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "gw.example"}},
		{"unknown authority", x509.UnknownAuthorityError{Cert: &x509.Certificate{}}},
		{"record header", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}},
		{"alert", tls.AlertError(48)},
		{"tls handshake text", errors.New("tls: handshake failure")},
		{"wrapped", fmt.Errorf("Post: %w", &tls.CertificateVerificationError{Err: errors.New("bad cert")})},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := WhyUnreachable("https://gw.example", c.err, 0); got != "secure connection failed: gw.example port 443" {
				t.Fatalf("WhyUnreachable = %q", got)
			}
		})
	}
	_ = leaf
}

// GH-260 (gate finding): whether a request went through a proxy is read from
// the route, never guessed from proxy variables. NO_PROXY exempts the gateway
// from an ambient proxy; a proxy's refused door says nothing about the gateway.
func TestWhyUnreachableReadsWhichDoorCurlKnockedOn(t *testing.T) {
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	for _, c := range []struct {
		name, endpoint string
		viaProxy       bool
		err            error
		want           string
	}{
		{"a refused port, direct", "https://127.0.0.1:9", false, errDial(syscall.ECONNREFUSED), "connection refused: 127.0.0.1 port 9"},
		{"a refused port through a proxy", "https://gw.example", true, errDial(syscall.ECONNREFUSED), "no answer from gw.example port 443" + advice},
		{"no route through a proxy", "https://gw.example", true, errDial(syscall.EHOSTUNREACH), "no answer from gw.example port 443" + advice},
		{"a host spelled in another case", "http://GW.example:9", false, errDial(syscall.ECONNREFUSED), "connection refused: gw.example port 9"},
		{"an IPv6 gateway", "http://[::1]:9", false, errDial(syscall.ECONNREFUSED), "connection refused: ::1 port 9"},
		{"a proxy's own refusal", "https://gw.example", true, &fakeTunnelRefused{code: 403}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := whyUnreachableWithin(c.endpoint, c.err, 0, c.viaProxy, 0)
			if got != c.want {
				t.Fatalf("sentence %q, want %q", got, c.want)
			}
		})
	}
}

// GH-260: a proxy's own CONNECT refusal is never read as the gateway's word,
// and a proxy's refusal in a plain probe is no answer about the gateway.
func TestWhyUnreachableReadsEveryCurlWording(t *testing.T) {
	const advice = " (if it is an internal endpoint, connect your private network and try again)"
	noProxy(t)
	// The proxy answers every CONNECT with 403: nothing the destination said.
	p := newStubProxy(t, func(r *http.Request) stubReply { return stubReply{status: 403} })
	_ = p
	// A strict probe against a proxy refusing CONNECT yields an unconfirmed route.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	v := ReachGatewayStatus("http://gateway.invalid", "k", proxy.URL, nil, nil)
	if v.Code != 0 || v.Why != "" {
		t.Fatalf("a proxy's CONNECT refusal is unconfirmed: %+v", v)
	}
	// A non-strict probe through the same proxy sees no gateway answer.
	t.Setenv("HTTPS_PROXY", proxy.URL)
	r := ReachListing(context.Background(), "https://gateway.invalid", "k", "", nil, nil)
	if !strings.HasPrefix(r.Why, "no answer from gateway.invalid port 443") && r.Why != "" {
		t.Fatalf("a refused proxy door: %+v", r)
	}
	_ = advice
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
// a gateway that ignores its own bound, the progress line still comes after
// the product's one second and within two, and the probe has returned within
// doctor's five counted from the call plus the grace.
func TestReachListingReturnsWithinDoctorsBoundWhenCurlIgnoresItsOwn(t *testing.T) {
	noProxy(t)
	srv := silentServer(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "2.1")
	t.Setenv("CCMORPH_REACH_BOUND", "5.1")
	start := time.Now()
	var progressAt time.Duration
	said := 0
	r := ReachListing(context.Background(), srv.URL, "k", "", nil, func() { said++; progressAt = time.Since(start) })
	took := time.Since(start)
	if said != 1 || progressAt < 900*time.Millisecond || progressAt > 2*time.Second {
		t.Fatalf("progress ran %d time(s), at %v of %v; want once, between 0.9 s and 2 s", said, progressAt, took)
	}
	if took > 5*time.Second+reachGrace {
		t.Fatalf("gave up after %v, past doctor's 5 s bound plus the %v grace", took, reachGrace)
	}
	if !r.Waited || !strings.HasPrefix(r.Why, "no answer from 127.0.0.1 port ") ||
		(!strings.Contains(r.Why, "after 5 seconds") && !strings.Contains(r.Why, "after 6 seconds")) {
		t.Fatalf("verdict %+v, want a waited no-answer claiming no more than 5 s plus the %v grace", r, reachGrace)
	}
}

// A shortened bound is kept the same way: the probe returns within it plus the
// grace.
func TestReachListingReturnsBeforeAShortenedBound(t *testing.T) {
	noProxy(t)
	srv := silentServer(t)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "1")
	start := time.Now()
	r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil)
	if took, limit := time.Since(start), time.Second+reachGrace; took > limit || !r.Waited {
		t.Fatalf("returned after %v with %+v, want a waited verdict within the 1 s bound plus the %v grace", took, r, reachGrace)
	}
}

// GH-260 (gate finding): a gateway that has sent its status line is answering:
// headers alone, or headers and the start of the listing, then nothing until
// the probe stops the request, is not "no answer" and carries no private-network
// advice. A gateway that accepts the connection and sends nothing is silence.
func TestReachListingWithRealCurlCountsAnyResponseAsAnAnswer(t *testing.T) {
	noProxy(t)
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
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.headers {
					w.Header().Set("Content-Length", "11")
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, c.body)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil)
			if c.answered && r != (Reach{}) {
				t.Fatalf("got %+v, want nothing to say about a gateway that answered", r)
			}
			if !c.answered && (!r.Waited || !strings.HasPrefix(r.Why, "no answer from 127.0.0.1 port ")) {
				t.Fatalf("got %+v, want a waited no-answer", r)
			}
		})
	}
}

// A listing still arriving when the probe stops is a slow answer, not silence:
// the launch goes on and the listing's own wait judges it.
func TestReachListingCountsAListingCutShortAsAnAnswer(t *testing.T) {
	noProxy(t)
	answered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"data":[`)
		w.(http.Flusher).Flush()
		select {
		case answered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	stops := 0
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		stops++
		fire, quit := make(chan time.Time, 1), make(chan struct{})
		go func() {
			select {
			case <-answered:
				time.Sleep(100 * time.Millisecond)
				fire <- time.Now()
			case <-quit:
			case <-time.After(20 * time.Second):
				fire <- time.Now()
			}
		}()
		return fire, func() bool { close(quit); return true }
	}
	r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil)
	if stops != 1 {
		t.Fatalf("the probe asked for %d stops, want one: verdict %+v", stops, r)
	}
	if r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say about a gateway that was answering", r)
	}
}

// GH-947: a probe the scheduler holds across its stop must read the answer the
// request already delivered, not call it silence. The handler writes its status
// before the test releases the stop, and the stop fires only after that answer
// arrived, exactly as a descheduled probe sees it.
func TestReachListingKeepsAnAnswerThatArrivedBeforeTheStop(t *testing.T) {
	noProxy(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	fire := make(chan time.Time, 1)
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		go func() {
			time.Sleep(100 * time.Millisecond)
			fire <- time.Now()
		}()
		return fire, func() bool { return true }
	}
	if r := ReachListing(context.Background(), srv.URL, "k", "", nil, nil); r != (Reach{}) {
		t.Fatalf("got %+v, want nothing to say about a command that answered before the stop", r)
	}
}

// A hop ends a live session on this verdict, so the strict question reads only
// what the endpoint itself sent — the status line of a response the gateway
// finished. The body is discarded, so a transfer that stalls after the headers
// keeps the status the endpoint already gave.
func TestReachGatewayStatusKeepsTheFinalStatusOfAStoppedTransfer(t *testing.T) {
	noProxy(t)
	answered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case answered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	stopWhenAnsweredChan(t, answered)
	v := ReachGatewayStatus(srv.URL, "k", "", nil, nil)
	if v != (GatewayVerdict{Code: 200}) {
		t.Fatalf("verdict %+v, want the 200 whose headers arrived before the stop", v)
	}
}

// stopWhenAnsweredChan makes the probe's stop a readiness mark, not a clock:
// the server answers as its first action, and the stop fires the moment that
// answer arrived, so a cold start cannot land the cancel first.
func stopWhenAnsweredChan(t *testing.T, answered <-chan struct{}) {
	t.Helper()
	saved := reachStop
	t.Cleanup(func() { reachStop = saved })
	reachStop = func(time.Duration) (<-chan time.Time, func() bool) {
		fire, quit := make(chan time.Time, 1), make(chan struct{})
		go func() {
			select {
			case <-answered:
				time.Sleep(100 * time.Millisecond)
				fire <- time.Now()
			case <-quit:
			case <-time.After(20 * time.Second):
				fire <- time.Now()
			}
		}()
		return fire, func() bool { close(quit); return true }
	}
}

// The statuses a strict verdict reads: a block the gateway completed is its own
// word, whatever then happened. A 404 answers the reachability question without
// saying anything about which models the route serves, and a proxy's 407 is the
// credential verdict a hop must not switch past.
func TestReachGatewayStatusReadsTheFinalStatusOfACompletedBlock(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{
		{"a plain answer", 200, `{"data":[]}`},
		{"a rejected key", 401, ""},
		{"a forbidden key", 403, ""},
		{"no such path", 404, ""},
		{"a proxy that wants auth", 407, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			t.Cleanup(srv.Close)
			if v := ReachGatewayStatus(srv.URL, "k", "", nil, nil); v != (GatewayVerdict{Code: c.status}) {
				t.Fatalf("verdict %+v, want status %d and nothing else", v, c.status)
			}
		})
	}
}

func TestReachGatewayStatusRequiresATunnelThroughAForwardProxy(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusProxyAuthRequired, http.StatusBadGateway, http.StatusGatewayTimeout} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			noProxy(t)
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			t.Setenv("HOME", t.TempDir())
			method := make(chan string, 4)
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
					if got != http.MethodConnect || v.Code != 0 || v.Why != "" {
						t.Errorf("proxy got %s; verdict %+v; want CONNECT and no destination status", got, v)
					}
				default:
					t.Fatal("the probe never contacted the proxy")
				}
			}
		})
	}
}

func TestReachGatewayStatusReadsAResponseInsideTheTunnel(t *testing.T) {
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
	// An inherited NO_PROXY exemption for the upstream must not make the probe
	// bypass the profile's explicit proxy.
	t.Setenv("NO_PROXY", "gateway.invalid")
	if v := ReachGatewayStatus("http://gateway.invalid", "k", proxy.URL, nil, nil); v.Code != 404 {
		t.Fatalf("with NO_PROXY listing the upstream: verdict %+v, want the tunneled response", v)
	}
}

func TestReachGatewayStatusStreamsLargeHeaderBlocks(t *testing.T) {
	noProxy(t)
	for _, complete := range []bool{true, false} {
		t.Run(strconv.FormatBool(complete), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				br := newLineReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				var b strings.Builder
				b.WriteString("HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\n")
				for i := 0; i < 90; i++ {
					b.WriteString("X-Padding: " + strings.Repeat("x", 1000) + "\r\n")
				}
				if complete {
					b.WriteString("\r\n")
				}
				conn.Write([]byte(b.String()))
				if complete {
					conn.Write([]byte("Content-Length: 0\r\n\r\n"))
				}
				conn.Close()
			}()
			want := 0
			if complete {
				want = 200
			}
			t.Setenv("CCMORPH_REACH_BOUND", "0.8")
			if v := ReachGatewayStatus("http://"+ln.Addr().String(), "k", "", nil, nil); v.Code != want {
				t.Fatalf("large header block (complete=%v): verdict %+v, want status %d", complete, v, want)
			}
		})
	}
}

// Everything else is unconfirmed, not answered: bytes that are no header
// block, an informational reply with no final one, a connection that closes
// before any status, and a probe that never ran. A launch may go on beside
// each of these; a hop must not end a session onto one of them.
func TestReachGatewayStatusCallsAnythingElseUnconfirmed(t *testing.T) {
	noProxy(t)
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	for _, c := range []struct{ name, response string }{
		{"nothing at all", ""},
		{"bytes that are no header block", "gone wrong"},
		{"a status line still in transit", "HTTP/1.1 200 OK"},
		{"only an informational reply", "HTTP/1.1 100 Continue\r\n\r\n"},
		{"a body with no headers", `{"data":[]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				br := newLineReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				io.WriteString(conn, c.response)
				conn.Close()
			}()
			if v := ReachGatewayStatus("http://"+ln.Addr().String(), "k", "", nil, nil); v != (GatewayVerdict{}) {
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
	saved := reachStart
	t.Cleanup(func() { reachStart = saved })
	reachStart = func(context.Context, store.NativeReq) <-chan store.NativeResp {
		ch := make(chan store.NativeResp, 1)
		ch <- store.NativeResp{Err: errors.New("no dial left")}
		return ch
	}
	if v := ReachGatewayStatus("http://10.255.255.1:8080", "k", "", nil, nil); v != (GatewayVerdict{}) {
		t.Fatalf("verdict %+v, want an unconfirmed route", v)
	}
}

// The strict question is the launch's own: doctor's bounds, one progress line,
// the named cause of silence, the profile's proxy route, the gateway's
// exemption kept, and neither secret in any sentence.
func TestReachGatewayStatusAsksTheDestinationTheLaunchAsks(t *testing.T) {
	noProxy(t)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	silent := silentServer(t)
	proxy := newStubProxy(t, func(r *http.Request) stubReply {
		return stubReply{status: 200, body: `{"data":[]}`}
	})
	// A tunnel to the silent server would hang: use the proxy with a dead
	// destination only for the refusal checks below.
	_ = proxy
	t.Run("silent gateway names the waited cause once", func(t *testing.T) {
		said := 0
		start := time.Now()
		v := ReachGatewayStatus(silent.URL, "sk-strict-1119-canary", "", nil, func() { said++ })
		_, port, _ := net.SplitHostPort(strings.TrimPrefix(silent.URL, "http://"))
		if v.Code != 0 || !strings.HasPrefix(v.Why, "no answer from 127.0.0.1 port "+port+" after 1 second") {
			t.Fatalf("verdict %+v, want the waited no-answer the launch's question gives", v)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Fatalf("the strict question ran %v, past the 0.8s bound", took)
		}
		if said != 1 {
			t.Fatalf("progress ran %d times, want once", said)
		}
	})
	t.Run("the profile's proxy route and key travel in-process", func(t *testing.T) {
		var gotReq atomic.Pointer[http.Request]
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				conn, pipe, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				fmt.Fprint(pipe, "HTTP/1.1 200 Connection Established\r\n\r\n")
				pipe.Flush()
				req, err := http.ReadRequest(pipe.Reader)
				if err != nil {
					return
				}
				gotReq.Store(req)
				fmt.Fprint(pipe, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
				pipe.Flush()
				return
			}
			gotReq.Store(r)
			w.WriteHeader(http.StatusOK)
		}))
		defer proxy.Close()
		proxyURL := strings.Replace(proxy.URL, "http://", "http://user:pw@", 1)
		if v := ReachGatewayStatus("http://10.0.0.5:8080", "sk-strict-1119-canary", proxyURL, nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the proxied answer", v)
		}
		r := gotReq.Load()
		if r == nil {
			t.Fatal("the proxy saw no request")
		}
		if r.Header.Get("x-api-key") != "sk-strict-1119-canary" {
			t.Fatalf("the strict question sent no key: %v", r.Header)
		}
	})
	t.Run("an inherited NO_PROXY exemption does not bypass the profile's proxy", func(t *testing.T) {
		t.Setenv("NO_PROXY", "10.0.0.5")
		var sawTunnel atomic.Bool
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				sawTunnel.Store(true)
				conn, pipe, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				fmt.Fprint(pipe, "HTTP/1.1 200 Connection Established\r\n\r\n")
				pipe.Flush()
				br := newLineReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				fmt.Fprint(pipe, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
				pipe.Flush()
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxy.Close()
		if v := ReachGatewayStatus("http://10.0.0.5:8080", "k", proxy.URL, nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the proxied answer", v)
		}
		if !sawTunnel.Load() {
			t.Fatal("the inherited exemption bypassed the profile's proxy: no CONNECT reached it")
		}
	})
	t.Run("without a profile proxy an exempt gateway is dialed direct", func(t *testing.T) {
		t.Setenv("NO_PROXY", "127.0.0.1")
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:31337")
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer direct.Close()
		if v := ReachGatewayStatus(direct.URL, "k", "", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("verdict %+v, want the exempt gateway's own answer", v)
		}
	})
	t.Run("a stripped edge proxy is not carried", func(t *testing.T) {
		p := newStubProxy(t, nil)
		t.Setenv("HTTPS_PROXY", p.URL)
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer direct.Close()
		if v := ReachGatewayStatus("https://gateway.invalid", "k", "", []string{"HTTPS_PROXY"}, nil); v.Code != 0 {
			// Without a proxy the gateway.invalid name does not resolve: unconfirmed.
			_ = v
		}
		if hits := p.Hits(); hits != 0 {
			t.Fatalf("the stripped edge proxy saw %d request(s)", hits)
		}
	})
}

// TestReachProbesBypassAmbientProxyForLoopback pins #1290: with via empty and
// all six proxy env vars pointing at a hostile proxy, both plain ReachListing
// and strict ReachGatewayStatus dial a loopback bridge directly (0 proxy hits,
// key never leaves for the proxy) and a direct strict dial drops the tunnel.
func TestReachProbesBypassAmbientProxyForLoopback(t *testing.T) {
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
	t.Setenv("CCMORPH_REACH_BOUND", "5")

	t.Run("plain ReachListing", func(t *testing.T) {
		proxyHits.Store(0)
		if r := ReachListing(context.Background(), bridge.URL, "profile-canary-key", "", nil, nil); r != (Reach{}) {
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

	t.Run("direct strict dial drops the tunnel while proxied keeps it", func(t *testing.T) {
		proxyHits.Store(0)
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer direct.Close()
		if v := ReachGatewayStatus(direct.URL, "k", "", nil, nil); v != (GatewayVerdict{Code: 200}) {
			t.Fatalf("direct loopback strict status = %+v, want Code 200", v)
		}
		if hits := proxyHits.Load(); hits != 0 {
			t.Fatalf("direct loopback strict probe hit the proxy %d time(s)", hits)
		}

		var tunneled atomic.Bool
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				tunneled.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxy.Close()
		if v := ReachGatewayStatus("https://gw.example.invalid", "k", proxy.URL, nil, nil); v.Code == 0 && !tunneled.Load() {
			t.Fatalf("proxied strict status = %+v, want a CONNECT tunnel attempt", v)
		}
	})
}

func TestReachListingCancelsOnContext(t *testing.T) {
	t.Setenv("CCMORPH_REACH_BOUND", "10")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Reach, 1)
	go func() {
		done <- ReachListing(ctx, srv.URL, "k", "", nil, nil)
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("ReachListing did not reach server")
	}
	cancel()

	select {
	case r := <-done:
		if r != (Reach{}) {
			t.Fatalf("ReachListing after cancel = %+v, want empty Reach", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReachListing did not abort promptly on context cancel")
	}
}
