package translator

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/netroute"
)

func publish(t *testing.T, s *server, cfg Config) {
	t.Helper()
	if err := (&Handler{s: s}).Update(cfg); err != nil {
		t.Fatal(err)
	}
}

func send(t *testing.T, s *server, body string) string {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test-key")
	r.Header.Set("X-Forwarded-For", "client")
	r.Header.Set("Anthropic-Beta", "feature")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func TestTranslatorShouldRetryAndBalanceHandling(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		hdr       string
		body      string
		wantCalls int32
		wantHdr   string
	}{
		{
			name:      "429 with x-should-retry false stops retries and forwards header",
			status:    429,
			hdr:       "false",
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"exhausted"}}`,
			wantCalls: 1,
			wantHdr:   "false",
		},
		{
			name:      "429 insufficient balance stops immediately with x-should-retry false",
			status:    429,
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"Insufficient balance: top up your account"}}`,
			wantCalls: 1,
			wantHdr:   "false",
		},
		{
			name:      "402 payment required stops immediately with x-should-retry false",
			status:    402,
			body:      `{"type":"error","error":{"type":"billing_error","message":"payment required"}}`,
			wantCalls: 1,
			wantHdr:   "false",
		},
		{
			name:      "transient 429 still retries and preserves full error body",
			status:    429,
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"too many requests, slow down"}}`,
			wantCalls: 3, // initial + RequestRetry(2)
			wantHdr:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if tc.hdr != "" {
					w.Header().Set("x-should-retry", tc.hdr)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer gw.Close()
			s := &server{}
			publish(t, s, Config{
				Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, RequestRetry: 2,
				Models: []ModelRoute{{Name: "m-anthropic", Dialect: "anthropic"}},
			})
			r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m-anthropic","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
			r.Header.Set("X-Api-Key", "test-key")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if attempts.Load() != tc.wantCalls {
				t.Fatalf("attempts = %d, want %d", attempts.Load(), tc.wantCalls)
			}
			if got := w.Header().Get("x-should-retry"); got != tc.wantHdr {
				t.Fatalf("x-should-retry = %q, want %q", got, tc.wantHdr)
			}
			if w.Body.String() != tc.body {
				t.Fatalf("body = %q, want %q", w.Body.String(), tc.body)
			}
		})
	}
}

func TestForwardRetryHonorsRetryAfterAndStopsOnLongLockout(t *testing.T) {
	var slept []time.Duration
	orig := forwardRetrySleep
	forwardRetrySleep = func(ctx context.Context, d time.Duration) bool {
		slept = append(slept, d)
		return ctx.Err() == nil
	}
	t.Cleanup(func() { forwardRetrySleep = orig })

	for _, tc := range []struct {
		name       string
		retryAfter string
		wantCalls  int32
		wantSleeps []time.Duration
	}{
		{
			name:       "short Retry-After spaces retries",
			retryAfter: "2",
			wantCalls:  3,
			wantSleeps: []time.Duration{2 * time.Second, 2 * time.Second},
		},
		{
			name:       "long Retry-After returns 429 immediately for caller failover",
			retryAfter: "60",
			wantCalls:  1,
			wantSleeps: nil,
		},
		{
			name:       "missing Retry-After uses exponential backoff",
			retryAfter: "",
			wantCalls:  3,
			wantSleeps: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slept = nil
			var attempts atomic.Int32
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
			}))
			defer gw.Close()
			s := &server{}
			publish(t, s, Config{
				Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, RequestRetry: 2,
				Models: []ModelRoute{{Name: "m-anthropic", Dialect: "anthropic"}},
			})
			r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m-anthropic","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
			r.Header.Set("X-Api-Key", "test-key")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", w.Code)
			}
			if attempts.Load() != tc.wantCalls {
				t.Fatalf("attempts = %d, want %d", attempts.Load(), tc.wantCalls)
			}
			if !slices.Equal(slept, tc.wantSleeps) {
				t.Fatalf("slept = %v, want %v", slept, tc.wantSleeps)
			}
			if tc.retryAfter != "" && w.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("Retry-After = %q, want %q", w.Header().Get("Retry-After"), tc.retryAfter)
			}
		})
	}

	t.Run("context cancel during retry backoff aborts without next attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		forwardRetrySleep = func(c context.Context, d time.Duration) bool {
			cancel()
			return orig(c, d)
		}
		var attempts atomic.Int32
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":"busy"}`)
		}))
		defer gw.Close()
		s := &server{}
		publish(t, s, Config{
			Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, RequestRetry: 3,
			Models: []ModelRoute{{Name: "m-anthropic", Dialect: "anthropic"}},
		})
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m-anthropic","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)).WithContext(ctx)
		r.Header.Set("X-Api-Key", "test-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})
}

