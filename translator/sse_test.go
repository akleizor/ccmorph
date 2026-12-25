package translator

import (
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestScanSSEBuffersMultiLineDataEvents(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    string
		want     []string
		wantStop bool
	}{
		{
			name:  "multi-line event flushes joined payload on blank line",
			input: "data: {\"choices\":\ndata: [{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n",
			want:  []string{"{\"choices\":\n[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}"},
		},
		{
			name:  "consecutive events separated by blank lines flush separately",
			input: "data: {\"a\":\ndata: 1}\n\ndata: {\"b\":\ndata: 2}\n\n",
			want:  []string{"{\"a\":\n1}", "{\"b\":\n2}"},
		},
		{
			name:  "multi-line event without trailing blank line flushes at EOF",
			input: "data: {\"a\":\ndata: 1}",
			want:  []string{"{\"a\":\n1}"},
		},
		{
			name:  "optional leading space after data colon",
			input: "data:{\"a\":\ndata:1}\n\n",
			want:  []string{"{\"a\":\n1}"},
		},
		{
			name:  "CRLF and non-data fields around single-line event",
			input: ": keepalive\r\nevent: message\r\nid: 7\r\ndata:  {\"a\":1}  \r\n\r\n",
			want:  []string{"{\"a\":1}"},
		},
		{
			name:  "non-data fields between data lines do not flush",
			input: "data: {\"a\":\nevent: noise\n: comment\nid: 1\ndata: 1}\n\n",
			want:  []string{"{\"a\":\n1}"},
		},
		{
			name:  "single-line event without trailing blank line flushes at EOF",
			input: "data: {\"a\":1}",
			want:  []string{"{\"a\":1}"},
		},
		{
			name:  "blank lines with no buffered data are ignored",
			input: "\n\ndata: {\"a\":1}\n\n\n",
			want:  []string{"{\"a\":1}"},
		},
		{
			name:  "whitespace-only line is not a blank event boundary",
			input: "data: {\"a\":\n \t \ndata: 1}\n\n",
			want:  []string{"{\"a\":\n1}"},
		},
		{
			name:  "empty data line inside event preserves joined blank line",
			input: "data: {\"a\":\ndata:\ndata: 1}\n\n",
			want:  []string{"{\"a\":\n\n1}"},
		},
		{
			name:  "empty data line at start preserves leading newline",
			input: "data:\ndata: {\"a\":1}\n\n",
			want:  []string{"\n{\"a\":1}"},
		},
		{
			name:  "empty data line at end preserves trailing newline",
			input: "data: {\"a\":1}\ndata:\n\n",
			want:  []string{"{\"a\":1}\n"},
		},
		{
			name:  "whitespace-only data value contributes an empty line",
			input: "data: {\"a\":\ndata:   \ndata: 1}\n\n",
			want:  []string{"{\"a\":\n\n1}"},
		},
		{
			name:  "single empty data event is ignored",
			input: "data:\n\n",
			want:  nil,
		},
		{
			name:     "[DONE] delivered and stops scan",
			input:    "data: {\"a\":1}\n\ndata: [DONE]\n\ndata: {\"after\":2}\n\n",
			want:     []string{"{\"a\":1}", "[DONE]"},
			wantStop: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			stopped := false
			err := scanSSE(strings.NewReader(tc.input), func(line []byte) bool {
				got = append(got, string(line))
				if string(line) == "[DONE]" {
					stopped = true
					return true
				}
				return false
			})
			if err != nil {
				t.Fatalf("scanSSE: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("payloads = %q, want %q", got, tc.want)
			}
			if stopped != tc.wantStop {
				t.Fatalf("stopped = %v, want %v", stopped, tc.wantStop)
			}
		})
	}
}

func TestStreamingCodecsMultiLineSSE(t *testing.T) {
	for _, tc := range []struct {
		name, dialect, wire, wantText string
	}{
		{
			name:     "chat multi-line data event",
			dialect:  "chat",
			wire:     "data: {\"choices\":[{\"delta\":{\"content\":\ndata: \"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			wantText: "hello",
		},
		{
			name:     "gemini multi-line data event",
			dialect:  "gemini",
			wire:     "data: {\"candidates\":[{\"content\":\ndata: {\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			wantText: "hello",
		},
		{
			name:     "responses multi-line data event",
			dialect:  "responses",
			wire:     "data: {\"type\":\"response.completed\",\"response\":\ndata: {\"id\":\"resp\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":\ndata: [{\"type\":\"output_text\",\"text\":\"hello\"}]}]}}\n\n",
			wantText: "hello",
		},
		{
			name:     "chat single-line event without trailing blank line",
			dialect:  "chat",
			wire:     `data: {"choices":[{"delta":{"content":"single"},"finish_reason":"stop"}]}`,
			wantText: "single",
		},
		{
			name:     "gemini single-line event without trailing blank line",
			dialect:  "gemini",
			wire:     `data: {"candidates":[{"content":{"parts":[{"text":"single"}]},"finishReason":"STOP"}]}`,
			wantText: "single",
		},
		{
			name:     "responses single-line event without trailing blank line",
			dialect:  "responses",
			wire:     `data: {"type":"response.completed","response":{"id":"resp","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"single"}]}]}}`,
			wantText: "single",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			newTurn(dialectCodec(tc.dialect), &sidecar{}, ModelRoute{Name: "m", Dialect: tc.dialect}, w, true).stream(strings.NewReader(tc.wire))
			got := w.Body.String()
			if strings.Contains(got, "event: error") {
				t.Fatalf("unexpected error event: %s", got)
			}
			if !strings.Contains(got, `"text":"`+tc.wantText+`"`) {
				t.Fatalf("missing text %q: %s", tc.wantText, got)
			}
			if strings.Count(got, "event: message_stop") != 1 {
				t.Fatalf("missing message_stop: %s", got)
			}
		})
	}
}
