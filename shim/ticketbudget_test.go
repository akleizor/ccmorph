package shim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A guarded launch (issue #1285) must bound what its session can bill: the
// guard reserves the launch's declared per-attempt maximum before every
// potentially billable upstream attempt, denies locally when the remaining
// allowance cannot cover one more, and a denial must not look to the retry
// loop, the breaker or the receipt store like an upstream ever answered.
// Every case below asserts the fake upstream's actual hit count — the bound
// is about what the provider sees, not about the status code alone.

// ticketUpstream is a paid-side stand-in: it counts every arrival per path and
// can hold its first message request until the test releases it, so a case can
// prove two sends genuinely competed for one reservation at the upstream.
type ticketUpstream struct {
	mu       sync.Mutex
	arrive   map[string]int
	sse      bool          // message replies are SSE streams
	hang     chan struct{} // when set, the first message reply waits on it
	once     sync.Once
	code     int    // when non-zero, every message reply answers this status
	redirect string // when set, the first message reply answers 302 to this path
}

func (u *ticketUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	if u.arrive == nil {
		u.arrive = map[string]int{}
	}
	u.arrive[r.URL.Path]++
	n := u.arrive[r.URL.Path]
	code, redirect := u.code, u.redirect
	u.mu.Unlock()
	if r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"m","type":"model"}]}`))
		return
	}
	if redirect != "" && n == 1 {
		// The first arrival is the paid attempt: answer its word to move.
		// Anything that comes after (a followed redirect, a retry) is served
		// normally, so a case that sees more than one arrival has already lost.
		w.Header().Set("Location", redirect)
		w.WriteHeader(302)
		return
	}
	if u.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_tk_1\",\"model\":\"m\",\"usage\":{\"input_tokens\":9}}}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5},\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
		return
	}
	if code != 0 {
		w.WriteHeader(code)
		if code == 500 {
			w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"unexpected EOF"}}`))
			return
		}
		w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"blocked"}}`))
		return
	}
	if u.hang != nil && n == 1 {
		u.once.Do(func() { <-u.hang })
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"id":"msg_tk_1","type":"message","model":"m","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":9,"output_tokens":5}}`))
}

func (u *ticketUpstream) calls(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.arrive[path]
}

