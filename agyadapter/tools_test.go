package agyadapter

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResolveActiveToolsAndChoices(t *testing.T) {
	t.Parallel()
	tools := []toolDef{
		{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Type: "web_search_20250305", Name: "web_search"},
		{Type: "bash_20250124", Name: "bash"},
	}

	got, allowed, eff, err := resolveActiveTools(tools, &toolChoice{Type: "auto"})
	if err != nil {
		t.Fatalf("auto: %v", err)
	}
	if len(got) != 2 || !allowed["Read"] || !allowed["bash"] || allowed["web_search"] {
		t.Fatalf("unexpected active tools: got=%v allowed=%v", got, allowed)
	}
	if eff == nil || eff.Type != "auto" {
		t.Fatalf("unexpected effective choice: %+v", eff)
	}

	// tool_choice=none disables all tools.
	got, allowed, eff, err = resolveActiveTools(tools, &toolChoice{Type: "none"})
	if err != nil || len(got) != 0 || len(allowed) != 0 || eff == nil || eff.Type != "none" {
		t.Fatalf("none: got=%v allowed=%v eff=%+v err=%v", got, allowed, eff, err)
	}

	// tool_choice=tool targeting stripped server tool downgrades gracefully.
	_, allowed, eff, err = resolveActiveTools(tools, &toolChoice{Type: "tool", Name: "web_search"})
	if err != nil || eff != nil || !allowed["Read"] {
		t.Fatalf("stripped server tool_choice: allowed=%v eff=%+v err=%v", allowed, eff, err)
	}

	// tool_choice=tool targeting specific client tool restricts allowed set.
	_, allowed, _, err = resolveActiveTools(tools, &toolChoice{Type: "tool", Name: "Read"})
	if err != nil || len(allowed) != 1 || !allowed["Read"] {
		t.Fatalf("forced Read: allowed=%v err=%v", allowed, err)
	}

	// Unknown tool_choice fails cleanly.
	if _, _, _, err := resolveActiveTools(tools, &toolChoice{Type: "tool", Name: "Nope"}); err == nil {
		t.Fatal("expected error for unknown tool_choice")
	}
}

func TestResponseParserStreamsByteByByteWithoutTagLeaks(t *testing.T) {
	t.Parallel()
	tag := "ccmorph_tool_call_deadbeef"
	open, closeT := "<"+tag+">", "</"+tag+">"
	allowed := map[string]bool{"Write": true, "Read": true}

	// JSON string inside Write contains a literal closing tag — must NOT split early.
	payload := `{"name":"Write","input":{"path":"a.go","content":"literal ` + closeT + ` inside string"}}`
	input := "Let me write that.\n" + open + payload + closeT + "\n" +
		open + `{"name":"Read","arguments":{"path":"b.go"}}` + closeT + "Done."

	p := newResponseParser(tag, allowed, nil)
	var texts []string
	var calls []toolCall
	emit := func(ev parsedEvent) {
		switch ev.kind {
		case parsedEventText:
			texts = append(texts, ev.text)
		case parsedEventTool:
			calls = append(calls, ev.call)
		}
	}
	for i := 0; i < len(input); i++ {
		p.feed(input[i:i+1], emit)
	}
	p.finish(emit, false)

	if len(calls) != 2 {
		t.Fatalf("got %d tool calls, want 2 (%+v)", len(calls), calls)
	}
	if calls[0].Name != "Write" || !strings.Contains(string(calls[0].Input), closeT) {
		t.Fatalf("Write call corrupted: %+v", calls[0])
	}
	if calls[1].Name != "Read" || string(calls[1].Input) != `{"path":"b.go"}` {
		t.Fatalf("Read call mismatch: %+v", calls[1])
	}
	joined := strings.Join(texts, "")
	if strings.Contains(joined, tag) {
		t.Fatalf("tag leaked into prose: %q", joined)
	}
	if !strings.Contains(joined, "Let me write that.") || !strings.Contains(joined, "Done.") {
		t.Fatalf("prose lost: %q", joined)
	}
}

