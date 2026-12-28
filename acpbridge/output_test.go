package acpbridge

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTurnOutputBatchAndStreamParity(t *testing.T) {
	t.Parallel()
	tag := "ccmorph_tool_call_abcd1234"
	open, closeT := "<"+tag+">", "</"+tag+">"
	allowed := map[string]bool{"Read": true, "Write": true}
	raw := "Checking files.\n" +
		open + `{"name":"Read","input":{"path":"a.go"}}` + closeT +
		"\n   \n" +
		open + `{"name":"Write","input":{"path":"b.go"}}` + closeT +
		"\n   \n"

	res := Result{
		StopReason: "end_turn",
		Thought:    "plan first",
		Response:   raw,
	}
	res.Usage.InputTokens = 10
	res.Usage.OutputTokens = 20

	// 1. Batch with disableParallel=true drops second tool call & post-tool whitespace.
	batch := newTurnOutput(nil, false, "msg_1", "claude-sonnet-5-5", tag, "test-thought", nil, allowed, nil, true, true, false)
	bStop, bSeq := batch.finishBlocks(res)
	_, bRec := batch.digest()
	if bStop != "tool_use" || bSeq != nil || bRec {
		t.Fatalf("batch stop=(%q,%v) recordable=%v", bStop, bSeq, bRec)
	}
	if len(batch.blocks) != 3 { // thinking + text + 1 tool_use
		t.Fatalf("batch blocks = %+v", batch.blocks)
	}

	// 2. Streaming byte-by-byte produces identical stop reason, block count, and digest.
	rec := httptest.NewRecorder()
	stream := newTurnOutput(rec, true, "msg_1", "claude-sonnet-5-5", tag, "test-thought", nil, allowed, nil, true, true, false)
	stream.thought("plan ")
	stream.thought("first")
	for i := 0; i < len(raw); i++ {
		stream.delta(raw[i : i+1])
	}
	sStop, sSeq := stream.finishBlocks(res)
	stream.finishStream(res, sStop, sSeq)
	_, sRec := stream.digest()
	if sStop != bStop || sSeq != bSeq || sRec != bRec || len(stream.blocks) != len(batch.blocks) {
		t.Fatalf("stream mismatch: stop=(%q,%v) rec=%v blocks=%d", sStop, sSeq, sRec, len(stream.blocks))
	}
	if stream.blocks[0]["thinking"] != batch.blocks[0]["thinking"] ||
		stream.blocks[1]["text"] != batch.blocks[1]["text"] ||
		stream.blocks[2]["name"] != batch.blocks[2]["name"] ||
		string(stream.blocks[2]["input"].(json.RawMessage)) != string(batch.blocks[2]["input"].(json.RawMessage)) {
		t.Fatalf("stream vs batch content mismatch:\nstream=%+v\nbatch=%+v", stream.blocks, batch.blocks)
	}
	sse := rec.Body.String()
	var sseText strings.Builder
	for _, line := range strings.Split(sse, "\n") {
		if raw, ok := strings.CutPrefix(line, "data: "); ok {
			var ev struct {
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			}
			if json.Unmarshal([]byte(raw), &ev) == nil && ev.Delta.Type == "text_delta" {
				sseText.WriteString(ev.Delta.Text)
			}
		}
	}
	if sseText.String() != "Checking files.\n" {
		t.Fatalf("reconstructed SSE text = %q, want %q", sseText.String(), "Checking files.\n")
	}
	for _, want := range []string{"thinking_delta", "signature_delta", "input_json_delta", `{\"path\":\"a.go\"}`, `"stop_reason":"tool_use"`, "event: message_stop"} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE missing %q:\n%s", want, sse)
		}
	}
}

func TestTurnOutputStripsJSONFenceStreamAndBatch(t *testing.T) {
	t.Parallel()
	fenced := "```json\n{\"ok\":true}\n```"
	res := Result{StopReason: "end_turn", Response: fenced}

	// Batch
	b := newTurnOutput(nil, false, "msg_b", "m", "", "", nil, nil, nil, false, false, true)
	bStop, bSeq := b.finishBlocks(res)
	msg := b.message(res, bStop, bSeq)
	bJSON, _ := json.Marshal(msg["content"])
	if !strings.Contains(string(bJSON), `"{\"ok\":true}"`) {
		t.Fatalf("batch did not strip json fence: %s", bJSON)
	}

	// Stream
	rec := httptest.NewRecorder()
	s := newTurnOutput(rec, true, "msg_s", "m", "", "", nil, nil, nil, false, false, true)
	for _, chunk := range []string{"```", "json\n", "{\"ok\":", "true}\n```"} {
		s.delta(chunk)
	}
	sStop, sSeq := s.finishBlocks(res)
	s.finishStream(res, sStop, sSeq)
	if strings.Contains(rec.Body.String(), "```") || !strings.Contains(rec.Body.String(), `{\"ok\":true}`) {
		t.Fatalf("stream did not strip json fence:\n%s", rec.Body.String())
	}
}

func TestTurnOutputFailPreAndMidStream(t *testing.T) {
	t.Parallel()
	// Pre-stream error writes HTTP JSON error with Retry-After on 429.
	rec := httptest.NewRecorder()
	o := newTurnOutput(rec, true, "msg_e1", "m", "", "", nil, nil, nil, false, false, false)
	o.fail(rec, errors.New("RESOURCE_EXHAUSTED: quota exceeded"))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("pre-stream 429: code=%d headers=%v", rec.Code, rec.Header())
	}

	// Mid-stream error writes SSE error event after 200 already sent.
	rec2 := httptest.NewRecorder()
	o2 := newTurnOutput(rec2, true, "msg_e2", "m", "", "", nil, nil, nil, false, false, false)
	o2.delta("partial")
	o2.fail(rec2, errors.New("boom"))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "event: error") {
		t.Fatalf("mid-stream fail: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
}
