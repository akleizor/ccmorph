package util

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/wire"
)

// PrivateNetworkAdvice rides only on the no-answer sentence: a gateway that
// never answers is the one cause a private network the person has not joined
// explains (#260).
const PrivateNetworkAdvice = "(if it is an internal endpoint, connect your private network and try again)"

// WhyUnreachable names why a request to endpoint got no HTTP answer, from the
// typed error the transport returned and how long the request ran: name not
// found, connection refused, secure connection failed, or no answer. It
// returns "" for any error it cannot name, so the caller keeps its own words.
// The host and port come from the redacted URL, never the raw one, so a
// credential in the URL cannot reach the sentence (#260).
func WhyUnreachable(endpoint string, err error, waited time.Duration) string {
	return whyUnreachableWithin(endpoint, err, waited, false, 0)
}

// whyUnreachableWithin is whyUnreachable with viaProxy (the caller sent the
// request through a proxy of its own choosing) and claim, the longest wait the
// caller's own progress line promised and its grace allow: 0 when the caller
// promised none. waited counts from the call, so scheduler delay can carry it
// past that promise; the sentence then states no more than claim, never a number
// the launch never advertised (#891).
func whyUnreachableWithin(endpoint string, err error, waited time.Duration, viaProxy bool, claim time.Duration) string {
	if err == nil {
		return ""
	}
	var re *redactedError
	if errors.As(err, &re) && re.viaProxy {
		viaProxy = true
	}
	host, port := hostPort(endpoint)
	where := ""
	if host != "" {
		where = host + " port " + port
	}
	at := func(cause string) string {
		if where == "" {
			return cause
		}
		return cause + ": " + where
	}
	noAnswer := func(detail string) string {
		s := "no answer"
		if where != "" {
			s += " from " + where
		}
		return s + detail + " " + PrivateNetworkAdvice
	}
	var dns *net.DNSError
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var recErr tls.RecordHeaderError
	var tunnel *tunnelRefused
	switch {
	case errors.As(err, &tunnel):
		// The proxy spoke, never the destination: nothing to say about the route.
		return ""
	case errors.As(err, &dns):
		return at("name not found")
	case errors.Is(err, syscall.ECONNREFUSED):
		if viaProxy {
			return noAnswer("")
		}
		return at("connection refused")
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		if viaProxy {
			return noAnswer("")
		}
		return noAnswer(": there is no network route to it")
	case errors.As(err, &certErr), errors.As(err, &hostErr), errors.As(err, &authErr), errors.As(err, &recErr),
		errors.Is(err, http.ErrSchemeMismatch), isTLSError(err):
		return at("secure connection failed")
	case isTimeout(err):
		n := max(int((waited+time.Second/2)/time.Second), 1)
		if claim > 0 {
			n = min(n, max(int((claim+time.Second/2)/time.Second), 1))
		}
		unit := "seconds"
		if n == 1 {
			unit = "second"
		}
		return noAnswer(fmt.Sprintf(" after %d %s", n, unit))
	case viaProxy:
		// The proxy was the only door: nothing it met says the gateway refused.
		return noAnswer("")
	}
	return ""
}

// isTimeout reports whether err is a timeout of any layer, staying inside the
// net.Error contract rather than matching strings.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}

// isTLSError reports whether any layer of err is a TLS handshake or alert
// failure, so an untrusted or incompatible secure connection is named as one.
func isTLSError(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if _, ok := e.(tls.AlertError); ok {
			return true
		}
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return true
	}
	msg := err.Error()
	// Go's transport wraps handshake failures in *tls.CertificateVerificationError
	// or returns opaque record errors; a crypto/x509 failure surfaces through
	// those. Any remaining tls: error prefix is a handshake complaint.
	return strings.HasPrefix(msg, "tls: ") || strings.Contains(msg, ": tls: ")
}

// hostPort is the host and port a URL dials, read from profile.RedactURL's
// output and never from the raw URL: a password may open on digits and hold a
// /, which Go would read as this host's port (alice:2024/ss@proxy:3128). The
// port is the scheme's default when the URL names none; "" when no host is
// left after redaction.
func hostPort(endpoint string) (host, port string) {
	u, err := url.Parse(profile.RedactURL(endpoint))
	if err != nil || u.Hostname() == "" {
		return "", ""
	}
	port = u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return u.Hostname(), port
}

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

// reachGrace is the grace the verdict may claim beyond the promised bound for
// scheduler delay around the stop (#891).
const reachGrace = time.Second

func envDuration(name string, def float64) time.Duration {
	if d, err := wire.EnvSeconds(os.Getenv, name, def); err == nil {
		return d
	}
	return time.Duration(def * float64(time.Second))
}

// ReachBoundSeconds is the give-up bound in whole seconds, for the progress
// line that says how long the wait can last.
func ReachBoundSeconds() int {
	return max(int((reachBound()+time.Second-1)/time.Second), 1)
}