func TestNativePassthroughPreservesRawBytesWhenUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		route     ModelRoute
		in        string
		wantCode  int
		wantRaw   string
		wantCheck func(t *testing.T, got string)
	}{
		{
			name:     "unchanged native payload forwarded byte-for-byte with original key order",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic", MaxTokens: 64},
			in:       `{ "z_order": 1, "model": "m-anthropic", "max_tokens": 32, "messages": [{"role":"user","content":"hi"}] }`,
			wantCode: 200,
			wantRaw:  `{ "z_order": 1, "model": "m-anthropic", "max_tokens": 32, "messages": [{"role":"user","content":"hi"}] }`,
		},
		{
			name:     "system word inside message text still forwards verbatim",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic"},
			in:       `{"z_order":2,"model":"m-anthropic","messages":[{"role":"user","content":"explain \"system\" prompt"}]}`,
			wantCode: 200,
			wantRaw:  `{"z_order":2,"model":"m-anthropic","messages":[{"role":"user","content":"explain \"system\" prompt"}]}`,
		},
		{
			name:     "mid-conversation system role still rewrites to user",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic"},
			in:       `{"model":"m-anthropic","messages":[{"role":"system","content":"note"},{"role":"user","content":"hi"}]}`,
			wantCode: 200,
			wantCheck: func(t *testing.T, got string) {
				in, err := decode(strings.NewReader(got))
				if err != nil {
					t.Fatalf("decode forwarded: %v", err)
				}
				if obj(array(in["messages"])[0])["role"] != "user" {
					t.Fatalf("forwarded role = %v, want user", obj(array(in["messages"])[0])["role"])
				}
			},
		},
		{
			name:     "escaped system role still rewrites to user",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic"},
			in:       `{"model":"m-anthropic","messages":[{"role":"\u0073ystem","content":"note"}]}`,
			wantCode: 200,
			wantCheck: func(t *testing.T, got string) {
				in, err := decode(strings.NewReader(got))
				if err != nil {
					t.Fatalf("decode forwarded: %v", err)
				}
				if obj(array(in["messages"])[0])["role"] != "user" {
					t.Fatalf("forwarded role = %v, want user", obj(array(in["messages"])[0])["role"])
				}
			},
		},
		{
			name:     "max_tokens above route cap still rewrites",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic", MaxTokens: 16},
			in:       `{"model":"m-anthropic","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			wantCode: 200,
			wantCheck: func(t *testing.T, got string) {
				in, err := decode(strings.NewReader(got))
				if err != nil || num(in["max_tokens"]) != 16 {
					t.Fatalf("forwarded max_tokens = %v (err %v), want 16", in["max_tokens"], err)
				}
			},
		},
		{
			name:     "trailing JSON token still rejected with 400",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic"},
			in:       `{"model":"m-anthropic"}{}`,
			wantCode: 400,
		},
		{
			name:     "null body still rejected with 400",
			route:    ModelRoute{Name: "m-anthropic", Dialect: "anthropic"},
			in:       `null`,
			wantCode: 400,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody string
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"content":[{"type":"text","text":"ok"}]}`)
			}))
			defer gw.Close()
			s := &server{}
			publish(t, s, Config{
				Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, RequestRetry: 1,
				Models: []ModelRoute{tc.route},
			})
			r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(tc.in))
			r.Header.Set("X-Api-Key", "test-key")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.wantCode, w.Body.String())
			}
			if tc.wantRaw != "" && gotBody != tc.wantRaw {
				t.Fatalf("forwarded = %q, want verbatim %q", gotBody, tc.wantRaw)
			}
			if tc.wantCheck != nil {
				tc.wantCheck(t, gotBody)
			}
		})
	}
}

