package agentproxy

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/modelid"
)

// GatewayOptions configures a multi-profile Anthropic HTTP gateway that serves
// any locally configured ccmorph profile under /p/<profile>/<path>.
//
// Authentication is fail-closed: Token is required unless AllowUnauthenticated
// is explicitly set on a loopback Listen address.
type GatewayOptions struct {
	Listen               string
	Token                string
	AllowUnauthenticated bool
	AllowedProfiles      map[string]bool
	Resolve              func(Pick) (Target, error)
	ConfDir              string
	Budget               *BudgetGate
	Upstream             *url.URL
	TLS                  *tls.Config
	Logf                 func(format string, args ...any)
}

// Gateway is a running multi-profile HTTP gateway.
type Gateway struct {
	opts            GatewayOptions
	ln              net.Listener
	srv             *http.Server
	rp              *httputil.ReverseProxy
	budget          *BudgetGate
	done            <-chan struct{}
	shutdownTimeout time.Duration
	activeMu        sync.Mutex
	active          sync.WaitGroup
	activeDone      chan struct{} // Non-nil once handler admission closes.
	upgrades        rawConns
}

type gatewayCtxKey struct{}

type gatewayDecision struct {
	url         *url.URL
	target      Target
	body        []byte
	profile     string
	trackBudget bool
}

// StartGateway binds o.Listen and starts serving /healthz and /p/<profile>/...
// until Close is called.
func StartGateway(o GatewayOptions) (*Gateway, error) {
	if o.Resolve == nil {
		return nil, errors.New("gateway requires a profile resolver")
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	listen := strings.TrimSpace(o.Listen)
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	if o.Token == "" {
		if !o.AllowUnauthenticated {
			return nil, errors.New("gateway requires a token (--token-file or CCMORPH_SERVE_TOKEN)")
		}
		if !isLoopbackListenHost(host) {
			return nil, fmt.Errorf("gateway refuses --no-auth on non-loopback address %q", listen)
		}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	budget := o.Budget
	if budget == nil && o.ConfDir != "" {
		budget = NewBudgetGate(o.ConfDir)
	}
	done := make(chan struct{})
	g := &Gateway{opts: o, ln: ln, budget: budget, done: done, shutdownTimeout: 5 * time.Second, upgrades: newRawConns()}
	tr := proxyTransport(o.Upstream, o.TLS)
	g.rp = &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1, // SSE streams through live
		Rewrite: func(pr *httputil.ProxyRequest) {
			d := pr.In.Context().Value(gatewayCtxKey{}).(*gatewayDecision)
			pr.Out.URL = d.url
			pr.Out.Host = d.url.Host
			d.target.setAuth(pr.Out.Header)
			replaceBody(pr.Out, d.body)
		},
		ModifyResponse: func(r *http.Response) error {
			d := r.Request.Context().Value(gatewayCtxKey{}).(*gatewayDecision)
			g.budget.tapUsage(r, nil, d.trackBudget, d.profile)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			g.opts.Logf("gateway: upstream error on %s %s: %v", r.Method, r.URL.Path, err)
			writeGatewayError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		},
	}
	g.srv = &http.Server{Handler: http.HandlerFunc(g.serveHTTP), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		defer close(done)
		if err := g.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.opts.Logf("gateway: serve failed: %v", err)
		}
	}()
	return g, nil
}

// Addr is the bound host:port the gateway is listening on.
func (g *Gateway) Addr() string { return g.ln.Addr().String() }

// Close stops the gateway and gives active handlers a bounded time to finish.
func (g *Gateway) Close() error {
	g.upgrades.closeAll()
	ctx, cancel := context.WithTimeout(context.Background(), g.shutdownTimeout)
	defer cancel()
	err := g.srv.Shutdown(ctx)
	if err != nil {
		_ = g.srv.Close()
	}
	<-g.done
	select {
	case <-g.joinHandlers():
	case <-time.After(g.shutdownTimeout):
		err = context.DeadlineExceeded
	}
	g.rp.Transport.(*http.Transport).CloseIdleConnections()
	return err
}