func TestResponseParserStopSequenceAndTruncatedTag(t *testing.T) {
	t.Parallel()
	tag := "ccmorph_tool_call_12345678"
	allowed := map[string]bool{"Read": true}

	// Stop sequence halts emission cleanly across chunk boundaries.
	p := newResponseParser(tag, allowed, []string{"STOP_HERE"})
	var out strings.Builder
	var matched string
	emit := func(ev parsedEvent) {
		switch ev.kind {
		case parsedEventText:
			out.WriteString(ev.text)
		case parsedEventStop:
			matched = ev.stop
		}
	}
	for _, chunk := range []string{"hello ", "STO", "P_HERE ignored"} {
		p.feed(chunk, emit)
	}
	p.finish(emit, false)
	if out.String() != "hello " || matched != "STOP_HERE" {
		t.Fatalf("stop sequence: out=%q matched=%q", out.String(), matched)
	}

	// Unclosed tag at max_tokens is dropped rather than leaked.
	p2 := newResponseParser(tag, allowed, nil)
	var out2 strings.Builder
	p2.feed("prefix <"+tag+`>{"name":"Read","input":{"path":"cut`, func(ev parsedEvent) {
		if ev.kind == parsedEventText {
			out2.WriteString(ev.text)
		}
	})
	p2.finish(func(ev parsedEvent) {
		if ev.kind == parsedEventText {
			out2.WriteString(ev.text)
		}
	}, true)
	if !p2.droppedUnclosedTag || out2.String() != "prefix " {
		t.Fatalf("unclosed tag drop: dropped=%v out=%q", p2.droppedUnclosedTag, out2.String())
	}
}

func TestStripJSONCodeFence(t *testing.T) {
	t.Parallel()
	got := stripJSONCodeFence("```json\n{\"ok\":true}\n```")
	if got != `{"ok":true}` {
		t.Fatalf("stripJSONCodeFence = %q", got)
	}
	raw := "```text\nnot json\n```"
	if stripJSONCodeFence(raw) != raw {
		t.Fatalf("non-json fence modified: %q", stripJSONCodeFence(raw))
	}
}

func TestResponseParserPreservesUTF8AndNewlineAfterOpenTag(t *testing.T) {
	t.Parallel()
	// 1. Multi-byte UTF-8 with stop sequence must never emit split rune fragments.
	p := newResponseParser("", nil, []string{"END"})
	var chunks []string
	emit := func(ev parsedEvent) {
		if ev.kind == parsedEventText {
			chunks = append(chunks, ev.text)
		}
	}
	p.feed("你好世界", emit)
	p.finish(emit, false)
	for _, c := range chunks {
		if strings.ContainsRune(c, '\uFFFD') || c != strings.ToValidUTF8(c, "") {
			t.Fatalf("emitted split UTF-8 chunk: %q", c)
		}
	}
	if strings.Join(chunks, "") != "你好世界" {
		t.Fatalf("joined UTF-8 = %q", strings.Join(chunks, ""))
	}

	// 2. Chunk ending right after "<tag>\n" must stay in JSON-string-aware mode.
	tag := "ccmorph_tool_call_cafe1234"
	open, closeT := "<"+tag+">", "</"+tag+">"
	p2 := newResponseParser(tag, map[string]bool{"Write": true}, nil)
	var calls []toolCall
	emit2 := func(ev parsedEvent) {
		if ev.kind == parsedEventTool {
			calls = append(calls, ev.call)
		}
	}
	p2.feed(open+"\n", emit2)
	p2.feed(`{"name":"Write","input":{"body":"inner `+closeT+` text"}}`+closeT, emit2)
	p2.finish(emit2, false)
	if len(calls) != 1 || !strings.Contains(string(calls[0].Input), closeT) {
		t.Fatalf("newline-split tag call = %+v", calls)
	}
}
