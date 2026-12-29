// Package translator serves the Messages API for one gateway credential.
package translator

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

type Config struct {
	Host           string       `json:"host"`
	Port           int          `json:"port"`
	APIKey         string       `json:"api_key"`
	Upstream       string       `json:"upstream"`
	OpenAIBase     string       `json:"openai_base"`
	ProxyURL       string       `json:"proxy_url,omitempty"`
	UserAgent      string       `json:"user_agent,omitempty"`
	AffinityHeader string       `json:"affinity_header,omitempty"`
	RequestRetry   int          `json:"request_retry,omitempty"`
	TransportRetry int          `json:"transport_retry,omitempty"`
	Models         []ModelRoute `json:"models"`
}

type ModelRoute struct {
	Name      string `json:"name"`
	Dialect   string `json:"dialect"`
	MaxTokens int    `json:"max_tokens,omitempty"`
	Nothink   bool   `json:"nothink,omitempty"`
}

type snapshot struct {
	cfg       Config
	info      os.FileInfo
	client    *http.Client
	cache     *sidecar
	routes    map[string]ModelRoute
	hasNative bool
}

type server struct {
	bridge *bridgeCatalog
	path   string
	active atomic.Pointer[snapshot]
	mu     sync.Mutex
}

// Handler serves the translator HTTP API in-process with atomic config updates.
type Handler struct {
	s *server
}

// NewHandler builds an in-process translator Handler from cfg without a file on disk.
func NewHandler(cfg Config) (*Handler, error) {
	s := &server{}
	snap, err := buildSnapshot(nil, cfg, false)
	if err != nil {
		return nil, err
	}
	s.active.Store(snap)
	return &Handler{s: s}, nil
}

// Update atomically swaps the in-process translator's active configuration,
// preserving the tool-signature sidecar and HTTP client when unchanged.
func (h *Handler) Update(cfg Config) error {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	snap, err := buildSnapshot(h.s.active.Load(), cfg, false)
	if err != nil {
		return err
	}
	h.s.active.Store(snap)
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.s.ServeHTTP(w, r)
}

// Close releases idle upstream connections held by the active snapshot.
func (h *Handler) Close() {
	if snap := h.s.active.Load(); snap != nil && snap.client != nil {
		snap.client.CloseIdleConnections()
	}
}

func buildRoutes(models []ModelRoute) (map[string]ModelRoute, bool) {
	routes := make(map[string]ModelRoute, len(models))
	hasNative := false
	for _, route := range models {
		routes[route.Name] = route
		if route.Dialect == "anthropic" {
			hasNative = true
		}
	}
	return routes, hasNative
}

func sameSidecarScope(old, c *snapshot) bool {
	return old != nil && old.cfg.APIKey == c.cfg.APIKey && old.cfg.Upstream == c.cfg.Upstream && old.cfg.OpenAIBase == c.cfg.OpenAIBase
}

func snapshotClient(old *snapshot, proxyURL string) *http.Client {
	if old != nil && old.cfg.ProxyURL == proxyURL {
		return old.client
	}
	via := netroute.Parse(proxyURL)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = tr.MaxIdleConns
	tr.Proxy = func(r *http.Request) (*url.URL, error) { return netroute.Proxy(via, r) }
	tr.TLSClientConfig = netroute.ExtraCAs()
	client := &http.Client{Transport: tr, CheckRedirect: shim.RedirectPolicy(false)}
	if old != nil && old.client != nil {
		old.client.CloseIdleConnections()
	}
	return client
}

func buildSnapshot(old *snapshot, cfg Config, requireLoopback bool) (*snapshot, error) {
	if cfg.APIKey == "" || (requireLoopback && cfg.Host != "127.0.0.1") {
		return nil, fmt.Errorf("expected loopback host and a nonempty key")
	}
	c := &snapshot{cfg: cfg}
	if c.cfg.RequestRetry == 0 {
		c.cfg.RequestRetry = 3
	}
	if c.cfg.TransportRetry == 0 {
		c.cfg.TransportRetry = DefaultTransportRetry
	}
	if c.cfg.OpenAIBase == "" {
		c.cfg.OpenAIBase = ctxwindow.APIURL(c.cfg.Upstream, "/v1")
	}
	c.routes, c.hasNative = buildRoutes(c.cfg.Models)
	if sameSidecarScope(old, c) {
		c.cache = old.cache
	} else {
		c.cache = &sidecar{}
	}
	c.client = snapshotClient(old, c.cfg.ProxyURL)
	return c, nil
}

