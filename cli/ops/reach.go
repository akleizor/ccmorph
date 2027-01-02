package ops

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

	"github.com/akleizor/ccmorph/cli/store"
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
// found, connection refused, secure connection failed, or no answer.
func WhyUnreachable(endpoint string, err error, waited time.Duration) string {
	return whyUnreachableWithin(endpoint, err, waited, false, 0)
}

func whyUnreachableWithin(endpoint string, err error, waited time.Duration, viaProxy bool, claim time.Duration) string {
	if err == nil {
		return ""
	}
	var vp interface{ ViaProxy() bool }
	if errors.As(err, &vp) && vp.ViaProxy() {
		viaProxy = true
	}
	where := ""
	if u, err := url.Parse(profile.RedactURL(endpoint)); err == nil && u.Hostname() != "" {
		port := u.Port()
		if port == "" {
			port = "80"
			if u.Scheme == "https" {
				port = "443"
			}
		}
		where = u.Hostname() + " port " + port
	}
	at := func(cause string) string { return appendReachLocation(cause, ": ", where) }
	noAnswer := func(detail string) string {
		return appendReachLocation("no answer", " from ", where) + detail + " " + PrivateNetworkAdvice
	}
	var dns *net.DNSError
	var tunnel interface{ TunnelRefused() bool }
	switch {
	case errors.As(err, &tunnel) && tunnel.TunnelRefused():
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
	case isTLSFailure(err):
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
		return noAnswer("")
	}
	return ""
}

func appendReachLocation(cause, sep, where string) string {
	if where == "" {
		return cause
	}
	return cause + sep + where
}
func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}

func isTLSFailure(err error) bool {
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var recErr tls.RecordHeaderError
	if errors.As(err, &certErr) || errors.As(err, &hostErr) ||
		errors.As(err, &authErr) || errors.As(err, &recErr) ||
		errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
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
	return strings.HasPrefix(msg, "tls: ") || strings.Contains(msg, ": tls: ")
}
func reachProgressAfter() time.Duration {
	return min(wire.EnvDuration("CCMORPH_REACH_PROGRESS", 1), time.Second)
}

const reachDefaultBound = 5 * time.Second

func reachBound() time.Duration {
	return min(wire.EnvDuration("CCMORPH_REACH_BOUND", 5), reachDefaultBound)
}

func reachRetryWindow(left, bound time.Duration) time.Duration {
	if left <= 0 {
		return 0
	}
	if bound < reachDefaultBound && left < time.Second {
		return 0
	}
	return left
}

const reachGrace = time.Second

// ReachBoundSeconds is the give-up bound in whole seconds, for the progress
// line that says how long the wait can last.
func ReachBoundSeconds() int {
	return max(int((reachBound()+time.Second-1)/time.Second), 1)
}

var reachStop = func(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

var reachProgressTick = func(t *time.Timer) <-chan time.Time { return t.C }

var reachStart = func(ctx context.Context, nr store.NativeReq) <-chan store.NativeResp {
	ch := make(chan store.NativeResp, 1)
	go func() { ch <- nr.Do(ctx) }()
	return ch
}

// Reach is what the launch's reachability probe met.
type Reach struct {
	Why    string
	Waited bool
}

// GatewayVerdict is what a pre-cutover question to a destination gateway met.
type GatewayVerdict struct {
	Code int
	Why  string
}

// ReachGatewayStatus is the strict sibling of ReachListing for a caller that is
// about to end something it cannot un-end.
func ReachGatewayStatus(base, key, via string, strip []string, progress func()) GatewayVerdict {
	r, code := reachRoute(context.Background(), base, key, via, strip, progress, time.Now, true)
	return GatewayVerdict{Code: code, Why: r.Why}
}

type reachProbe struct {
	listing string
	key     string
	base    string
	via     *url.URL
	proxy   bool
	tunnel  bool
	strict  bool
	strip   []string
	start   time.Time
	stopAt  time.Time
	bound   time.Duration
	now     func() time.Time
}

// ReachListing is the launch's early question to a gateway (#260).
func ReachListing(ctx context.Context, base, key, via string, strip []string, progress func()) Reach {
	return reachListing(ctx, base, key, via, strip, progress, time.Now)
}

func reachListing(ctx context.Context, base, key, via string, strip []string, progress func(), now func() time.Time) Reach {
	r, _ := reachRoute(ctx, base, key, via, strip, progress, now, false)
	return r
}

func reachRoute(ctx context.Context, base, key, via string, strip []string, progress func(), now func() time.Time, strict bool) (Reach, int) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := now()
	bound := reachBound()
	listing := listingURL(base)
	proxy := netroute.Parse(via)
	viaProxy := proxy != nil && !IsLoopbackURL(listing)
	if !viaProxy {
		proxy = nil
	}
	if progress != nil {
		ask, said := progress, false
		progress = func() {
			if !said {
				said = true
				ask()
			}
		}
	}
	tunnel := strict && (viaProxy || (!netroute.ExemptURL(listing) && hasEnvProxy(strip)))
	p := reachProbe{listing: listing, key: key, base: base, via: proxy, proxy: viaProxy || tunnel, tunnel: tunnel, strip: strip, strict: strict,
		start: start, stopAt: start.Add(bound - bound/20), bound: bound, now: now}
	r, code, again := reachDial(ctx, p, min(bound, 2*time.Second), bound, false, progress)
	if again <= 0 || ctx.Err() != nil {
		return r, code
	}
	r, code, _ = reachDial(ctx, p, again, again, true, progress)
	return r, code
}

