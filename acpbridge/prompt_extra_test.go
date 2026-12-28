package acpbridge

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPromptHelpersAndToolChoiceRules(t *testing.T) {
	t.Parallel()

	// resolveJSONSchema & jsonSchemaInstruction
	if got := resolveJSONSchema(messagesRequest{}); got != "" {
		t.Fatalf("empty request schema = %q, want empty", got)
	}
	schemaReq := messagesRequest{
		OutputConfig: &outputConfig{
			Format: &outputFormat{
				Type:   "json_schema",
				Schema: json.RawMessage(`{ "type": "object", "required": ["ok"] }`),
			},
		},
	}
	compact := resolveJSONSchema(schemaReq)
	if compact != `{"type":"object","required":["ok"]}` {
		t.Fatalf("resolveJSONSchema = %q", compact)
	}
	if !strings.HasPrefix(jsonSchemaInstruction(compact, true), "When producing your final") {
		t.Error("withTools=true instruction mismatch")
	}
	if !strings.HasPrefix(jsonSchemaInstruction(compact, false), "Return ONLY raw JSON") {
		t.Error("withTools=false instruction mismatch")
	}

	// toolChoiceRule
	if got := toolChoiceRule(nil); got != "" {
		t.Fatalf("nil choice = %q", got)
	}
	if got := toolChoiceRule(&toolChoice{Type: "any", DisableParallelToolUse: true}); !strings.Contains(got, "at least one") || !strings.Contains(got, "at most ONE") {
		t.Fatalf("any+disableParallel = %q", got)
	}
	if got := toolChoiceRule(&toolChoice{Type: "tool", Name: "Bash"}); !strings.Contains(got, "Bash") {
		t.Fatalf("named tool = %q", got)
	}

	// flattenToolResult, flattenDocument, appendOtherContent
	var media []mediaAttachment
	names := map[string]string{"tu_1": "Read"}
	tr := flattenToolResult(map[string]any{
		"tool_use_id": "tu_1",
		"is_error":    true,
		"content":     "boom",
	}, &media, names)
	if !strings.Contains(tr, "Read") || !strings.Contains(tr, "tool_use_id=tu_1") || !strings.Contains(tr, "is_error=true") || !strings.Contains(tr, "boom") {
		t.Fatalf("flattenToolResult = %q", tr)
	}

	docText := flattenDocument(map[string]any{
		"title":  "Spec",
		"source": map[string]any{"type": "text", "data": "hello doc"},
	}, &media, names)
	if !strings.Contains(docText, "title=Spec") || !strings.Contains(docText, "hello doc") {
		t.Fatalf("flattenDocument text = %q", docText)
	}
	docURL := flattenDocument(map[string]any{
		"source": map[string]any{"type": "url", "url": "https://example.test/a.pdf"},
	}, &media, names)
	if !strings.Contains(docURL, "https://example.test/a.pdf") {
		t.Fatalf("flattenDocument url = %q", docURL)
	}
	docNested := flattenDocument(map[string]any{
		"source": map[string]any{"type": "content", "content": "nested body"},
	}, &media, names)
	if docNested != "nested body" {
		t.Fatalf("flattenDocument content = %q", docNested)
	}
	docOmitted := flattenDocument(map[string]any{
		"source": map[string]any{"type": "unknown"},
	}, &media, names)
	if !strings.Contains(docOmitted, "document omitted") {
		t.Fatalf("flattenDocument omitted = %q", docOmitted)
	}

	parts := appendOtherContent(nil, map[string]any{"text": "hi"}, "custom", &media, names)
	parts = appendOtherContent(parts, map[string]any{"content": "body"}, "nested", &media, names)
	parts = appendOtherContent(parts, map[string]any{"k": "v"}, "raw", &media, names)
	if len(parts) != 3 {
		t.Fatalf("appendOtherContent parts = %v", parts)
	}
}