func TestNativeReloadAuthAndRetry(t *testing.T) {
	var attempts atomic.Int32
	const reply = `{"content":[{"type":"text","text":"ok"}]}`
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Anthropic-Beta") != "feature" || r.UserAgent() != "test-agent" || r.Header.Get("X-Api-Key") != "test-key" {
			t.Errorf("unexpected request %s %v", r.URL, r.Header)
		}
		in, err := decode(r.Body)
		if err != nil || num(in["max_tokens"]) != 32 || in["system"] != "preserve" || obj(in["thinking"])["type"] != "disabled" || obj(array(in["messages"])[0])["role"] != "user" {
			t.Errorf("bad native payload: %v %v", in, err)
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(408)
		case 2:
			w.WriteHeader(429)
		case 3:
			w.WriteHeader(503)
		default:
			io.WriteString(w, reply)
		}
	}))
	defer gw.Close()
	s := &server{}
	cfg := Config{Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, UserAgent: "test-agent", Models: []ModelRoute{{Name: "m-chat", Dialect: "chat"}}}
	publish(t, s, cfg)
	r := httptest.NewRequest("GET", "/v1/models", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 401 || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("missing key: %v", w)
	}
	r.Header.Set("X-Api-Key", cfg.APIKey)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"m-chat"`) {
		t.Fatalf("listing: %v", w)
	}
	cfg.Models = append(cfg.Models, ModelRoute{Name: "m-anthropic", Dialect: "anthropic", Nothink: true, MaxTokens: 32})
	publish(t, s, cfg)
	if got := send(t, s, `{"model":"m-anthropic","system":"preserve","messages":[{"role":"system","content":"mid"}],"max_tokens":100}`); got != reply || attempts.Load() != 4 {
		t.Fatalf("reply %q after %d requests", got, attempts.Load())
	}
}

func TestTranslatorForwardsConfiguredAffinityHeader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect string
		reply   string
	}{
		{
			name:    "anthropic passthrough",
			dialect: "anthropic",
			reply:   `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		},
		{
			name:    "chat translated",
			dialect: "chat",
			reply:   `{"id":"chatcmpl_1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotAffinity, gotXFF string
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAffinity = r.Header.Get("X-Session-ID")
				gotXFF = r.Header.Get("X-Forwarded-For")
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.reply)
			}))
			defer gw.Close()
			s := &server{}
			cfg := Config{
				Host:           "127.0.0.1",
				APIKey:         "test-key",
				Upstream:       gw.URL,
				OpenAIBase:     gw.URL + "/v1",
				AffinityHeader: "X-Session-ID",
				Models:         []ModelRoute{{Name: "m-1", Dialect: tc.dialect}},
			}
			publish(t, s, cfg)
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("X-Api-Key", cfg.APIKey)
			req.Header.Set("X-Session-ID", "sess-abc-123")
			req.Header.Set("X-Forwarded-For", "1.2.3.4")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if gotAffinity != "sess-abc-123" {
				t.Fatalf("upstream X-Session-ID = %q, want sess-abc-123", gotAffinity)
			}
			if gotXFF != "" {
				t.Fatalf("upstream X-Forwarded-For = %q, want empty", gotXFF)
			}
		})
	}
}

func TestTranslatorAnthropicCountTokensPassthrough(t *testing.T) {
	var gotPath, gotBody, gotKey, gotBeta string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotKey = r.Header.Get("X-Api-Key")
		gotBeta = r.Header.Get("Anthropic-Beta")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"input_tokens":42}`)
	}))
	defer gw.Close()

	s := &server{}
	cfg := Config{
		Host:       "127.0.0.1",
		APIKey:     "test-key",
		Upstream:   gw.URL,
		OpenAIBase: gw.URL + "/v1",
		Models: []ModelRoute{
			{Name: "m-anthropic", Dialect: "anthropic"},
			{Name: "m-chat", Dialect: "chat"},
		},
	}
	publish(t, s, cfg)

	// Anthropic-dialect route forwards POST /v1/messages/count_tokens verbatim.
	payload := `{"model":"m-anthropic","messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(payload))
	req.Header.Set("X-Api-Key", cfg.APIKey)
	req.Header.Set("Anthropic-Beta", "token-counting-2024-11-01")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 200 || w.Body.String() != `{"input_tokens":42}` {
		t.Fatalf("anthropic count_tokens: status=%d body=%q", w.Code, w.Body.String())
	}
	if gotPath != "/v1/messages/count_tokens" || gotBody != payload || gotKey != "test-key" || gotBeta != "token-counting-2024-11-01" {
		t.Fatalf("upstream request mismatch: path=%q body=%q key=%q beta=%q", gotPath, gotBody, gotKey, gotBeta)
	}

	// Non-anthropic dialect still returns 404 unknown endpoint.
	req2 := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(`{"model":"m-chat","messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("X-Api-Key", cfg.APIKey)
	w2 := httptest.NewRecorder()
	s.ServeHTTP(w2, req2)
	if w2.Code != 404 || !strings.Contains(w2.Body.String(), "unknown endpoint") {
		t.Fatalf("chat count_tokens: status=%d body=%q, want 404 unknown endpoint", w2.Code, w2.Body.String())
	}

	// Unknown model returns 404 unknown model.
	req3 := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(`{"model":"m-missing","messages":[{"role":"user","content":"hi"}]}`))
	req3.Header.Set("X-Api-Key", cfg.APIKey)
	w3 := httptest.NewRecorder()
	s.ServeHTTP(w3, req3)
	if w3.Code != 404 || !strings.Contains(w3.Body.String(), "unknown model") {
		t.Fatalf("unknown model count_tokens: status=%d body=%q, want 404 unknown model", w3.Code, w3.Body.String())
	}
}

