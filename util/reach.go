package util

import (
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
)

// reachProgressAfter and reachBound are the launch probe's patience: a
// progress line after one second, and no more than doctor's own five seconds
// before it gives up. CCMORPH_REACH_PROGRESS and CCMORPH_REACH_BOUND can shorten
// them for a test, never lengthen them (#260).
func reachProgressAfter() time.Duration {
	return min(envDuration("CCMORPH_REACH_PROGRESS", 1), time.Second)
}

// reachDefaultBound is doctor's own five seconds: the promise the progress
// line advertises and the bound a shortened one is told apart from.
const reachDefaultBound = 5 * time.Second

func reachBound() time.Duration { return min(envDuration("CCMORPH_REACH_BOUND", 5), reachDefaultBound) }

// reachRetryWindow is the window a second dial may take of the probe's shared
// deadline: left itself, or 0 for none. It reads the deadline alone, so a
// start the scheduler held (#935) can neither be credited nor start a dial
// after the deadline — the past-deadline and negative-flag dial the gate
// refused (#1021). Under a shortened bound — the test knob, never the product
// — today's rule stands: less than a second left is not worth a dial.
func reachRetryWindow(left, bound time.Duration) time.Duration {
	if left <= 0 {
		return 0
	}
	if bound < reachDefaultBound && left < time.Second {
		return 0
	}
	return left
}

// reachWaitDelay is the grace the probe gives curl to be reaped after it
// stops it at the bound (cmd.WaitDelay). A loaded scheduler can also delay
// Start, so the verdict may claim the bound plus this grace, never the
// scheduler's own delay (#891).
const reachWaitDelay = time.Second

func envDuration(name string, def float64) time.Duration {
	if d, err := EnvSeconds(os.Getenv, name, def); err == nil {
		return d
	}
	return time.Duration(def * float64(time.Second))
}

// ReachBoundSeconds is the give-up bound in whole seconds, for the progress
// line that says how long the wait can last.
func ReachBoundSeconds() int {
	return max(int((reachBound()+time.Second-1)/time.Second), 1)
}

// reachStart starts curl. A package var, like reachStop and connectProbe, so a
// test can hold the start the way a saturated scheduler does and prove the probe
// does not blame the gateway for it (#935).
var reachStart = func(cmd *exec.Cmd) error { return cmd.Start() }

// reachStop is the probe's stop: a timer that fires after d, what is left of
// the bound counted from the call. A package var, like connectProbe, so a test
// about what the probe reads from a curl it stopped can stop curl once its stub
// has answered, not when a loaded scheduler lets the timer win (#891).
var reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// reachProgressTick is the channel the probe's progress line waits on: the
// progress timer's own. A package var, like reachStop, so a test about what the
// probe says of an instant failure can hold the line back instead of racing a
// loaded scheduler; the bound tests keep the real timer and own when it fires
// (#891).
var reachProgressTick = func(t *time.Timer) <-chan time.Time { return t.C }

// Reach is what the launch's reachability probe met.
type Reach struct {
	Why    string // the cause in plain words, "" when the gateway answered or failed in a way WhyUnreachable cannot name
	Waited bool   // nothing answered within the bound: curl timed out, or was stopped at the bound
}

// GatewayVerdict is what a pre-cutover question to a destination gateway met.
// Code is the final HTTP status a completed header block carried, 0 when none
// completed; Why is the named cause of no answer, "" when no cause names it;
// Waited says the wait ran out. A caller that must not act on a guess reads
// Code == 0 as "unconfirmed", whichever reason left nothing behind.
type GatewayVerdict struct {
	Code   int
	Why    string
	Waited bool
}

// ReachGatewayStatus is the strict sibling of ReachListing for a caller that is
// about to end something it cannot un-end: the same request, route,
// timers, retry, progress and redaction as the launch's own question. HTTP
// proxies must establish a tunnel before any response can count. The
// answer must be something the endpoint actually sent — a completed HTTP header
// block whose final status line is read. The body is discarded, so a stalled
// transfer cannot hide a status that arrived, and a status that arrived is kept
// even when curl then timed out: it is the endpoint's own word, and it wins over
// a retry and over silence. Anything else — curl exiting 0 on nothing, an error
// status curl -f failed without a header block in hand, stray bytes, a probe the
// scheduler never started — leaves Code 0: an unconfirmed route, which a launch
// may go on beside and a hop must not switch onto.
func ReachGatewayStatus(base, key, via string, strip []string, progress func()) GatewayVerdict {
	return reachGatewayStatus(base, key, via, strip, progress, time.Now)
}