// reachStop is the probe's stop: a timer that fires after d, what is left of
// the bound counted from the call. A package var so a test can own when the
// stop fires instead of racing a loaded scheduler.
var reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// reachProgressTick is the channel the probe's progress line waits on: the
// progress timer's own. A package var so a test about what the probe says of an
// instant failure can hold the line back instead of racing a loaded scheduler.
var reachProgressTick = func(t *time.Timer) <-chan time.Time { return t.C }

// reachStart is the dial seam: it launches one exchange and returns the
// channel its answer arrives on. A test may script how long the launch takes
// and what answer arrives, so a loaded scheduler cannot move the sentence a
// test pins.
var reachStart = func(ctx context.Context, nr nativeRequest) <-chan nativeResponse {
	ch := make(chan nativeResponse, 1)
	go func() { ch <- nr.do(ctx) }()
	return ch
}

// Reach is what the launch's reachability probe met.
type Reach struct {
	Why    string // the cause in plain words, "" when the gateway answered or failed in a way WhyUnreachable cannot name
	Waited bool   // nothing answered within the bound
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
// about to end something it cannot un-end: the same request, route, timers,
// retry, progress and redaction as the launch's own question. A forward proxy
// must establish a tunnel before any response can count. The answer must be
// something the endpoint actually sent — a completed HTTP header block whose
// final status is read. The body is discarded, so a stalled transfer cannot
// hide a status that arrived, and a status that arrived is kept even when the
// call is then cut at the bound. Anything else — a proxy's own refusal, a
// failed handshake, silence — leaves Code 0: an unconfirmed route, which a
// launch may go on beside and a hop must not switch onto.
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
	key     string // the credential sent in-process, never on a command line
	base    string // the gateway endpoint, for the sentence's host and port
	via     *url.URL
	proxy   bool // the request goes through the profile's own proxy
	tunnel  bool // strict dial must tunnel through any forward proxy
	strict  bool // only a completed header block is an answer (ReachGatewayStatus)
	strip   []string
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
// dial's own connect timeout spent its budget inside a window still open
// and returns what the probe met plus the final HTTP status a strict
// dial read. strict keeps only a completed header block as an answer: see
// ReachGatewayStatus.
func reachRoute(base, key, via string, strip []string, progress func(), now func() time.Time, strict bool) (Reach, int) {
	start := now()
	bound := reachBound()
	listing := listingURL(base)
	proxy := netroute.Parse(via)
	viaProxy := proxy != nil && !IsLoopbackURL(listing)
	if !viaProxy {
		proxy = nil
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
	// The dial is stopped with a twentieth of the bound to spare, so the probe
	// has returned, sockets closed, within the bound: never later than doctor's
	// own request, in one dial or two.
	tunnel := strict && (viaProxy || (!netroute.ExemptURL(listing) && hasEnvProxy(strip)))
	p := reachProbe{listing: listing, key: key, base: base, via: proxy, proxy: viaProxy || tunnel, tunnel: tunnel, strip: strip, strict: strict,
		start: start, stopAt: start.Add(bound - bound/20), bound: bound, now: now}
	r, code, again := reachDial(p, min(bound, 2*time.Second), bound, false, progress)
	if again <= 0 {
		return r, code
	}
	r, code, _ = reachDial(p, again, again, true, progress)
	return r, code
}

// hasEnvProxy reports whether any proxy variable is non-empty in the current
// environment apart from the stripped names.
func hasEnvProxy(strip []string) bool {
	getenv := envGetenv(strip)
	for _, k := range profile.ProxyEnv {
		if getenv(k) != "" {
			return true
		}
	}
	return false
}

// reachDial asks the gateway once, the connect bound and total window as given,
// inside the probe p's shared deadline, and says what the probe would report if
// this dial ended it. again is the window of a second dial, 0 for none: it is
// set only when the dial's own connect timeout ended it and the shared deadline
// still holds time (reachRetryWindow, #1021). retryAfter says this dial is that
// second dial: its silence is the whole probe's, so the sentence counts the
// probe's wait, never one dial's.
func reachDial(p reachProbe, connect, window time.Duration, retryAfter bool, progress func()) (r Reach, code int, again time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nr := nativeRequest{
		URL:     p.listing,
		Headers: listingHeaders(p.key, "anthropic-version: 2023-06-01"),
		via:     p.via,
		strip:   p.strip,
		connect: connect,
		window:  window,
		tunnel:  p.tunnel,
	}
	// A strict probe keeps only the status: the body is discarded, so a stalled
	// transfer cannot hide a status that arrived. Both probes read any response
	// headers as an answer.
	answered := reachStart(ctx, nr)
	requestStart := p.now()
	tick := time.NewTimer(reachProgressAfter() - requestStart.Sub(p.start))
	defer tick.Stop()
	ticked := reachProgressTick(tick)
	stop, stopTimer := reachStop(p.stopAt.Sub(requestStart))
	defer stopTimer()
	killed, told := false, false
	var res nativeResponse
	for waiting := true; waiting; {
		select {
		case res = <-answered:
			waiting = false
		case <-ticked:
			if !told && progress != nil {
				progress()
			}
			told = true
		case <-stop:
			killed = true
			cancel()
			res = <-answered
			waiting = false
		}
	}
	// An answer is the endpoint's own word, whatever ended the transfer.
	if p.strict {
		if res.answered && res.status > 0 {
			return Reach{}, res.status, 0
		}
	} else if res.answered {
		return Reach{}, 0, 0
	}
	// A stop that left the request less than half its window never gave it a
	// fair hearing: the scheduler spent the rest before the request could run,
	// so there is no evidence of silence to name (#935).
	if killed && p.stopAt.Sub(requestStart) < p.stopAt.Sub(p.start)/2 {
		return Reach{}, 0, 0
	}
	err := res.err
	if killed && (err == nil || errors.Is(err, context.Canceled)) {
		err = context.DeadlineExceeded
	}
	waited := p.now().Sub(p.start)
	why := whyUnreachableWithin(p.base, err, waited, p.proxy, p.bound+reachGrace)
	if why == "" {
		return Reach{}, 0, 0
	}
	// A dial's own connect timeout spent the connect bound, not the promise:
	// the second dial gets what the shared deadline still holds (#1021).
	if !retryAfter && res.connectTimed && !killed {
		again = reachRetryWindow(p.stopAt.Sub(p.now()), p.bound)
	}
	return Reach{Why: why, Waited: isTimeout(err)}, 0, again
}

// ProbeListing is the never-failing probe behind doctor's route checks and the
// launch's native key check (#255): the body and the HTTP status, "000" when
// nothing answered. Each header is sent as a request header, so a native
// Anthropic check can ask for a version the way the launch route does.
func ProbeListing(base, key string, headers ...string) (body, code string) {
	body, code, _ = probeListing(base, key, false, headers)
	return body, code
}

// ProbeListingWhy is ProbeListing with why: when nothing answered (code "000"
// or ""), the cause in plain words, "" when WhyUnreachable cannot name it
// (#260). doctor's gateway row and the launch's route check read it.
func ProbeListingWhy(base, key string, headers ...string) (body, code, why string) {
	return probeListing(base, key, true, headers)
}

func probeListing(base, key string, name bool, headers []string) (body, code, why string) {
	start := time.Now()
	res := nativeRequest{
		URL:     listingURL(base),
		Headers: listingHeaders(key, headers...),
		connect: 2 * time.Second,
		window:  5 * time.Second,
	}.do(context.Background())
	if res.answered && res.status > 0 {
		return undisguise(string(res.body)), fmt.Sprintf("%03d", res.status), ""
	}
	if name {
		why = WhyUnreachable(base, res.err, time.Since(start))
	}
	return "", "000", why
}

// ProbeStatus is what a probe's HTTP status says about the credential it
// offered — the verdict, not the answer itself.
type ProbeStatus int

const (
	ProbeAccepted ProbeStatus = iota // a 2xx: the credential was taken
	ProbeRejected                    // 401 or 403: the credential was refused
	ProbeSilent                      // "000" or "": nothing answered
	ProbeOther                       // any other status: no verdict on the credential
)

// ProbeVerdict is the status switch every probe of a credential reads, spelled
// once (#488 gave it one copy in cli; #516 moved it down so doctor's four route
// checks read the same one): a 2xx accepts, 401/403 rejects, "000" or empty
// says nothing answered, and anything else is an answer that is no verdict on
// the credential — #255, #286 and #374 all landed in one of this switch's
// copies. The probe that produces the code stays each caller's own, with the
// header set its branch needs: a native endpoint is asked with the
// anthropic-version header its route sends, a gateway with none, doctor's own
// request.
func ProbeVerdict(code string) ProbeStatus {
	switch {
	case strings.HasPrefix(code, "2") && len(code) == 3:
		return ProbeAccepted
	case code == "401" || code == "403":
		return ProbeRejected
	case code == "000" || code == "":
		return ProbeSilent
	default:
		return ProbeOther
	}
}

// probeStatusToken is the never-failing check of a Claude OAuth token: the
// HTTP status of a Bearer-only listing request to Anthropic, "000" when nothing
// answered. An x-api-key header is never sent, because the launch that spends
// this token sends none.
func probeStatusToken(token string) (code string) {
	res := nativeRequest{
		URL:     listingURL("https://api.anthropic.com"),
		Headers: [][2]string{{"Authorization", "Bearer " + token}, {"anthropic-version", "2023-06-01"}},
		connect: 2 * time.Second,
		window:  5 * time.Second,
	}.do(context.Background())
	if res.answered && res.status > 0 {
		return fmt.Sprintf("%03d", res.status)
	}
	return "000"
}
