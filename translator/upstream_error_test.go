package translator

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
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
			s := &server{path: filepath.Join(t.TempDir(), "config.json")}
			publish(t, s, Config{
				Host:         "127.0.0.1",
				APIKey:       "test-key",
				Upstream:     "https://alice:" + upstreamSecret + "@gateway.example.test:18443",
				ProxyURL:     "http://bob:" + proxySecret + "@" + proxyAddr,
				Models:       []ModelRoute{{Name: "gemini-4-neon", Dialect: "anthropic"}},
				RequestRetry: 1,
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

	s := &server{path: filepath.Join(t.TempDir(), "config.json")}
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