func reachGatewayStatus(base, key, via string, strip []string, progress func(), now func() time.Time) GatewayVerdict {
	r, code := reachRoute(base, key, via, strip, progress, now, true)
	return GatewayVerdict{Code: code, Why: r.Why, Waited: r.Waited}
}

// reachProbe is one launch question's shared setting: what to ask and the
// promise all its dials answer to, so a dial can state the whole probe's wait
// and never outlast its deadline.
type reachProbe struct {
	listing string // the listing request's URL, the launch's own shape
	config  string // curl's stdin config: the key, the profile's proxy route
	base    string // the gateway endpoint, for the sentence's host and port
	via     bool   // the request goes through the profile's own proxy
	tunnel  bool   // strict dial may use a proxy: emit --proxytunnel
	strict  bool   // only a completed header block is an answer (ReachGatewayStatus)
	env     []string
	start   time.Time     // when the probe began
	stopAt  time.Time     // the deadline every dial shares
	bound   time.Duration // the promise the progress line advertises
	now     func() time.Time
}

// ReachListing is the launch's early question to a gateway (#260): a listing
// request with doctor's bounds (two seconds to connect, five in all), so a
// gateway that never answers cannot hold a launch silent. The request is
// the launch listing's own shape, so a stub that answers the listing answers
// this. progress runs once, if the request is still running after
// reachProgressAfter. Any HTTP answer, an error status included, is an answer:
// Why is "". via is the profile's CCMORPH_UPSTREAM_PROXY: the probe admits a
// session, so it takes the session's own route, through netroute's rules
// (GH-580): the proxy it names even where an inherited NO_PROXY lists the
// gateway, or a direct dial where the gateway is loopback; empty or unusable,
// the environment's resolution stands, exemptions included. strip names
// environment keys the request must not carry (the Remote Control edge's
// proxy, which a named profile never dials through).
//
// One connect timeout inside the bound is not yet the silence a launch ends a
// turn on (#1021): a route that was down for two seconds and back a second
// later lost a turn whose retry 11 s later succeeded, on the sentence "after
// 2 seconds" — three fifths of the promised bound never spent. A dial whose
// own connect timeout fires while the probe's window is still open is answered
// by a second dial given the rest of that window whole; the question, however
// many dials, stays inside the bound the progress line advertised.
func ReachListing(base, key, via string, strip []string, progress func()) Reach {
	return reachListing(base, key, via, strip, progress, time.Now)
}

// Use one clock for the shared deadline and every dial's elapsed time.
func reachListing(base, key, via string, strip []string, progress func(), now func() time.Time) Reach {
	r, _ := reachRoute(base, key, via, strip, progress, now, false)
	return r
}

