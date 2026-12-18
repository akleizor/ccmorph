package ctxwindow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// OvershootChars is what an opt-in probe sends: characters, NOT a token count.
	OvershootChars = 6_000_000
	probeTimeout   = 10
	listTimeout    = 5
	runTimeout     = 30
)

// Request is one HTTP exchange.
type Request struct {
	Method, URL string
	Header      [][2]string
	Body        []byte
}

// HTTPError is urllib.error.HTTPError: a response with a status of 400 or more.
type HTTPError struct {
	Code int
	Body []byte
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP Error %d", e.Code) }

// URLError is urllib.error.URLError: the request never produced a response.
type URLError struct{ Reason error }

func (e *URLError) Error() string { return "<urlopen error " + reasonText(e.Reason) + ">" }
func (e *URLError) Unwrap() error { return e.Reason }

// errnoText is the system's message for errno, capitalised as Python's OSError prints it.
func errnoText(errno syscall.Errno) string {
	msg := []rune(errno.Error())
	msg[0] = unicode.ToUpper(msg[0])
	return fmt.Sprintf("[Errno %d] %s", int(errno), string(msg))
}

func reasonText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errnoText(errno)
	}
	return err.Error()
}

// crossOriginError is a refused redirect; urllib raises it as a URLError whose
// reason is text, which asStr() shows inside <urlopen error ...>.
type crossOriginError struct{ msg string }

func (e *crossOriginError) Error() string { return e.msg }

// Opener performs requests; tests substitute their own.
type Opener interface {
	Open(ctx context.Context, req Request, timeout time.Duration) ([]byte, error)
}

// waitTimer is the part of *time.Timer the per-wait timeout drives; tests
// substitute a fake clock through afterFunc.
type waitTimer interface {
	Reset(time.Duration) bool
	Stop() bool
}

// afterFunc arms the per-wait idle timer. Production uses time.AfterFunc;
// tests replace it with a fake clock so no wait depends on wall time.
var afterFunc = func(d time.Duration, f func()) waitTimer { return time.AfterFunc(d, f) }

type sameOriginClient struct{ client *http.Client }

func origin(u *url.URL) string { return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) }

// BuildOpener never carries the credential to another origin: Go, like urllib,
// copies request headers (x-api-key included) onto a redirect, so a cross-origin
// redirect fails as a transport error and a same-origin one is followed. It
// reads HTTPS_PROXY/NO_PROXY from the environment, so an ambient proxy exported
// by whatever bridge the operator runs reaches the probe unchanged.
func BuildOpener() Opener {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyFromEnvironment
	return &sameOriginClient{&http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if origin(req.URL) != origin(via[0].URL) {
				return &crossOriginError{fmt.Sprintf("cross-origin redirect refused: %s -> %s", via[len(via)-1].URL, req.URL)}
			}
			return nil
		},
	}}
}

// progress resets the idle timer whenever bytes move, so the timeout bounds
// each wait on the socket (connect, the headers, the first body byte, every
// read) the way urllib's timeout did, not the whole exchange. The run's own deadline still arrives
// through ctx and bounds the total.
type progress struct {
	io.ReadCloser
	timer waitTimer
	idle  time.Duration
}

func (p *progress) Read(b []byte) (int, error) {
	n, err := p.ReadCloser.Read(b)
	if n > 0 {
		p.timer.Reset(p.idle)
	}
	return n, err
}

func (c *sameOriginClient) Open(ctx context.Context, r Request, timeout time.Duration) ([]byte, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	timer := afterFunc(timeout, func() {
		idle.Store(true)
		cancel()
	})
	defer timer.Stop()
	var body io.Reader
	if r.Body != nil {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(rctx, r.Method, r.URL, body)
	if err != nil {
		return nil, &URLError{err}
	}
	if r.Body != nil {
		// A slow upload is a slow socket operation too. The wrapper keeps
		// ContentLength set, so the request is never sent chunked.
		req.Body = &progress{io.NopCloser(bytes.NewReader(r.Body)), timer, timeout}
	}
	for _, h := range r.Header {
		req.Header.Set(h[0], h[1])
	}
	resp, err := c.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if idle.Load() {
			err = context.DeadlineExceeded
		}
		return nil, &URLError{err}
	}
	// The headers are in: that wait is over, and the first body byte gets
	// a wait of its own, as the shim's upstream timer does.
	timer.Reset(timeout)
	defer resp.Body.Close()
	data, err := io.ReadAll(&progress{resp.Body, timer, timeout})
	if err != nil {
		if idle.Load() {
			err = context.DeadlineExceeded
		}
		return nil, &URLError{err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{resp.StatusCode, data}
	}
	return data, nil
}

// defaultOpener is the opener a nil Opener argument means; tests replace it.
var defaultOpener Opener = BuildOpener()

func pick(o Opener) Opener {
	if o != nil {
		return o
	}
	return defaultOpener
}

// IsTimeout reports a timeout however it is wrapped: the whole safety property
// (never read the clock as a ceiling) rests on recognising it.
func IsTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, os.ErrDeadlineExceeded)
}

