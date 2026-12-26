package translator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func runChatTurn(t *testing.T, stream bool, upstream string) string {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream path = %q, want /v1/chat/completions", r.URL.Path)
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("read request body: %v", err)
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		if _, err := io.WriteString(w, upstream); err != nil {
			t.Errorf("write upstream response: %v", err)
		}
	}))
	defer gw.Close()
	s := &server{path: filepath.Join(t.TempDir(), "config.json")}
	publish(t, s, Config{
		Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL,
		Models: []ModelRoute{{Name: "m-chat", Dialect: "chat"}},
	})
	body := fmt.Sprintf(`{"model":"m-chat","stream":%t,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, stream)
	return send(t, s, body)
}

func TestChatRefusalTranslation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   bool
		upstream string
		want     string
	}{
		{
			name:     "non-streaming message refusal with null content",
			upstream: `{"id":"chatcmpl_refusal","choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"I cannot do that."},"finish_reason":"stop"}],"usage":{}}`,
			want:     "I cannot do that.",
		},
		{
			name:     "non-streaming message refusal with absent content",
			upstream: `{"id":"chatcmpl_refusal_absent","choices":[{"index":0,"message":{"role":"assistant","refusal":"Blocked by policy."},"finish_reason":"stop"}],"usage":{}}`,
			want:     "Blocked by policy.",
		},
		{
			name:     "non-streaming message refusal with empty content",
			upstream: `{"id":"chatcmpl_refusal_empty","choices":[{"index":0,"message":{"role":"assistant","content":"","refusal":"Not allowed."},"finish_reason":"stop"}],"usage":{}}`,
			want:     "Not allowed.",
		},
		{
			name:     "non-streaming message refusal alongside content",
			upstream: `{"id":"chatcmpl_both","choices":[{"index":0,"message":{"role":"assistant","content":"Prefix. ","refusal":"Refusal suffix."},"finish_reason":"stop"}],"usage":{}}`,
			want:     "Prefix. Refusal suffix.",
		},
		{
			name:     "non-streaming message empty refusal keeps content",
			upstream: `{"id":"chatcmpl_empty_refusal","choices":[{"index":0,"message":{"role":"assistant","content":"ok","refusal":""},"finish_reason":"stop"}],"usage":{}}`,
			want:     "ok",
		},
		{
			name:     "non-streaming message normal content unchanged",
			upstream: `{"id":"chatcmpl_text","choices":[{"index":0,"message":{"role":"assistant","content":"Hello.","refusal":null},"finish_reason":"stop"}],"usage":{}}`,
			want:     "Hello.",
		},
		{
			name:   "streaming delta refusal with null content",
			stream: true,
			upstream: `data: {"id":"chatcmpl_stream","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot do that."},"finish_reason":null}]}

data: {"id":"chatcmpl_stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`,
			want: "I cannot do that.",
		},
		{
			name:   "streaming refusal split across multiple deltas",
			stream: true,
			upstream: `data: {"id":"chatcmpl_stream_multi","choices":[{"index":0,"delta":{"content":null,"refusal":"Sorry, "},"finish_reason":null}]}

data: {"id":"chatcmpl_stream_multi","choices":[{"index":0,"delta":{"content":null,"refusal":"I cannot do that."},"finish_reason":"stop"}]}

data: [DONE]

`,
			want: "Sorry, I cannot do that.",
		},
		{
			name:   "streaming refusal alongside content",
			stream: true,
			upstream: `data: {"id":"chatcmpl_stream_both","choices":[{"index":0,"delta":{"content":"Prefix. ","refusal":"Refusal suffix."},"finish_reason":"stop"}]}

data: [DONE]

`,
			want: "Prefix. Refusal suffix.",
		},
		{
			name:   "streaming refusal with empty content",
			stream: true,
			upstream: `data: {"id":"chatcmpl_stream_empty","choices":[{"index":0,"delta":{"content":"","refusal":"Not allowed."},"finish_reason":"stop"}]}

data: [DONE]

`,
			want: "Not allowed.",
		},
		{
			name:   "streaming normal content unchanged",
			stream: true,
			upstream: `data: {"id":"chatcmpl_stream_text","choices":[{"index":0,"delta":{"content":"Hello.","refusal":null},"finish_reason":"stop"}]}

data: [DONE]

`,
			want: "Hello.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := runChatTurn(t, tc.stream, tc.upstream)
			var got string
			if tc.stream {
				got = refusalStreamText(t, body)
			} else {
				got = refusalJSONText(t, body)
			}
			if got != tc.want {
				t.Fatalf("translated text = %q, want %q (body: %s)", got, tc.want, body)
			}
		})
	}
}
