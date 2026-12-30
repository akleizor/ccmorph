package shim

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/akleizor/ccmorph/util/budget"
)

func meter(balance, hold int64) *TicketAllowance {
	return NewLaunchAllowance(&budget.TicketBudget{Remaining: balance, Reserve: hold})
}

func TestMeteredGateway(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			up := &ticketUpstream{sse: stream}
			srv := httptest.NewServer(up)
			defer srv.Close()
			ts := newTicketServer(t, srv.URL, nil)
			defer ts.cleanup()
			seedOwnedPrices(t, ts.state, "any", map[string]price{"m": {Input: 1, Output: 2}})
			a := meter(38, 30)
			ts.s.policy.Budget = a
			ts.s.setClients()
			// The settled first attempt leaves a balance that cannot cover a
			// second full hold: the guard denies locally instead of forwarding
			// the partial hold and billing past the allowance.
			for _, want := range []int{200, 402, 402} {
				status, body := ts.post(pathMessages, ticketBody)
				if status != want || a.left() != 19 {
					t.Fatalf("%d: %d %s, balance=%d", want, status, body, a.left())
				}
			}
			if up.calls(pathMessages) != 1 {
				t.Fatal("denial reached provider")
			}
		})
	}
}

func TestMeteredZeroConcurrentAndOverage(t *testing.T) {
	for _, balance := range []int64{0, 1, 5} {
		t.Run(fmt.Sprint(balance), func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				io.WriteString(w, `{"usage":{"cost":0.000007}}`)
			}))
			defer up.Close()
			a := meter(balance, 10)
			ts := newTicketServer(t, up.URL, a)
			defer ts.cleanup()
			ts.s.policy.RetryTransport = true
			ts.s.policy.Breaker = NewBreaker()
			var wg sync.WaitGroup
			for range 24 {
				wg.Go(func() {
					resp := post(t, ts.url, pathMessages, ticketBody, "x-api-key", ticketKey)
					defer resp.Body.Close()
					b, _ := io.ReadAll(resp.Body)
					if resp.StatusCode != 200 && (resp.StatusCode != 402 || resp.Header.Get("x-should-retry") != "false" || !strings.Contains(string(b), "billing_error")) {
						t.Errorf("%d %s", resp.StatusCode, b)
					}
				})
			}
			wg.Wait()
			// Every balance here is below the hold: a metered pool admits
			// whole holds only, so all twenty-four requests are denied
			// locally and the balance stays exactly as seeded.
			if hits.Load() != 0 || a.left() != balance || len(ts.rowFiles()) != 0 || ts.s.policy.Breaker.wait() != nil {
				t.Fatalf("hits=%d remaining=%d", hits.Load(), a.left())
			}
		})
	}
}

func TestMeteredSettlement(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"usage":{"cost":0.000001}}}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		code       int
		sse        bool
		want       int64
	}{
		{"missing", `{}`, 200, false, 5},
		{"unknown", `{"model":"?","usage":{"input_tokens":1,"output_tokens":1}}`, 200, false, 5},
		{"truncated", start, 200, true, 5},
		{"aborted", start + "data: {\"type\":\"error\"}\n\n", 200, true, 5},
		{"complete", start + "data: {\"type\":\"message_stop\"}\n\n", 200, true, 9},
		{"free", `{"usage":{"cost":0}}`, 200, false, 10},
		{"invalid", `{"usage":{"cost":-1}}`, 200, false, 5},
		{"overage", `{"usage":{"cost":0.000011}}`, 200, false, 0},
		{"refused", `{"error":{"type":"invalid_request_error"}}`, 400, false, 10},
		{"uncertain", `{}`, 503, false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateHome(t)
			a := meter(10, 5)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.sse {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.code)
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			s := NewServer(up.URL)
			s.policy.Budget = a
			s.setClients()
			send := func() int {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest("POST", pathMessages, strings.NewReader(ticketBody)))
				return w.Code
			}
			if code := send(); code != tc.code || a.left() != tc.want {
				t.Fatalf("status=%d left=%d want=%d", code, a.left(), tc.want)
			}
			if tc.want == 0 && send() != 402 {
				t.Fatal("overage admitted next turn")
			}
		})
	}
}

func TestMeteredPaidForwarder(t *testing.T) {
	seedOwnedPrices(t, stateHome(t), "any", map[string]price{"m": {Input: 1, Output: 2}})
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/v1/responses" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"type":"response.completed","response":{"model":"m","usage":{"input_tokens":2,"output_tokens":1}}}`+"\n\n")
			return
		}
		io.WriteString(w, `{"model":"m","usage":{"prompt_tokens":2,"completion_tokens":1}}`)
	}))
	defer up.Close()
	a := meter(8, 7)
	h, err := PaidForwarder(up.URL, ticketKey, nil, 0, a)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/v1/chat/completions", "/v1/responses", pathMessages} {
		req := httptest.NewRequest("POST", path, strings.NewReader(ticketBody))
		req.Header.Set("x-api-key", ticketKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		// The settled first request leaves four micro-USD below the hold
		// of seven: the next two are refused locally, never upstream.
		if w.Code != []int{200, 402, 402}[i] || a.left() != []int64{4, 4, 4}[i] {
			t.Fatalf("%s: %d %s left=%d", path, w.Code, w.Body, a.left())
		}
	}
	if hits.Load() != 1 {
		t.Fatal(hits.Load())
	}
}