func (g *Gateway) joinHandlers() <-chan struct{} {
	g.activeMu.Lock()
	defer g.activeMu.Unlock()
	// An accepted connection can enter ServeHTTP after Server.Close returns.
	// Close admission before Wait so a late request cannot add new work.
	if g.activeDone == nil {
		done := make(chan struct{})
		g.activeDone = done
		go func() {
			g.active.Wait()
			close(done)
		}()
	}
	return g.activeDone
}

func (g *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request) {
	g.activeMu.Lock()
	if g.activeDone != nil {
		g.activeMu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	g.active.Add(1)
	g.activeMu.Unlock()
	defer g.active.Done()
	origRawPath, cleanedPath := canonicalGatewayPath(r.URL)
	if r.URL.Path == "/healthz" {
		serveGatewayHealth(w, r)
		return
	}
	prof, restPath, ok := parseGatewayPath(r.URL.Path)
	if !ok {
		writeGatewayError(w, http.StatusNotFound, "not_found_error", "expected /p/<profile>/<path>")
		return
	}
	if !g.allowGatewayProfile(w, r, prof) {
		return
	}
	routeStatus, inference := gatewayRoute(r.Method, restPath)
	if routeStatus != 0 {
		if routeStatus == http.StatusMethodNotAllowed {
			writeGatewayError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		} else {
			writeGatewayError(w, http.StatusNotFound, "not_found_error", "unsupported gateway path")
		}
		return
	}
	restRawPath, sepOK := gatewayRawRestPath(origRawPath, prof, restPath, cleanedPath)
	if !sepOK {
		writeGatewayError(w, http.StatusBadRequest, "invalid_request_error", "encoded path separators are not allowed")
		return
	}

	trackBudget, ok := g.checkGatewayBudget(w, r, prof, restPath, inference)
	if !ok {
		return
	}
	body, ok := readGatewayBody(w, r, inference)
	if !ok {
		return
	}

	target, err := g.opts.Resolve(Pick{Word: prof, Model: body.askedModel, Strict: true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeGatewayError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("profile %q not found", prof))
			return
		}
		g.opts.Logf("gateway: resolve %s (model=%q) failed: %v", prof, body.askedModel, err)
		writeGatewayError(w, http.StatusBadGateway, "api_error", fmt.Sprintf("profile %q unavailable: %v", prof, err))
		return
	}
	if target.Release != nil {
		defer target.Release()
	}

	outBody := body.rewrite(target)

	outURL := join(target.Base, &url.URL{Path: restPath, RawPath: restRawPath, RawQuery: r.URL.RawQuery})
	d := &gatewayDecision{
		url:         outURL,
		target:      target,
		body:        outBody,
		profile:     prof,
		trackBudget: trackBudget,
	}
	serveTrackedUpgrade(g.rp, &g.upgrades, w, r.WithContext(context.WithValue(r.Context(), gatewayCtxKey{}, d)))
}

func serveGatewayHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeGatewayError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
	}
}

func (g *Gateway) allowGatewayProfile(w http.ResponseWriter, r *http.Request, prof string) bool {
	if g.opts.Token != "" && !authorizedGatewayRequest(r, g.opts.Token) {
		writeGatewayError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing gateway token")
		return false
	}
	if !profile.ValidName(prof) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_request_error", "invalid profile name")
		return false
	}
	if len(g.opts.AllowedProfiles) > 0 && !g.opts.AllowedProfiles[prof] {
		writeGatewayError(w, http.StatusForbidden, "permission_error", fmt.Sprintf("profile %q is not exposed by this gateway", prof))
		return false
	}
	return true
}

