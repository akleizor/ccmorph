package shim

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestShimUpstreamKeepAlivePolicy(t *testing.T) {
	t.Run("non-guarded reuses upstream TCP connection and preserves SSE Connection close", func(t *testing.T) {
		var conns atomic.Int32
		upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/v1/messages/stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg_1","content":[{"type":"text","text":"ok"}]}`)
		}))
		upstream.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				conns.Add(1)
			}
		}
		upstream.Start()
		defer upstream.Close()

		s := NewServer(upstream.URL)
		defer s.CloseIdleConnections()
		front := httptest.NewServer(s)
		defer front.Close()

		for i := 0; i < 3; i++ {
			resp, err := http.Post(front.URL+"/v1/messages", "application/json", bytes.NewReader([]byte(`{"model":"claude-sonnet-5-5","messages":[]}`)))
			if err != nil {
				t.Fatalf("req %d: %v", i, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("req %d status = %d", i, resp.StatusCode)
			}
		}
		if got := conns.Load(); got != 1 {
			t.Fatalf("upstream TCP connections for 3 sequential non-guarded requests = %d, want 1", got)
		}

		// Client-facing SSE responses still advertise Connection: close.
		streamResp, err := http.Post(front.URL+"/v1/messages/stream", "application/json", bytes.NewReader([]byte(`{"model":"claude-sonnet-5-5","stream":true}`)))
		if err != nil {
			t.Fatalf("stream req: %v", err)
		}
		_, _ = io.Copy(io.Discard, streamResp.Body)
		streamResp.Body.Close()
		if !streamResp.Close {
			t.Fatalf("expected SSE response to close client connection")
		}
	})

	t.Run("guarded keeps DisableKeepAlives enabled", func(t *testing.T) {
		s := NewServer("http://127.0.0.1:1")
		s.policy.Guarded = true
		s.setClients()
		defer s.CloseIdleConnections()

		for name, cl := range map[string]*http.Client{"loopback": s.transport.loopback, "remote": s.transport.remote} {
			tr, ok := cl.Transport.(*http.Transport)
			if !ok || !tr.DisableKeepAlives {
				t.Fatalf("%s transport DisableKeepAlives = %v, want true for guarded shim", name, ok && tr.DisableKeepAlives)
			}
		}
	})
}