func TestMeteredOneShotExact(t *testing.T) {
	a := meter(math.MaxInt64, math.MaxInt64)
	l, _ := a.Acquire()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { l.settle(1, true) })
	}
	wg.Wait()
	if a.left() != math.MaxInt64-1 {
		t.Fatal(a.left())
	}
	for raw, want := range map[string]int64{"0.0000001": 1, "0.317": 317000, "1e-6": 1, "9223372036854.775807": math.MaxInt64} {
		if got, ok := explicitMicro([]byte(raw)); !ok || got != want {
			t.Fatalf("%s: %d %v", raw, got, ok)
		}
	}
	if got, ok := (price{Input: 0.1, Output: 0.2}).micro(3, 0, 0, 0, 3); !ok || got != 1 {
		t.Fatalf("fractional rates: %d %v", got, ok)
	}
}

func TestTapUsagePendingNormalizesCachedDetailsTokens(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		body                      string
		wantIn, wantRead, wantOut int64
	}{
		{
			name:     "responses input_tokens_details",
			body:     `{"model":"m","usage":{"input_tokens":100000,"output_tokens":50,"input_tokens_details":{"cached_tokens":90000}}}`,
			wantIn:   10000,
			wantRead: 90000,
			wantOut:  50,
		},
		{
			name:     "chat prompt_tokens_details",
			body:     `{"model":"m","usage":{"prompt_tokens":100000,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":80000}}}`,
			wantIn:   20000,
			wantRead: 80000,
			wantOut:  40,
		},
		{
			name:     "anthropic native cache_read_input_tokens",
			body:     `{"model":"m","usage":{"input_tokens":10000,"cache_read_input_tokens":90000,"output_tokens":30}}`,
			wantIn:   10000,
			wantRead: 90000,
			wantOut:  30,
		},
		{
			name:     "corrupt cached exceeding input stays conservative",
			body:     `{"model":"m","usage":{"input_tokens":1000,"output_tokens":10,"input_tokens_details":{"cached_tokens":2000}}}`,
			wantIn:   1000,
			wantRead: 0,
			wantOut:  10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotModel string
			var gotIn, gotRead, gotWrite, gotOut int64
			resp := &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {"application/json"}},
				ContentLength: int64(len(tc.body)),
				Body:          io.NopCloser(strings.NewReader(tc.body)),
			}
			TapUsage(resp, nil, func(model string, in, read, write, out int64) {
				gotModel, gotIn, gotRead, gotWrite, gotOut = model, in, read, write, out
			})
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if gotModel != "m" || gotIn != tc.wantIn || gotRead != tc.wantRead || gotWrite != 0 || gotOut != tc.wantOut {
				t.Fatalf("pending(%q, in=%d, read=%d, write=%d, out=%d), want (m, in=%d, read=%d, write=0, out=%d)",
					gotModel, gotIn, gotRead, gotWrite, gotOut, tc.wantIn, tc.wantRead, tc.wantOut)
			}
		})
	}
}

// The metered cap is a fact about the guard, not about the receipt stream:
// these cases drive a whole sequence of streaming requests through the real
// relay and prove the US$5 lifetime bound with observed upstream hits, and
// that an empty-data keepalive can no longer strand the lease it crosses.

const capStart = `data: {"type":"message_start","message":{"id":"msg_cap","model":"m","usage":{"cost":0.3}}}`

func TestMeteredCapHardBoundOverStreamingSequence(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, capStart+"\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer up.Close()
	const cap, hold, cost = int64(5_000_000), int64(250_000), int64(300_000)
	a := meter(cap, hold)
	ts := newTicketServer(t, up.URL, a)
	defer ts.cleanup()
	var admitted int
	for range 18 { // 18 x $0.30 of would-be billing: over the cap, so the guard must cut the tail off.
		status, body := ts.post(pathMessages, ticketBody)
		switch status {
		case 200:
			admitted++
		case 402:
			if !strings.Contains(body, "billing_error") {
				t.Fatalf("cap denial is not the guard's answer: %s", body)
			}
		default:
			t.Fatalf("status %d body %s", status, body)
		}
	}
	if int64(admitted) != int64(hits.Load()) {
		t.Fatalf("%d local denials still reached the provider", int64(admitted)-int64(hits.Load()))
	}
	if billed := int64(hits.Load()) * cost; billed > cap+hold {
		t.Fatalf("sequence billed %d micro-USD, over the %d cap plus one %d max hold", billed, cap, hold)
	}
	if admitted != 16 || a.left() != 200_000 {
		t.Fatalf("admitted %d with %d left: admission must stop while remaining cannot cover the hold", admitted, a.left())
	}
}