func canonicalGatewayPath(u *url.URL) (string, bool) {
	// The server mounts serveHTTP directly, not on an http.ServeMux, so the
	// request path arrives raw: "//" and ".." segments are exactly as the
	// client typed them. Canonicalize before anything reads the path, so
	// profile parsing, the allowlist, route enforcement, isInference and the
	// upstream join all see one cleaned spelling. A traversal that cleans out
	// of /p/<profile>/ then simply fails parseGatewayPath and is 404, and an
	// unclean inference path is enforced on like the canonical one.
	origRawPath := u.RawPath
	cleanedPath := false
	if cleaned := path.Clean(u.Path); cleaned != u.Path {
		// path.Clean also drops the trailing slash that http.ServeMux keeps
		// for a route path. Restore one the request already carried, so a
		// path whose only oddity was its slash is served exactly as typed and
		// the upstream endpoint never moves; an unclean path is still cleaned
		// around the kept slash.
		if cleaned != "/" && strings.HasSuffix(u.Path, "/") {
			cleaned += "/"
		}
		if cleaned != u.Path {
			u.Path = cleaned
			u.RawPath = ""
			cleanedPath = true
		}
	}
	return origRawPath, cleanedPath
}

func (g *Gateway) checkGatewayBudget(w http.ResponseWriter, r *http.Request, prof, restPath string, inference bool) (trackBudget, allowed bool) {
	if inference && g.budget != nil {
		limit, spent, exceeded, err := g.budget.Check(prof)
		if err != nil {
			g.opts.Logf("gateway: budget read for %s failed: %v", prof, err)
		}
		if exceeded {
			if limit > 0 {
				g.opts.Logf("gateway: blocked %s %s on %s (monthly budget $%.2f / $%.2f)", r.Method, restPath, prof, spent, limit)
			}
			writeBudgetError(w, prof, spent, limit)
			return false, false
		}
		if limit > 0 {
			trackBudget = true
		}
	}

	return trackBudget, true
}

type gatewayBody struct {
	wire, plain []byte
	bodyCoding  coding
	obj         *ordjson.Obj
	modelSpan   shim.Span
	askedModel  string
}

func readGatewayBody(w http.ResponseWriter, r *http.Request, inference bool) (gatewayBody, bool) {
	var b gatewayBody
	if inference && r.Body != nil && r.Body != http.NoBody {
		var whole bool
		var err error
		b.wire, whole, err = readUpTo(r, inferenceMax)
		if err != nil {
			writeGatewayError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
			return b, false
		}
		if whole && len(b.wire) > 0 {
			if p, c, derr := decodeBody(b.wire, r.Header, inferenceMax); derr == nil {
				b.plain, b.bodyCoding = p, c
				b.askedModel, b.modelSpan, b.obj = gatewayModelSpan(b.plain)
			}
		} else {
			// Body exceeded inferenceMax; readUpTo restored r.Body so ReverseProxy streams it untouched.
			b.wire = nil
		}
	}

	return b, true
}

func (b gatewayBody) rewrite(target Target) []byte {
	outBody := b.wire
	if b.obj != nil {
		changed := normalizeWindowMarker(b.obj)
		if bare := modelid.TrimWindowMarker(b.askedModel); modelid.IsTier(modelid.TierWord(bare)) {
			if mapped := target.Spec().tier(bare); mapped != "" && mapped != bare {
				b.obj.Set("model", mapped)
				changed = true
			}
		}
		if changed {
			outBody = encodeBody(ordjson.Marshal(b.obj, false), b.bodyCoding)
		}
	} else if b.modelSpan.End != 0 {
		model := modelid.TrimWindowMarker(b.askedModel)
		if modelid.IsTier(modelid.TierWord(model)) {
			if mapped := target.Spec().tier(model); mapped != "" && mapped != model {
				model = mapped
			}
		}
		if model != b.askedModel {
			outBody = encodeBody(shim.Apply(b.plain, []shim.Edit{{
				Start: b.modelSpan.Start, End: b.modelSpan.End, Raw: ordjson.Marshal(model, false),
			}}), b.bodyCoding)
		}
	}

	return outBody
}

