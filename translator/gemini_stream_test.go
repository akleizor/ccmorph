package translator

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiStreamDoneRequiresFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name, events, want string
		ok                 bool
	}{
		{
			name:   "empty done without chunks fails",
			events: "data: [DONE]",
		},
		{
			name:   "text without finishReason before done fails",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\ndata: [DONE]",
		},
		{
			name:   "empty finishReason before done fails",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"\"}]}\n\ndata: [DONE]",
		},
		{
			name:   "empty candidates chunk before done fails",
			events: "data: {\"candidates\":[]}\n\ndata: [DONE]",
		},
		{
			name:   "finishReason STOP before done succeeds",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"answer\"}]}}]}\n\ndata: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"end_turn"`,
			ok:     true,
		},
		{
			name:   "finishReason STOP followed by usage chunk before done succeeds",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"answer\"}]}}]}\n\ndata: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\ndata: {\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2}}\n\ndata: [DONE]",
			want:   `"stop_reason":"end_turn"`,
			ok:     true,
		},
		{
			name:   "finishReason MAX_TOKENS before done succeeds",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"answer\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"max_tokens"`,
			ok:     true,
		},
		{
			name:   "finishReason STOP with functionCall before done succeeds",
			events: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"a\",\"args\":{}}}]},\"finishReason\":\"STOP\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"tool_use"`,
			ok:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			newTurn(geminiCodec{}, &sidecar{}, ModelRoute{Name: "m", Dialect: "gemini"}, w, true).stream(strings.NewReader(tc.events))
			got := w.Body.String()
			if tc.ok {
				if strings.Contains(got, "event: error") {
					t.Fatalf("unexpected error event: %s", got)
				}
				if strings.Count(got, "event: message_stop") != 1 {
					t.Fatalf("message_stop count = %d, want 1: %s", strings.Count(got, "event: message_stop"), got)
				}
				if !strings.Contains(got, tc.want) {
					t.Fatalf("missing %q: %s", tc.want, got)
				}
				return
			}
			if strings.Contains(got, "event: message_stop") {
				t.Fatalf("incomplete stream emitted message_stop: %s", got)
			}
			if strings.Count(got, "event: error") != 1 {
				t.Fatalf("error event count = %d, want 1: %s", strings.Count(got, "event: error"), got)
			}
			if !strings.Contains(got, `"message":"incomplete gateway response"`) {
				t.Fatalf("missing incomplete-response error: %s", got)
			}
		})
	}
}
