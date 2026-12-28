package shim

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// answering is an upstream that plays one scripted answer per call (the last one
// repeats) and records the bodies it received.
type answering struct {
	mu     sync.Mutex
	script []string // "400", "400 sse", "200"
	bodies []string
}

func (a *answering) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	a.mu.Lock()
	n := len(a.bodies)
	a.bodies = append(a.bodies, string(b))
	step := a.script[min(n, len(a.script)-1)]
	a.mu.Unlock()
	if strings.HasSuffix(step, "sse") {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(step, "400") {
		w.WriteHeader(400)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
		return
	}
	w.Write([]byte(`{"id":"msg_ok","type":"message","content":[],"usage":{"input_tokens":1}}`))
}

const resendOriginal = `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"t"}]}]}`
const resendReplaced = `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"."}]}]}`

// swapOnce resends with resendReplaced, but only a request that still carries
// the original, and counts how often it is asked.
func swapOnce(asked *int) Hooks {
	return Hooks{ResendBody: func(req, _ []byte) []byte {
		*asked++
		if string(req) != resendOriginal {
			return nil
		}
		return []byte(resendReplaced)
	}}
}

func TestResendAfter400(t *testing.T) {
	for _, tc := range []struct {
		name        string
		script      []string
		body        string
		path        string
		status      int
		wantBodies  []string
		wantAsked   int
		withoutHook bool
	}{
		{"400 then success", []string{"400", "200"}, resendOriginal, "/v1/messages", 200, []string{resendOriginal, resendReplaced}, 1, false},
		{"400 twice reaches the client", []string{"400", "400"}, resendOriginal, "/v1/messages", 400, []string{resendOriginal, resendReplaced}, 1, false},
		{"stream content type", []string{"400 sse", "200"}, resendOriginal, "/v1/messages", 200, []string{resendOriginal, resendReplaced}, 1, false},
		{"nothing to strip means no resend", []string{"400", "200"}, `{"messages":[]}`, "/v1/messages", 400, []string{`{"messages":[]}`}, 1, false},
		{"other paths never resend", []string{"400", "200"}, resendOriginal, "/v1/messages/count_tokens", 400, []string{resendOriginal}, 0, false},
		{"no hook means no resend", []string{"400", "200"}, resendOriginal, "/v1/messages", 400, []string{resendOriginal}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &answering{script: tc.script}
			srv := httptest.NewServer(up)
			defer srv.Close()
			s := NewServer(srv.URL)
			asked := 0
			if !tc.withoutHook {
				s.Hooks = swapOnce(&asked)
			}
			resp := post(t, front(t, s), tc.path, tc.body)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if strings.Join(up.bodies, "\n") != strings.Join(tc.wantBodies, "\n") || asked != tc.wantAsked {
				t.Fatalf("bodies %q asked %d", up.bodies, asked)
			}
		})
	}
}

// The accepted callback fires once only when the resend itself gets a 2xx;
// a refused resend or a non-JSON stream refusal never reaches it.
func TestResendAcceptedRunsOnlyForAnAcceptedResend(t *testing.T) {
	for _, tc := range []struct {
		name      string
		script    []string
		status    int
		wantCalls int
	}{
		{"accepted", []string{"400", "200"}, 200, 1},
		{"stream accepted", []string{"400 sse", "200"}, 200, 1},
		{"refused twice", []string{"400", "400"}, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &answering{script: tc.script}
			srv := httptest.NewServer(up)
			defer srv.Close()
			s := NewServer(srv.URL)
			calls := 0
			s.Hooks = Hooks{
				ResendBody: func(req, _ []byte) []byte {
					if string(req) == resendOriginal {
						return []byte(resendReplaced)
					}
					return nil
				},
				ResendAccepted: func() { calls++ },
			}
			resp := post(t, front(t, s), "/v1/messages", resendOriginal)
			resp.Body.Close()
			if resp.StatusCode != tc.status || calls != tc.wantCalls {
				t.Fatalf("status %d calls %d, want status %d calls %d", resp.StatusCode, calls, tc.status, tc.wantCalls)
			}
		})
	}
}

func TestPanickingResendAcceptedHookStillAnswers(t *testing.T) {
	up := &answering{script: []string{"400", "200"}}
	srv := httptest.NewServer(up)
	defer srv.Close()
	s := NewServer(srv.URL)
	s.Hooks = Hooks{
		ResendBody:     func(req, _ []byte) []byte { return []byte(resendReplaced) },
		ResendAccepted: func() { panic("boom") },
	}
	resp := post(t, front(t, s), "/v1/messages", resendOriginal)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(up.bodies) != 2 {
		t.Fatalf("status %d bodies %d", resp.StatusCode, len(up.bodies))
	}
}

func TestResendIsNotATransportRetryAndNotCountedByTheBreaker(t *testing.T) {
	up := &answering{script: []string{"400", "200"}}
	srv := httptest.NewServer(up)
	defer srv.Close()
	r := newRetrying(t, srv.URL)
	asked := 0
	r.s.Hooks = swapOnce(&asked)
	resp := post(t, r.url, "/v1/messages", resendOriginal)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(up.bodies) != 2 {
		t.Fatalf("status %d bodies %d", resp.StatusCode, len(up.bodies))
	}
	if len(r.delays) != 0 || len(r.s.Breaker.failures) != 0 {
		t.Fatalf("delays %v failures %v", r.delays, r.s.Breaker.failures)
	}
}

func TestPanickingResendHookSendsNothingMore(t *testing.T) {
	up := &answering{script: []string{"400", "200"}}
	srv := httptest.NewServer(up)
	defer srv.Close()
	s := NewServer(srv.URL)
	s.Hooks = Hooks{ResendBody: func(_, _ []byte) []byte { panic("boom") }}
	resp := post(t, front(t, s), "/v1/messages", resendOriginal)
	resp.Body.Close()
	if resp.StatusCode != 400 || len(up.bodies) != 1 {
		t.Fatalf("status %d bodies %d", resp.StatusCode, len(up.bodies))
	}
}

// #646: a resend refused with any 4xx, not only a 400, leaves the client the
// upstream's first refusal: the repair never replaces the real error.
func TestAResendRefusedWithA422KeepsTheFirstRefusal(t *testing.T) {
	first := `{"type":"error","error":{"type":"invalid_request_error","message":"first refusal"}}`
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(400)
			w.Write([]byte(first))
			return
		}
		w.WriteHeader(422)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"the repair's own refusal"}}`))
	}))
	defer up.Close()
	s := NewServer(up.URL)
	s.Hooks = Hooks{ResendBody: func(_, _ []byte) []byte { return []byte(`{"messages":[]}`) }}
	resp := post(t, front(t, s), "/v1/messages", resendOriginal)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if calls.Load() != 2 {
		t.Fatalf("upstream saw %d requests, want the first and one resend", calls.Load())
	}
	if resp.StatusCode != 400 || string(got) != first {
		t.Fatalf("the client got %d %s, want the first 400", resp.StatusCode, got)
	}
}
