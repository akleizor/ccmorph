// Package shim is the id-uniquifier relay that sits between Claude Code and an
// LLM gateway.
//
// Root cause of a run of session deaths traced on a private gateway: its
// Anthropic translation mints DETERMINISTIC tool_use ids (Bash_0, Edit_115).
// Claude Code's transcript repair treats a repeated id as a corrupted duplicate
// and strips the block from the model's context, planting "[Tool use
// interrupted]" placeholders in its place; the model then spirals and finally
// parrots the placeholder as its own reply, poisoning every later turn.
//
// This shim kills the seed at the wire: every tool_use id a response's protocol
// content carries is rewritten to a globally unique value before Claude Code
// sees it. The tool's input is its own data: an object inside it that happens to
// spell type tool_use keeps its id. Claude Code echoes the rewritten id in its
// tool_result, so the history stays self-consistent; the upstream treats ids as
// opaque.
//
// Everything else passes through: non-SSE responses are byte-identical unless
// they are JSON that needs an edit; SSE streams are filtered line by line so
// streaming latency is unchanged. Ids are toolu_shim_<per-process-random>_<n>;
// the random half is load-bearing (see uniqueID).
//
// Requests keep the client's schema: body, metadata, the User-Agent and every
// header go upstream exactly as sent, except one per-profile opt-in:
// --random-device-id swaps the device_id inside metadata.user_id for a random
// 64-hex value minted once per session. Per-profile rewrites come from Hooks,
// compiled into a private main that calls Main.
package shim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

func parseInbound(raw string) (*inbound, error) {
	var v struct {
		SHA256 string `json:"sha256"`
		Key    string `json:"key"`
	}
	if err := jsonv2.Unmarshal([]byte(raw), &v, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, err
	}
	if v.SHA256 == "" || v.Key == "" {
		return nil, errors.New("sha256 and key are required")
	}
	return &inbound{v.SHA256, v.Key}, nil
}

// RequestInfo identifies the request a hook runs for. Model is the wire model
// after catalogue/model_map resolution, never the pre-map picker name.
type RequestInfo struct {
	Path  string // request target without query
	Model string // resolved wire model, "" if the body has none
}

// Hooks are the per-profile request rewrites; every field is optional. A hook
// replacing a header just sets it (http.Header canonicalises the name).
type Hooks struct {
	// UserAgent rewrites the outbound User-Agent from the client's.
	UserAgent func(clientUA string) string
	// RepairRequest gets the request body (a valid JSON object it must not
	// modify in place). Returning true with new bytes means those bytes are the
	// body, re-serialised compactly with key order kept; it must not reorder keys
	// itself (see Object, Array and Apply for splicing). It runs on every POST
	// body whatever the path. A panic leaves the request unchanged.
	RepairRequest func(body []byte) ([]byte, bool)
	// PrepareMessage gets a valid JSON object only for POST /v1/messages, after
	// masking and model resolution, to try a proactive rewrite before the first
	// upstream attempt. Returning true with new bytes sends those bytes first;
	// the body before the change is kept as original for a 400 resend, while
	// request info names the resolved model and path. Other paths, including
	// /v1/messages/count_tokens, never call it. A panic leaves the request
	// unchanged.
	PrepareMessage func(body []byte, req RequestInfo) ([]byte, bool)
	// OutboundHeaders mutates the outgoing headers; session is the Claude Code
	// session id ("" when none was sent).
	OutboundHeaders func(h http.Header, session string)
	// TranslatorUserAgent is printed by the translator-user-agent subcommand: the
	// adapter's passthrough entries use it instead of the client's frozen UA.
	TranslatorUserAgent func() string
	// ResendBody is the bytes to send once more after a 400 on POST /v1/messages,
	// or nil. request is the body that was sent; original is the body before
	// PrepareMessage changed it (equal to request when it did not); response is
	// the 400's body (nil for a stream content type, which is never read); req
	// names the path and resolved model. It runs only while nothing has gone
	// downstream, at most once per request, and the resend does not count as a
	// transport retry or toward the breaker. The second answer is final, except
	// that when it is a non-retryable 4xx too and the first 400 was read (not a
	// stream), the client gets the first 400: the repair must not replace the
	// real error. A retryable status (429, 5xx) is passed through and counted by
	// the breaker as the failure it is. A panic means no resend.
	ResendBody func(request, response, original []byte, req RequestInfo) []byte
	// ResendAccepted runs once after a ResendBody resend was answered with a 2xx,
	// so a hook can remember a repair this upstream accepts. request is the body
	// that was accepted (the resend bytes, which may be original); req names the
	// path and resolved model. A panic is ignored.
	ResendAccepted func(request []byte, req RequestInfo)
}

var hopByHop = map[string]bool{
	"host": true, "content-length": true, "connection": true, "transfer-encoding": true,
	"keep-alive": true, "proxy-authenticate": true, "proxy-authorization": true, "te": true,
	"trailer": true, "upgrade": true,
}

// ccmorph's own tags (any x-ccmorph-* header) end at the shim: the launcher writes
// them into ANTHROPIC_CUSTOM_HEADERS, and a session started before a tag was
// retired still carries it.
// bigBody is the request size past which the shim returns freed memory to the OS.
const bigBody = 1 << 20

const (
	internalPrefix   = "x-ccmorph-"
	mappedFromHeader = "x-ccmorph-mapped-from"
)