func Main(args []string, watch func(int) error) int {
	flags := flag.NewFlagSet("translator", flag.ContinueOnError)
	path := flags.String("config", "", "adapter configuration")
	port := flags.Int("bridge", 0, "published bridge port")
	internal := flags.Int("internal", 0, "private provider port")
	provider := flags.String("provider", "", "provider hint")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *port != 0 {
		if err := validateBridgeArgs(*port, *internal, flags.Args()); err != nil {
			fmt.Fprintln(os.Stderr, "translator:", err)
			return 1
		}
		key, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil || len(key) == 0 {
			fmt.Fprintln(os.Stderr, "translator: missing bridge key")
			return 1
		}
		ctx, stop := signal.NotifyContext(context.Background(), proc.TermSignals()...)
		defer stop()
		if err := runBridge(ctx, *port, *internal, *provider, string(key), flags.Args(), watch); err != nil {
			fmt.Fprintln(os.Stderr, "translator:", err)
			return 1
		}
		return 0
	}
	s := &server{path: *path}
	snap, err := s.load()
	if err == nil {
		srv := http.Server{Addr: net.JoinHostPort(snap.cfg.Host, strconv.Itoa(snap.cfg.Port)), Handler: s, ReadHeaderTimeout: 10 * time.Second}
		ctx, stop := signal.NotifyContext(context.Background(), proc.TermSignals()...)
		defer stop()
		err = runHTTPServer(ctx, &srv)
		if err == nil {
			return 0
		}
	}
	fmt.Fprintln(os.Stderr, "translator:", err)
	return 1
}

// ServerShutdownTimeout bounds how long active HTTP requests have to finish on shutdown.
const ServerShutdownTimeout = 1500 * time.Millisecond

func runHTTPServer(ctx context.Context, srv *http.Server) error {
	result := make(chan error, 1)
	go func() { result <- srv.ListenAndServe() }()
	select {
	case err := <-result:
		return errors.Join(err, shutdownHTTPServer(srv, ServerShutdownTimeout))
	case <-ctx.Done():
		stopErr := shutdownHTTPServer(srv, ServerShutdownTimeout)
		err := <-result
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		return errors.Join(err, stopErr)
	}
}

func shutdownHTTPServer(srv *http.Server, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}