func TestToolReplay(t *testing.T) {
	const first = `{"id":"call_a","index":0,"function":{"name":"a","arguments":"{}"},"extra_content":{"google":{"thought_signature":"real"}}}`
	const second = `{"id":"call_b","index":0,"function":{"name":"b","arguments":"{}"}}`
	const details = `[{"type":"tool","signature":"turn-secret"}]`
	const usage = `{"prompt_tokens":17,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens":4}`
	const reason = `{"type":"reasoning","id":"r","encrypted_content":"cipher","summary":[{"type":"summary_text","text":"plan"}]}`
	const fn = `{"type":"function_call","name":"a","call_id":"call_a","arguments":"{}"}`
	const result = `{"output":[` + reason + `,` + fn + `],"usage":{"input_tokens":17,"input_tokens_details":{"cached_tokens":5},"output_tokens":4}}`
	for _, tc := range []struct {
		name, model, dialect, reply, path string
		stream                            bool
		want, omit                        []string
	}{
		{"chat parallel", "vendor/Gemini-2.5-pro", "chat", `data: {"choices":[{"delta":{"tool_calls":[` + first + `]}}]}

data: {"choices":[{"delta":{"tool_calls":[` + second + `]}}]}

data: {"choices":[{"delta":{"content":"tail"},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":` + usage + `}

data: [DONE]

`, "/v1/chat/completions", true, []string{`"thought_signature":"real"`, `"thought_signature":"skip_thought_signature_validator"`, `"reasoning_effort":"high"`, `"stream_options":{"include_usage":true}`}, []string{"reasoning_details"}},
		{"chat details", "gemini-2.5-pro", "chat-noreason", `{"choices":[{"message":{"tool_calls":[` + first + `,` + second + `],"reasoning_details":` + details + `},"finish_reason":"tool_calls"}],"usage":` + usage + `}`, "/v1/chat/completions", false, []string{`"thought_signature":"real"`, `"signature":"turn-secret"`}, []string{"skip_thought_signature_validator", "reasoning_effort"}},
		{"responses", "m-responses", "responses", result, "/v1/responses", false, []string{`"encrypted_content":"cipher"`, `"max_output_tokens":16`, `"summary":"auto"`, `"store":false`}, []string{"image_generation", "skip_thought_signature_validator"}},
		{"responses stream", "m-responses", "responses", `data: {"type":"response.created","response":{"id":"resp"}}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"plan"}

data: {"type":"response.output_item.done","output_index":0,"item":` + reason + `}

data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","name":"a","call_id":"call_a"}}

data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}

data: {"type":"response.output_item.done","output_index":1,"item":` + fn + `}

data: {"type":"response.completed","response":` + result + `}

`, "/v1/responses", true, []string{`"encrypted_content":"cipher"`, `"type":"function_call_output"`, `"type":"input_image"`}, []string{"image_generation", "skip_thought_signature_validator"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan string, 2)
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Forwarded-For") != "" {
					t.Errorf("bad request %s %v", r.URL, r.Header)
				}
				body, _ := io.ReadAll(r.Body)
				requests <- string(body)
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				io.WriteString(w, tc.reply)
			}))
			defer gw.Close()
			s := &server{}
			cfg := Config{Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, Models: []ModelRoute{{Name: tc.model, Dialect: tc.dialect, MaxTokens: 16}}}
			publish(t, s, cfg)
			prefix := fmt.Sprintf(`{"model":%q,"system":[{"type":"text","text":"rules"}],"stream":%t,"max_tokens":20,"output_config":{"effort":"high"},"tools":[{"name":"a","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"},"messages":`, tc.model, tc.stream)
			out := send(t, s, prefix+`[{"role":"user","content":"hi"}]}`)
			<-requests
			for _, v := range []string{`"input_tokens":12`, `"output_tokens":4`, `"cache_read_input_tokens":5`, `"stop_reason":"tool_use"`, `"id":"call_a"`} {
				if strings.Count(out, v) != 1 {
					t.Fatalf("want one %s: %s", v, out)
				}
			}
			if strings.Contains(out, "signature") || strings.Contains(out, "cipher") || strings.Contains(out, "secret") {
				t.Fatalf("metadata leaked: %s", out)
			}
			if tc.dialect == "responses" {
				if strings.Count(out, "plan") != 1 {
					t.Fatalf("bad summary %s", out)
				}
			} else if !strings.Contains(out, "call_b") || strings.Contains(out, "thinking") || tc.stream && !strings.Contains(out, "tail") {
				t.Fatalf("bad parallel calls %s", out)
			}
			publish(t, s, cfg)
			send(t, s, prefix+`[{"role":"assistant","content":[{"type":"thinking","thinking":"foreign"},{"type":"tool_use","name":"a","id":"call_a","input":{}},{"type":"tool_use","name":"b","id":"call_b","input":{}}]},{"role":"user","content":[{"type":"text","text":"later"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}},{"type":"tool_result","tool_use_id":"call_a","content":"ok"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_b","content":"done"}]}]}`)
			replay := <-requests
			for _, v := range append(tc.want, "data:image/png;base64,YQ==", "required", "rules") {
				if !strings.Contains(replay, v) {
					t.Fatalf("missing %s: %s", v, replay)
				}
			}
			for _, v := range append(tc.omit, "foreign") {
				if strings.Contains(replay, v) {
					t.Fatalf("unexpected %s: %s", v, replay)
				}
			}
			if strings.Index(replay, "done") > strings.Index(replay, "later") {
				t.Fatalf("tool outputs not contiguous: %s", replay)
			}
		})
	}
}

