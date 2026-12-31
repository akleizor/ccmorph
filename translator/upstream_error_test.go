package translator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A CONNECT proxy that answers 502 is what lan-bridge returns when the
// office gateway behind the private route is down. The translator must not
// turn that transport error into the bare "gateway request failed" that sent
// the person looking at a healthy inference gateway instead of the upstream.
func TestUpstreamConnectFailureNamesUpstreamAndProxyCause(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			var connects atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect {
					t.Errorf("proxy method = %q, want CONNECT", r.Method)
				}
				connects.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxyAddr := proxyURL.Host

			slept := 0
			origSleep := forwardRetrySleep
			forwardRetrySleep = func(context.Context, time.Duration) bool { slept++; return true }
			t.Cleanup(func() { forwardRetrySleep = origSleep })

			const upstreamSecret = "upstream-secret-value"
			const proxySecret = "proxy-secret-value"
			s := &server{}
			publish(t, s, Config{
				Host:           "127.0.0.1",
				APIKey:         "test-key",
				Upstream:       "https://alice:" + upstreamSecret + "@gateway.example.test:18443",
				ProxyURL:       "http://bob:" + proxySecret + "@" + proxyAddr,
				Models:         []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
				RequestRetry:   1,
				TransportRetry: 1,
			})

			body := `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`
			r := httptest.NewRequest("POST", path, strings.NewReader(body))
			r.Header.Set("X-Api-Key", "test-key")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)

			if w.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			got := w.Body.String()
			if strings.Contains(got, "gateway request failed") {
				t.Fatalf("generic 502 body hides the upstream/proxy cause: %s", got)
			}
			for _, want := range []string{"gateway.example.test:18443", proxyAddr} {
				if !strings.Contains(got, want) {
					t.Fatalf("body %q does not name %q", got, want)
				}
			}
			for _, secret := range []string{upstreamSecret, proxySecret} {
				if strings.Contains(got, secret) {
					t.Fatalf("body leaks credential %q: %s", secret, got)
				}
			}
			if connects.Load() != 2 {
				t.Fatalf("connect attempts = %d, want 2 (initial + RequestRetry 1)", connects.Load())
			}
			if slept != 1 {
				t.Fatalf("retry sleeps = %d, want 1", slept)
			}
		})
	}
}

func TestUpstreamFailureMessageRedactsEveryEmbeddedURL(t *testing.T) {
	const upstreamSecret = "upstream-embedded-secret"
	const proxySecret = "proxy-embedded-secret"
	cases := []struct {
		name  string
		cause string
		want  []string
		leaks []string
	}{
		{
			name:  "bare url",
			cause: "dial https://alice:" + upstreamSecret + "@upstream.example.test:18443/v1 failed",
			want:  []string{"https://upstream.example.test:18443/v1"},
			leaks: []string{upstreamSecret, "alice"},
		},
		{
			name:  "multiple quoted urls",
			cause: "first \"http://bob:" + proxySecret + "@proxy.example.test:3128\" second 'https://carol:" + upstreamSecret + "@gateway.example.test:9/x' done",
			want:  []string{"\"http://proxy.example.test:3128\"", "'https://gateway.example.test:9/x'"},
			leaks: []string{proxySecret, upstreamSecret, "bob", "carol"},
		},
		{
			name:  "underscore before scheme",
			cause: "ready foo_bar://alice:" + upstreamSecret + "@gw.example.test/x",
			want:  []string{"foo_bar://gw.example.test/x"},
			leaks: []string{upstreamSecret, "alice"},
		},
		{
			name:  "empty tail is not a url",
			cause: "broken scheme:// with no tail",
			want:  []string{"broken scheme:// with no tail"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := upstreamFailureMessage("https://target.example.test", "", errors.New(tc.cause))
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Fatalf("message %q does not contain %q", msg, want)
				}
			}
			for _, leak := range tc.leaks {
				if strings.Contains(msg, leak) {
					t.Fatalf("message %q leaks %q", msg, leak)
				}
			}
		})
	}
}