var outcomes = []string{"accepted", "rejected", "escalated", "parked"}

type taskTags struct {
	task    *string
	attempt int
	session *string
	parent  *string
}

var noTags = taskTags{attempt: 1}

// tagsOf are the whitelisted task/attempt tags and Claude Code session id from the
// request headers; the session id is held to the task tag's shape and is dropped if it equals the request's own key.
func tagsOf(h http.Header) taskTags {
	t := noTags
	if task := strings.TrimSpace(h.Get("x-ccmorph-task")); util.ValidTaskTag(task) {
		t.task = &task
	}
	if sess := strings.TrimSpace(h.Get("x-claude-code-session-id")); util.ValidTaskTag(sess) && sess != bearerKey(h) {
		t.session = &sess
	}
	if parent := strings.TrimSpace(h.Get("x-ccmorph-parent")); util.ValidTaskTag(parent) && parent != bearerKey(h) {
		t.parent = &parent
	}
	if a := strings.TrimSpace(h.Get("x-ccmorph-attempt")); util.ValidAttemptTag(a) {
		if n, _ := strconv.Atoi(a); n > 0 && n < 1000 {
			t.attempt = n
		}
	}
	return t
}

const (
	eofRetryNeedle = "unexpected EOF"
	eofRetryPath   = "/v1/messages"
	eofRetries     = 1
	// Transport retry, on only with --retry-transport. The adapter sets it when
	// the shim fronts a provider directly; behind the translator, its
	// request_retry owns retries, so attempts must not multiply. The shim
	// resends the same bytes to the same target, and only before the client has
	// any bytes. A stall is not retried: it already waited the stall timeout, and
	// Claude Code retries that itself.
	transportRetries = 2
)

func retryStatus(code int) bool {
	switch code {
	case 429, 500, 502, 503, 504, 529:
		return true
	}
	return false
}

// ShouldRetryHeader is Anthropic's response header telling clients whether an
// error response is safe to retry.
const ShouldRetryHeader = "X-Should-Retry"

// RetryForbidden reports whether h explicitly forbids retries via
// X-Should-Retry: false.
func RetryForbidden(h http.Header) bool {
	return strings.EqualFold(h.Get(ShouldRetryHeader), "false")
}

// balanceExhaustedRE matches upstream error bodies proving a shared account
// balance is empty (never transient, never worth transport or SDK retries).
var balanceExhaustedRE = regexp.MustCompile(`(?i)\binsufficient[\s_-]+(?:balance|funds?|credits?)\b|\b(?:no|zero|empty)\s+(?:account\s+)?balance\b|\bout\s+of\s+(?:balance|credits?|funds?)\b|\b(?:account\s+)?balance\b[^.\n]{0,24}\b(?:too\s+low|low|exhausted|depleted|empty|zero)\b|\b(?:credits?|funds?)\s+(?:are\s+|is\s+)?(?:exhausted|depleted|too\s+low|empty|zero)\b|\btop\s+up\s+(?:your\s+)?(?:account|balance|credits?)\b`)

// BalanceExhausted reports whether an upstream error body indicates an
// exhausted shared account balance.
func BalanceExhausted(body []byte) bool { return balanceExhaustedRE.Match(body) }

// BalanceExhaustedText is the string form of BalanceExhausted.
func BalanceExhaustedText(text string) bool { return balanceExhaustedRE.MatchString(text) }

// IsNonRetryableError reports terminal billing/balance errors (HTTP 402 or
// HTTP 429 carrying a balance-exhausted body) that must neither be retried
// locally nor left without X-Should-Retry: false for the Claude Code SDK.
func IsNonRetryableError(status int, body []byte) bool {
	return status == http.StatusPaymentRequired || (status == http.StatusTooManyRequests && BalanceExhausted(body))
}

// shouldRetryResp honors X-Should-Retry: false so terminal 429/5xx refusals
// (e.g. budget caps or exhausted accounts) fail fast without transport retries.
func shouldRetryResp(resp *http.Response) bool {
	return !RetryForbidden(resp.Header) && retryStatus(resp.StatusCode)
}

var errStall = errors.New("upstream stalled")

// stallError is a stall during connect or send: Python wrapped those in
// URLError, so they answer 502 (not 504) and are not retried.
var errConnectStall = errors.New("upstream connect stalled")

func (s *Server) stallMessage() string {
	return fmt.Sprintf("gateway sent nothing for %.0fs; ended by ccmorph so the session can retry", s.Stall.Seconds())
}

var idPrefix = "toolu_shim_" + randHex(4) + "_"

func randRead(b []byte) { rand.Read(b) }

func randHex(n int) string {
	b := make([]byte, n)
	randRead(b)
	return hex.EncodeToString(b)
}