// reachRoute asks the gateway the launch's question once, or twice when one
// dial's own connect timeout spent its bound inside a window still open
// and returns what the probe met plus the final HTTP status a strict
// dial read. strict keeps only a completed header block as an answer: see
// ReachGatewayStatus.
func reachRoute(base, key, via string, strip []string, progress func(), now func() time.Time, strict bool) (Reach, int) {
	start := now()
	bound := reachBound()
	listing := ctxwindow.APIURL(base, "/v1/models?limit=1000")
	config, viaProxy := keyedConfig(key), false
	u, uErr := url.Parse(listing)
	exempt := uErr == nil && netroute.Exempt(u)
	proxy := netroute.Parse(via)
	switch {
	case proxy != nil && (uErr != nil || !netroute.Loopback(u)):
		// The profile's explicit route wins over an inherited NO_PROXY
		// exemption for ordinary clients; curl would otherwise bypass the
		// named proxy, so clear its exemption list for this request. Loopback
		// still dials direct: a proxy cannot reach this machine's 127.0.0.1.
		// On curl's stdin, never its argv: the proxy URL may carry a password.
		config += "proxy = \"" + escCred(proxy.String()) + "\"\n"
		config += "noproxy = \"\"\n"
		viaProxy = true
	case exempt:
		// No explicit profile route: the environment's own exemption stands.
		// Bypass any ambient proxy (curl does not exempt numeric loopback from
		// all_proxy/http_proxy) whether or not the profile names a via proxy (#1290).
		config += "noproxy = \"*\"\n"
	}
	var env []string
	if len(strip) > 0 {
		env = slices.DeleteFunc(os.Environ(), func(e string) bool {
			k, _, _ := strings.Cut(e, "=")
			return slices.Contains(strip, k)
		})
	}
	// progress is the probe's promise, not one dial's: one line after one
	// second of the whole question, even when the probe asks it twice.
	if progress != nil {
		ask, said := progress, false
		progress = func() {
			if !said {
				said = true
				ask()
			}
		}
	}
	// curl is stopped with a twentieth of the bound to spare, so the probe has
	// returned, curl reaped, within the bound: never later than doctor's own
	// request, in one dial or two.
	tunnel := strict && (viaProxy || (!exempt && hasEnvProxy(env)))
	p := reachProbe{listing: listing, config: config, base: base, via: viaProxy, tunnel: tunnel, env: env, strict: strict,
		start: start, stopAt: start.Add(bound - bound/20), bound: bound, now: now}
	r, code, again := reachDial(p, min(bound, 2*time.Second), bound, false, progress)
	if again <= 0 {
		return r, code
	}
	r, code, _ = reachDial(p, again, again, true, progress)
	return r, code
}

// hasEnvProxy reports whether any curl proxy variable is non-empty in env
// (or the current process environment when env is nil).
func hasEnvProxy(env []string) bool {
	if env == nil {
		for _, k := range profile.ProxyEnv {
			if os.Getenv(k) != "" {
				return true
			}
		}
		return false
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && v != "" && slices.Contains(profile.ProxyEnv, k) {
			return true
		}
	}
	return false
}