func isSSE(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

// The adapter publishes by rename. Stat the open descriptor so the identity
// attached to a snapshot always refers to the bytes we decoded.
func (s *server) load() (*snapshot, error) {
	old := s.active.Load()
	if s.bridge != nil || s.path == "" {
		return old, nil
	}
	if old != nil {
		st, err := os.Stat(s.path)
		if err != nil {
			return nil, err
		}
		if sameFile(old.info, st) {
			return old, nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old = s.active.Load()
	f, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if old != nil && sameFile(old.info, info) {
		return old, nil
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err = json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	c, err := buildSnapshot(old, cfg, true)
	if err != nil {
		return nil, err
	}
	c.info = info
	s.active.Store(c)
	return c, nil
}

func sendJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func failure(status int, msg string) object {
	kind := map[int]string{400: "invalid_request_error", 401: "authentication_error", 404: "not_found_error"}[status]
	if kind == "" {
		kind = "api_error"
	}
	return object{"type": "error", "error": object{"type": kind, "message": msg}}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := s.load()
	if err != nil {
		sendJSON(w, 503, failure(503, "configuration unavailable"))
		return
	}
	matches := func(k string) bool { return subtle.ConstantTimeCompare([]byte(k), []byte(c.cfg.APIKey)) == 1 }
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !matches(r.Header.Get("X-Api-Key")) && !(bearer && matches(token)) {
		sendJSON(w, 401, failure(401, "invalid API key"))
		return
	}
	if r.Method == "GET" && r.URL.Path == "/v1/models" {
		if s.bridge != nil {
			s.bridge.list(r.Context(), c, w, r.URL.RawQuery)
			return
		}
		data := make([]object, 0, len(c.cfg.Models))
		for _, m := range c.cfg.Models {
			data = append(data, object{"id": m.Name, "object": "model"})
		}
		sendJSON(w, 200, object{"object": "list", "data": data})
		return
	}
	if r.Method == "POST" && r.URL.Path == "/v1/messages/count_tokens" {
		s.serveCountTokens(w, r, c)
		return
	}
	if r.Method != "POST" || r.URL.Path != "/v1/messages" {
		sendJSON(w, 404, failure(404, "unknown endpoint"))
		return
	}
	s.serveMessages(w, r, c)
}

func (s *server) serveCountTokens(w http.ResponseWriter, r *http.Request, c *snapshot) {
	raw, err := io.ReadAll(r.Body)
	var top map[string]json.RawMessage
	if err == nil {
		top, err = decodeTop(raw)
	}
	if err != nil {
		sendJSON(w, 400, failure(400, "invalid request"))
		return
	}
	var model string
	_ = json.Unmarshal(top["model"], &model)
	route, ok := c.routes[model]
	if s.bridge != nil && model != "" {
		route, ok = s.bridge.route(r.Context(), c, model), true
	}
	if !ok {
		sendJSON(w, 404, failure(404, "unknown model"))
		return
	}
	if route.Dialect != "anthropic" {
		sendJSON(w, 404, failure(404, "unknown endpoint"))
		return
	}
	target := ctxwindow.APIURL(c.cfg.Upstream, "/v1/messages/count_tokens")
	resp, err := c.forward(r, target, route.Dialect, raw)
	if err != nil {
		c.upstreamFailure(w, r, target, err)
		return
	}
	defer resp.Body.Close()
	copyUpstreamResponse(w, resp)
}

func (s *server) serveMessages(w http.ResponseWriter, r *http.Request, c *snapshot) {
	body, raw, top, model, err := readMessages(r, s.bridge != nil || c.hasNative)
	if err != nil {
		sendJSON(w, 400, failure(400, "invalid request"))
		return
	}
	route, ok := c.routes[model]
	if s.bridge != nil && model != "" {
		route, ok = s.bridge.route(r.Context(), c, model), true
		w.Header().Set(shim.PreserveToolIDsHeader, "true")
	}
	if !ok {
		sendJSON(w, 404, failure(404, "unknown model"))
		return
	}
	native := route.Dialect == "anthropic"
	var cd codec
	var target string
	var payload []byte
	if native {
		target = ctxwindow.APIURL(c.cfg.Upstream, "/v1/messages")
		if top != nil && nativePassthroughUnchanged(route, top) {
			payload = raw
		}
	} else {
		cd = dialectCodec(route.Dialect)
		if cd == nil {
			sendJSON(w, 400, failure(400, "unsupported dialect"))
			return
		}
	}
	if payload == nil {
		if body == nil {
			body, err = decode(bytes.NewReader(raw))
			if err != nil {
				sendJSON(w, 400, failure(400, "invalid request"))
				return
			}
		}
		if !native {
			target = cd.endpoint(c, route, body["stream"] == true)
		}
		translated, err := translateRequestErr(cd, c.cache, route, body)
		if err != nil {
			sendJSON(w, 400, failure(400, err.Error()))
			return
		}
		payload, _ = json.Marshal(translated)
	}
	c.serveMessageResponse(w, r, route, cd, target, payload, body)
}

func readMessages(r *http.Request, readRaw bool) (body object, raw []byte, top map[string]json.RawMessage, model string, err error) {
	if readRaw {
		raw, err = io.ReadAll(r.Body)
		if err == nil {
			top, err = decodeTop(raw)
		}
		if err == nil {
			_ = json.Unmarshal(top["model"], &model)
		}
		return
	}
	body, err = decode(r.Body)
	if err == nil {
		model = str(body["model"])
	}
	return
}

func (c *snapshot) serveMessageResponse(w http.ResponseWriter, r *http.Request, route ModelRoute, cd codec, target string, payload []byte, body object) {
	resp, err := c.forward(r, target, route.Dialect, payload)
	if err != nil {
		c.upstreamFailure(w, r, target, err)
		return
	}
	defer resp.Body.Close()
	if route.Dialect == "anthropic" || resp.StatusCode/100 != 2 {
		copyUpstreamResponse(w, resp)
		return
	}
	t := newTurn(cd, c.cache, route, w, body["stream"] == true)
	if isSSE(resp) {
		t.stream(resp.Body)
	} else {
		out, err := decode(resp.Body)
		if err != nil {
			t.fail(nil)
			return
		}
		t.complete(out)
	}
}

// urlInError matches a URL embedded in an error string so its userinfo can
// be removed before the error reaches a client or the log.
var urlInError = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"']+`)

// upstreamFailureMessage names the upstream and proxy route a transport error
// happened on, never a credential. The bare "gateway request failed" made an
// unreachable private route look like a healthy local gateway's transient
// server error; the cause is what the person needs.
func upstreamFailureMessage(target, proxyURL string, err error) string {
	cause := err
	var ue *url.Error
	if errors.As(err, &ue) {
		cause = ue.Err
	}
	detail := urlInError.ReplaceAllStringFunc(cause.Error(), profile.RedactURL)
	msg := "upstream request to " + profile.RedactURL(target) + " failed"
	if proxyURL != "" {
		msg += " via proxy " + profile.RedactURL(proxyURL)
	}
	if detail != "" {
		msg += ": " + detail
	}
	return msg
}

// upstreamFailure logs the transport error and answers the client with the
// cause, not a generic 502. Headers and payload bytes never reach this path.
func (c *snapshot) upstreamFailure(w http.ResponseWriter, r *http.Request, target string, err error) {
	msg := upstreamFailureMessage(target, c.cfg.ProxyURL, err)
	fmt.Fprintf(os.Stderr, "translator: upstream error on %s %s: %s\n", r.Method, r.URL.Path, msg)
	sendJSON(w, 502, failure(502, msg))
}

func copyUpstreamResponse(w http.ResponseWriter, resp *http.Response) {
	for _, h := range []string{"Content-Type", "Retry-After", shim.ShouldRetryHeader, "Request-Id", "X-Request-Id", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(flushWriter{w}, resp.Body)
}

type flushWriter struct{ http.ResponseWriter }

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	http.NewResponseController(w.ResponseWriter).Flush()
	return n, err
}

type readCloser struct {
	io.Reader
	io.Closer
}

const (
	// DefaultTransportRetry bounds pre-stream transport/proxy retries. With
	// 250 ms..5 s exponential backoff, 12 retries span ~43 s — clearing proxy
	// fast-fail holds and brief tunnel or daemon reconnects while canceling
	// immediately when the caller's request context ends.
	DefaultTransportRetry = 12
	forwardRetryBase      = 250 * time.Millisecond
	forwardRetryCap       = 5 * time.Second
)

var forwardRetrySleep = func(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func parseRetryAfterHeader(h http.Header) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(raw); err == nil {
		if d := time.Until(when); d > 0 {
			return d, true
		}
	}
	return 0, false
}

func forwardRetryDelay(h http.Header, attempt int) time.Duration {
	if d, ok := parseRetryAfterHeader(h); ok {
		return min(d, forwardRetryCap)
	}
	shift := min(attempt, 10)
	return min(forwardRetryBase<<shift, forwardRetryCap)
}

// Peek before committing downstream headers: a connection dropped immediately
// after the gateway's 200 is still a pre-stream transport failure.
func (c *snapshot) forward(r *http.Request, target, dialect string, payload []byte) (*http.Response, error) {
	httpAttempts, transportAttempts := 0, 0
	for {
		req, err := c.newUpstreamRequest(r, target, dialect, payload)
		if err != nil {
			return nil, err
		}
		var retryHdr http.Header
		resp, err := c.client.Do(req)
		if err == nil {
			var done bool
			done, retryHdr, err = c.checkUpstreamResponse(resp, httpAttempts)
			if done {
				return resp, nil
			}
		}
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		var delay time.Duration
		if err != nil {
			// Evict pooled idle sockets so the next attempt dials a fresh tunnel
			// instead of reusing half-open connections left behind by a network drop.
			c.client.CloseIdleConnections()
			if transportAttempts >= c.cfg.TransportRetry {
				return nil, err
			}
			delay = forwardRetryDelay(nil, transportAttempts)
			transportAttempts++
		} else {
			delay = forwardRetryDelay(retryHdr, httpAttempts)
			httpAttempts++
		}
		if !forwardRetrySleep(r.Context(), delay) {
			return nil, r.Context().Err()
		}
	}
}

func (c *snapshot) newUpstreamRequest(r *http.Request, target, dialect string, payload []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(r.Context(), "POST", target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.AffinityHeader != "" {
		if v := r.Header.Get(c.cfg.AffinityHeader); v != "" {
			req.Header.Set(c.cfg.AffinityHeader, v)
		}
	}
	if dialect == "anthropic" {
		req.Header.Set("X-Api-Key", c.cfg.APIKey)
		v := r.Header.Get("Anthropic-Version")
		if v == "" {
			v = wire.AnthropicVersion
		}
		req.Header.Set("Anthropic-Version", v)
		for _, b := range r.Header.Values("Anthropic-Beta") {
			req.Header.Add("Anthropic-Beta", b)
		}
		ua := c.cfg.UserAgent
		if ua == "" {
			ua = r.UserAgent()
		}
		req.Header.Set("User-Agent", ua)
	} else if dialect == "gemini" {
		req.Header.Set("X-Goog-Api-Key", c.cfg.APIKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	return req, nil
}

func peekSuccessBody(resp *http.Response) (bool, error) {
	if isSSE(resp) {
		reader := bufio.NewReader(resp.Body)
		if _, err := reader.Peek(1); err == nil {
			resp.Body = readCloser{reader, resp.Body}
			return true, nil
		} else {
			resp.Body.Close()
			return false, err
		}
	}
	// A truncated JSON body is still retryable: nothing has been sent yet.
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		resp.Body = io.NopCloser(bytes.NewReader(data))
		return true, nil
	}
	return false, err
}

func (c *snapshot) checkRateLimitResponse(resp *http.Response, httpAttempts int) (bool, http.Header) {
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	nonRetryable := shim.IsNonRetryableError(resp.StatusCode, errBody)
	ra, hasRA := parseRetryAfterHeader(resp.Header)
	longLockout := hasRA && ra > forwardRetryCap
	if nonRetryable || longLockout || httpAttempts >= c.cfg.RequestRetry {
		if nonRetryable {
			resp.Header.Set(shim.ShouldRetryHeader, "false")
		}
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(errBody), resp.Body), resp.Body}
		return true, nil
	}
	resp.Body.Close()
	return false, resp.Header
}

func isRetryableStatus(code int) bool {
	return code == 408 || code == 429 || code >= 500
}

func (c *snapshot) checkUpstreamResponse(resp *http.Response, httpAttempts int) (bool, http.Header, error) {
	code := resp.StatusCode
	if code/100 == 2 {
		ok, err := peekSuccessBody(resp)
		return ok, nil, err
	}
	if code == http.StatusPaymentRequired {
		resp.Header.Set(shim.ShouldRetryHeader, "false")
		return true, nil, nil
	}
	if code == http.StatusTooManyRequests && !shim.RetryForbidden(resp.Header) {
		done, retryHdr := c.checkRateLimitResponse(resp, httpAttempts)
		return done, retryHdr, nil
	}
	if httpAttempts >= c.cfg.RequestRetry || shim.RetryForbidden(resp.Header) || !isRetryableStatus(code) {
		return true, nil, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return false, resp.Header, nil
}