// WhyUnreachable words an error as something a reader can act on: an exception
// class is what the code caught, never what went wrong.
func WhyUnreachable(err error, base string) string {
	host := base
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host, _, _ = strings.Cut(host, "/")
	if host == "" {
		host = base
	}
	var he *HTTPError
	if errors.As(err, &he) {
		if he.Code == 401 || he.Code == 403 {
			return fmt.Sprintf("%s: model listing denied (HTTP %d); check credentials and gateway access rules", host, he.Code)
		}
		return fmt.Sprintf("%s: model listing failed (HTTP %d)", host, he.Code)
	}
	// URLError wraps the real cause, sometimes more than once; the useful
	// sentence is in the innermost one.
	cause := err
	for {
		var ue *URLError
		if !errors.As(cause, &ue) || ue.Reason == nil {
			break
		}
		cause = ue.Reason
	}
	var dns *net.DNSError
	var errno syscall.Errno
	var cross *crossOriginError
	var detail string
	switch {
	case errors.As(cause, &cross):
		detail = fmt.Sprintf("did not answer at %s (<urlopen error %s>)", host, cross.msg)
	case IsTimeout(cause):
		detail = fmt.Sprintf("did not answer at %s (timed out)", host)
	case errors.As(cause, &dns):
		detail = fmt.Sprintf("could not resolve %s (DNS)", host)
	case errors.As(cause, &errno):
		// The note names the errno's sentence, as Python's OSError branch did;
		// errnoText keeps the "[Errno N]" prefix for reasonText's callers.
		_, text, _ := strings.Cut(errnoText(errno), "] ")
		detail = fmt.Sprintf("did not answer at %s (%s)", host, text)
	default:
		detail = fmt.Sprintf("could not be reached at %s (%s)", host, cause)
	}
	return detail + "; check the endpoint and network access"
}

var sdkBytes = regexp.MustCompile(`0x((?:[0-9a-fA-F]{2})+)`)

func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		sb.WriteRune(r) // an invalid byte decodes to U+FFFD, one per byte
		b = b[size:]
	}
	return sb.String()
}

// DecodeHexBodies appends the decoded text of any 0x... blob, keeping the
// original: a gateway may hand back the upstream body as a hex blob.
func DecodeHexBodies(detail string) string {
	for _, m := range sdkBytes.FindAllStringSubmatch(detail, -1) {
		raw := make([]byte, len(m[1])/2)
		for i := range raw {
			raw[i] = unhex(m[1][2*i])<<4 | unhex(m[1][2*i+1])
		}
		if text := decodeReplace(raw); text != "" {
			detail = detail + " " + text
		}
	}
	return detail
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

// APIURL is the one join of a base with a /v1 path (#563 — util's and the
// adapter's spellings of it are gone): a base whose path ends in a version
// segment (the OpenAI SDK convention, ".../v1" in either case, after every
// trailing slash) absorbs a /v1 prefix — except /v1/messages, which is
// appended verbatim, because Claude Code and cliproxyapi's Anthropic client
// append it verbatim too, doubled version and all. The base is a profile's
// validated endpoint — scheme://netloc, userinfo kept — so the shapes on
// which the old spellings differed (a query on the base, an uppercase or
// missing scheme) cannot reach this join.
func APIURL(base, path string) string {
	trimmed := strings.TrimRight(base, "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed + path
	}
	prefix := strings.TrimRight(u.EscapedPath(), "/")
	if path != "/v1/messages" && versionSuffix.MatchString(prefix) && strings.HasPrefix(path, "/v1") {
		path = path[3:]
	}
	netloc := u.Host
	if u.User != nil {
		netloc = u.User.String() + "@" + netloc
	}
	return u.Scheme + "://" + netloc + prefix + path
}

var versionSuffix = regexp.MustCompile(`(?i)/v[0-9]+$`)

func payload(nChars int) string {
	var sb strings.Builder
	n := 0
	for i := 0; n < nChars; i++ {
		s := fmt.Sprintf("The quick brown fox jumps over the lazy dog number %d. ", i)
		sb.WriteString(s)
		n += len(s)
	}
	return sb.String()
}

func pad(s string, width int) string {
	if n := cells(s); n < width {
		return s + strings.Repeat(" ", width-n)
	}
	return s
}

func padLeft(s string, width int) string {
	if n := cells(s); n < width {
		return strings.Repeat(" ", width-n) + s
	}
	return s
}

// Commas is printf "%'d" in an en_US-style locale: the digits grouped in
// threes, a negative count keeping its minus before them (#562). The minus is
// split off the formatted string, never negated out of the value: -n overflows
// at math.MinInt64 and would print two minuses.
func Commas(n int64) string {
	s := fmt.Sprint(n)
	minus := ""
	if strings.HasPrefix(s, "-") {
		minus, s = "-", s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return minus + s
}