// Server is one shim: the relay in front of Target.
type Server struct {
	Target         string
	Routes         *ModelRoutes
	Inbound        *inbound
	PreserveIDs    bool
	RandomDeviceID bool
	RetryTransport bool
	KeepAdvisor    bool // CCMORPH_KEEP_ADVISOR: preserve advisor_* server tool on opted-in non-first-party gateways
	Hooks          Hooks
	Breaker        *Breaker
	Stall          time.Duration
	RetryBase      time.Duration
	Sleep          func(time.Duration) // injected in tests: the retry waits must not cost real time
	// Budget is a guarded launch's remaining-ticket allowance (#1285): nil on
	// an ordinary launch, an allowance on one the caller opted in. When set,
	// every potentially billable upstream attempt reserves the launch's
	// declared per-attempt maximum before the wire send, and a local denial
	// ends the exchange before transport retries, the breaker and any receipt.
	Budget  *TicketAllowance
	Guarded bool
	mask    *masker // CCMORPH_MASK: secrets go upstream as placeholders
	// Upstream is the profile's CCMORPH_UPSTREAM_PROXY, parsed once at Listen:
	// the remote client dials through it, so a native gateway the process
	// cannot reach still serves. nil: the environment resolves each call.
	Upstream *url.URL

	loopback, remote *http.Client
	devicesMu        sync.Mutex
	devices          map[string]string
}

type inbound struct{ sha256, key string }

const maxConnectTimeout = 30 * time.Second

// ConnectTimeout bounds TCP dial, TLS handshake, and loopback request-header
// reads at 30 s (or stall when an explicit shorter stall opt-in is set).
func ConnectTimeout(stall time.Duration) time.Duration {
	if stall > 0 && stall < maxConnectTimeout {
		return stall
	}
	return maxConnectTimeout
}

// NewServer builds a Server with its HTTP clients. Stall defaults to 0 (no
// read/stall timeout; upstream requests stay bound to the client connection).
func NewServer(target string) *Server {
	s := &Server{Target: target, RetryBase: 500 * time.Millisecond,
		Sleep: time.Sleep, devices: map[string]string{}}
	s.setClients()
	return s
}

func (s *Server) setClients() {
	s.CloseIdleConnections()
	guarded := s.Guarded || s.Budget != nil
	redirect := RedirectPolicy(guarded)
	mk := func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{
			CheckRedirect: redirect,
			Transport: &http.Transport{
				Proxy:               proxy,
				DisableKeepAlives:   guarded, // guarded routes keep a fresh connection per request
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     60 * time.Second,
				DialContext:         (&net.Dialer{Timeout: ConnectTimeout(s.Stall)}).DialContext,
			},
		}
	}
	// Loopback target (the translator): no proxy, whatever http_proxy says (same
	// reason as --noproxy '*' in ccmorph.sh). A remote target and the catalogue
	// take the profile's upstream route when it names one, the environment's
	// otherwise; netroute keeps the loopback exemption either way, while an
	// inherited NO_PROXY exemption never bypasses the profile's explicit route.
	s.loopback = mk(nil)
	s.remote = mk(func(r *http.Request) (*url.URL, error) { return netroute.Proxy(s.Upstream, r) })
}

// CloseIdleConnections releases idle upstream keep-alive sockets owned by this
// shim server.
func (s *Server) CloseIdleConnections() {
	if s == nil {
		return
	}
	if s.loopback != nil {
		s.loopback.CloseIdleConnections()
	}
	if s.remote != nil {
		s.remote.CloseIdleConnections()
	}
}

// RedirectPolicy keeps guarded attempts from following a redirect upstream:
// a client following it instead must pass through the local admission again.
func RedirectPolicy(guarded bool) func(*http.Request, []*http.Request) error {
	if guarded {
		return func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return CheckRedirect
}

// CheckRedirect never carries the credential to another origin: Go, like urllib,
// copies request headers (x-api-key/Authorization) onto a redirect target.
// Same-origin redirects follow where urllib followed; a cross-origin one fails
// as a transport error; every other 3xx is the response.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	prev := via[len(via)-1]
	if !strings.EqualFold(req.URL.Scheme, prev.URL.Scheme) || !strings.EqualFold(req.URL.Host, prev.URL.Host) {
		return fmt.Errorf("cross-origin redirect refused: %s -> %s", prev.URL, req.URL)
	}
	code := req.Response.StatusCode
	if (code >= 301 && code <= 303 && (prev.Method == "GET" || prev.Method == "HEAD" || prev.Method == "POST")) ||
		((code == 307 || code == 308) && (prev.Method == "GET" || prev.Method == "HEAD")) {
		if len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return http.ErrUseLastResponse
}

// --- circuit breaker --------------------------------------------------------------

const (
	breakerFailures = 3   // requests that still failed after their retries...
	breakerWindow   = 300 // ...within this many seconds open the breaker...
	breakerOpen     = 600 // ...for this long; then the next real request probes it.
)

// Breaker is the circuit for the one provider this shim fronts (one shim per
// launch). It counts requests that still failed after their retries, never single
// attempts, so a blip cannot take a single-provider route offline. While open the
// shim answers a readable 503 without calling out. After breakerOpen the next
// real request is the probe (no synthetic call is ever made): success closes the
// breaker, failure reopens it.
type Breaker struct {
	clock    func() float64
	mu       sync.Mutex
	failures []float64
	opened   *float64
	probing  bool
}

func NewBreaker() *Breaker {
	start := time.Now()
	return &Breaker{clock: func() float64 { return time.Since(start).Seconds() + 1e6 }}
}

// wait is nil when a request may go upstream, else the seconds until one may.
func (b *Breaker) wait() *float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.opened == nil {
		return nil
	}
	left := breakerOpen - (b.clock() - *b.opened)
	if left > 0 || b.probing {
		left = math.Max(left, 1)
		return &left
	}
	b.probing = true
	return nil
}

