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
			a := meter(70, 30)
			ts.s.policy.Budget = a
			ts.s.setClients()
			for i, want := range []int{200, 200, 200, 402} {
				status, body := ts.post(pathMessages, ticketBody)
				if left := []int64{51, 32, 13, 13}[i]; status != want || a.left() != left {
					t.Fatalf("%d: %d %s, balance=%d want=%d", i, status, body, a.left(), left)
				}
			}
			billed := int64(up.calls(pathMessages)) * 19
			if up.calls(pathMessages) != 3 || billed > 70 || billed+19 <= 70 {
				t.Fatalf("denial did not land at the cap boundary: hits=%d billed=%d cap=70", up.calls(pathMessages), billed)
			}
		})
	}
}

func TestMeteredZeroConcurrentAndOverage(t *testing.T) {
	for _, tc := range []struct {
		name              string
		balance, wantLeft int64
		wantHits          int32
	}{
		{"zero", 0, 0, 0},
		{"below reserve", 5, 5, 0},
		{"one reserve", 10, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				io.WriteString(w, `{"usage":{"cost":0.000007}}`)
			}))
			defer up.Close()
			a := meter(tc.balance, 10)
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
			if hits.Load() != tc.wantHits || a.left() != tc.wantLeft || len(ts.rowFiles()) != 0 || ts.s.policy.Breaker.wait() != nil {
				t.Fatalf("hits=%d remaining=%d", hits.Load(), a.left())
			}
		})
	}
}

