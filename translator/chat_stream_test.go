package translator

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatStreamDoneRequiresFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name, events, want string
		ok                 bool
	}{
		{
			name:   "empty done without chunks fails",
			events: "data: [DONE]",
		},
		{
			name:   "delta without finish_reason before done fails",
			events: "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: [DONE]",
		},
		{
			name:   "empty finish_reason before done fails",
			events: "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"\"}]}\n\ndata: [DONE]",
		},
		{
			name:   "reasoning delta without finish_reason before done fails",
			events: "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thought\"}}]}\n\ndata: [DONE]",
		},
		{
			name:   "finish_reason stop before done succeeds",
			events: "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"end_turn"`,
			ok:     true,
		},
		{
			name:   "finish_reason stop followed by usage-only chunk before done succeeds",
			events: "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\ndata: [DONE]",
			want:   `"stop_reason":"end_turn"`,
			ok:     true,
		},
		{
			name:   "finish_reason length before done succeeds",
			events: "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"max_tokens"`,
			ok:     true,
		},
		{
			name:   "finish_reason tool_calls before done succeeds",
			events: "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"a\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]",
			want:   `"stop_reason":"tool_use"`,
			ok:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			newTurn(dialectCodec("chat"), &sidecar{}, ModelRoute{Name: "m", Dialect: "chat"}, w, true).stream(strings.NewReader(tc.events))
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