func (b *Breaker) record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	switch {
	case ok:
		b.failures, b.opened, b.probing = nil, nil, false
	case b.probing:
		b.opened, b.probing = &now, false
	default:
		kept := b.failures[:0]
		for _, t := range b.failures {
			if now-t < breakerWindow {
				kept = append(kept, t)
			}
		}
		b.failures = append(kept, now)
		if len(b.failures) >= breakerFailures {
			b.failures, b.opened = nil, &now
		}
	}
}

func breakerMessage(seconds float64) string {
	return fmt.Sprintf("the provider failed %d requests within %d min; ccmorph holds calls to it for %.0fs more, then tries one",
		breakerFailures, breakerWindow/60, seconds)
}

// retryDelay is full jitter: retry 1 waits up to RetryBase, retry 2 up to twice that.
func (s *Server) retryDelay(retry int) time.Duration {
	return time.Duration(mrand.Float64() * float64(s.RetryBase) * math.Pow(2, float64(retry-1)))
}

// --- request handling ---------------------------------------------------------------

const PreserveToolIDsHeader = "X-Ccmorph-Preserve-Tool-Ids"

type request struct {
	preserveIDs bool // the translator indexes this turn’s metadata by tool id
	w           http.ResponseWriter
	r           *http.Request
	rc          *http.ResponseController
	path        string // request target without the query
	session     string
	header      http.Header // the (possibly inbound-swapped) client headers
	meter       bool        // a guarded launch has decided this request is potentially billable
}

// GuardedOperation classifies one request for a guarded launch (#1285). Only a
// known metadata-only method/path pair goes unmetered; the operations this
// route knows can be billed — the message send and token counting, which an
// Anthropic-compatible gateway may bill — reserve before they go out; anything
// else is ambiguous, and an ambiguous request is refused locally rather than
// sent on the guess that it is free.
func GuardedOperation(method, path string) (metered, allowed bool) {
	switch method {
	case "POST":
		switch path {
		case pathMessages, pathCount:
			return true, true
		}
	case "GET":
		if path == "/v1/models" {
			return false, true
		}
	}
	return false, false
}

func (rq *request) flush() error { return rq.rc.Flush() }

// fail ends the exchange with a bodiless status the client can finish reading.
// Under HTTP/1.1 keep-alive a bodiless response with neither content-length nor
// a close hangs the client forever.
func (rq *request) fail(status int) {
	h := rq.w.Header()
	h.Set("Content-Length", "0")
	h.Set("Connection", "close")
	rq.w.WriteHeader(status)
}

// errorBody ends the exchange with an Anthropic-shaped error Claude Code can read.
func (rq *request) errorBody(status int, body []byte) {
	if IsNonRetryableError(status, body) {
		rq.w.Header().Set(ShouldRetryHeader, "false")
	}
	h := rq.w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Connection", "close")
	rq.w.WriteHeader(status)
	rq.w.Write(body)
}

// ServeHTTP relays GET, POST, PUT and DELETE; anything else is unsupported.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET", "POST", "PUT", "DELETE":
	default:
		http.Error(w, fmt.Sprintf("Unsupported method (%q)", r.Method), http.StatusNotImplemented)
		return
	}
	rq := &request{w: w, r: r, rc: http.NewResponseController(w), header: r.Header}
	rq.path, _, _ = strings.Cut(r.RequestURI, "?")
	s.relay(rq)
}

func bearerKey(h http.Header) string {
	if k := h.Get("x-api-key"); k != "" {
		return k
	}
	scheme, token, _ := strings.Cut(strings.TrimSpace(h.Get("Authorization")), " ")
	if strings.EqualFold(scheme, "bearer") {
		return strings.TrimSpace(token)
	}
	return ""
}

func shaMatches(got, want string) bool {
	sum := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(want)) == 1
}

// swapInbound: a sandboxed client holds only the per-launch token; check it, then
// send the real key onward so the gateway key never enters the sandbox.
func (s *Server) swapInbound(h http.Header) bool {
	if !shaMatches(bearerKey(h), s.Inbound.sha256) {
		return false
	}
	h.Del("x-api-key")
	h.Del("Authorization")
	h.Set("x-api-key", s.Inbound.key)
	h.Set("Authorization", "Bearer "+s.Inbound.key)
	return true
}

func allDigits(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return v != ""
}

// readBody reads the request body whole. An ABSENT Content-Length means no body.
// A PRESENT but unparseable one is rejected, and an empty value is malformed too,
// not a synonym for absent: either way the body would desync and poison the next
// request on the reused connection.
func readBody(rq *request) ([]byte, bool) {
	if vals, present := rq.r.Header["Content-Length"]; present && !allDigits(strings.TrimSpace(vals[0])) {
		rq.errorBody(http.StatusBadRequest, []byte("invalid Content-Length"))
		return nil, false
	}
	n := rq.r.ContentLength
	if n == 0 {
		return nil, true
	}
	var buf bytes.Buffer
	if n > 0 {
		buf.Grow(int(min(n, 64<<20)))
	}
	if _, err := io.Copy(&buf, rq.r.Body); err != nil {
		return nil, false // the client died mid-body: nothing to answer
	}
	if buf.Len() == 0 {
		return nil, true
	}
	return buf.Bytes(), true
}