const ticketBody = `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

const ticketKey = "tk-key"

// ticketServer is a guarded (or ordinary) shim fronting up, with a real usage
// sidecar under a scratch state home so receipt assertions read the store.
type ticketServer struct {
	t       *testing.T
	s       *Server
	url     string
	state   string
	cleanup func()
}

func newTicketServer(t *testing.T, target string, budget *TicketAllowance) *ticketServer {
	t.Helper()
	dir := stateHome(t)
	s := NewServer(target)
	s.transport.Stall = 5 * time.Second
	s.policy.Budget = budget
	s.setClients()
	sum := sha256Hex(ticketKey)
	spec := fmt.Sprintf(`{"profile":"p","identity":"i","upstream":%q,"timeout":1,"models":["m"],"key_sha256":%q}`, target, sum)
	routes, err := newModelRoutes(spec, s.transport.remote)
	if err != nil {
		t.Fatal(err)
	}
	routes.usage.prices = nil
	s.Routes = routes
	front := httptest.NewServer(s)
	return &ticketServer{t: t, s: s, url: front.URL, state: dir, cleanup: front.Close}
}

func (ts *ticketServer) post(path, body string) (int, string) {
	resp := post(ts.t, ts.url, path, body, "x-api-key", ticketKey)
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

func (ts *ticketServer) get(path string) (int, string) {
	req, _ := http.NewRequest("GET", ts.url+path, nil)
	req.Header.Set("x-api-key", ticketKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

func (ts *ticketServer) rowFiles() []string {
	var out []string
	base := ts.state
	filepath.Walk(base, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestTicketBudgetZeroRemainderDeniesBeforeTheWire(t *testing.T) {
	up := &ticketUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(0, 317000))
	defer ts.cleanup()
	status, body := ts.post("/v1/messages", ticketBody)
	if status != http.StatusPaymentRequired {
		t.Fatalf("status %d body %s", status, body)
	}
	if !strings.Contains(body, "billing_error") || !strings.Contains(body, "Reconcile") || !strings.Contains(body, "ccmorph run") {
		t.Fatalf("denial must be Anthropic-shaped and tell the caller the repair: %s", body)
	}
	if !strings.Contains(body, `"type": "error"`) {
		t.Fatalf("denial body is not the error shape: %s", body)
	}
	if up.calls("/v1/messages") != 0 {
		t.Fatal("a zero-remainder denial sent a request upstream")
	}
	if files := ts.rowFiles(); len(files) != 0 {
		t.Fatalf("a local denial wrote receipts: %v", files)
	}
}

func TestTicketBudgetExactFitThenDenial(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remaining   int64
		wantStatus2 int
	}{
		{"exact fit: the first attempt fits exactly", 317000, http.StatusPaymentRequired},
		{"one unit short: it never fits", 316999, http.StatusPaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &ticketUpstream{}
			srv := httptest.NewServer(up)
			defer srv.Close()
			ts := newTicketServer(t, srv.URL, NewTicketAllowance(tc.remaining, 317000))
			defer ts.cleanup()
			first, firstBody := ts.post("/v1/messages", ticketBody)
			if tc.remaining == 317000 {
				if first != 200 {
					t.Fatalf("first send: %d %s", first, firstBody)
				}
			} else if first != tc.wantStatus2 {
				t.Fatalf("one-unit-short first send: %d", first)
			}
			second, _ := ts.post("/v1/messages", ticketBody)
			wantCalls := 0
			if tc.remaining == 317000 {
				wantCalls = 1
			}
			if second != http.StatusPaymentRequired || up.calls("/v1/messages") != wantCalls {
				t.Fatalf("second send: status %d, upstream calls %d", second, up.calls("/v1/messages"))
			}
		})
	}
}

func TestTicketBudgetParallelSendsShareOneReservation(t *testing.T) {
	release := make(chan struct{})
	up := &ticketUpstream{hang: release}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(317000, 317000))
	defer ts.cleanup()
	// First send: parked inside the upstream reply, so its reservation is held
	// while the second send arrives.
	first := make(chan int, 1)
	go func() {
		status, _ := ts.post("/v1/messages", ticketBody)
		first <- status
	}()
	deadline := time.Now().Add(5 * time.Second)
	for up.calls("/v1/messages") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	second, _ := ts.post("/v1/messages", ticketBody)
	if second != http.StatusPaymentRequired {
		close(release)
		t.Fatalf("the loser of the final reservation: %d", second)
	}
	close(release)
	if status := <-first; status != 200 {
		t.Fatalf("the winner of the final reservation: %d", status)
	}
	if up.calls("/v1/messages") != 1 {
		t.Fatalf("two sends competing for one reservation billed the upstream %d times", up.calls("/v1/messages"))
	}
}

func TestTicketBudgetRetryLoopReservesEveryAttempt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		remaining  int64
		wantCalls  int
		wantStatus int
	}{{
		// Three attempts fit, so all three transport-retry attempts go out and
		// the provider's final 503 is relayed whole.
		name: "each transport retry takes its own reservation", remaining: 3 * 317000, wantCalls: 3, wantStatus: 503,
	}, {
		// Only two attempts fit: the third is refused locally before the wire.
		name: "the retry loop cannot outrun the allowance", remaining: 2 * 317000, wantCalls: 2, wantStatus: http.StatusPaymentRequired,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			up := &ticketUpstream{code: 503}
			srv := httptest.NewServer(up)
			defer srv.Close()
			ts := newTicketServer(t, srv.URL, NewTicketAllowance(tc.remaining, 317000))
			defer ts.cleanup()
			ts.s.policy.RetryTransport = true
			ts.s.policy.Breaker = NewBreaker()
			ts.s.transport.Sleep = func(time.Duration) {}
			status, body := ts.post("/v1/messages", ticketBody)
			if status != tc.wantStatus {
				t.Fatalf("status %d body %s", status, body)
			}
			if up.calls("/v1/messages") != tc.wantCalls {
				t.Fatalf("upstream calls %d want %d", up.calls("/v1/messages"), tc.wantCalls)
			}
			if tc.wantStatus == http.StatusPaymentRequired {
				// The two real 503s are below the breaker's three-failure
				// threshold; the local denial must not be the third — a local
				// refusal is not an upstream failure (#1285).
				if ts.s.policy.Breaker.wait() != nil {
					t.Fatal("a local budget denial opened the breaker")
				}
			}
		})
	}
}

func TestTicketBudgetEOFReplayAndRepairedResendBothReAdmit(t *testing.T) {
	t.Run("EOF replay needs two reservations", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			first := n == 1
			mu.Unlock()
			if first {
				w.WriteHeader(500)
				w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"unexpected EOF"}}`))
				return
			}
			w.Write([]byte(`{"id":"msg_tk_1","type":"message","model":"m","content":[],"usage":{"input_tokens":1}}`))
		}))
		defer up.Close()
		ts := newTicketServer(t, up.URL, NewTicketAllowance(2*317000, 317000))
		defer ts.cleanup()
		if status, body := ts.post("/v1/messages", ticketBody); status != 200 {
			t.Fatalf("status %d %s", status, body)
		}
	})
	t.Run("with one reservation the replay is denied", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			w.WriteHeader(500)
			w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"unexpected EOF"}}`))
		}))
		defer up.Close()
		ts := newTicketServer(t, up.URL, NewTicketAllowance(317000, 317000))
		defer ts.cleanup()
		status, _ := ts.post("/v1/messages", ticketBody)
		if status != http.StatusPaymentRequired || n != 1 {
			t.Fatalf("status %d upstream calls %d", status, n)
		}
	})
	t.Run("the 400 repair resend cannot outrun the allowance", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
		}))
		defer up.Close()
		ts := newTicketServer(t, up.URL, NewTicketAllowance(317000, 317000))
		defer ts.cleanup()
		ts.s.Hooks.ResendBody = func(request, response []byte) []byte { return []byte(`{"model":"m"}`) }
		// The guard's denial on the resend is terminal: it does not restore
		// the first 400, because the session must learn the local cause.
		status, body := ts.post("/v1/messages", ticketBody)
		if status != http.StatusPaymentRequired || !strings.Contains(body, "billing_error") {
			t.Fatalf("status %d body %s", status, body)
		}
		if n != 1 {
			t.Fatalf("upstream calls %d", n)
		}
	})
}

func TestTicketBudgetGuardedLaunchNeverFollowsAPaidRedirect(t *testing.T) {
	up := &ticketUpstream{redirect: "/v1/messages"}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(317000, 317000))
	defer ts.cleanup()
	// A test client that follows redirects would re-post to the shim on the
	// 302's word — that follow is by design a brand new admission (and the
	// spent allowance refuses it). This client stands still to watch what the
	// shim itself answers with the attempt it made.
	nofollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, _ := http.NewRequest("POST", ts.url+"/v1/messages", strings.NewReader(ticketBody))
	req.Header.Set("x-api-key", ticketKey)
	resp, err := nofollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("guarded launch followed a redirect: %d", resp.StatusCode)
	}
	if resp.Header.Get("Location") != "/v1/messages" {
		t.Fatalf("the 3xx did not reach the client whole: %q", resp.Header.Get("Location"))
	}
	if up.calls("/v1/messages") != 1 {
		t.Fatalf("the redirect replayed the paid attempt upstream: %d calls", up.calls("/v1/messages"))
	}
	// Ordinary launches keep the old same-origin behaviour, untouched.
	up2 := &ticketUpstream{redirect: "/v1/messages"}
	srv2 := httptest.NewServer(up2)
	defer srv2.Close()
	ts2 := newTicketServer(t, srv2.URL, nil)
	defer ts2.cleanup()
	if status, _ := ts2.post("/v1/messages", ticketBody); status != 200 {
		t.Fatalf("ordinary launch lost its redirect follow: %d", status)
	}
}

func TestTicketBudgetOnlyKnownMetadataPathsGoUnmetered(t *testing.T) {
	up := &ticketUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	// A launch that can pay for nothing still reads its model list: metadata
	// only, unmetered; every other operation refuses before the wire.
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(0, 1))
	defer ts.cleanup()
	if status, _ := ts.get("/v1/models"); status != 200 {
		t.Fatalf("GET /v1/models on a zero allowance: %d", status)
	}
	if up.calls("/v1/models") != 1 {
		t.Fatalf("the model list never reached the gateway: %d", up.calls("/v1/models"))
	}
	for _, path := range []string{"/v1/messages/count_tokens"} {
		// count_tokens is potentially billable: metered even at zero remaining.
		status, body := ts.post(path, ticketBody)
		if status != http.StatusPaymentRequired {
			t.Fatalf("%s with zero allowance: %d %s", path, status, body)
		}
		if up.calls(path) != 0 {
			t.Fatalf("%s crossed the zero allowance: %d", path, up.calls(path))
		}
	}
	for _, m := range []string{"PUT", "DELETE"} {
		req, _ := http.NewRequest(m, ts.url+"/v1/messages", strings.NewReader(ticketBody))
		req.Header.Set("x-api-key", ticketKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("%s on a guarded launch: %d", m, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("GET", ts.url+"/v1/messages/msg_1", nil)
	req.Header.Set("x-api-key", ticketKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("an ambiguous path must be refused, not guessed free: %d", resp.StatusCode)
	}
}

func TestTicketBudgetCountTokensIsMeteredAndAdmitted(t *testing.T) {
	up := &ticketUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(2, 1))
	defer ts.cleanup()
	if status, _ := ts.post("/v1/messages/count_tokens", ticketBody); status != 200 {
		t.Fatalf("count_tokens: %d", status)
	}
	if up.calls("/v1/messages/count_tokens") != 1 {
		t.Fatal("count_tokens never reached the gateway")
	}
	// One unit consumed, one left: a second count_tokens still fits, the
	// third does not.
	if status, _ := ts.post("/v1/messages/count_tokens", ticketBody); status != 200 {
		t.Fatalf("second count_tokens: %d", status)
	}
	if status, _ := ts.post("/v1/messages/count_tokens", ticketBody); status != http.StatusPaymentRequired {
		t.Fatalf("third count_tokens: %d", status)
	}
}

func TestTicketBudgetStreamSpendsOneReservationAndKeepsItsReceipt(t *testing.T) {
	up := &ticketUpstream{sse: true}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(317000, 317000))
	defer ts.cleanup()
	status, body := ts.post("/v1/messages", ticketBody)
	if status != 200 || !strings.Contains(body, "message_stop") {
		t.Fatalf("stream: %d %s", status, body)
	}
	// Attribution survives the guard: the admitted stream wrote its row.
	files := ts.rowFiles()
	if len(files) == 0 {
		t.Fatal("an admitted stream wrote no receipt")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if row["response_id"] != "msg_tk_1" || row["requested_model"] != "m" || row["complete"] != true {
		t.Fatalf("receipt lost attribution: %s", data)
	}
	// The stream spent its whole reservation and no usage settle refunds it.
	if status, _ := ts.post("/v1/messages", ticketBody); status != http.StatusPaymentRequired {
		t.Fatalf("after a full-reservation stream: %d", status)
	}
}

func TestTicketBudgetReceiptWriteFailureNeverBlocksAdmission(t *testing.T) {
	// The row store is where bookkeeping lands; a guard decision never waits
	// on it and a failed row never fails the admitted relay. Point the state
	// root at a plain file so every row write fails.
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", blocker)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	up := &ticketUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	s := NewServer(srv.URL)
	s.policy.Budget = NewTicketAllowance(317000, 317000)
	s.setClients()
	sum := sha256Hex(ticketKey)
	spec := fmt.Sprintf(`{"profile":"p","identity":"i","upstream":%q,"timeout":1,"key_sha256":%q}`, srv.URL, sum)
	routes, err := newModelRoutes(spec, s.transport.remote)
	if err != nil {
		t.Fatal(err)
	}
	s.Routes = routes
	front := httptest.NewServer(s)
	defer front.Close()
	resp := post(t, front.URL, "/v1/messages", ticketBody, "x-api-key", ticketKey)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("admitted request failed on a broken row store: %d", resp.StatusCode)
	}
}

func TestTicketBudgetFailedAttemptNeverRefunds(t *testing.T) {
	up := &ticketUpstream{code: 502}
	srv := httptest.NewServer(up)
	defer srv.Close()
	ts := newTicketServer(t, srv.URL, NewTicketAllowance(317000, 317000))
	defer ts.cleanup()
	if status, _ := ts.post("/v1/messages", ticketBody); status != 502 {
		t.Fatalf("failing upstream: %d", status)
	}
	// The failed attempt holds its reservation: the next send is refused,
	// even though no usage ever came back.
	if status, _ := ts.post("/v1/messages", ticketBody); status != http.StatusPaymentRequired {
		t.Fatalf("a failed attempt freed credit: %d", status)
	}
}

func TestTicketBudgetListenKnobs(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	_, ln, err := Listen(Hooks{}, Options{Target: "http://x"},
		env("CCMORPH_REMAINING_BUDGET_MICRO_USD", "178000", "CCMORPH_MAX_ATTEMPT_MICRO_USD", "317000"))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if _, _, err := Listen(Hooks{}, Options{Target: "http://x"},
		env("CCMORPH_REMAINING_BUDGET_MICRO_USD", "178000.5", "CCMORPH_MAX_ATTEMPT_MICRO_USD", "1")); err == nil {
		t.Fatal("Listen accepted a fractional micro-USD value")
	}
	if _, _, err := Listen(Hooks{}, Options{Target: "http://x"},
		env("CCMORPH_MAX_ATTEMPT_MICRO_USD", "0")); err == nil {
		t.Fatal("Listen accepted a zero attempt bound")
	}
}

func TestTicketAllowanceReservesOncePerSend(t *testing.T) {
	a := NewTicketAllowance(1000, 400)
	if !a.reserve() || !a.reserve() {
		t.Fatal("two attempts inside the allowance were refused")
	}
	if a.left() != 200 {
		t.Fatalf("left %d", a.left())
	}
	if a.reserve() {
		t.Fatal("the third attempt fits by hope, not by arithmetic")
	}
	if a.left() != 200 {
		t.Fatalf("a refusal changed the remaining total: %d", a.left())
	}
}