func hasEnvProxy(strip []string) bool {
	getenv := store.EnvGetenv(strip)
	for _, k := range profile.ProxyEnv() {
		if getenv(k) != "" {
			return true
		}
	}
	return false
}

func reachDial(ctx context.Context, p reachProbe, connect, window time.Duration, retryAfter bool, progress func()) (r Reach, code int, again time.Duration) {
	if ctx.Err() != nil {
		return Reach{}, 0, 0
	}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	nr := store.NativeReq{
		URL:     p.listing,
		Headers: listingHeaders(p.key, wire.AnthropicVersionHeader),
		Via:     p.via,
		Strip:   p.strip,
		Connect: connect,
		Window:  window,
		Tunnel:  p.tunnel,
	}
	answered := reachStart(dialCtx, nr)
	requestStart := p.now()
	tick := time.NewTimer(reachProgressAfter() - requestStart.Sub(p.start))
	defer tick.Stop()
	ticked := reachProgressTick(tick)
	stop, stopTimer := reachStop(p.stopAt.Sub(requestStart))
	defer stopTimer()
	res, killed := awaitReach(answered, ticked, stop, cancel, progress)
	if ctx.Err() != nil {
		return Reach{}, 0, 0
	}
	return finishReachDial(p, res, killed, requestStart, retryAfter)
}

func finishReachDial(p reachProbe, res store.NativeResp, killed bool, requestStart time.Time, retryAfter bool) (r Reach, code int, again time.Duration) {
	if p.strict {
		if res.Answered && res.Status > 0 {
			return Reach{}, res.Status, 0
		}
	} else if res.Answered {
		return Reach{}, 0, 0
	}
	if killed && p.stopAt.Sub(requestStart) < p.stopAt.Sub(p.start)/2 {
		return Reach{}, 0, 0
	}
	err := res.Err
	if killed && (err == nil || errors.Is(err, context.Canceled)) {
		err = context.DeadlineExceeded
	}
	waited := p.now().Sub(p.start)
	why := whyUnreachableWithin(p.base, err, waited, p.proxy, p.bound+reachGrace)
	if why == "" {
		return Reach{}, 0, 0
	}
	if !retryAfter && res.ConnectTimed && !killed {
		again = reachRetryWindow(p.stopAt.Sub(p.now()), p.bound)
	}
	return Reach{Why: why, Waited: isTimeout(err)}, 0, again
}

func awaitReach(answered <-chan store.NativeResp, ticked, stop <-chan time.Time, cancel context.CancelFunc, progress func()) (store.NativeResp, bool) {
	killed, told := false, false
	var res store.NativeResp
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
	return res, killed
}

func probeVia(base, via string) *url.URL {
	proxy := netroute.Parse(via)
	if proxy == nil || IsLoopbackURL(listingURL(base)) {
		return nil
	}
	return proxy
}

// ProbeListing is the never-failing probe behind doctor's route checks and the
// launch's native key check (#255): the body and HTTP status, "000" when nothing
// answered.
func ProbeListing(base, key string, headers ...string) (body, code string) {
	return ProbeListingVia(base, key, "", nil, headers...)
}

// ProbeListingVia is ProbeListing routed through an explicit profile proxy
// (via) when non-empty and the target is non-loopback, with strip dropped from
// ambient proxy lookups.
func ProbeListingVia(base, key, via string, strip []string, headers ...string) (body, code string) {
	body, code, _ = ProbeListingWhyVia(base, key, via, strip, headers...)
	return body, code
}

// ProbeListingWhy is ProbeListing with why: when nothing answered (code "000"
// or ""), the cause in plain words, "" when WhyUnreachable cannot name it (#260).
func ProbeListingWhy(base, key string, headers ...string) (body, code, why string) {
	return ProbeListingWhyVia(base, key, "", nil, headers...)
}

// ProbeListingWhyVia is ProbeListingWhy routed through via with strip dropped
// from ambient proxy lookups.
func ProbeListingWhyVia(base, key, via string, strip []string, headers ...string) (body, code, why string) {
	start := time.Now()
	res := store.NativeReq{
		URL:     listingURL(base),
		Headers: listingHeaders(key, headers...),
		Via:     probeVia(base, via),
		Strip:   strip,
		Connect: 2 * time.Second,
		Window:  5 * time.Second,
	}.Do(context.Background())
	if res.Answered && res.Status > 0 {
		return undisguise(string(res.Body)), fmt.Sprintf("%03d", res.Status), ""
	}
	return "", "000", WhyUnreachable(base, res.Err, time.Since(start))
}

// ProbeStatus is what a probe's HTTP status says about the credential it offered.
type ProbeStatus int

const (
	ProbeAccepted ProbeStatus = iota
	ProbeRejected
	ProbeSilent
	ProbeOther
)

// ProbeVerdict is the status switch every probe of a credential reads.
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