func (s *Server) relay(rq *request) {
	if s.Inbound != nil && !s.swapInbound(rq.header) {
		rq.fail(401)
		return
	}
	body, ok := readBody(rq)
	if !ok {
		return
	}
	if len(body) >= bigBody {
		// Multi-MB bodies leave the heap several times their size after the GC
		// runs; a session-long shim must hand that back, not sit on it.
		defer debug.FreeOSMemory()
	}
	// A guarded launch decides what may go out before anything else can spend:
	// the metadata-only paths pass unmetered, the billable ones carry the
	// meter flag into open, and an operation the guard has no rule for ends
	// here, locally, before any upstream byte (#1285).
	if s.Guarded || s.Budget != nil {
		if s.Routes != nil && !shaMatches(bearerKey(rq.header), s.Routes.keySHA256) {
			rq.fail(401)
			return
		}
		metered, allowed := GuardedOperation(rq.r.Method, rq.path)
		if !allowed {
			rq.errorBody(http.StatusPaymentRequired, guardPathRefusedBody(rq.r.Method, rq.path))
			return
		}
		rq.meter = metered
		// Do not even resolve a catalogue entry for an exhausted ticket.
		if metered && s.Budget != nil && s.Budget.hold > 0 && s.Budget.left() == 0 {
			s.Budget.Deny(rq.w)
			return
		}
	}
	var answerAs string
	var requested *string
	rq.session = rq.header.Get("x-claude-code-session-id")
	// One parse per body version: d is the current version's doc, handed to
	// each stage below instead of the bytes; resolve and cleanRequest, which
	// rewrite the body, return the new version's doc with it. docOf parses a
	// version the first time a stage asks for it and keeps the answer — nil
	// included (not a JSON object) — so no version is scanned twice.
	var d *doc
	parsed := false
	docOf := func() *doc {
		if !parsed {
			d, parsed = parseDoc(body), true
		}
		return d
	}
	isPost := rq.r.Method == "POST"
	isMessagePost := isPost && rq.path == pathMessages
	isModelPost := isMessagePost
	mappedFrom := ""
	if isPost && (isMessagePost || rq.path == pathCount) && len(body) > 0 && s.Routes != nil && len(s.Routes.modelMap) > 0 {
		if m, ok := requestedModel(docOf()); ok {
			mappedFrom = s.alreadyMapped(rq.header, m)
			if !isModelPost {
				if mappedFrom != "" {
					isModelPost = true
				} else {
					_, isModelPost = s.Routes.mappingTarget(m)
				}
			}
		}
	}
	var sidecar *UsageSidecar
	if len(body) > 0 && s.Routes != nil && isModelPost {
		key := bearerKey(rq.header)
		if !shaMatches(key, s.Routes.keySHA256) {
			rq.fail(401)
			return
		}
		if isMessagePost {
			sidecar = s.Routes.usage
		}
		// The client's choice, before any explicit map or family resolution.
		if sidecar != nil || s.Routes.command == nil {
			if mappedFrom != "" {
				m := mappedFrom
				requested = &m
			} else if m, ok := requestedModel(docOf()); ok {
				requested = &m
			}
		}
		if sidecar != nil {
			sidecar = sidecar.tagged(tagsOf(rq.header))
		}
		if mappedFrom != "" {
			// Edge proxy already applied this single-hop model_map entry; keep
			// the mapped wire model and preserve the pre-map picker identity.
			answerAs = mappedFrom
		} else {
			body, d, answerAs = s.resolve(body, docOf(), key)
		}
		if sidecar != nil {
			if m, ok := requestedModel(d); ok {
				sidecar.served = &m
			}
		}
		if msg := s.Routes.ensure(d, key, requested, rq.path); msg != "" {
			rq.errorBody(400, errorJSON("invalid_request_error", msg))
			return
		}
	}
	// Anthropic server tools (typed, with no input_schema) are refused by a
	// non-first-party upstream; drop them and their server tool history there
	// before hooks see the body. A first-party target keeps its own server tools.
	if isPost && len(body) > 0 && (rq.path == pathMessages || rq.path == pathCount) && !s.firstParty() {
		body, d = s.dropServerTools(body, docOf())
		// Anthropic-only cache marker fields split one session's cacheable
		// prefix in two on a gateway that has no write tiers to price them;
		// a first-party target keeps the ttl and scope it can honor.
		body, d = s.portableCacheMarkers(body, docOf())
	}
	// Request hooks (if any) read every POST body, whatever the path; the
	// device-id swap only the two metadata endpoints. Resend hooks also need
	// the parsed doc so they see the resolved wire model.
	swap := s.RandomDeviceID && isPost && (rq.path == pathMessages || rq.path == pathCount)
	if len(body) > 0 && (swap || s.Hooks.RepairRequest != nil || s.Hooks.PrepareMessage != nil ||
		s.Hooks.OutboundHeaders != nil || s.Hooks.ResendBody != nil || s.Hooks.ResendAccepted != nil) {
		body, d = s.cleanRequest(body, docOf(), swap, &rq.session)
	}
	// Mask before the message preflight so both the stripped request and the
	// original kept for a 400 resend are masked. Hooks and routing already read
	// what the session wrote.
	if s.mask != nil && len(body) > 0 && isPost && (rq.path == pathMessages || rq.path == pathCount) {
		out, masked, ok := s.mask.maskRequest(docOf())
		if !ok {
			rq.errorBody(503, errorJSON("api_error", "ccmorph masking could not read this request, so it was not sent"))
			return
		}
		body = out
		if sidecar != nil {
			sidecar.masked = masked
		}
	}
	reqInfo := RequestInfo{Path: rq.path}
	if d != nil {
		reqInfo.Model, _ = d.str("model")
	}
	// original is the post-mask body before PrepareMessage, so a 400 resend can
	// fall back to the other variant without ever sending unmasked bytes.
	original := body
	if isMessagePost && len(body) > 0 && d != nil && s.Hooks.PrepareMessage != nil {
		if nb, ok := s.callPrepareMessage(body, reqInfo); ok {
			if nd := reparse(nb, d); nd != nil && !bytes.Equal(nb, body) {
				original = body
				body, d = nb, nd
			}
		}
	}
	retrying := s.RetryTransport && isMessagePost
	limit := eofRetries
	if retrying {
		limit = transportRetries
	}
	retries := 0
	resent := false
	var breaker *Breaker
	if retrying {
		breaker = s.Breaker
	}
	if breaker != nil {
		// The open breaker's answer is the whole exchange: no call goes out.
		if held := breaker.wait(); held != nil {
			rq.errorBody(503, errorJSON("api_error", breakerMessage(*held)))
			return
		}
	}
	var up *upstream
	var data []byte
	var isStream bool
	// A resend is a speculative repair. When the repaired request is refused
	// too, the upstream's first answer is the truth the client needs: keep it,
	// so a second refusal the repair itself provoked (a stripped signature the
	// provider required) never replaces the real error.
	var firstType string
	var firstData []byte
	var haveFirst bool
	var nonRetryable bool
	for {
		var err error
		up, err = s.open(rq, body)
		if err != nil {
			// The guard's denial is branched on before anything a transport
			// failure earns: no retry consumes it, the first-400 restoration
			// never rewrites it, the breaker never counts a local refusal as
			// an upstream failure, and no receipt follows. Nothing went out;
			// the caller's allowance is the only authority here (#1285).
			if errors.Is(err, errTicketBudget) {
				s.Budget.Deny(rq.w)
				return
			}
			if rq.r.Context().Err() != nil {
				return
			}
			if !errors.Is(err, errStall) && retrying && retries < limit && !errors.Is(err, errConnectStall) {
				retries++
				s.Sleep(s.retryDelay(retries))
				continue
			}
			if breaker != nil {
				breaker.record(false)
			}
			if errors.Is(err, errStall) {
				rq.errorBody(504, errorJSON("api_error", s.stallMessage()))
			} else {
				rq.fail(502)
			}
			return
		}
		isStream = strings.Contains(up.resp.Header.Get("Content-Type"), "text/event-stream")
		// Read only non-SSE bodies before sending downstream headers. That makes
		// the exact EOF 500 safely replayable; healthy SSE streams keep their
		// original low-latency line-by-line path.
		if !isStream {
			data, err = io.ReadAll(up)
			if err != nil {
				up.close()
				if rq.r.Context().Err() != nil {
					return
				}
				if breaker != nil {
					breaker.record(false)
				}
				if errors.Is(err, errStall) {
					rq.errorBody(504, errorJSON("api_error", s.stallMessage()))
				} else {
					rq.fail(502)
				}
				return
			}
			if !resent && isMessagePost && up.resp.StatusCode == 400 {
				if nb := s.callResend(body, data, original, reqInfo); nb != nil {
					firstType, firstData, haveFirst = up.resp.Header.Get("Content-Type"), data, true
					up.close()
					body, resent = nb, true
					continue
				}
			}
			nonRetryable = !RetryForbidden(up.resp.Header) && IsNonRetryableError(up.resp.StatusCode, data)
			var failed bool
			if retrying {
				failed = shouldRetryResp(up.resp) && !nonRetryable
			} else {
				failed = !RetryForbidden(up.resp.Header) && strings.HasSuffix(rq.path, eofRetryPath) &&
					up.resp.StatusCode == 500 && bytes.Contains(data, []byte(eofRetryNeedle))
			}
			if failed && retries < limit {
				up.close()
				retries++
				if retrying {
					s.Sleep(s.retryDelay(retries))
				}
				continue
			}
			break
		}
		data, nonRetryable = nil, false
		if !resent && isMessagePost && up.resp.StatusCode == 400 {
			if nb := s.callResend(body, nil, original, reqInfo); nb != nil {
				up.close()
				body, resent = nb, true
				continue
			}
		}
		if retrying && shouldRetryResp(up.resp) && retries < limit {
			// A failing status that declares itself a stream, with nothing sent
			// downstream yet: only a delivered stream's bytes are unreplayable.
			up.close()
			retries++
			s.Sleep(s.retryDelay(retries))
			continue
		}
		break
	}
	status := up.resp.StatusCode
	ctype := up.resp.Header.Get("Content-Type")
	restored := !isStream && resent && haveFirst && status >= 400 && status < 500 && !retryStatus(status) &&
		!(s.Guarded && status == http.StatusPaymentRequired)
	if restored {
		data, ctype, status = firstData, firstType, 400 // only a 400 is resent
	}
	if resent && status >= 200 && status < 300 {
		s.callResendAccepted(body, reqInfo)
	}
	if breaker != nil {
		breaker.record(!retryStatus(status))
	}
	if sidecar != nil {
		sidecar.retries = retries
		// The lineage is of the bytes that produced the recorded response: the
		// final version, after resolve, hooks, masking and any 400 resend.
		sidecar.lineageHead, sidecar.lineage = lineageOf(body, d)
	}
	defer up.close()
	h := rq.w.Header()
	// A mixed gateway may recycle native ids while translated tool calls
	// need their original ids for the next turn's metadata lookup.
	rq.preserveIDs = s.behindTranslator() && up.resp.Header.Get(PreserveToolIDsHeader) == "true"
	up.resp.Header.Del(PreserveToolIDsHeader)
	for k, vs := range up.resp.Header {
		if !hopByHop[strings.ToLower(k)] {
			for _, v := range vs {
				h.Add(k, v)
			}
		}
	}
	if !restored && (nonRetryable || (isStream && status == http.StatusPaymentRequired)) {
		h.Set(ShouldRetryHeader, "false")
	}
	if s.Guarded || s.Budget != nil {
		if status == http.StatusPaymentRequired {
			sidecar = nil
		}
		guardRedirect(status, h)
	}
	if restored {
		h.Set("Content-Type", ctype)
	}
	if isStream {
		h.Set("Connection", "close") // EOF is the client's only completion signal
		rq.w.WriteHeader(status)
		rq.flush()
		s.streamSSE(rq, up, sidecar, requested, answerAs)
		return
	}
	if strings.Contains(ctype, "json") {
		var out []byte
		if status >= 400 {
			out = unwrapGatewayError(data)
		}
		if out == nil {
			out, _ = s.rewrite(data, answerAs, true, rq.preserveIDs)
			if s.mask != nil {
				out = s.mask.restoreBody(out, true)
			}
		}
		if status == 400 {
			data = thoughtSignatureRefusal(out, s.behindTranslator())
		} else {
			data = out
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	rq.w.WriteHeader(status)
	rq.w.Write(data)
	// After the client has its bytes: the response is the product, the row is
	// bookkeeping.
	if sidecar != nil {
		sidecar.response(data, requested)
	}
}

// behindTranslator is whether the upstream is the adapter's translator: its
// route spec names a translator config.
func (s *Server) behindTranslator() bool {
	return s.Routes != nil && s.Routes.command != nil
}

// callPrepareMessage shields the request from a panicking message preflight:
// the body is left unchanged.
func (s *Server) callPrepareMessage(body []byte, req RequestInfo) (out []byte, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	return s.Hooks.PrepareMessage(body, req)
}

// callResend shields the request from a panicking hook: no resend.
func (s *Server) callResend(request, response, original []byte, req RequestInfo) (out []byte) {
	if s.Hooks.ResendBody == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	return s.Hooks.ResendBody(request, response, original, req)
}

// callResendAccepted tells the hook the resend was accepted, shielding the
// server from a panicking hook.
func (s *Server) callResendAccepted(request []byte, req RequestInfo) {
	if s.Hooks.ResendAccepted == nil {
		return
	}
	defer func() { _ = recover() }()
	s.Hooks.ResendAccepted(request, req)
}

// streamSSE relays the stream. Every exit closes the client connection (the
// header said so): an SSE response carries no content-length.
func (s *Server) streamSSE(rq *request, up *upstream, sidecar *UsageSidecar, requested *string, answerAs string) {
	var src lineSource = &thinkingStream{r: bufio.NewReaderSize(up, 64<<10)}
	if s.mask != nil {
		src = &unmaskStream{src: src, m: s.mask}
	}
	readErr, _ := s.relayStream(rq, src, sidecar, requested, answerAs)
	// A client that hung up mid-stream (cancelled turn, /clear, quit) is routine.
	if errors.Is(readErr, errStall) {
		// The upstream went quiet mid-reply. Say so as a stream error event, the
		// same shape an overloaded Anthropic stream ends with.
		event := errorJSON("api_error", s.stallMessage())
		rq.w.Write(append(append([]byte("event: error\ndata: "), event...), '\n', '\n'))
		rq.flush()
	}
}

// --- upstream ----------------------------------------------------------------------

// upstream is one open upstream response whose body reads are each bounded by the
// stall timeout.
type upstream struct {
	resp   *http.Response
	timer  *time.Timer
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  time.Duration
}

func (u *upstream) Read(p []byte) (int, error) {
	if u.timer != nil {
		u.timer.Reset(u.stall)
	}
	n, err := u.resp.Body.Read(p)
	if u.timer != nil {
		u.timer.Stop()
	}
	if err != nil && errors.Is(context.Cause(u.ctx), errStall) {
		err = errStall
	}
	return n, err
}

func (u *upstream) close() {
	if u.timer != nil {
		u.timer.Stop()
	}
	u.resp.Body.Close()
	u.cancel(nil)
}

// headers for the upstream request: the client's, minus hop-by-hop and ccmorph's
// own tags, with the hooks applied.
func (s *Server) outboundHeaders(rq *request) http.Header {
	out := http.Header{}
	for k, vs := range rq.header {
		lk := strings.ToLower(k)
		if hopByHop[lk] || lk == "accept-encoding" || strings.HasPrefix(lk, internalPrefix) {
			continue
		}
		out[k] = []string{vs[len(vs)-1]}
	}
	if s.Hooks.UserAgent != nil {
		out.Set("User-Agent", s.Hooks.UserAgent(rq.header.Get("User-Agent")))
	}
	if s.Hooks.OutboundHeaders != nil {
		s.Hooks.OutboundHeaders(out, rq.session)
	}
	// Force identity: a gzipped response fails to parse and would be passed
	// through UNREWRITTEN and silently: the shim's whole job skipped because the
	// client happened to offer compression. Loopback hop, so it costs nothing.
	out.Set("Accept-Encoding", "identity")
	return out
}

// open sends one upstream request. HTTP error statuses are responses; transport
// errors come back as errors so the caller can return one finite 502 (or 504 for
// a stall once the request was written).
func (s *Server) open(rq *request, body []byte) (*upstream, error) {
	ctx, cancel := context.WithCancelCause(rq.r.Context())
	var timer *time.Timer
	var wrote atomic.Bool
	if s.Stall > 0 {
		timer = time.AfterFunc(s.Stall, func() { cancel(errStall) })
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest:         func(httptrace.WroteRequestInfo) { wrote.Store(true); timer.Reset(s.Stall) },
			GotFirstResponseByte: func() { timer.Reset(s.Stall) },
		})
	}
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
		}
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, rq.r.Method, s.Target+rq.r.RequestURI, reader)
	if err != nil {
		stopTimer()
		cancel(nil)
		return nil, err
	}
	req.Header = s.outboundHeaders(rq)
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header["User-Agent"] = []string{""} // no Go default: send what the client sent
	}
	client := s.remote
	if u, err := url.Parse(s.Target); err == nil {
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			client = s.loopback
		}
	}
	// A guarded launch takes the attempt's declared maximum off the allowance
	// immediately before the wire send — after authentication and the final
	// body repair have settled, so what is reserved is what goes out. Every
	// way this loop can reach the wire (first attempt, transport retry, the
	// 400 repair resend, the EOF replay) passes through this one admission, so
	// one send reserves once and no retry slips past the guard unmetered
	// (#1285). A denial is terminal and local: the caller answers 402 without
	// touching the breaker or writing a receipt.
	var lease *Lease
	if s.Budget != nil && rq.meter {
		var ok bool
		lease, ok = s.Budget.Acquire()
		if !ok {
			stopTimer()
			cancel(nil)
			return nil, errTicketBudget
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		stopTimer()
		stalled := errors.Is(context.Cause(ctx), errStall)
		cancel(nil)
		var ne net.Error
		switch {
		case stalled && wrote.Load():
			return nil, errStall
		case stalled || (errors.As(err, &ne) && ne.Timeout()):
			return nil, fmt.Errorf("%w: %v", errConnectStall, err)
		}
		return nil, err
	}
	stopTimer()
	if lease != nil {
		TapUsage(resp, lease, nil)
	}
	up := &upstream{resp: resp, timer: timer, ctx: ctx, cancel: cancel, stall: s.Stall}
	return up, nil
}

