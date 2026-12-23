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

	"github.com/akleizor/ccmorph/util"
)

func meter(balance, hold int64) *TicketAllowance {
	return NewLaunchAllowance(&util.TicketBudget{Remaining: balance, Reserve: hold})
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
			a := meter(38, 19)
			ts.s.Budget = a
			ts.s.setClients()
			for i, want := range []int{200, 200, 402} {
				status, body := ts.post(pathMessages, ticketBody)
				if status != want || a.left() != max(0, 38-int64(i+1)*19) {
					t.Fatalf("%d: %d %s, balance=%d", i, status, body, a.left())
				}
			}
			if up.calls(pathMessages) != 2 {
				t.Fatal("denial reached provider")
			}
		})
	}
}

func TestMeteredBoundedAdmission(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		a := meter(4, 5)
		if _, ok := a.Acquire(); ok || a.left() != 4 {
			t.Fatalf("admitted below hold: ok=%v left=%d", ok, a.left())
		}
		a = meter(5, 5)
		l, ok := a.Acquire()
		if !ok || a.left() != 0 {
			t.Fatalf("exact fit not admitted: ok=%v left=%d", ok, a.left())
		}
		l.settle(1, true)
		if a.left() != 4 {
			t.Fatalf("settled balance=%d", a.left())
		}
		if _, ok := a.Acquire(); ok || a.left() != 4 {
			t.Fatalf("admitted below hold after settlement: ok=%v left=%d", ok, a.left())
		}
	})
	t.Run("server", func(t *testing.T) {
		var hits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			io.WriteString(w, `{"usage":{"cost":0.000001}}`)
		}))
		defer up.Close()
		a := meter(4, 5)
		s := NewServer(up.URL)
		s.Budget = a
		s.setClients()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", pathMessages, strings.NewReader(ticketBody)))
		if w.Code != 402 || hits.Load() != 0 || a.left() != 4 || !strings.Contains(w.Body.String(), "billing_error") {
			t.Fatalf("status=%d hits=%d left=%d body=%s", w.Code, hits.Load(), a.left(), w.Body)
		}
	})
}

func TestMeteredZeroConcurrentAndOverage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		balance, hold int64
		hits          int32
		left          int64
	}{
		{"zero", 0, 10, 0, 0},
		{"below-hold-one", 1, 10, 0, 1},
		{"below-hold-five", 5, 10, 0, 5},
		{"exact-hold-overage", 10, 10, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				io.WriteString(w, `{"usage":{"cost":0.000011}}`)
			}))
			defer up.Close()
			a := meter(tc.balance, tc.hold)
			ts := newTicketServer(t, up.URL, a)
			defer ts.cleanup()
			ts.s.RetryTransport = true
			ts.s.Breaker = NewBreaker()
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
			if hits.Load() != tc.hits || a.left() != tc.left || len(ts.rowFiles()) != 0 || ts.s.Breaker.wait() != nil {
				t.Fatalf("hits=%d remaining=%d want hits=%d remaining=%d", hits.Load(), a.left(), tc.hits, tc.left)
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
		{"heartbeat", start + "data:\n\ndata:   \n\n" + "data: {\"type\":\"message_stop\"}\n\n", 200, true, 9},
		{"malformed", start + "data: not-json\n\n" + "data: {\"type\":\"message_stop\"}\n\n", 200, true, 5},
		{"free", `{"usage":{"cost":0}}`, 200, false, 10},
		{"invalid", `{"usage":{"cost":-1}}`, 200, false, 5},
		{"null-cost-tokens", `{"model":"m","usage":{"cost":null,"input_tokens":1,"output_tokens":1}}`, 200, false, 7},
		{"invalid-cost-tokens", `{"model":"m","usage":{"cost":-1,"input_tokens":1,"output_tokens":1}}`, 200, false, 7},
		{"overage", `{"usage":{"cost":0.000011}}`, 200, false, 0},
		{"refused", `{"error":{"type":"invalid_request_error"}}`, 400, false, 10},
		{"uncertain", `{}`, 503, false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := stateHome(t)
			seedOwnedPrices(t, dir, "any", map[string]price{"m": {Input: 1, Output: 2}})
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
			s.Budget = a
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
	a := meter(8, 4)
	h, err := PaidForwarder(up.URL, ticketKey, nil, 0, a)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/v1/chat/completions", "/v1/responses", pathMessages} {
		req := httptest.NewRequest("POST", path, strings.NewReader(ticketBody))
		req.Header.Set("x-api-key", ticketKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != []int{200, 200, 402}[i] || a.left() != []int64{4, 0, 0}[i] {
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
