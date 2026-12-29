package agentproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStartGatewayAuthGuards(t *testing.T) {
	noop := func(Pick) (Target, error) { return Target{}, nil }

	if _, err := StartGateway(GatewayOptions{Listen: "127.0.0.1:0", Resolve: noop}); err == nil {
		t.Fatal("expected error when no token and AllowUnauthenticated=false")
	}
	for _, listen := range []string{"0.0.0.0:0", ":0"} {
		gw, err := StartGateway(GatewayOptions{Listen: listen, AllowUnauthenticated: true, Resolve: noop})
		if err == nil {
			gw.Close()
			t.Errorf("expected error for AllowUnauthenticated on wildcard address %q", listen)
		}
	}
	gw, err := StartGateway(GatewayOptions{Listen: "127.0.0.1:0", AllowUnauthenticated: true, Resolve: noop})
	if err != nil {
		t.Fatalf("loopback AllowUnauthenticated should succeed: %v", err)
	}
	defer gw.Close()
}

func TestGatewayRoutingAuthCredentialsModelsAndStreaming(t *testing.T) {
	type captured struct {
		path      string
		query     string
		apiKey    string
		auth      string
		beta      string
		body      string
		pickedMod string
	}
	var got captured
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = captured{
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			apiKey: r.Header.Get("X-Api-Key"),
			auth:   r.Header.Get("Authorization"),
			beta:   r.Header.Get("Anthropic-Beta"),
			body:   string(b),
		}
		if r.URL.Path == "/v1/messages" && strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\"}\n\n")
			if fl != nil {
				fl.Flush()
			}
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message"}`))
	}))
	defer upstream.Close()
	upURL, _ := url.Parse(upstream.URL)
	prefixedURL, _ := url.Parse(upstream.URL + "/anthropic")

	var lastPick Pick
	gw, err := StartGateway(GatewayOptions{
		Listen:          "127.0.0.1:0",
		Token:           "gw-secret-token",
		AllowedProfiles: map[string]bool{"gw": true, "acct": true, "missing": true},
		Resolve: func(p Pick) (Target, error) {
			lastPick = p
			switch p.Word {
			case "gw":
				return Target{
					Base:  prefixedURL,
					Key:   "real-upstream-key",
					Tiers: map[string]string{"sonnet": "provider-sonnet-v2"},
				}, nil
			case "acct":
				return Target{Base: upURL, OAuth: "oauth-live-token"}, nil
			case "missing":
				return Target{}, fmt.Errorf("profile %q: %w", p.Word, os.ErrNotExist)
			default:
				return Target{}, errors.New("unexpected profile")
			}
		},
	})
	if err != nil {
		t.Fatalf("StartGateway: %v", err)
	}
	defer gw.Close()
	base := "http://" + gw.Addr()

	// 1. /healthz works without auth; POST /healthz -> 405.
	resp, err := http.Get(base + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: status=%v err=%v", resp, err)
	}
	resp.Body.Close()
	resp, err = http.Post(base+"/healthz", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz: status=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// 2. Missing or wrong token -> 401.
	resp, err = http.Post(base+"/p/gw/v1/messages", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request: status=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// 3. Disallowed profile -> 403; invalid name -> 400; missing -> 404; bad path -> 404.
	doReq := func(method, path, authHeader, apiKeyHeader, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if apiKeyHeader != "" {
			req.Header.Set("X-Api-Key", apiKeyHeader)
		}
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"bad root", "/v1/messages", http.StatusNotFound},
		{"disallowed profile", "/p/other/v1/messages", http.StatusForbidden},
		{"invalid profile name", "/p/bad..name/v1/messages", http.StatusBadRequest},
		{"missing profile", "/p/missing/v1/messages", http.StatusNotFound},
	} {
		r := doReq(http.MethodPost, tc.path, "Bearer gw-secret-token", "", `{"model":"x"}`)
		r.Body.Close()
		if r.StatusCode != tc.want {
			t.Errorf("%s (%s): status=%d, want %d", tc.name, tc.path, r.StatusCode, tc.want)
		}
	}

	// 4. Concrete model passes byte-for-byte untouched; gateway token replaced with upstream key; base path joined.
	rawConcrete := `{"model":"concrete-model-id","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	r := doReq(http.MethodPost, "/p/gw/v1/messages?beta=true", "", "gw-secret-token", rawConcrete)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("gw concrete model: status=%d", r.StatusCode)
	}
	if lastPick.Word != "gw" || lastPick.Model != "concrete-model-id" {
		t.Fatalf("Resolve pick = %+v, want gw/concrete-model-id", lastPick)
	}
	if got.path != "/anthropic/v1/messages" || got.query != "beta=true" {
		t.Fatalf("upstream URL = %s?%s", got.path, got.query)
	}
	if got.apiKey != "real-upstream-key" || got.auth != "Bearer real-upstream-key" {
		t.Fatalf("upstream auth = key:%q auth:%q", got.apiKey, got.auth)
	}
	if got.body != rawConcrete {
		t.Fatalf("concrete body was modified:\ngot:  %s\nwant: %s", got.body, rawConcrete)
	}

	// 5. Bare tier alias + window marker resolves to profile tier model.
	r = doReq(http.MethodPost, "/p/gw/v1/messages", "Bearer gw-secret-token", "", `{"model":"sonnet[1m]","max_tokens":1}`)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("gw tier alias: status=%d", r.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got.body), &parsed); err != nil || parsed["model"] != "provider-sonnet-v2" {
		t.Fatalf("tier rewrite got body=%s err=%v", got.body, err)
	}

	// 6. OAuth account target strips X-Api-Key, sets Bearer OAuth + oauth beta, and streams SSE live.
	r = doReq(http.MethodPost, "/p/acct/v1/messages", "", "gw-secret-token", `{"model":"claude-sonnet-5-5","stream":true}`)
	sseBody, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("acct SSE: status=%d", r.StatusCode)
	}
	if got.apiKey != "" || got.auth != "Bearer oauth-live-token" || !strings.Contains(got.beta, oauthBeta) {
		t.Fatalf("acct OAuth headers = key:%q auth:%q beta:%q", got.apiKey, got.auth, got.beta)
	}
	if !bytes.Contains(sseBody, []byte("message_start")) || !bytes.Contains(sseBody, []byte("message_stop")) {
		t.Fatalf("SSE stream body = %q", string(sseBody))
	}
}

func TestGatewayCloseDropsIdleUpstreamAudit25(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "upstream")
	}))
	idle, closed := watchUpstreamKeepAlive(upstream)
	upstream.Start()
	t.Cleanup(upstream.Close)
	base, _ := url.Parse(upstream.URL)
	gw, err := StartGateway(GatewayOptions{
		Listen: "127.0.0.1:0", AllowUnauthenticated: true,
		Resolve: func(Pick) (Target, error) { return Target{Base: base}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Close() })
	client := &http.Client{Transport: &http.Transport{}, Timeout: time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Post("http://"+gw.Addr()+"/p/gw/v1/messages", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "upstream" {
		t.Fatalf("upstream response = %s, %q, %v", resp.Status, body, err)
	}
	awaitAudit25(t, idle, "upstream keep-alive to become idle")
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	awaitAudit25(t, closed, "upstream keep-alive to close after Gateway.Close")
}

func TestGatewayCloseStopsUpgradeAudit26(t *testing.T) {
	testUpgradeShutdownAudit26(t, func(t *testing.T, upstream *httptest.Server) (net.Conn, string, func() error) {
		upstream.Start()
		base, _ := url.Parse(upstream.URL)
		gw, err := StartGateway(GatewayOptions{
			AllowUnauthenticated: true,
			Resolve:              func(Pick) (Target, error) { return Target{Base: base}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gw.Close() })
		return dialUpgradeAudit26(t, gw.Addr()), "/p/gw/v1/models", gw.Close
	})
}

// A bare HandlerFunc (unlike http.ServeMux) receives the raw request path, so
// "//" and ".." segments must be canonicalized before profile parsing, the
// allowlist, isInference and the upstream join: unclean inference paths still
// hit the BudgetGate and tier rewriting, and traversal out of /p/<profile>/
// reaches no profile's upstream, allowed or not.
func TestGatewayCanonicalizesUncleanPathsBeforeChecks(t *testing.T) {
	type capture struct {
		path, query, body string
	}
	var lastGW, lastCapped capture
	newUp := func(dst *capture) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			*dst = capture{path: r.URL.Path, query: r.URL.RawQuery, body: string(b)}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message"}`))
		}))
		t.Cleanup(s.Close)
		return s
	}
	gwBase, err := url.Parse(newUp(&lastGW).URL + "/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	cappedBase, err := url.Parse(newUp(&lastCapped).URL)
	if err != nil {
		t.Fatal(err)
	}

	gate := &BudgetGate{
		ReadLimit: func(_, name string) (float64, bool, error) {
			if name == "capped" {
				return 1.0, true, nil
			}
			return 100.0, true, nil
		},
		ReadSpend: func(string) (float64, error) { return 2.0, nil },
	}
	gw, err := StartGateway(GatewayOptions{
		Listen:               "127.0.0.1:0",
		AllowUnauthenticated: true,
		AllowedProfiles:      map[string]bool{"capped": true, "gw": true},
		Budget:               gate,
		Resolve: func(p Pick) (Target, error) {
			switch p.Word {
			case "capped":
				return Target{Base: cappedBase, Key: "k"}, nil
			case "gw":
				return Target{Base: gwBase, Key: "k", Tiers: map[string]string{"sonnet": "provider-sonnet-v2"}}, nil
			}
			return Target{}, fmt.Errorf("profile %q: %w", p.Word, os.ErrNotExist)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	base := "http://" + gw.Addr()
	post := func(path, body string) int {
		t.Helper()
		resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, tc := range []struct{ name, path string }{
		{"empty segment", "/p/capped//v1/messages"},
		{"dotdot segment", "/p/capped/v1/../v1/messages"},
		{"dot segment", "/p/capped/v1/./messages"},
		{"encoded traversal", "/p/capped/v1/%2e%2e/v1/messages"},
		{"empty segment trailing slash", "/p/capped//v1/messages/"},
		{"dotdot segment trailing slash", "/p/capped/v1/../v1/messages/"},
	} {
		lastCapped = capture{}
		if code := post(tc.path, `{"model":"m"}`); code != http.StatusTooManyRequests {
			t.Errorf("over-budget %s (%s): status=%d, want 429", tc.name, tc.path, code)
		}
		if lastCapped != (capture{}) {
			t.Errorf("over-budget %s reached the upstream at %q", tc.name, lastCapped.path)
		}
	}

	// ".." cannot reach a profile the allowlist omits: cleaning lands on the
	// profile the traversal resolves to, so the allowlist rejects it (403),
	// and a traversal that cleans out of /p/ entirely matches no route (404).
	for _, tc := range []struct {
		name, path string
		want       int
	}{
		{"traversal switches profile", "/p/gw/../other/v1/messages", http.StatusForbidden},
		{"traversal switches profile trailing slash", "/p/gw/../other/v1/messages/", http.StatusForbidden},
		{"encoded traversal switches profile trailing slash", "/p/gw/%2e%2e/other/v1/messages/", http.StatusForbidden},
		{"dotdot chain switches profile", "/p/gw/v1/../../other/v1/messages", http.StatusForbidden},
		{"encoded traversal switches profile", "/p/gw/%2e%2e/other/v1/messages", http.StatusForbidden},
		{"traversal escapes /p/", "/p/gw/../../other/v1/messages", http.StatusNotFound},
		{"encoded traversal escapes /p/", "/p/%2e%2e/other/v1/messages", http.StatusNotFound},
	} {
		lastGW, lastCapped = capture{}, capture{}
		if code := post(tc.path, `{"model":"m"}`); code != tc.want {
			t.Errorf("%s (%s): status=%d, want %d", tc.name, tc.path, code, tc.want)
		}
		if lastGW != (capture{}) {
			t.Errorf("%s (%s) still forwarded %q to the allowed profile's upstream", tc.name, tc.path, lastGW.path)
		}
		if lastCapped != (capture{}) {
			t.Errorf("%s (%s) still forwarded %q to a dialed upstream", tc.name, tc.path, lastCapped.path)
		}
	}

	// Canonicalizing must not weaken enforcement on the way in: an unclean
	// path that cleans back to a tier request still rewrites the model and
	// joins the canonical path under target.Base.
	for _, tc := range []struct{ name, path string }{
		{"empty segment", "/p/gw//v1/messages?beta=true"},
		{"dotdot segment", "/p/gw/v1/../v1/messages?beta=true"},
	} {
		lastGW = capture{}
		if code := post(tc.path, `{"model":"sonnet","max_tokens":1}`); code != http.StatusOK {
			t.Errorf("unclean tier request %s (%s): status=%d, want 200", tc.name, tc.path, code)
		}
		if lastGW.path != "/anthropic/v1/messages" || lastGW.query != "beta=true" {
			t.Errorf("%s tier request: upstream URL = %s?%s, want /anthropic/v1/messages?beta=true", tc.name, lastGW.path, lastGW.query)
		}
		if !strings.Contains(lastGW.body, `"model":"provider-sonnet-v2"`) {
			t.Errorf("tier rewrite did not reach the upstream for %s: body=%s", tc.name, lastGW.body)
		}
	}

	// Nearest unaffected cases: the canonical route, the same route with its
	// trailing slash (canonicalization must not move the endpoint http.ServeMux
	// would keep), and healthz are untouched.
	if code := post("/p/gw/v1/messages", `{"model":"concrete-model-id"}`); code != http.StatusOK {
		t.Fatalf("canonical request: status=%d, want 200", code)
	}
	if lastGW.path != "/anthropic/v1/messages" || !strings.Contains(lastGW.body, `"model":"concrete-model-id"`) {
		t.Fatalf("canonical request reached upstream as %s body=%s", lastGW.path, lastGW.body)
	}
	if code := post("/p/gw/v1/messages/", `{"model":"concrete-model-id"}`); code != http.StatusOK {
		t.Fatalf("trailing-slash request: status=%d, want 200", code)
	}
	if lastGW.path != "/anthropic/v1/messages/" {
		t.Fatalf("trailing-slash request moved the endpoint: upstream path = %s, want /anthropic/v1/messages/", lastGW.path)
	}
	if code := post("/p/gw/v1/messages", `{"model":"concrete-model-id"}`); code != http.StatusOK {
		t.Fatalf("canonical request: status=%d, want 200", code)
	}
	if lastGW.path != "/anthropic/v1/messages" || !strings.Contains(lastGW.body, `"model":"concrete-model-id"`) {
		t.Fatalf("canonical request reached upstream as %s body=%s", lastGW.path, lastGW.body)
	}
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: status=%d, want 200", resp.StatusCode)
	}
}

func TestGatewayMonthlyBudgetGate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "capped.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k\nmonthly_budget_usd=10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)

	gate := &BudgetGate{
		ConfDir:   dir,
		ReadLimit: readConfBudget,
		ReadSpend: func(string) (float64, error) { return 12.5, nil },
	}
	gw, err := StartGateway(GatewayOptions{
		Listen:               "127.0.0.1:0",
		AllowUnauthenticated: true,
		Budget:               gate,
		Resolve:              func(Pick) (Target, error) { return Target{Base: upURL, Key: "k"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	resp, err := http.Post("http://"+gw.Addr()+"/p/capped/v1/messages", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("exceeded monthly budget status = %d, want 429", resp.StatusCode)
	}
}

func TestGatewayRejectsNonAnthropicRoutesAndEncodedSeparators(t *testing.T) {
	var hits int
	var lastRawPath, lastPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		lastPath = r.URL.Path
		lastRawPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL + "/anthropic")

	gate := &BudgetGate{
		ReadLimit: func(_, _ string) (float64, bool, error) { return 1.0, true, nil },
		ReadSpend: func(string) (float64, error) { return 5.0, nil },
	}
	gw, err := StartGateway(GatewayOptions{
		Listen:               "127.0.0.1:0",
		AllowUnauthenticated: true,
		Budget:               gate,
		Resolve:              func(Pick) (Target, error) { return Target{Base: upURL, Key: "k"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	base := "http://" + gw.Addr()

	// Non-Anthropic inference paths must be rejected before Resolve/upstream,
	// so they can never bypass BudgetGate or model-tier rewrites.
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/p/capped/v1/chat/completions", http.StatusNotFound},
		{http.MethodPost, "/p/capped/v1/responses", http.StatusNotFound},
		{http.MethodGet, "/p/capped/admin", http.StatusNotFound},
		{http.MethodPost, "/p/capped/v1/models", http.StatusMethodNotAllowed},
		{http.MethodPost, "/p/capped/v1%2fmessages", http.StatusBadRequest},
	} {
		req, err := http.NewRequest(tc.method, base+tc.path, strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: status=%d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if hits != 0 {
		t.Fatalf("blocked routes still contacted upstream %d time(s)", hits)
	}

	// Read-only /v1/models works and preserves %2F model-id escaping in RawPath.
	resp, err := http.Get(base + "/p/capped/v1/models/openai%2Fgpt-4")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /p/capped/v1/models/openai%%2Fgpt-4: status=%d, want 200", resp.StatusCode)
	}
	if lastRawPath != "/anthropic/v1/models/openai%2Fgpt-4" {
		t.Fatalf("upstream escaped path = %q (path=%q), want /anthropic/v1/models/openai%%2Fgpt-4", lastRawPath, lastPath)
	}
}

func TestGatewayCallsTargetReleaseOnlyAfterStreamCompletes(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	released := make(chan struct{}, 1)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(started)
		<-finish
		fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)

	gw, err := StartGateway(GatewayOptions{
		Listen:               "127.0.0.1:0",
		AllowUnauthenticated: true,
		Resolve: func(Pick) (Target, error) {
			return Target{
				Base:    upURL,
				Key:     "k",
				Release: func() { released <- struct{}{} },
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	respCh := make(chan *http.Response, 1)
	go func() {
		r, err := http.Post("http://"+gw.Addr()+"/p/gw/v1/messages", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
		if err != nil {
			return
		}
		respCh <- r
	}()

	<-started
	select {
	case <-released:
		t.Fatal("Target.Release fired while SSE stream was still in flight")
	default:
	}

	close(finish)
	resp := <-respCh
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	<-released
}

func TestGatewayModelBodyPreservation(t *testing.T) {
	type captured struct {
		body   []byte
		header http.Header
		err    error
	}
	bodies := make(chan captured, 1)
	picks := make(chan Pick, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		bodies <- captured{body, r.Header.Clone(), err}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := StartGateway(GatewayOptions{
		AllowUnauthenticated: true,
		Resolve: func(p Pick) (Target, error) {
			picks <- p
			return Target{Base: base, Tiers: map[string]string{"sonnet": "provider-sonnet-v2"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gw.Close() })

	// Nested model keys, escapes, whitespace, Unicode and number spellings are
	// not the gateway's to rewrite, even when the top-level model changes.
	const rest = `, "messages" : [{"role":"user","content":"香港 \u4f60 \/ \" \\","model":"sonnet[1m]","input":{"n":1e+03,"n":2}}], "max_tokens":16 }` + "\n"
	large := `{"model":"concrete-model-id","messages":[` + strings.Repeat(`{"role":"user","content":"hello"},`, 32768) + `{"role":"user","content":"last"}]}`
	cases := []struct {
		name, body, asked, want string
	}{
		{"normal unchanged", " \n{ \"model\" : \"concrete-model-id\"" + rest, "concrete-model-id", " \n{ \"model\" : \"concrete-model-id\"" + rest},
		{"large unchanged", large, "concrete-model-id", large},
		{"escaped unchanged", `{"model":"concrete\u002dmodel-id"` + rest, "concrete-model-id", `{"model":"concrete\u002dmodel-id"` + rest},
		{"window marker", `{"model":"claude-sonnet-5-5[1m]"` + rest, "claude-sonnet-5-5[1m]", `{"model":"claude-sonnet-5-5"` + rest},
		{"lone surrogate marker", `{"model":"\ud800[1m]"` + rest, "\xed\xa0\x80[1m]", `{"model":"\ud800"` + rest},
		{"invalid utf8 untouched", "{\"model\":\"claude-sonnet-5-5[1m]\",\"x\":\"\xff\"}", "", "{\"model\":\"claude-sonnet-5-5[1m]\",\"x\":\"\xff\"}"},
		{"invalid utf8 model untouched", "{\"model\":\"\xff[1m]\"}", "", "{\"model\":\"\xff[1m]\"}"},
		{"200k marker unchanged", `{"model":"claude-sonnet-5-5[200k]"` + rest, "claude-sonnet-5-5[200k]", `{"model":"claude-sonnet-5-5[200k]"` + rest},
		{"tier", `{"model":"sonnet"` + rest, "sonnet", `{"model":"provider-sonnet-v2"` + rest},
		{"tier with marker", `{"model":"sonnet[1m]"` + rest, "sonnet[1m]", `{"model":"provider-sonnet-v2"` + rest},
		{"escaped key", `{"mo\u0064el":"sonnet"` + rest, "sonnet", `{"mo\u0064el":"provider-sonnet-v2"` + rest},
		{"duplicate rewrite", ` {"model":"first", "x":{"n":1,"n":2}, "mo\u0064el":"sonnet[1m]"} `, "sonnet[1m]", `{"model":"provider-sonnet-v2","x":{"n":2}}`},
		{"duplicate unchanged", ` {"model":"sonnet", "model":"concrete-model-id"} `, "concrete-model-id", ` {"model":"sonnet", "model":"concrete-model-id"} `},
		{"duplicate non-string", `{"model":"sonnet[1m]","model":null}`, "", `{"model":"sonnet[1m]","model":null}`},
		{"null model", `{"model":null` + rest, "", `{"model":null` + rest},
		{"number model", `{"model":42` + rest, "", `{"model":42` + rest},
		{"object model", `{"model":{"model":"sonnet"}` + rest, "", `{"model":{"model":"sonnet"}` + rest},
		{"missing model", `{"messages":[{"model":"sonnet"}]}`, "", `{"messages":[{"model":"sonnet"}]}`},
		{"malformed", `{"model":"sonnet","messages":[}`, "", `{"model":"sonnet","messages":[}`},
		{"trailing garbage", `{"model":"sonnet"} bad`, "", `{"model":"sonnet"} bad`},
		{"array", `[{"model":"sonnet"}]`, "", `[{"model":"sonnet"}]`},
		{"scalar", `"sonnet"`, "", `"sonnet"`},
		{"empty object", ` { } `, "", ` { } `},
		{"whitespace", " \n\t\r", "", " \n\t\r"},
	}
	for _, tc := range cases {
		for _, compressed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gzip=%t", tc.name, compressed), func(t *testing.T) {
				wire := []byte(tc.body)
				if compressed {
					var buf bytes.Buffer
					zw := gzip.NewWriter(&buf)
					zw.Name = "original-wire.json" // Re-encoding would lose this header.
					if _, err := zw.Write(wire); err != nil {
						t.Fatal(err)
					}
					if err := zw.Close(); err != nil {
						t.Fatal(err)
					}
					wire = buf.Bytes()
				}
				req, err := http.NewRequest(http.MethodPost, "http://"+gw.Addr()+"/p/gw/v1/messages", bytes.NewReader(wire))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				if compressed {
					req.Header.Set("Content-Encoding", "gzip")
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d", resp.StatusCode)
				}
				got, pick := <-bodies, <-picks
				if got.err != nil {
					t.Fatal(got.err)
				}
				if pick.Model != tc.asked {
					t.Errorf("resolver model = %q, want %q", pick.Model, tc.asked)
				}
				if got.header.Get("Content-Encoding") != req.Header.Get("Content-Encoding") {
					t.Fatal("content coding changed")
				}
				if tc.body == tc.want && !bytes.Equal(got.body, wire) {
					t.Fatal("unchanged request wire bytes were re-encoded")
				}
				plain, _, err := decodeBody(got.body, got.header, inferenceMax)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(plain, []byte(tc.want)) {
					t.Fatalf("forwarded body differs: got %d bytes, want %d bytes", len(plain), len(tc.want))
				}
			})
		}
	}
}

func BenchmarkGatewayModelRewrite(b *testing.B) {
	for _, messages := range []int{1, 32768} {
		body := []byte(`{"model":"claude-sonnet-5-5","messages":[` + strings.Repeat(`{"role":"user","content":"hello"},`, messages-1) + `{"role":"user","content":"last"}]}`)
		b.Run(fmt.Sprintf("messages=%d", messages), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				model, span, obj := gatewayModelSpan(body)
				if model != "claude-sonnet-5-5" || span.End == 0 || obj != nil {
					b.Fatal("unexpected model scan")
				}
			}
		})
	}
}

func TestGatewayServeErrorLoggedAndDoneCloses(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	gw, err := StartGateway(GatewayOptions{
		Listen:               "127.0.0.1:0",
		AllowUnauthenticated: true,
		Resolve:              func(Pick) (Target, error) { return Target{}, nil },
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("StartGateway: %v", err)
	}
	defer gw.Close()

	// Closing the underlying listener directly produces a non-ErrServerClosed error from Serve.
	if err := gw.ln.Close(); err != nil {
		t.Fatalf("ln.Close: %v", err)
	}
	select {
	case <-gw.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Gateway did not stop serving after listener failure")
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "gateway: serve failed:") {
		t.Fatalf("expected serve failure log, got %q", joined)
	}
}

func TestGatewayCloseJoinsReleaseAfterForceClose(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cleanup         func(*testing.T)
		wantReleased    bool
		shutdownTimeout time.Duration
	}{
		{"slow release", func(*testing.T) { time.Sleep(25 * time.Millisecond) }, true, 250 * time.Millisecond},
		{"hung release", func(t *testing.T) { <-t.Context().Done() }, false, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testGatewayForceClose(t, func() { tc.cleanup(t) }, tc.wantReleased, tc.shutdownTimeout)
		})
	}
}

func testGatewayForceClose(t *testing.T, release func(), wantReleased bool, timeout time.Duration) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(up.Close)
	base, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	gw, err := StartGateway(GatewayOptions{
		AllowUnauthenticated: true,
		Resolve: func(Pick) (Target, error) {
			return Target{Base: base, Release: func() {
				release()
				close(released)
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gw.shutdownTimeout = timeout
	t.Cleanup(func() {
		_ = gw.srv.Close()
		<-gw.done
	})

	const testTimeout = 5 * time.Second
	client := &http.Client{Timeout: testTimeout}
	resp, err := client.Post("http://"+gw.Addr()+"/p/gw/v1/messages", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", resp.StatusCode)
	}

	type closeResult struct {
		err      error
		released bool
	}
	closed := make(chan closeResult, 1)
	go func() {
		result := closeResult{err: gw.Close()}
		select {
		case <-released:
			result.released = true
		default:
		}
		closed <- result
	}()
	select {
	case result := <-closed:
		if !errors.Is(result.err, context.DeadlineExceeded) {
			t.Fatalf("Close error = %v, want graceful shutdown deadline", result.err)
		}
		if result.released != wantReleased {
			t.Fatalf("Target.Release completed before Close returned = %t, want %t", result.released, wantReleased)
		}
	case <-time.After(testTimeout):
		t.Fatal("Close did not return within the test timeout")
	}
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("stream read error after force-close = %v, want unexpected EOF", err)
	}
}
