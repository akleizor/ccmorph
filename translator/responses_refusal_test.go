package translator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func runResponsesTurn(t *testing.T, stream bool, upstream string) string {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %q, want /v1/responses", r.URL.Path)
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
		Models: []ModelRoute{{Name: "m-responses", Dialect: "responses"}},
	})
	body := fmt.Sprintf(`{"model":"m-responses","stream":%t,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, stream)
	return send(t, s, body)
}

func refusalStreamText(t *testing.T, body string) string {
	t.Helper()
	var text strings.Builder
	stops := 0
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		ev, err := decode(strings.NewReader(data))
		if err != nil {
			t.Fatalf("decode SSE data %q: %v", data, err)
		}
		switch ev["type"] {
		case "content_block_delta":
			if delta := obj(ev["delta"]); delta["type"] == "text_delta" {
				text.WriteString(str(delta["text"]))
			}
		case "error":
			t.Fatalf("unexpected SSE error event: %s", data)
		case "message_stop":
			stops++
		}
	}
	if stops != 1 {
		t.Fatalf("message_stop count = %d, want 1: %s", stops, body)
	}
	return text.String()
}

func refusalJSONText(t *testing.T, body string) string {
	t.Helper()
	msg, err := decode(strings.NewReader(body))
	if err != nil {
		t.Fatalf("decode response JSON %q: %v", body, err)
	}
	if msg["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v, want end_turn: %s", msg["stop_reason"], body)
	}
	var text strings.Builder
	for _, raw := range array(msg["content"]) {
		b := obj(raw)
		if b["type"] != "text" {
			t.Fatalf("unexpected content block %v: %s", b, body)
		}
		text.WriteString(str(b["text"]))
	}
	return text.String()
}

func TestResponsesRefusalTranslation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   bool
		upstream string
		want     string
	}{
		{
			name:   "stream refusal deltas without completed copy",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_delta_only"}}

data: {"type":"response.refusal.delta","output_index":0,"delta":"Only "}

data: {"type":"response.refusal.delta","output_index":0,"delta":"streamed."}

data: {"type":"response.completed","response":{"id":"resp_delta_only","output":[]}}

`,
			want: "Only streamed.",
		},
		{
			name:   "stream refusal delta deduped against output_item.done and completed",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_dedupe"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","content":[]}}

data: {"type":"response.refusal.delta","output_index":0,"delta":"I can't help with that."}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I can't help with that."}]}}

data: {"type":"response.completed","response":{"id":"resp_dedupe","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I can't help with that."}]}]}}

`,
			want: "I can't help with that.",
		},
		{
			name:   "stream multiple refusal deltas concatenate and dedupe",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_multi"}}

data: {"type":"response.refusal.delta","output_index":0,"delta":"Sorry, "}

data: {"type":"response.refusal.delta","output_index":0,"delta":"I cannot do that."}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Sorry, I cannot do that."}]}}

data: {"type":"response.completed","response":{"id":"resp_multi","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Sorry, I cannot do that."}]}]}}

`,
			want: "Sorry, I cannot do that.",
		},
		{
			name:   "stream refusal delta deduped against completed without output_item.done",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_completed_dedupe"}}

data: {"type":"response.refusal.delta","output_index":0,"delta":"Refused."}

data: {"type":"response.completed","response":{"id":"resp_completed_dedupe","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Refused."}]}]}}

`,
			want: "Refused.",
		},
		{
			name:   "stream output_item.done refusal part without deltas",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_done"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Not allowed."}]}}

data: {"type":"response.completed","response":{"id":"resp_done","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Not allowed."}]}]}}

`,
			want: "Not allowed.",
		},
		{
			name:   "stream completed refusal part without output_item.done",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_fallback"}}

data: {"type":"response.completed","response":{"id":"resp_fallback","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Blocked by policy."}]}]}}

`,
			want: "Blocked by policy.",
		},
		{
			name:   "stream mixed output_text and refusal parts preserve order",
			stream: true,
			upstream: `data: {"type":"response.completed","response":{"id":"resp_mixed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Prefix. "},{"type":"refusal","refusal":"Refusal suffix."}]}]}}

`,
			want: "Prefix. Refusal suffix.",
		},
		{
			name:   "stream refusal part with text field prefers refusal",
			stream: true,
			upstream: `data: {"type":"response.completed","response":{"id":"resp_both","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","text":"legacy","refusal":"authoritative refusal"}]}]}}

`,
			want: "authoritative refusal",
		},
		{
			name:   "stream output_text delta unchanged",
			stream: true,
			upstream: `data: {"type":"response.created","response":{"id":"resp_text"}}

data: {"type":"response.output_text.delta","output_index":0,"delta":"hello"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}}

data: {"type":"response.completed","response":{"id":"resp_text","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}

`,
			want: "hello",
		},
		{
			name:     "non-streaming refusal content part",
			upstream: `{"id":"resp_refusal","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot do that."}]}],"usage":{"input_tokens":4,"output_tokens":2}}`,
			want:     "I cannot do that.",
		},
		{
			name:     "non-streaming refusal part with text field prefers refusal",
			upstream: `{"id":"resp_refusal_both","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","text":"legacy","refusal":"authoritative refusal"}]}]}`,
			want:     "authoritative refusal",
		},
		{
			name:     "non-streaming empty text falls back to refusal",
			upstream: `{"id":"resp_empty_text","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"","refusal":"fallback refusal"}]}]}`,
			want:     "fallback refusal",
		},
		{
			name:     "non-streaming refusal part with empty refusal keeps text",
			upstream: `{"id":"resp_empty_refusal","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","text":"legacy","refusal":""}]}]}`,
			want:     "legacy",
		},
		{
			name:     "non-streaming mixed refusal and output_text parts preserve order",
			upstream: `{"id":"resp_mixed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"No. "},{"type":"output_text","text":"Done."}]}]}`,
			want:     "No. Done.",
		},
		{
			name:     "non-streaming empty refusal part ignored",
			upstream: `{"id":"resp_empty","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":""},{"type":"output_text","text":"ok"}]}]}`,
			want:     "ok",
		},
		{
			name:     "non-streaming output_text unchanged",
			upstream: `{"id":"resp_text","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello."}]}]}`,
			want:     "Hello.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := runResponsesTurn(t, tc.stream, tc.upstream)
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

	t.Run("reasoning summary does not use refusal fallback", func(t *testing.T) {
		body := runResponsesTurn(t, false, `{"id":"resp_reason","output":[{"type":"reasoning","id":"r","encrypted_content":"cipher","summary":[{"type":"summary_text","refusal":"not thinking"},{"type":"summary_text","text":"plan"}]}]}`)
		msg, err := decode(strings.NewReader(body))
		if err != nil {
			t.Fatalf("decode response JSON %q: %v", body, err)
		}
		var thinking strings.Builder
		for _, raw := range array(msg["content"]) {
			b := obj(raw)
			if b["type"] != "thinking" {
				t.Fatalf("unexpected content block %v: %s", b, body)
			}
			thinking.WriteString(str(b["thinking"]))
		}
		if got := thinking.String(); got != "plan" {
			t.Fatalf("thinking = %q, want %q (body: %s)", got, "plan", body)
		}
	})
}