// reachDial asks the gateway once, curl's connect bound and total window as
// given, inside the probe p's shared deadline, and says what the probe would
// report if this dial ended it. again is the window of a second dial, 0 for
// none: it is set only when the dial's own connect timeout ended it — curl's
// 28, not the probe's stop, which has no time left to ask with — and the
// shared deadline still holds time (reachRetryWindow, #1021). retryAfter says
// this dial is that second dial: its silence is the whole probe's, so the
// sentence counts the probe's wait, never curl's count of one dial.
func reachDial(p reachProbe, connect, window time.Duration, retryAfter bool, progress func()) (r Reach, code int, again time.Duration) {
	// -D - writes the response headers to stdout the moment they arrive and
	// -N keeps curl from holding them back, so a gateway that has begun to
	// answer is seen before the probe stops curl; real curl holds a short body
	// until the transfer ends. A proxy's own CONNECT reply is not the gateway's
	// answer and stays out (--suppress-connect-headers). A strict probe sends
	// the body away (-o): what the endpoint sent is in the headers, and a body
	// that never finishes must not bury a status that did.
	args := []string{"-sS", "-f", "-N", "-D", "-", "--suppress-connect-headers",
		"--connect-timeout", seconds(connect), "--max-time", seconds(window)}
	config := p.config
	if p.strict {
		// Forwarded HTTP responses do not identify their sender. Require a
		// tunnel when a proxy may be in play so a proxy's refusal cannot look
		// like a destination response; a direct dial drops --proxytunnel (#1290).
		if p.tunnel {
			args = append(args, "--proxytunnel")
		}
		args = append(args, "-o", os.DevNull)
	}
	if p.strict && strings.Contains(p.listing, "@") {
		// The endpoint URL itself can carry credentials. Keep it off argv
		// even if a malformed URL prevents identifying its userinfo.
		config += "url = \"" + escCred(p.listing) + "\"\n"
	} else {
		args = append(args, p.listing)
	}
	args = append(args, "-H", "anthropic-version: 2023-06-01")
	cmd := curlCmd(config, args)
	var complaint strings.Builder
	got := httpBlocks{keep: p.strict}
	cmd.Stdout, cmd.Stderr = &got, &complaint
	cmd.WaitDelay = reachWaitDelay
	if p.env != nil {
		cmd.Env = p.env
	}
	dialStart := p.now()
	if err := reachStart(cmd); err != nil {
		return Reach{}, 0, 0
	}
	// The stop is the call's deadline, as it always was; requestStart is when
	// the request could first run. cmd.Start blocks through the scheduler's
	// fork/exec, and a starved host can hold it past the whole bound, leaving
	// the request none of its window — the loaded gate's red: a 136 ms start
	// against a 142 ms window left 38 ms of curl's own run and no answer
	// (#935). That is the scheduler's time, not the gateway's silence, so the
	// stop below withholds its verdict when less than half the window was left.
	requestStart := p.now()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Both timers count from the call, not from curl's start.
	tick := time.NewTimer(reachProgressAfter() - p.now().Sub(p.start))
	defer tick.Stop()
	ticked := reachProgressTick(tick)
	stop, stopTimer := reachStop(p.stopAt.Sub(p.now()))
	defer stopTimer()
	killed, told := false, false
	var err error
	for waiting := true; waiting; {
		select {
		case err = <-done:
			waiting = false
		case <-ticked:
			if !told && progress != nil {
				progress()
			}
			told = true
		case <-stop:
			killed = true
			cmd.Process.Kill()
		}
	}
	// curl's own exit, never the stop's assumption: a probe the scheduler held
	// across its stop wakes after curl has answered, and rewriting that answer
	// as the stop's signal ended a healthy launch on the gateway-down class
	// (#947). ProcessState carries the exit even when Wait returned
	// ErrWaitDelay over a pipe a surviving child held.
	exit := exitOf(err)
	if state := cmd.ProcessState; state != nil {
		exit = state.ExitCode()
	}
	// A strict dial's only proof is the endpoint's own word: the status line of
	// a completed header block, kept however the transfer ended — it wins over
	// the retry below and over silence. Nothing else answers it: not curl
	// leaving 0, not the status curl -f complained about with no block in
	// hand, not a byte of body.
	if p.strict {
		if code = got.code; code != 0 {
			return Reach{}, code, 0
		}
	} else {
		if err == nil {
			return Reach{}, 0, 0
		}
		if exit == 22 || refused.MatchString(complaint.String()) {
			return Reach{}, 0, 0 // an HTTP status is an answer
		}
		if m := bytesReceived.FindStringSubmatch(complaint.String()); m != nil && m[1] != "0" {
			return Reach{}, 0, 0 // a slow answer is still an answer: the listing's own wait judges it
		}
		if got.count > 0 {
			// the gateway had begun to answer — its headers are in hand — no matter
			// whose timeout ended curl: ours, or its own with a count of zero body
			// bytes (low speed, --max-time just beating the stop).
			return Reach{}, 0, 0
		}
	}
	// A stop that left the request less than half its window never gave it a
	// fair hearing: the scheduler spent the rest before curl could run, so
	// there is no evidence of silence to name. The launch goes on and the
	// adapter's and listing's own bounds judge the route; naming the gateway
	// dead here was the false timeout of a healthy endpoint under load — a
	// loaded run measured a 136 ms start against a 142 ms window, the stop
	// firing with 38 ms run and no answer (#935). The window is this dial's:
	// a retry held by the same scheduler owes the probe no verdict either.
	if killed && p.stopAt.Sub(requestStart) < p.stopAt.Sub(dialStart)/2 {
		return Reach{}, 0, 0
	}
	words := complaint.String()
	if retryAfter && (exit == 28 || exit == -1) {
		words = "" // the whole probe's wait counts, not one dial's curl count (#1021)
	}
	why := whyUnreachableWithin(p.base, exit, words, p.now().Sub(p.start), p.via, p.bound+reachWaitDelay)
	// A dial's own connect timeout spent the connect bound, not the promise:
	// the second dial gets what the shared deadline still holds (#1021).
	if !retryAfter && exit == 28 {
		again = reachRetryWindow(p.stopAt.Sub(p.now()), p.bound)
	}
	return Reach{Why: why, Waited: why != "" && (exit == 28 || exit == -1)}, 0, again
}

// seconds is a duration as curl's timeout flags spell it: "2", or "0.5".
func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
}