// gatewayModelSpan reads only top-level members, without decoding the message
// tree. Duplicate model keys retain the legacy parser's deduplication semantics.
func gatewayModelSpan(plain []byte) (string, shim.Span, *ordjson.Obj) {
	if !utf8.Valid(plain) || !json.Valid(plain) {
		return "", shim.Span{}, nil
	}
	i := 0
	for plain[i] == ' ' || plain[i] == '\t' || plain[i] == '\n' || plain[i] == '\r' {
		i++
	}
	if plain[i] != '{' {
		return "", shim.Span{}, nil
	}
	members, _ := shim.Object(plain, i)
	var span shim.Span
	for _, member := range members {
		if member.Key != "model" {
			continue
		}
		if span.End != 0 {
			v, err := ordjson.Parse(plain)
			if err == nil {
				if obj, ok := v.(*ordjson.Obj); ok {
					asked, _ := str(obj, "model")
					return asked, shim.Span{}, obj
				}
			}
			return "", shim.Span{}, nil
		}
		span = member.Value
	}
	if span.End == 0 || plain[span.Start] != '"' {
		return "", shim.Span{}, nil
	}
	return shim.Unquote(plain[span.Start:span.End]), span, nil
}

// gatewayRoute restricts forwarding to the Anthropic Messages and Models API
// surface so arbitrary upstream paths (such as /v1/chat/completions or /v1/responses)
// cannot bypass BudgetGate and model-tier rewrites with the profile's credential.
func gatewayRoute(method, restPath string) (status int, inference bool) {
	if isInference(restPath) {
		return 0, true
	}
	if restPath == "/v1/models" || strings.HasPrefix(restPath, "/v1/models/") {
		if method == http.MethodGet || method == http.MethodHead {
			return 0, false
		}
		return http.StatusMethodNotAllowed, false
	}
	return http.StatusNotFound, false
}

// gatewayRawRestPath rejects percent-encoded path separators (%2f, %5c) on
// route segments where they would turn into path separators or disguise routing,
// while preserving RawPath escaping on /v1/models/<id> lookups (e.g. openai%2Fmodel).
func gatewayRawRestPath(origRawPath, prof, restPath string, cleanedPath bool) (string, bool) {
	if origRawPath == "" {
		return "", true
	}
	lower := strings.ToLower(origRawPath)
	hasEncodedSep := strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
	if !hasEncodedSep {
		return "", true
	}
	if cleanedPath || !strings.HasPrefix(restPath, "/v1/models/") {
		return "", false
	}
	rawPrefix := "/p/" + prof + "/v1/models/"
	if !strings.HasPrefix(origRawPath, rawPrefix) {
		return "", false
	}
	rawID := origRawPath[len(rawPrefix):]
	if strings.Contains(strings.ToLower(rawID), "%5c") {
		return "", false
	}
	return "/v1/models/" + rawID, true
}

func parseGatewayPath(path string) (prof, rest string, ok bool) {
	after, found := strings.CutPrefix(path, "/p/")
	if !found || after == "" {
		return "", "", false
	}
	if i := strings.IndexByte(after, '/'); i >= 0 {
		return after[:i], after[i:], after[:i] != ""
	}
	return after, "/", true
}

func authorizedGatewayRequest(r *http.Request, want string) bool {
	if got := strings.TrimSpace(r.Header.Get("X-Api-Key")); got != "" {
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
			return true
		}
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		got := strings.TrimSpace(auth[7:])
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
			return true
		}
	}
	return false
}

func isLoopbackListenHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeGatewayError(w http.ResponseWriter, status int, errType, msg string) {
	// The gateway's existing encoding writes type before error and a newline.
	type detail struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	payload, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Error detail `json:"error"`
	}{"error", detail{errType, msg}})
	writeJSONError(w, status, payload)
	_, _ = w.Write([]byte("\n"))
}