func TestMeteredHighWaterRaisesAdmission(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"usage":{"cost":0.000006}}`)
	}))
	defer up.Close()
	a := meter(10, 3)
	ts := newTicketServer(t, up.URL, a)
	defer ts.cleanup()
	if status, body := ts.post(pathMessages, ticketBody); status != 200 {
		t.Fatalf("first send: %d %s", status, body)
	}
	if a.left() != 4 {
		t.Fatalf("left %d after settling a cost of 6 above the hold of 3", a.left())
	}
	if status, _ := ts.post(pathMessages, ticketBody); status != 402 {
		t.Fatalf("second send admitted with remaining below the settled high-water: %d", status)
	}
	if hits.Load() != 1 || a.left() != 4 {
		t.Fatalf("hits=%d left=%d", hits.Load(), a.left())
	}
}

func TestMeteredEmptyKeepaliveSettlesLease(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data:\n\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_k\",\"model\":\"m\",\"usage\":{\"cost\":0.000001}}}\n\ndata:   \n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer up.Close()
	a := meter(6, 5)
	ts := newTicketServer(t, up.URL, a)
	defer ts.cleanup()
	if status, body := ts.post(pathMessages, ticketBody); status != 200 {
		t.Fatalf("keepalive stream: %d %s", status, body)
	}
	if a.left() != 5 {
		t.Fatalf("left %d: the keepalive stranded the lease that settled cost 1 against hold 5", a.left())
	}
	if status, body := ts.post(pathMessages, ticketBody); status != 200 {
		t.Fatalf("the next request was falsely denied after the keepalive: %d %s", status, body)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits=%d", hits.Load())
	}
}

type partsReader struct{ parts [][]byte }

func (p *partsReader) Read(b []byte) (int, error) {
	for len(p.parts) > 0 && len(p.parts[0]) == 0 {
		p.parts = p.parts[1:]
	}
	if len(p.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.parts[0])
	p.parts[0] = p.parts[0][n:]
	return n, nil
}

func (p *partsReader) Close() error { return nil }

func TestMeteredUsageTapKeepaliveFraming(t *testing.T) {
	const (
		start = `data: {"type":"message_start","message":{"id":"m1","model":"m","usage":{"cost":0.000002}}}`
		stop  = `data: {"type":"message_stop"}`
	)
	for _, tc := range []struct {
		name     string
		parts    []string
		wantLeft int64
	}{
		{"empty-data keepalive", []string{start + "\n\ndata:\n\n", stop + "\n\n"}, 8},
		{"whitespace-only payload", []string{start + "\n\ndata:   \n\n", stop + "\n\n"}, 8},
		{"crlf framing", []string{start + "\r\n\r\ndata:\r\n\r\n", stop + "\r\n\r\n"}, 8},
		{"bare cr framing", []string{start + "\r\rdata:\r\r", stop + "\r\r"}, 8},
		{"crlf split across reads", []string{start + "\r", "\n\r", "\ndata:\r\n\r\n", stop + "\r\n\r\n"}, 8},
		{"done sentinel", []string{start + "\n\ndata:\n\n", "data: [DONE]\n\n"}, 8},
		{"terminal line without newline", []string{start + "\n\n", stop}, 8},
		{"bare error event line fails closed", []string{"event: error\n\n", start + "\n\n", stop + "\n\n"}, 5},
		{"named error with empty data fails closed", []string{"event: error\ndata:\n\n", start + "\n\n", stop + "\n\n"}, 5},
		{"named error with unrelated data fails closed", []string{"event: error\ndata: {\"type\":\"ping\"}\n\n", start + "\n\n", stop + "\n\n"}, 5},
		{"error payload fails closed", []string{`data: {"type":"error"}` + "\n\n", start + "\n\n", stop + "\n\n"}, 5},
		{"named ping with empty data is a keepalive", []string{"event: ping\ndata:\n\n", start + "\n\n", stop + "\n\n"}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := meter(10, 5)
			l, ok := a.Acquire()
			if !ok {
				t.Fatal("admission refused a metered pool with one full hold left")
			}
			parts := make([][]byte, len(tc.parts))
			for i, p := range tc.parts {
				parts[i] = []byte(p)
			}
			resp := &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": []string{"text/event-stream"}},
				ContentLength: -1,
				Body:          &partsReader{parts},
			}
			TapUsage(resp, l, nil)
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if got := a.left(); got != tc.wantLeft {
				t.Fatalf("left=%d want=%d for %q", got, tc.wantLeft, tc.parts)
			}
		})
	}
	t.Run("close before EOF preserves the hold", func(t *testing.T) {
		a := meter(10, 5)
		l, _ := a.Acquire()
		resp := &http.Response{
			StatusCode:    200,
			Header:        http.Header{"Content-Type": []string{"text/event-stream"}},
			ContentLength: -1,
			Body:          io.NopCloser(strings.NewReader(start + "\n\n" + stop)),
		}
		TapUsage(resp, l, nil)
		buf := make([]byte, 10)
		if _, err := resp.Body.Read(buf); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := a.left(); got != 5 {
			t.Fatalf("close mid-frame settled or stranded the lease: left=%d", got)
		}
	})
}
