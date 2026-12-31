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
			// Full-hold admission (#2292): the 38-micro balance covers one
			// 30-micro hold; the attempt settles to its 19-micro actual cost,
			// and the 19 left cannot cover the next whole hold.
			a := meter(38, 30)
			ts.s.policy.Budget = a
			ts.s.setClients()
			for i, tc := range []struct {
				status int
				left   int64
			}{{200, 19}, {402, 19}} {
				status, body := ts.post(pathMessages, ticketBody)
				if status != tc.status || a.left() != tc.left {
					t.Fatalf("%d: %d %s, balance=%d", i, status, body, a.left())
				}
			}
			if up.calls(pathMessages) != 1 {
				t.Fatal("denial reached provider")
			}
		})
	}
}

func TestMeteredZeroConcurrentAndOverage(t *testing.T) {
	// Full-hold admission (#2292): a balance below the whole hold never
	// admits — no partial hold is ever taken — and of the racing sends only
	// the ones the remaining balance can cover in full get through.
	for _, tc := range []struct {
		balance, wantHits, wantLeft int64
	}{
		{0, 0, 0},
		{1, 0, 1},
		{5, 0, 5},
		{15, 1, 8}, // one full 10-hold taken, settled to its 7-micro cost
	} {
		t.Run(fmt.Sprint(tc.balance), func(t *testing.T) {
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
			if hits.Load() != int32(tc.wantHits) || a.left() != tc.wantLeft || len(ts.rowFiles()) != 0 || ts.s.policy.Breaker.wait() != nil {
				t.Fatalf("hits=%d remaining=%d want %d/%d", hits.Load(), a.left(), tc.wantHits, tc.wantLeft)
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
		{"keepalive", start + "data:\n\n" + "data: {\"type\":\"message_stop\"}\n\n", 200, true, 9},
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

// TestMeteredSettlementFallsBackWhenExplicitCostUnusable (#2315, #1589):
// a complete, billable response whose explicit cost is null or invalid must
// settle its metered hold from owned token pricing instead of stranding it
// into a false local 402, while a response with nothing priceable still
// keeps the whole hold. The happy-path settlement numbers: ticket 8, hold 5,
// owned price m {Input:1, Output:2}, usage 1 input + 1 output = 3 micro.
func TestMeteredSettlementFallsBackWhenExplicitCostUnusable(t *testing.T) {
	seedOwnedPrices(t, stateHome(t), "any", map[string]price{"m": {Input: 1, Output: 2}})
	for _, tc := range []struct {
		name    string
		body    string
		sse     bool
		want    int64
		wantAdm bool
	}{
		{"null_cost_json", `{"id":"x","model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":null}}`, false, 5, true},
		{"invalid_cost_negative", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":-1}}`, false, 5, true},
		{"invalid_cost_string", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":"nope"}}`, false, 5, true},
		{"invalid_cost_exponent", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":1e999}}`, false, 5, true},
		{"null_cost_sse", "data: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"cost\":null}}}\n\ndata: {\"type\":\"message_stop\"}\n\n", true, 5, true},
		{"null_cost_keepalive_sse", "data: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"cost\":null}}}\n\ndata:\n\ndata: {\"type\":\"message_stop\"}\n\n", true, 5, true},
		{"valid_cost_precedence", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":0.000001}}`, false, 7, true},
		{"free_cost", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"cost":0}}`, false, 8, true},
		{"unpriceable_model", `{"model":"unknown","usage":{"input_tokens":1,"output_tokens":1,"cost":null}}`, false, 3, false},
		{"incomplete_usage", `{"model":"m","usage":{"cost":null}}`, false, 3, false},
		{"bad_cached", `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":2},"cost":null}}`, false, 3, false},
		{"truncated_sse", "data: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"cost\":null}}}\n\n", true, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := meter(8, 5)
			lease, ok := a.Acquire()
			if !ok {
				t.Fatal("acquire refused on a fresh metered ticket")
			}
			resp := &http.Response{
				StatusCode:    200,
				Header:        http.Header{"Content-Type": {map[bool]string{true: "text/event-stream", false: "application/json"}[tc.sse]}},
				ContentLength: -1,
				Body:          io.NopCloser(strings.NewReader(tc.body)),
			}
			if !tc.sse {
				resp.ContentLength = int64(len(tc.body))
			}
			TapUsage(resp, lease, nil)
			if _, err := io.ReadAll(resp.Body); err != nil {
				t.Fatalf("read tapped response: %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("close tapped response: %v", err)
			}
			if left := a.left(); left != tc.want {
				t.Fatalf("settled balance=%d want %d (ticket 8, hold 5, priced cost 3)", left, tc.want)
			}
			if _, ok := a.Acquire(); ok != tc.wantAdm {
				t.Fatalf("next whole hold admitted=%v want %v at %d remaining", ok, tc.wantAdm, a.left())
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
	// Full-hold admission (#2292): each 4-micro request must be admitted on
	// the whole 7-micro hold; the third is denied while 4 micro — below the
	// hold — is left, and no partial hold is ever taken.
	a := meter(12, 7)
	h, err := PaidForwarder(up.URL, ticketKey, nil, 0, a)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{"/v1/chat/completions", "/v1/responses", pathMessages} {
		req := httptest.NewRequest("POST", path, strings.NewReader(ticketBody))
		req.Header.Set("x-api-key", ticketKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != []int{200, 200, 402}[i] || a.left() != []int64{8, 4, 4}[i] {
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

// pumpStream taps body as an SSE response on lease and then drains and closes
// it, as a client of a forwarded stream does.
func pumpStream(t *testing.T, lease *Lease, body string) {
	t.Helper()
	resp := &http.Response{
		StatusCode:    200,
		Header:        http.Header{"Content-Type": {"text/event-stream"}},
		ContentLength: -1,
		Body:          io.NopCloser(strings.NewReader(body)),
	}
	TapUsage(resp, lease, nil)
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read tapped stream: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close tapped stream: %v", err)
	}
}

// TestMeteredKeepaliveTurnsNeverStrandHold (#2292): a streaming turn whose
// terminal message_stop arrives after an empty-data keepalive frame must
// settle to its real 1-micro cost like the identical stream without that
// frame. Three such turns on a 10-micro budget at 5-micro hold keep being
// admitted (10 -> 9 -> 8 -> 7) instead of a stranded hold exhausting the
// balance into the false local 402 chain of #1589.
func TestMeteredKeepaliveTurnsNeverStrandHold(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"model":"m","usage":{"cost":0.000001}}}` + "\n\n"
	const stop = `data: {"type":"message_stop"}` + "\n\n"
	a := meter(10, 5)
	for turn := 1; turn <= 3; turn++ {
		lease, ok := a.Acquire()
		if !ok {
			t.Fatalf("false local 402 denying turn %d: a stranded hold exhausted a 10 micro budget at real spend %d micro", turn, turn-1)
		}
		pumpStream(t, lease, start+"data:\n\n"+stop)
		if left := a.left(); left != int64(10-turn) {
			t.Fatalf("empty-data SSE keepalive stranded the metered hold: left=%d want %d (the stream ended at message_stop and must settle to its 1 micro cost)", left, 10-turn)
		}
	}
}

// TestMeteredTruncatedStreamPreservesHold (#2292, preservation guard): a
// stream closed before its terminal event calls report(false) on Close, which
// must never settle — the provider may still bill what arrived, so the full
// hold stays deducted.
func TestMeteredTruncatedStreamPreservesHold(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"model":"m","usage":{"cost":0.000001}}}` + "\n\n"
	for _, tc := range []struct{ name, body string }{
		{"ends_after_message_start", start},
		{"cut_mid_frame", start + `data: {"type":"message_s`},
		{"keepalive_then_cut", start + "data:\n\n" + `data: {"type":"message_s`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := meter(10, 5)
			lease, ok := a.Acquire()
			if !ok {
				t.Fatal("acquire refused")
			}
			pumpStream(t, lease, tc.body)
			if left := a.left(); left != 5 {
				t.Fatalf("a truncated stream settled or lost its hold: left=%d want 5 (10 balance minus the whole 5 hold)", left)
			}
		})
	}
}

// TestMeteredAcquireNeverTakesPartialHold (#2292): admission requires the full
// headroom of max(reserve, observed peak settled cost) and deducts that whole
// amount; a balance below it is denied outright, never admitted on a partial
// hold.
func TestMeteredAcquireNeverTakesPartialHold(t *testing.T) {
	t.Run("below the whole hold denies", func(t *testing.T) {
		// Live agents-harness#5480 shape: $0.056 left against a $0.25 hold
		// before a request that cost $0.097.
		small := meter(56_000, 250_000)
		if lease, ok := small.Acquire(); ok {
			t.Fatalf("Acquire admitted a partial hold of %d micro while remaining 56000 < hold 250000", lease.hold)
		}
		if left := small.left(); left != 56_000 {
			t.Fatalf("a denial moved the balance: %d", left)
		}
	})
	t.Run("the observed peak raises the required headroom", func(t *testing.T) {
		a := meter(1_000_000, 250_000)
		first, ok := a.Acquire()
		if !ok {
			t.Fatal("first acquire refused")
		}
		if first.hold != 250_000 {
			t.Fatalf("first hold=%d want 250000 (the reserve)", first.hold)
		}
		// Live claude-sonnet-5-5 single-request cost, above the reserve.
		first.settle(323_000, true)
		second, ok := a.Acquire()
		if !ok {
			t.Fatal("second acquire refused at 677000 remaining with a 323000 observed peak")
		}
		if second.hold != 323_000 {
			t.Fatalf("second hold=%d want the observed peak 323000, not the 250000 reserve", second.hold)
		}
	})
	t.Run("exact fit admits, one micro short denies", func(t *testing.T) {
		// Settle to exactly the peak: remaining == max(hold, peak) admits, and
		// one micro less never admits a partial hold.
		for _, tc := range []struct {
			balance int64
			admits  bool
		}{{20, true}, {19, false}} {
			a := meter(tc.balance, 5)
			first, ok := a.Acquire()
			if !ok {
				t.Fatalf("balance %d: first acquire refused", tc.balance)
			}
			first.settle(10, true) // balance now tc.balance-10, peak 10
			_, ok = a.Acquire()
			if ok != tc.admits {
				t.Fatalf("balance %d: acquire admitted=%v want %v at remaining %d against max(hold, peak) 10", tc.balance, ok, tc.admits, a.left())
			}
			if ok {
				if left := a.left(); left != 0 {
					t.Fatalf("the exact fit deducted %d, not the whole 10 headroom", 10-left)
				}
			} else if left := a.left(); left != 9 {
				t.Fatalf("a denial moved the balance: %d", left)
			}
		}
	})
	t.Run("unknown or negative settled costs do not raise the peak", func(t *testing.T) {
		a := meter(500, 100)
		unknown, ok := a.Acquire()
		if !ok {
			t.Fatal("first acquire refused")
		}
		unknown.settle(450, false) // unknown cost: no peak, no balance move
		if left := a.left(); left != 400 {
			t.Fatalf("an unknown settle moved the balance: %d", left)
		}
		negative, ok := a.Acquire()
		if !ok {
			t.Fatal("second acquire refused at 400 remaining with a 100 hold")
		}
		negative.settle(-1, true)
		third, ok := a.Acquire()
		if !ok {
			t.Fatal("a negative settle raised the required headroom above the hold")
		}
		if third.hold != 100 {
			t.Fatalf("hold=%d want 100", third.hold)
		}
	})
}

// TestMeteredOverlappingSettlementKeepsDebt (#2301): when held reservations
// temporarily exhaust the free credit, a settle whose cost exceeds its own
// hold must carry the difference as debt that later refunds repay before they
// restore credit — clamping the free balance at zero discards it, and later
// refunds then restore credit as if the overage had never been billed. Four
// 250000-micro holds on a 1000000-micro ticket, one settled to 700000 (above
// the 250000 reserve, so it is also the observed peak) and the other three
// refunded to zero, must read the same true headroom (300000) and the same
// admission result (denied — admitting the peak again would take total spend
// to 1400000 of a 1000000 ticket) in both settlement orders. Controls: an
// ordinary refund still returns the difference below the hold, a balance
// exactly at the observed peak still admits, and provider-visible costs near
// MaxInt64 saturate the debt instead of wrapping it into free credit.
func TestMeteredOverlappingSettlementKeepsDebt(t *testing.T) {
	const ticket, hold, cost = 1_000_000, 250_000, 700_000
	for _, bigFirst := range []bool{true, false} {
		order := "refunds first"
		if bigFirst {
			order = "cost first"
		}
		t.Run(order, func(t *testing.T) {
			a := meter(ticket, hold)
			var holds []*Lease
			for i := range 4 {
				l, ok := a.Acquire()
				if !ok {
					t.Fatalf("hold %d of 4 refused on a %d-micro ticket at a %d-micro hold", i, ticket, hold)
				}
				holds = append(holds, l)
			}
			if left := a.left(); left != 0 {
				t.Fatalf("four whole holds left free credit %d, want 0", left)
			}
			big, refunds := holds[0], holds[1:]
			settleRefunds := func() {
				for _, l := range refunds {
					l.settle(0, true)
				}
			}
			if !bigFirst {
				settleRefunds()
			}
			big.settle(cost, true)
			if bigFirst {
				settleRefunds()
			}
			// The whole ticket is conserved: one billed 700000, three holds
			// refunded in full. Order must not decide the balance.
			if left := a.left(); left != ticket-cost {
				t.Fatalf("settlement order %q lost a settlement debt of %d micro: the %d-micro settle of a %d-micro hold clamped the free balance at zero and discarded the %d-micro difference, so the refunds restored credit as if it had never been billed — balance reads %d micro, true headroom is %d-%d=%d micro. Refunds must repay the debt first, not re-sell it.", order, cost-hold, cost, hold, cost-hold, left, ticket, cost, ticket-cost)
			}
			if l, ok := a.Acquire(); ok {
				t.Fatalf("settlement order %q admitted a %d-micro hold when the true balance is %d: the %d micro billed above the first hold was lost, and one more request at the observed peak would take total spend to %d micro of a %d-micro ticket", order, l.hold, ticket-cost, cost-hold, 2*cost, ticket)
			}
		})
	}
	t.Run("ordinary refund still returns credit", func(t *testing.T) {
		a := meter(ticket, hold)
		l, ok := a.Acquire()
		if !ok {
			t.Fatal("acquire refused on a fresh metered ticket")
		}
		l.settle(100_000, true)
		if left := a.left(); left != ticket-100_000 {
			t.Fatalf("a refund below the hold did not return the difference: left=%d want %d", left, ticket-100_000)
		}
		if _, ok := a.Acquire(); !ok {
			t.Fatal("a refunded ticket stopped admitting")
		}
	})
	t.Run("exact-peak admission still works", func(t *testing.T) {
		// A ticket whose headroom lands exactly on the observed peak admits
		// the whole peak — keeping debt must not degrade into blanket denial.
		a := meter(ticket+cost, hold)
		first, ok := a.Acquire()
		if !ok {
			t.Fatal("first acquire refused")
		}
		first.settle(cost, true)
		second, ok := a.Acquire()
		if !ok {
			t.Fatalf("exact-peak admission refused at %d micro remaining against max(hold, peak) %d", a.left(), cost)
		}
		if second.hold != cost {
			t.Fatalf("second hold=%d want the observed peak %d", second.hold, cost)
		}
	})
	t.Run("near-MaxInt64 settles saturate the debt", func(t *testing.T) {
		// explicitMicro accepts a provider-reported cost up to MaxInt64, so
		// two overlapping settles above MaxInt64/2 are attacker-visible: the
		// conserved debt must saturate, never wrap into a huge positive
		// balance that re-opens admission.
		const big = 1<<62 + 100
		a := meter(20, 10)
		first, ok := a.Acquire()
		if !ok {
			t.Fatal("first acquire refused")
		}
		second, ok := a.Acquire()
		if !ok {
			t.Fatal("second acquire refused")
		}
		first.settle(big, true)
		second.settle(big, true)
		if left := a.left(); left != 0 {
			t.Fatalf("two overlapping near-MaxInt64 settles wrapped the conserved balance to %d micro — the debt became free credit and admission is re-opened past the ticket", left)
		}
		if l, ok := a.Acquire(); ok {
			t.Fatalf("admitted a %d-micro hold after the balance saturated at debt: the wrapped balance re-opened admission", l.hold)
		}
	})
}

// TestMeteredPeakHeadroomBoundsBilledSpend (#2292) replays the live
// multi-request sequence through the real gateway: a $1.25 metered ticket
// budget, the $0.25 default reserve, and streamed requests that each bill
// $0.323 (live claude-sonnet-5-5 range per ccmorph#2285). Admission must stop
// with a local 402 before billed spend crosses the budget; on main the fourth
// request was admitted with only 281000 micro left — below its $0.323 cost —
// and billed to 1292000.
//
// The budget is chosen so the denial proves *peak-aware* admission, not just
// bounded spend: after three settles the balance is 281000 micro, which sits
// in [reserve 250000, peak 323000). An admission rule that still used only
// the fixed reserve — even one that refuses partial holds — would admit the
// fourth request there and bill 1292000 micro past the $1.25 ticket; only a
// threshold raised to the observed $0.323 peak produces the 402.
func TestMeteredPeakHeadroomBoundsBilledSpend(t *testing.T) {
	const budget, per, reserve = 1_250_000, 323_000, 250_000
	const stream = `data: {"type":"message_start","message":{"model":"m","usage":{"cost":0.323}}}` + "\n\n" +
		`data: {"type":"message_stop"}` + "\n\n"
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, stream)
	}))
	defer up.Close()
	a := meter(budget, reserve)
	ts := newTicketServer(t, up.URL, a)
	defer ts.cleanup()
	var billed int64
	admits := 0
	for attempt := 1; attempt <= 5; attempt++ {
		status, body := ts.post(pathMessages, ticketBody)
		switch status {
		case 200:
			billed += per
			admits++
			if billed > budget {
				t.Fatalf("admission let billed spend reach %d micro of a %d micro ticket budget", billed, budget)
			}
		case http.StatusPaymentRequired:
			// The denial must be the peak raising the threshold, not the
			// balance falling under the fixed reserve: a balance in
			// [reserve, peak) is one a reserve-only rule would still admit.
			if left := a.left(); left < reserve || left >= per {
				t.Fatalf("attempt %d: denial at balance %d micro is outside [%d, %d), so it does not prove the observed peak raised the admission threshold", attempt, left, reserve, per)
			}
			if billed+per <= budget {
				t.Fatalf("attempt %d: 402 although billed %d plus one %d micro request still fits %d", attempt, billed, per, budget)
			}
		default:
			t.Fatalf("status %d %s", status, body)
		}
	}
	// 3 x 323000 = 969000 fits the budget; the fourth would bill 1292000,
	// leaving 281000 micro — enough for the $0.25 reserve, not for the peak.
	if admits != 3 || billed != 3*per || hits.Load() != 3 || a.left() != budget-3*per {
		t.Fatalf("admits=%d billed=%d upstream hits=%d left=%d want 3/969000/3/281000 and a 402 for the rest", admits, billed, hits.Load(), a.left())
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