func TestStreamTerminalEvents(t *testing.T) {
	for _, tc := range []struct{ name, dialect, events, want string }{
		{"chat length", "chat", `data: {"choices":[{"delta":{"reasoning_content":"plan","content":"answer"},"finish_reason":"length"}]}

data: [DONE]`, `"stop_reason":"max_tokens"`},
		{"responses length", "responses", `data: {"type":"response.output_text.delta","delta":"answer","output_index":0}

data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`, `"stop_reason":"max_tokens"`},
		{"responses failure", "responses", `data: {"type":"response.failed","response":{"error":{"message":"busy"}}}`, `"message":"busy"`},
		{"responses empty reasoning done does not close prior block", "responses", `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"a","call_id":"call_a"}}

data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"k\":"}

data: {"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"r1","encrypted_content":"c","summary":[]}}

data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"1}"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"a","call_id":"call_a","arguments":"{\"k\":1}"}}

data: {"type":"response.completed","response":{"output":[{"type":"function_call","name":"a","call_id":"call_a","arguments":"{\"k\":1}"}]}}`, `"partial_json":"1}"`},
		{"chat lost stream", "chat", `data: {"choices":[{"delta":{"content":"answer"}}]}`, `"message":"incomplete gateway response"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			newTurn(dialectCodec(tc.dialect), &sidecar{}, ModelRoute{Name: "m", Dialect: tc.dialect}, w, true).stream(strings.NewReader(tc.events))
			got := w.Body.String()
			if !strings.Contains(got, tc.want) || strings.Count(got, "event: message_stop")+strings.Count(got, "event: error") != 1 {
				t.Fatalf("unexpected terminal event: %s", got)
			}
			if strings.Contains(tc.events, "plan") && !strings.Contains(got, `"thinking":"plan"`) {
				t.Fatalf("lost reasoning: %s", got)
			}
			if strings.Contains(tc.name, "empty reasoning") && strings.Count(got, "event: content_block_stop") != 1 {
				t.Fatalf("premature block close: %s", got)
			}
		})
	}
}

func TestThinkingDisabledOmitsEffortOnOpenAIDialects(t *testing.T) {
	sc := &sidecar{}
	in := object{"model": "m", "thinking": object{"type": "disabled"}, "output_config": object{"effort": "high"}, "messages": []any{object{"role": "user", "content": "hi"}}}
	respOut, err := translateRequestErr(dialectCodec("responses"), sc, ModelRoute{Name: "m", Dialect: "responses"}, in)
	if err != nil {
		t.Fatalf("responses translateRequestErr: %v", err)
	}
	if _, has := respOut["reasoning"]; has {
		t.Fatalf("responses must omit reasoning when thinking is disabled: %v", respOut)
	}
	chatOut, err := translateRequestErr(dialectCodec("chat"), sc, ModelRoute{Name: "m", Dialect: "chat"}, in)
	if err != nil {
		t.Fatalf("chat translateRequestErr: %v", err)
	}
	if _, has := chatOut["reasoning_effort"]; has {
		t.Fatalf("chat must omit reasoning_effort when thinking is disabled: %v", chatOut)
	}
}

func TestEffortMaxPassedVerbatimOnOpenAIDialects(t *testing.T) {
	sc := &sidecar{}
	in := object{"model": "m", "output_config": object{"effort": "max"}, "messages": []any{object{"role": "user", "content": "hi"}}}
	respOut, err := translateRequestErr(dialectCodec("responses"), sc, ModelRoute{Name: "m", Dialect: "responses"}, in)
	if err != nil {
		t.Fatalf("responses translateRequestErr: %v", err)
	}
	if got := str(obj(respOut["reasoning"])["effort"]); got != "max" {
		t.Fatalf("responses reasoning.effort = %q, want max", got)
	}
	chatOut, err := translateRequestErr(dialectCodec("chat"), sc, ModelRoute{Name: "m", Dialect: "chat"}, in)
	if err != nil {
		t.Fatalf("chat translateRequestErr: %v", err)
	}
	if got := str(chatOut["reasoning_effort"]); got != "max" {
		t.Fatalf("chat reasoning_effort = %q, want max", got)
	}
}

func TestTranslatorShutdownBoundsHungHandler(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer ts.Close()
	defer close(release)
	client := ts.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	shutdown := make(chan error, 1)
	go func() { shutdown <- netroute.Shutdown(ts.Config, 50*time.Millisecond) }()
	deadline := time.NewTimer(250 * time.Millisecond)
	defer deadline.Stop()
	select {
	case err := <-shutdown:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown error = %v, want deadline exceeded", err)
		}
	case <-deadline.C:
		t.Fatal("shutdown blocked on the hung handler")
	}
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(resp.Body); read <- err }()
	select {
	case err := <-read:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("active connection read error = %v, want unexpected EOF", err)
		}
	case <-deadline.C:
		t.Fatal("shutdown returned without force-closing the active connection")
	}
}

type blackHoleConn struct {
	net.Conn
	drop   *atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func (c *blackHoleConn) Read(p []byte) (int, error) {
	if c.drop.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *blackHoleConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *blackHoleConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestSnapshotClientHTTP2BlackHoleRecovers(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	client := snapshotClient(nil, "")
	defer client.CloseIdleConnections()
	tr := client.Transport.(*http.Transport)
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("snapshotClient missing HTTP/2 health pings: %+v", tr.HTTP2)
	}
	tr.Proxy = nil
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 100 * time.Millisecond, PingTimeout: 100 * time.Millisecond}
	tr.TLSClientConfig = &tls.Config{
		RootCAs:    upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		ServerName: "127.0.0.1",
	}
	var dials atomic.Int32
	var drop atomic.Bool
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, upstream.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		if dials.Add(1) == 1 {
			return &blackHoleConn{Conn: conn, drop: &drop, closed: make(chan struct{})}, nil
		}
		return conn, nil
	}
	client.Timeout = 600 * time.Millisecond

	resp, err := client.Get("https://upstream.test/")
	if err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	proto, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(proto) != "HTTP/2.0" {
		t.Fatalf("warmup proto = %q, want HTTP/2.0", proto)
	}
	drop.Store(true)
	for i := 0; i < 4; i++ {
		r, err := client.Get("https://upstream.test/")
		if err != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode == http.StatusOK && dials.Load() >= 2 {
			return
		}
	}
	t.Fatalf("snapshotClient did not recover from black-holed HTTP/2 connection (dials=%d)", dials.Load())
}

func TestTranslatorUpstreamTrustsNodeExtraCA(t *testing.T) {
	const reply = `{"id":"custom-ca-reply","content":[],"usage":{"input_tokens":0,"output_tokens":0}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("CURL_CA_BUNDLE", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", ca)

	h, err := NewHandler(Config{
		APIKey: "test-key", Upstream: upstream.URL, TransportRetry: 1,
		Models: []ModelRoute{{Name: "test-model", Dialect: "anthropic"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	got := send(t, h.s, `{"model":"test-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if got != reply {
		t.Errorf("response = %q, want upstream reply %q", got, reply)
	}
}