func TestMeteredPartialHoldRefused(t *testing.T) {
	for _, tc := range []struct {
		name          string
		balance, hold int64
		admitted      bool
	}{
		{"zero balance", 0, 5, false},
		{"one below reserve", 4, 5, false},
		{"exact reserve", 5, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := meter(tc.balance, tc.hold)
			l, ok := a.Acquire()
			if ok != tc.admitted {
				t.Fatalf("balance=%d hold=%d: acquired=%v want %v", tc.balance, tc.hold, ok, tc.admitted)
			}
			if ok {
				if l == nil || a.left() != 0 {
					t.Fatalf("exact reserve acquisition: lease=%v left=%d", l, a.left())
				}
				return
			}
			if l != nil || a.left() != tc.balance {
				t.Fatalf("refused acquisition changed state: lease=%v left=%d", l, a.left())
			}
		})
	}
	stateHome(t)
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"usage":{"cost":0.000007}}`)
	}))
	defer up.Close()
	a := meter(10, 5)
	s := NewServer(up.URL)
	s.policy.Budget = a
	var hooks atomic.Int32
	s.Hooks.RepairRequest = func(body []byte) ([]byte, bool) {
		hooks.Add(1)
		return body, false
	}
	s.setClients()
	send := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", pathMessages, strings.NewReader(ticketBody)))
		return w
	}
	if w := send(); w.Code != 200 || a.left() != 3 || hits.Load() != 1 || hooks.Load() != 1 {
		t.Fatalf("first: status=%d left=%d hits=%d hooks=%d body=%s", w.Code, a.left(), hits.Load(), hooks.Load(), w.Body)
	}
	if w := send(); w.Code != 402 || a.left() != 3 || hits.Load() != 1 || hooks.Load() != 1 ||
		!strings.Contains(w.Body.String(), "billing_error") || w.Header().Get("x-should-retry") != "false" {
		t.Fatalf("second: status=%d left=%d hits=%d hooks=%d body=%s", w.Code, a.left(), hits.Load(), hooks.Load(), w.Body)
	}
}

func TestMeteredHighWaterReserve(t *testing.T) {
	for _, tc := range []struct {
		name         string
		balance      int64
		wantStatuses []int
		wantLeft     []int64
		wantHits     int32
	}{
		{"denies below observed high-water", 13, []int{200, 402}, []int64{6, 6}, 1},
		{"admits exact observed high-water then denies", 20, []int{200, 200, 402}, []int64{13, 6, 6}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateHome(t)
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				io.WriteString(w, `{"usage":{"cost":0.000007}}`)
			}))
			defer up.Close()
			a := meter(tc.balance, 5)
			s := NewServer(up.URL)
			s.policy.Budget = a
			s.setClients()
			for i, status := range tc.wantStatuses {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest("POST", pathMessages, strings.NewReader(ticketBody)))
				if w.Code != status || a.left() != tc.wantLeft[i] {
					t.Fatalf("%d: status=%d left=%d want status=%d left=%d", i, w.Code, a.left(), status, tc.wantLeft[i])
				}
			}
			if hits.Load() != tc.wantHits {
				t.Fatalf("upstream hits=%d want=%d", hits.Load(), tc.wantHits)
			}
		})
	}
}

func TestMeteredEmptySSEKeepalive(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"usage":{"cost":0.000001}}}` + "\n\n"
	const stop = `data: {"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		wantLeft   int64
	}{
		{"empty-data keepalive", start + "data: \n\n" + stop, 9},
		{"whitespace-only keepalive", start + "data: \t  \n\n" + stop, 9},
		{"malformed non-empty json", start + "data: not-json\n\n" + stop, 5},
		{"oversized multiline event stays bounded", start + "data: {" + strings.Repeat(" ", maxJSONCapture/2) + "\ndata: \"type\":\"message_stop\"" + strings.Repeat(" ", maxJSONCapture/2) + "}\n\n", 5},
		{"json error event", start + `data: {"type":"error"}` + "\n\n", 5},
		{"named error event with empty data", start + "event: error\ndata:\n\n" + stop, 5},
		{"named error event with whitespace data", start + "event: error\ndata: \t  \n\n" + stop, 5},
		{"named error event without data", start + "event: error\n\n" + stop, 5},
		{"named error event with terminal payload", start + `event: error` + "\ndata: {\"type\":\"message_stop\"}\n\n" + stop, 5},
		{"named error event after terminal data", start + `data: {"type":"message_stop"}` + "\nevent: error\n\n", 5},
		{"crlf named error event", start + "event: error\r\ndata:\r\n\r\n" + stop, 5},
		{"bare cr named error event", start + "event: error\rdata:\r\r" + stop, 5},
		{"bare cr keepalive then stop", start + "data: \r\r" + stop, 9},
		{"named response.failed event with empty data", start + "event: response.failed\ndata:\n\n" + stop, 5},
		{"truncated after keepalive", start + "data: \n\n", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateHome(t)
			a := meter(10, 5)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			s := NewServer(up.URL)
			s.policy.Budget = a
			s.setClients()
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest("POST", pathMessages, strings.NewReader(ticketBody)))
			if w.Code != 200 || a.left() != tc.wantLeft {
				t.Fatalf("status=%d left=%d want=%d", w.Code, a.left(), tc.wantLeft)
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
	a := meter(14, 7)
	h, err := PaidForwarder(up.URL, ticketKey, nil, 0, a)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/v1/chat/completions", "/v1/responses", pathMessages} {
		req := httptest.NewRequest("POST", path, strings.NewReader(ticketBody))
		req.Header.Set("x-api-key", ticketKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != []int{200, 200, 402}[i] || a.left() != []int64{10, 6, 6}[i] {
			t.Fatalf("%s: %d %s left=%d", path, w.Code, w.Body, a.left())
		}
	}
	if hits.Load() != 2 {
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

func TestUsageTapScanSplitsBareCRAndSplitCRLF(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"bare cr", []string{"event: error\rdata:\r\r"}},
		{"crlf split across reads", []string{"event: error\r", "\ndata:\r\n\r\n"}},
		{"crlf split within line", []string{"event: err", "or\r\ndata:\r", "\n\r\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &usageTapReader{sse: true}
			for _, c := range tc.chunks {
				u.scan([]byte(c))
			}
			u.flushEvent()
			if !u.invalid {
				t.Fatal("named error event over a CR/CRLF separator was not fail-closed")
			}
		})
	}
}