// The Gemini native route forwards the Anthropic Messages body verbatim,
// including signed thinking blocks and cache markers. A retried transport
// failure must resend the exact same bytes: no signature or cache rewrite.
func TestNativeGeminiThinkingAndCachePreservedAcrossTransportRetry(t *testing.T) {
	const payload = `{"model":"gemini-4-neon","max_tokens":2048,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"evolved-sig"},{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"ok","thoughtSignature":"tool-sig"}]},{"role":"user","content":"next"}]}`
	var calls atomic.Int32
	var got string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		got = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_ok","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1}}`)
	}))
	defer gw.Close()

	slept := 0
	origSleep := forwardRetrySleep
	forwardRetrySleep = func(context.Context, time.Duration) bool { slept++; return true }
	t.Cleanup(func() { forwardRetrySleep = origSleep })

	s := &server{}
	publish(t, s, Config{
		Host:         "127.0.0.1",
		APIKey:       "test-key",
		Upstream:     gw.URL,
		Models:       []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
		RequestRetry: 1,
	})
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(payload))
	r.Header.Set("X-Api-Key", "test-key")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if calls.Load() != 2 || slept != 1 {
		t.Fatalf("calls = %d sleeps = %d, want 2 and 1", calls.Load(), slept)
	}
	if got != payload {
		t.Fatalf("retried payload changed:\ngot  %s\nwant %s", got, payload)
	}
}

// Pre-stream transport failures (dropped socket before response bytes, proxy
// CONNECT 502 during a brief fast-fail hold or tunnel reconnect) must use the
// dedicated TransportRetry budget without burning HTTP status retries, and must
// still cancel immediately when the caller's context ends.
func TestTransportRetryRidesOutTransientOutageBeyondHTTPBudget(t *testing.T) {
	t.Run("recovers after outage longer than RequestRetry and keeps HTTP retry budget", func(t *testing.T) {
		var slept []time.Duration
		origSleep := forwardRetrySleep
		forwardRetrySleep = func(ctx context.Context, d time.Duration) bool {
			slept = append(slept, d)
			return ctx.Err() == nil
		}
		t.Cleanup(func() { forwardRetrySleep = origSleep })

		const payload = `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`
		var calls atomic.Int32
		var got string
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			// First 5 attempts drop the socket before sending any response (transport errors),
			// exceeding RequestRetry (3) and spanning > 2 s of backoff.
			if n <= 5 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						conn.Close()
						return
					}
				}
				t.Errorf("ResponseWriter did not support Hijack")
				return
			}
			// 6th attempt reaches upstream but gets 503 — must still have HTTP retry budget.
			if n == 6 {
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
				return
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			got = string(b)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"msg_ok","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1}}`)
		}))
		defer gw.Close()

		s := &server{}
		publish(t, s, Config{
			Host:         "127.0.0.1",
			APIKey:       "test-key",
			Upstream:     gw.URL,
			Models:       []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
			RequestRetry: 3, // TransportRetry omitted -> DefaultTransportRetry (12)
		})
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(payload))
		r.Header.Set("X-Api-Key", "test-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		if calls.Load() != 7 {
			t.Fatalf("calls = %d, want 7 (5 transport drops + 1 HTTP 503 + 1 OK)", calls.Load())
		}
		wantSleeps := []time.Duration{
			250 * time.Millisecond,
			500 * time.Millisecond,
			1 * time.Second,
			2 * time.Second,
			4 * time.Second,
			250 * time.Millisecond, // HTTP 503 starts its own backoff ladder
		}
		if !slices.Equal(slept, wantSleeps) {
			t.Fatalf("slept = %v, want %v", slept, wantSleeps)
		}
		if got != payload {
			t.Fatalf("payload changed after retries:\ngot  %s\nwant %s", got, payload)
		}
	})

	t.Run("persistent proxy outage exhausts DefaultTransportRetry and names cause", func(t *testing.T) {
		var slept []time.Duration
		origSleep := forwardRetrySleep
		forwardRetrySleep = func(ctx context.Context, d time.Duration) bool {
			slept = append(slept, d)
			return ctx.Err() == nil
		}
		t.Cleanup(func() { forwardRetrySleep = origSleep })

		var connects atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxy.Close()

		s := &server{}
		publish(t, s, Config{
			Host:         "127.0.0.1",
			APIKey:       "test-key",
			Upstream:     "https://gateway.example.test:18443",
			ProxyURL:     proxy.URL,
			Models:       []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
			RequestRetry: 3, // TransportRetry omitted -> DefaultTransportRetry (12)
		})
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
		r.Header.Set("X-Api-Key", "test-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)

		if w.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		if connects.Load() != DefaultTransportRetry+1 {
			t.Fatalf("connects = %d, want %d", connects.Load(), DefaultTransportRetry+1)
		}
		if len(slept) != DefaultTransportRetry {
			t.Fatalf("sleeps = %d, want %d", len(slept), DefaultTransportRetry)
		}
		var total time.Duration
		for _, d := range slept {
			total += d
		}
		if total < 40*time.Second {
			t.Fatalf("total transport retry window = %v, want >= 40s to clear proxy holds and brief tunnel reconnects", total)
		}
	})

	t.Run("context cancel aborts transport backoff immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		origSleep := forwardRetrySleep
		forwardRetrySleep = func(c context.Context, d time.Duration) bool {
			cancel()
			return origSleep(c, d)
		}
		t.Cleanup(func() { forwardRetrySleep = origSleep })

		var connects atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxy.Close()

		s := &server{}
		publish(t, s, Config{
			Host:     "127.0.0.1",
			APIKey:   "test-key",
			Upstream: "https://gateway.example.test:18443",
			ProxyURL: proxy.URL,
			Models:   []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
		})
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)).WithContext(ctx)
		r.Header.Set("X-Api-Key", "test-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)

		if connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1 after context cancel", connects.Load())
		}
	})
}