// alreadyMapped returns the pre-map model_map key when an upstream edge proxy
// already applied the single-hop rewrite for this request, verified against
// this shim's own model_map and the body's current model id.
func (s *Server) alreadyMapped(h http.Header, bodyModel string) string {
	from := modelid.TrimWindowMarker(strings.TrimSpace(h.Get(mappedFromHeader)))
	if from == "" {
		return ""
	}
	if target, ok := s.Routes.mappingTarget(from); ok && modelid.TrimWindowMarker(target) == modelid.TrimWindowMarker(bodyModel) {
		return from
	}
	return ""
}

// resolve is (body to send, its doc, Anthropic id to answer as). It never
// fails. The doc in is the caller's parse of body; the doc out is the parse of
// the body out — the caller's own doc again when the model was left alone or
// the rewrite came back as the same bytes (an encoder that refused).
func (s *Server) resolve(body []byte, d *doc, key string) ([]byte, *doc, string) {
	if d == nil {
		return body, d, ""
	}
	asked, ok := d.str("model")
	if !ok {
		return body, d, ""
	}
	base := modelid.TrimWindowMarker(asked)
	// One lookup, on the id this request will be routed by: the window marker is
	// stripped from it, the shell strips it before it hands a map its model and
	// refuses a key that carries it, so a second lookup on the exact spelling
	// could only pick a target nothing else resolved.
	if mapped, ok := s.Routes.mappingTarget(asked); ok {
		// Explicit maps are final: do not substitute even a newer Claude target.
		out := withModel(d, modelid.TrimWindowMarker(mapped))
		return out, reparse(out, d), base
	}
	if _, _, ok := claudeVersion(base); !ok {
		return body, d, ""
	}
	served := s.Routes.catalogue.served(key, base)
	chosen := resolveModel(base, served)
	if chosen == base {
		if len(served) > 0 && !served[base] {
			fmt.Fprintf(os.Stderr, "shim: %s is not served and no same-family model of "+
				"that version or newer is; sending it unchanged\n", base)
		}
		return body, d, base
	}
	fmt.Fprintf(os.Stderr, "shim: %s is not served; sending newest same-family %s\n", base, chosen)
	out := withModel(d, chosen+asked[len(base):])
	return out, reparse(out, d), chosen
}