func TestBackendDefaultsAndServerActivity(t *testing.T) {
	t.Parallel()
	var b Backend
	if b.name() != "acp" || b.displayName() != "CLI" || b.thoughtSignature() != "acp-thought" {
		t.Fatalf("unexpected defaults: %q %q %q", b.name(), b.displayName(), b.thoughtSignature())
	}
	if b.binaryFlag() != "bin" || b.defaultBinary() != "acp" {
		t.Fatalf("unexpected binary defaults: %q %q", b.binaryFlag(), b.defaultBinary())
	}
	if b.canSysAppend(nil) || !b.isEffort("high") || b.isEffort("bogus") {
		t.Fatal("default canSysAppend/isEffort mismatch")
	}
	m := NewModel("m-1", "Model 1")
	if m.ID != "m-1" || m.Object != "model" || len(m.SupportedEndpoints) == 0 {
		t.Fatalf("NewModel = %+v", m)
	}
	if b.sanitizeSystemText("keep me") != "keep me" {
		t.Fatal("default sanitizeSystemText changed text")
	}
	if base, ok := b.fallbackEffortBase("m"); ok || base != "" {
		t.Fatalf("unexpected default fallback: (%q, %v)", base, ok)
	}
	if meta := b.sessionNewMeta("m", true); meta["disableBuiltInTools"] != true {
		t.Fatalf("unexpected default meta: %v", meta)
	}
	if cmd, err := b.prepareCommand("mybin", ""); err != nil || len(cmd.Args) < 2 || cmd.Args[1] != "--acp" {
		t.Fatalf("default prepareCommand = (%v, %v)", cmd, err)
	}
	if st, typ := b.classifyError(errors.New("boom")); st != http.StatusBadGateway || typ != "api_error" {
		t.Fatalf("default classifyError = (%d, %q)", st, typ)
	}
	custom := Backend{
		Name:               "x",
		DisplayName:        "X",
		ThoughtSignature:   "sig",
		BinaryFlag:         "x-bin",
		DefaultBinary:      "xbin",
		CanSysAppend:       func(json.RawMessage) bool { return true },
		SessionNewMeta:     func(string, bool) map[string]any { return map[string]any{"k": 1} },
		IsEffort:           func(string) bool { return false },
		FallbackEffortBase: func(string) (string, bool) { return "base", true },
		SanitizeSystemText: func(s string) string { return "clean:" + s },
		ClassifyError:      func(error) (int, string, bool) { return http.StatusTooManyRequests, "rate_limit_error", true },
	}
	if custom.name() != "x" || custom.displayName() != "X" || custom.thoughtSignature() != "sig" || custom.binaryFlag() != "x-bin" || custom.defaultBinary() != "xbin" {
		t.Fatal("custom backend accessors mismatch")
	}
	if !custom.canSysAppend(nil) || custom.isEffort("high") || custom.sanitizeSystemText("a") != "clean:a" {
		t.Fatal("custom backend hooks mismatch")
	}
	if base, ok := custom.fallbackEffortBase("m"); !ok || base != "base" {
		t.Fatal("custom fallbackEffortBase mismatch")
	}
	if custom.sessionNewMeta("s", true)["k"] != 1 {
		t.Fatal("custom sessionNewMeta mismatch")
	}
	if st, typ := custom.classifyError(nil); st != http.StatusTooManyRequests || typ != "rate_limit_error" {
		t.Fatalf("custom classifyError = (%d, %q)", st, typ)
	}

	if got, _ := resolveStopReason("max_tokens", 0, ""); got != "max_tokens" {
		t.Fatalf("resolveStopReason max_tokens = %q", got)
	}
	if got, _ := resolveStopReason("max_turn_requests", 1, ""); got != "tool_use" {
		t.Fatalf("resolveStopReason max_turn_requests tools = %q", got)
	}
	if got, _ := resolveStopReason("max_turn_requests", 0, ""); got != "pause_turn" {
		t.Fatalf("resolveStopReason max_turn_requests pause = %q", got)
	}
	if got, _ := resolveStopReason("end_turn", 1, ""); got != "tool_use" {
		t.Fatalf("resolveStopReason tool_use = %q", got)
	}
	if got, seq := resolveStopReason("end_turn", 0, "STOP"); got != "stop_sequence" || seq != "STOP" {
		t.Fatalf("resolveStopReason stop_sequence = (%q, %v)", got, seq)
	}
	longHarness := "You are an interactive agent " + strings.Repeat("x", 500) + "\n# Environment\n"
	longPlain := "You are an interactive agent " + strings.Repeat("x", 500)
	if !isClaudeCodeHarnessBlock("intro\n# Harness\nbody") || !isClaudeCodeHarnessBlock(longHarness) || isClaudeCodeHarnessBlock(longPlain) || isClaudeCodeHarnessBlock("ordinary prompt") {
		t.Fatal("isClaudeCodeHarnessBlock mismatch")
	}

	srv := &Server{Backend: Backend{Name: "test"}}
	inFlight, _ := srv.Activity()
	if inFlight != 0 {
		t.Fatalf("initial Activity inFlight = %d", inFlight)
	}

	rec := httptest.NewRecorder()
	to := newTurnOutput(rec, true, "msg_1", "m", "", "", nil, nil, nil, false, false, false)
	to.sse.begin()
	to.sse.lastWrite = time.Now().Add(-ssePingInterval - time.Second)
	to.ping()
	if !strings.Contains(rec.Body.String(), "event: ping") {
		t.Fatalf("ping output = %q", rec.Body.String())
	}

	if got := (&acpRPCError{Message: "fail", Data: json.RawMessage(`{"k": 1}`)}).Error(); got != `fail: {"k":1}` {
		t.Fatalf("acpRPCError with data = %q", got)
	}
	if got := (&acpRPCError{Message: "plain"}).Error(); got != "plain" {
		t.Fatalf("acpRPCError plain = %q", got)
	}
	var tb tailBuffer
	big := strings.Repeat("a", acpStderrTailCap+64) + "END"
	if _, err := tb.Write([]byte(big)); err != nil {
		t.Fatal(err)
	}
	if got := tb.String(); len(got) != acpStderrTailCap || !strings.HasSuffix(got, "END") {
		t.Fatalf("tailBuffer len=%d suffix ok=%v", len(got), strings.HasSuffix(got, "END"))
	}
	names := toolNamesByUseID([]message{
		{Role: "assistant", Content: "plain"},
		{Role: "assistant", Content: []any{
			"skip",
			map[string]any{"type": "text", "text": "x"},
			map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read"},
			map[string]any{"type": "server_tool_use", "id": "tu_2", "name": "WebSearch"},
		}},
	})
	if names["tu_1"] != "Read" || names["tu_2"] != "WebSearch" {
		t.Fatalf("toolNamesByUseID = %v", names)
	}
	var media []mediaAttachment
	flat := flattenContent([]any{
		123,
		map[string]any{"type": "text", "text": "hello"},
		map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"cmd": "ls"}},
		map[string]any{"type": "image", "source": map[string]any{"url": "https://example.com/a.png"}},
		map[string]any{"type": "image", "source": map[string]any{}},
		map[string]any{"type": "document", "source": map[string]any{"type": "text", "data": "doc"}},
	}, &media, names)
	for _, want := range []string{"[unknown content block omitted]", "hello", "[tool call Bash", "[image url: https://example.com/a.png]", "[image omitted: base64 source required]"} {
		if !strings.Contains(flat, want) {
			t.Errorf("flattenContent missing %q in %q", want, flat)
		}
	}
	if flattenContent(nil, nil, nil) != "" || flattenContent("raw", nil, nil) != "raw" {
		t.Fatal("flattenContent nil/string mismatch")
	}
}
