package acpbridge

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPromptAndBridgeEdges(t *testing.T) {
	t.Parallel()
	schema := resolveJSONSchema(messagesRequest{OutputConfig: &outputConfig{Format: &outputFormat{
		Type: "json_schema", Schema: json.RawMessage(`{ "type": "object", "required": ["ok"] }`)}}})
	anyRule := toolChoiceRule(&toolChoice{Type: "any", DisableParallelToolUse: true})
	if resolveJSONSchema(messagesRequest{}) != "" || schema != `{"type":"object","required":["ok"]}` ||
		!strings.HasPrefix(jsonSchemaInstruction(schema, true), "When producing your final") ||
		!strings.HasPrefix(jsonSchemaInstruction(schema, false), "Return ONLY raw JSON") ||
		toolChoiceRule(nil) != "" || !strings.Contains(toolChoiceRule(&toolChoice{Type: "tool", Name: "Bash"}), "Bash") ||
		!strings.Contains(anyRule, "at least one") || !strings.Contains(anyRule, "at most ONE") {
		t.Fatalf("schema/toolChoiceRule mismatch: %q | %q", schema, anyRule)
	}
	var media []mediaAttachment
	names := toolNamesByUseID([]message{{Role: "assistant", Content: "plain"}, {Role: "assistant", Content: []any{
		"skip", map[string]any{"type": "text", "text": "x"},
		map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read"},
		map[string]any{"type": "server_tool_use", "id": "tu_2", "name": "WebSearch"}}}})
	tr := flattenToolResult(map[string]any{"tool_use_id": "tu_1", "is_error": true, "content": "boom"}, &media, names)
	dText := flattenDocument(map[string]any{"title": "Spec", "source": map[string]any{"type": "text", "data": "hello doc"}}, &media, names)
	dURL := flattenDocument(map[string]any{"source": map[string]any{"type": "url", "url": "https://example.test/a.pdf"}}, &media, names)
	dNested := flattenDocument(map[string]any{"source": map[string]any{"type": "content", "content": "nested body"}}, &media, names)
	dOmit := flattenDocument(map[string]any{"source": map[string]any{"type": "unknown"}}, &media, names)
	parts := appendOtherContent(appendOtherContent(nil, map[string]any{"text": "hi"}, "custom", &media, names),
		map[string]any{"content": "body"}, "nested", &media, names)
	flat := flattenContent([]any{123, map[string]any{"type": "text", "text": "hello"},
		map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"cmd": "ls"}},
		map[string]any{"type": "image", "source": map[string]any{"url": "https://example.com/a.png"}},
		map[string]any{"type": "image", "source": map[string]any{}},
		map[string]any{"type": "document", "source": map[string]any{"type": "text", "data": "doc"}}}, &media, names)
	if names["tu_1"] != "Read" || names["tu_2"] != "WebSearch" ||
		!strings.Contains(tr, "Read") || !strings.Contains(tr, "tool_use_id=tu_1") ||
		!strings.Contains(tr, "is_error=true") || !strings.Contains(tr, "boom") ||
		!strings.Contains(dText, "title=Spec") || !strings.Contains(dText, "hello doc") ||
		!strings.Contains(dURL, "https://example.test/a.pdf") || dNested != "nested body" ||
		!strings.Contains(dOmit, "document omitted") ||
		len(appendOtherContent(parts, map[string]any{"k": "v"}, "raw", &media, names)) != 3 ||
		flattenContent(nil, nil, nil) != "" || flattenContent("raw", nil, nil) != "raw" ||
		!strings.Contains(flat, "[unknown content block omitted]") || !strings.Contains(flat, "hello") ||
		!strings.Contains(flat, "[tool call Bash") || !strings.Contains(flat, "[image url: https://example.com/a.png]") ||
		!strings.Contains(flat, "[image omitted: base64 source required]") {
		t.Fatalf("flatten/document/other mismatch: %q | %q", tr, flat)
	}
	r1, _ := resolveStopReason("max_tokens", 0, "")
	r2, _ := resolveStopReason("max_turn_requests", 1, "")
	r3, _ := resolveStopReason("max_turn_requests", 0, "")
	r4, _ := resolveStopReason("end_turn", 1, "")
	r5, s5 := resolveStopReason("end_turn", 0, "STOP")
	long := "You are an interactive agent " + strings.Repeat("x", 500)
	rec := httptest.NewRecorder()
	to := newTurnOutput(rec, true, "msg_1", "m", "", "", nil, nil, nil, false, false, false)
	to.sse.begin()
	to.sse.lastWrite = time.Now().Add(-ssePingInterval - time.Second)
	to.ping()
	var tb tailBuffer
	_, tbErr := tb.Write([]byte(strings.Repeat("a", acpStderrTailCap+64) + "END"))
	if inFlight, _ := (&Server{Backend: Backend{Name: "test"}}).Activity(); inFlight != 0 ||
		r1 != "max_tokens" || r2 != "tool_use" || r3 != "pause_turn" || r4 != "tool_use" || r5 != "stop_sequence" || s5 != "STOP" ||
		!isClaudeCodeHarnessBlock("intro\n# Harness\nbody") || !isClaudeCodeHarnessBlock(long+"\n# Environment\n") ||
		isClaudeCodeHarnessBlock(long) || isClaudeCodeHarnessBlock("ordinary prompt") ||
		!strings.Contains(rec.Body.String(), "event: ping") ||
		(&acpRPCError{Message: "fail", Data: json.RawMessage(`{"k": 1}`)}).Error() != `fail: {"k":1}` ||
		(&acpRPCError{Message: "plain"}).Error() != "plain" ||
		tbErr != nil || len(tb.String()) != acpStderrTailCap || !strings.HasSuffix(tb.String(), "END") {
		t.Fatal("stopReason/harness/activity/ping/rpc/tailBuffer mismatch")
	}
}
