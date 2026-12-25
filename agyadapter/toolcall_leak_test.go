package agyadapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// toolCallLeakShapes are the complete-valid-tool-call shapes that must become
// tool_use blocks instead of leaking raw <ccmorph_tool_call_...> XML as chat
// text. Each shape also exercises a separate parser branch: end-of-turn
// recovery, nested unclosed tags, trailing prose, and stale tag ids.
type toolCallLeakShape struct {
	name      string
	raw       func(tag string) string
	wantCalls []string
	wantText  []string // substrings expected in concatenated text blocks
}

func toolCallLeakShapes() []toolCallLeakShape {
	const stale = "ccmorph_tool_call_5a1e5a1e5a1e5a1e"
	return []toolCallLeakShape{
		{
			name: "single unclosed complete call at end of turn",
			raw: func(tag string) string {
				return "Let me read.\n<" + tag + `>{"name":"Read","input":{"file_path":"/tmp/a.txt"}}`
			},
			wantCalls: []string{"Read"},
			wantText:  []string{"Let me read."},
		},
		{
			name: "two unclosed complete calls",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}` + "\n" +
					"<" + tag + `>{"name":"Bash","input":{"command":"ls"}}`
			},
			wantCalls: []string{"Read", "Bash"},
		},
		{
			name: "unclosed complete call before closed call",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}` + "\n" +
					"<" + tag + `>{"name":"Bash","input":{"command":"ls"}}</` + tag + ">"
			},
			wantCalls: []string{"Read", "Bash"},
		},
		{
			name: "unclosed complete call followed by trailing prose",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}` + "\nDone reading."
			},
			wantCalls: []string{"Read"},
			wantText:  []string{"Done reading."},
		},
		{
			name: "unclosed complete call followed by partial closing tag",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag[:len("ccmorph_tool_call_")+3]
			},
			wantCalls: []string{"Read"},
		},
		{
			name: "stale tag id with matching closing tag",
			raw: func(tag string) string {
				return "Using an old tag.\n<" + stale + `>{"name":"Read","input":{"path":"a.go"}}</` + stale + ">"
			},
			wantCalls: []string{"Read"},
			wantText:  []string{"Using an old tag."},
		},
		{
			name:      "stale tag id unclosed at end of turn",
			raw:       func(tag string) string { return "Old tag.\n<" + stale + `>{"name":"Read","input":{"path":"a.go"}}` },
			wantCalls: []string{"Read"},
			wantText:  []string{"Old tag."},
		},
		{
			name:      "open tag id differs from closing tag id",
			raw:       func(tag string) string { return "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + stale + ">" },
			wantCalls: []string{"Read"},
		},
		{
			name: "multiple unclosed calls mixing current and stale tags",
			raw: func(tag string) string {
				return "<" + stale + `>{"name":"Read","input":{"path":"a.go"}}` + "\n" +
					"<" + tag + `>{"name":"Bash","input":{"command":"ls"}}`
			},
			wantCalls: []string{"Read", "Bash"},
		},
		{
			// The JSON string carries quoted opening tags; a mismatched closer
			// must close the payload without the scanner searching inside strings.
			name: "mismatched closer with tag text inside JSON string",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Write","input":{"content":"example <` + tag + `> and <` + stale + `> inside"}}</` + stale + ">\nDone."
			},
			wantCalls: []string{"Write"},
			wantText:  []string{"Done."},
		},
		{
			name: "mismatched closer with closing tag inside JSON string",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Write","input":{"content":"example </` + tag + `> inside"}}</` + stale + ">"
			},
			wantCalls: []string{"Write"},
		},
		{
			// Same string-aware scan on the EOF recovery path: trailing prose
			// after a complete unclosed call containing quoted tag text.
			name: "unclosed call with tag text inside JSON string and trailing prose",
			raw: func(tag string) string {
				return "<" + tag + `>{"name":"Write","input":{"content":"example <` + tag + `> inside"}}` + "\nDone writing."
			},
			wantCalls: []string{"Write"},
			wantText:  []string{"Done writing."},
		},
	}
}

func blocksText(blocks []any) string {
	var b strings.Builder
	for _, raw := range blocks {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if m["type"] == "text" {
			if txt, ok := m["text"].(string); ok {
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

func blockToolNames(blocks []any) []string {
	var names []string
	for _, raw := range blocks {
		m, ok := raw.(map[string]any)
		if !ok || m["type"] != "tool_use" {
			continue
		}
		name, _ := m["name"].(string)
		names = append(names, name)
	}
	return names
}

func assertBlocksMatchShape(t *testing.T, shape toolCallLeakShape, blocks []any) {
	t.Helper()
	got := blockToolNames(blocks)
	if strings.Join(got, ",") != strings.Join(shape.wantCalls, ",") {
		t.Fatalf("tool_use names = %v, want %v (blocks=%#v)", got, shape.wantCalls, blocks)
	}
	text := blocksText(blocks)
	for _, want := range shape.wantText {
		if !strings.Contains(text, want) {
			t.Fatalf("text blocks missing %q: %q", want, text)
		}
	}
	if strings.Contains(text, "ccmorph_tool_call_") {
		t.Fatalf("raw tool-call XML leaked into text blocks: %q", text)
	}
}

func batchBlocks(t *testing.T, raw, tag string, allowed map[string]bool) []any {
	t.Helper()
	msg, _ := buildAnthropicMessageWithToolsOpts("msg_b", "model-alpha", Result{Response: raw}, tag, allowed, nil, false, false, false)
	rawBlocks := msg["content"].([]map[string]any)
	blocks := make([]any, len(rawBlocks))
	for i, b := range rawBlocks {
		blocks[i] = b
	}
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("batch stop_reason = %v, want tool_use (blocks=%#v)", msg["stop_reason"], blocks)
	}
	return blocks
}

func streamBlocks(t *testing.T, raw, tag string, allowed map[string]bool, step int) ([]any, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	turn := newStreamTurn(rec, "msg_s", "model-alpha", tag, allowed, nil, false)
	if step <= 0 {
		step = len(raw) + 1
	}
	for i := 0; i < len(raw); i += step {
		end := min(i+step, len(raw))
		turn.delta(raw[i:end])
	}
	sr, ss := turn.finishBlocks(Result{Response: raw})
	turn.finishMessage(Result{}, sr, ss)
	blocks, gotSR, gotSS := reassembleSSE(t, rec.Body.String())
	if sr != gotSR || ss != gotSS {
		t.Fatalf("stream finish mismatch: finishBlocks=(%q,%v) reassembled=(%q,%v)", sr, ss, gotSR, gotSS)
	}
	if sr != "tool_use" {
		t.Fatalf("stream stop_reason = %q, want tool_use", sr)
	}
	return blocks, rec.Body.String()
}

func parseToolResponseBlocks(t *testing.T, raw, tag string, allowed map[string]bool) ([]any, string) {
	t.Helper()
	prose, calls := parseToolResponse(raw, tag, allowed)
	blocks := make([]any, 0, len(calls)+1)
	blocks = append(blocks, map[string]any{"type": "text", "text": prose})
	for _, c := range calls {
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    c.ID,
			"name":  c.Name,
			"input": c.Input,
		})
	}
	return blocks, prose
}

func TestToolCallLeakParserPaths(t *testing.T) {
	const tag = "ccmorph_tool_call_aaaa1111aaaa2222"
	allowed := map[string]bool{"Read": true, "Bash": true, "Write": true}

	for _, shape := range toolCallLeakShapes() {
		raw := shape.raw(tag)
		t.Run(shape.name, func(t *testing.T) {
			// Direct parseToolResponse (batch helper) path.
			proseBlocks, prose := parseToolResponseBlocks(t, raw, tag, allowed)
			assertBlocksMatchShape(t, shape, proseBlocks)
			if strings.Contains(prose, "ccmorph_tool_call_") {
				t.Fatalf("parseToolResponse prose leaked raw tag: %q", prose)
			}

			// Batch message path.
			batch := batchBlocks(t, raw, tag, allowed)
			assertBlocksMatchShape(t, shape, batch)

			// Streaming parser path at several chunk boundaries must match batch.
			wantNorm := normalizeBlocks(t, batch)
			for _, step := range []int{1, 2, 7, 0} {
				streamed, sse := streamBlocks(t, raw, tag, allowed, step)
				assertBlocksMatchShape(t, shape, streamed)
				if got := normalizeBlocks(t, streamed); got != wantNorm {
					t.Fatalf("step=%d stream blocks differ from batch:\n got=%s\nwant=%s", step, got, wantNorm)
				}
				if strings.Contains(sse, "<"+tag+">") {
					t.Fatalf("step=%d raw open tag leaked into SSE:\n%s", step, sse)
				}
			}
		})
	}
}

func TestToolCallLeakStaleAndMultipleTags(t *testing.T) {
	const tag = "ccmorph_tool_call_bbbb1111bbbb2222"
	const stale = "ccmorph_tool_call_5a1e5a1e5a1e5a1e"
	allowed := map[string]bool{"Read": true, "Bash": true, "Write": true}

	// Every valid-call shape over stale/mismatched/multiple tag ids must parse
	// through every path; any remaining unknown-tool or truncated payload keeps
	// the existing prose behavior.
	for _, shape := range toolCallLeakShapes() {
		if !strings.Contains(shape.name, "stale") && !strings.Contains(shape.name, "differs") && !strings.Contains(shape.name, "mismatched") && !strings.Contains(shape.name, "two unclosed") && !strings.Contains(shape.name, "multiple unclosed") {
			continue
		}
		raw := shape.raw(tag)
		t.Run(shape.name, func(t *testing.T) {
			blocks, _ := parseToolResponseBlocks(t, raw, tag, allowed)
			assertBlocksMatchShape(t, shape, blocks)

			batch := batchBlocks(t, raw, tag, allowed)
			assertBlocksMatchShape(t, shape, batch)

			for _, step := range []int{1, 3, 0} {
				streamed, _ := streamBlocks(t, raw, tag, allowed, step)
				assertBlocksMatchShape(t, shape, streamed)
				if got, want := normalizeBlocks(t, streamed), normalizeBlocks(t, batch); got != want {
					t.Fatalf("step=%d stream blocks differ from batch:\n got=%s\nwant=%s", step, got, want)
				}
			}
		})
	}

	t.Run("unknown tool name stays prose", func(t *testing.T) {
		raw := "<" + tag + `>{"name":"NotDeclared","input":{}}</` + tag + ">"
		prose, calls := parseToolResponse(raw, tag, allowed)
		if len(calls) != 0 || prose != raw {
			t.Fatalf("prose=%q calls=%+v, want untouched prose and 0 calls", prose, calls)
		}
	})

	t.Run("truncated JSON stays prose", func(t *testing.T) {
		raw := "Start <" + tag + `>{"name":"Read","input":{"file_path":"/tmp/half`
		prose, calls := parseToolResponse(raw, tag, allowed)
		if len(calls) != 0 || prose != raw {
			t.Fatalf("prose=%q calls=%+v, want untouched prose and 0 calls", prose, calls)
		}
	})

	t.Run("malformed unclosed payload before trailing prose stays prose", func(t *testing.T) {
		raw := "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}}` + "\nDone!"
		rec := httptest.NewRecorder()
		turn := newStreamTurn(rec, "msg_m", "m", tag, allowed, nil, false)
		turn.delta(raw)
		sr, _ := turn.finishBlocks(Result{Response: raw})
		if sr != "end_turn" || turn.emittedTools != 0 {
			t.Fatalf("stopReason=%q emittedTools=%d, want end_turn/0", sr, turn.emittedTools)
		}
		if !strings.Contains(rec.Body.String(), "Done!") {
			t.Fatalf("trailing prose dropped: %s", rec.Body.String())
		}
	})

	t.Run("closed parallel calls with stale ids all parse", func(t *testing.T) {
		raw := "<" + stale + `>{"name":"Read","input":{"path":"a.go"}}</` + stale + ">\n" +
			"<" + tag + `>{"name":"Bash","input":{"command":"ls"}}</` + tag + ">"
		blocks, _ := parseToolResponseBlocks(t, raw, tag, allowed)
		if got := blockToolNames(blocks); strings.Join(got, ",") != "Read,Bash" {
			t.Fatalf("calls = %v, want Read,Bash", got)
		}
	})
}

func sseTextDeltas(t *testing.T, sse string) []string {
	t.Helper()
	var texts []string
	for _, frame := range strings.Split(sse, "\n\n") {
		var event, data string
		for _, line := range strings.Split(frame, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		if event != "content_block_delta" || data == "" {
			continue
		}
		var ev struct {
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("decode SSE delta %q: %v", data, err)
		}
		if ev.Delta.Type == "text_delta" {
			texts = append(texts, ev.Delta.Text)
		}
	}
	return texts
}

// TestToolCallLeakTranscriptRule is the transcript invariant: text blocks
// reconstructed from adapter output (batch or SSE) never carry raw
// <ccmorph_tool_call_...> markup when the model emitted a complete valid call.
func TestToolCallLeakTranscriptRule(t *testing.T) {
	const tag = "ccmorph_tool_call_cccc1111cccc2222"
	allowed := map[string]bool{"Read": true, "Bash": true, "Write": true}

	for _, shape := range toolCallLeakShapes() {
		raw := shape.raw(tag)
		t.Run(shape.name, func(t *testing.T) {
			for _, step := range []int{1, 5, 0} {
				rec := httptest.NewRecorder()
				turn := newStreamTurn(rec, "msg_t", "model-alpha", tag, allowed, nil, false)
				if step == 0 {
					step = len(raw) + 1
				}
				for i := 0; i < len(raw); i += step {
					end := min(i+step, len(raw))
					turn.delta(raw[i:end])
				}
				turn.finishBlocks(Result{Response: raw})
				sse := rec.Body.String()
				for _, delta := range sseTextDeltas(t, sse) {
					if strings.Contains(delta, "ccmorph_tool_call_") {
						t.Fatalf("SSE text_delta leaked raw tool-call XML: %q", delta)
					}
					if strings.Contains(delta, "</ccmorph_tool_call_") {
						t.Fatalf("SSE text_delta leaked raw closing tag: %q", delta)
					}
				}
				// The transcript-level helper added for this invariant: every
				// text content block of the reassembled message.
				blocks, _, _ := reassembleSSE(t, sse)
				for _, rawBlk := range blocks {
					m, _ := rawBlk.(map[string]any)
					if m["type"] == "text" {
						txt, _ := m["text"].(string)
						if strings.Contains(txt, "ccmorph_tool_call_") {
							t.Fatalf("reassembled transcript text leaked raw tool-call XML: %q", txt)
						}
					}
				}

				batch := batchBlocks(t, raw, tag, allowed)
				for _, rawBlk := range batch {
					m, _ := rawBlk.(map[string]any)
					if m["type"] == "text" {
						txt, _ := m["text"].(string)
						if strings.Contains(txt, "ccmorph_tool_call_") {
							t.Fatalf("batch transcript text leaked raw tool-call XML: %q", txt)
						}
					}
				}
			}
		})
	}
}

// leakProbeAgy writes an `agy acp --stdio` stub that emits each leak shape
// with the per-turn tag extracted from session/prompt.
func leakProbeAgy(t *testing.T, mode string) string {
	t.Helper()
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-leak"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      TAG=$(printf '%s\n' "$line" | grep -oE 'ccmorph_tool_call_[0-9a-f]+' | head -n 1)
      emit_msg() {
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-leak","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$1"
      }
      case "` + mode + `" in
        single_unclosed)
          emit_msg "Let me read.\\n<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}"
          ;;
        multiple_unclosed)
          emit_msg "<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}\\n<"
          emit_msg "${TAG}>{\\\"name\\\":\\\"Bash\\\",\\\"input\\\":{\\\"command\\\":\\\"ls\\\"}}"
          ;;
        stale_closed)
          emit_msg "<ccmorph_tool_call_5a1e5a1e5a1e5a1e>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}</ccmorph_tool_call_5a1e5a1e5a1e5a1e>"
          ;;
        stale_unclosed)
          emit_msg "Old tag.\\n<ccmorph_tool_call_5a1e5a1e5a1e5a1e>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}"
          ;;
        trailing_prose)
          emit_msg "<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}\\nFinished."
          ;;
        mismatched_closer_quoted_tag)
          emit_msg "<${TAG}>{\\\"name\\\":\\\"Write\\\",\\\"input\\\":{\\\"content\\\":\\\"example <${TAG}> and <ccmorph_tool_call_5a1e5a1e5a1e5a1e> inside\\\"}}</ccmorph_tool_call_5a1e5a1e5a1e5a1e>\\nFinished."
          ;;
        partial_close)
          emit_msg "<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\"}}</ccmorph_to"
          ;;
      esac
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
exit 0
`
	dir := t.TempDir()
	p := filepath.Join(dir, "agy")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestToolCallLeakOutcomeProbe(t *testing.T) {
	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object"}},{"name":"Bash","description":"Run shell","input_schema":{"type":"object"}},{"name":"Write","description":"Write file","input_schema":{"type":"object"}}]`
	cases := []struct {
		mode      string
		wantCalls string
		wantText  string
	}{
		{"single_unclosed", "Read", "Let me read."},
		{"multiple_unclosed", "Read,Bash", ""},
		{"stale_closed", "Read", ""},
		{"stale_unclosed", "Read", "Old tag."},
		{"trailing_prose", "Read", "Finished."},
		{"mismatched_closer_quoted_tag", "Write", "Finished."},
		{"partial_close", "Read", ""},
	}

	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			name := tc.mode
			if stream {
				name += "/stream"
			} else {
				name += "/batch"
			}
			t.Run(name, func(t *testing.T) {
				agy := leakProbeAgy(t, tc.mode)
				s := &Server{Agy: agy, WorkDir: t.TempDir()}
				t.Cleanup(s.Close)
				body := `{"model":"model-alpha","stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"go"}]}`
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				var blocks []any
				var stopReason string
				if stream {
					var gotSS any
					blocks, stopReason, gotSS = reassembleSSE(t, rec.Body.String())
					_ = gotSS
				} else {
					var resp struct {
						StopReason string           `json:"stop_reason"`
						Content    []map[string]any `json:"content"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
					}
					stopReason = resp.StopReason
					for _, b := range resp.Content {
						blocks = append(blocks, b)
					}
				}
				if stopReason != "tool_use" {
					t.Fatalf("stop_reason = %q, want tool_use", stopReason)
				}
				if got := strings.Join(blockToolNames(blocks), ","); got != tc.wantCalls {
					t.Fatalf("tool_use names = %q, want %q (blocks=%#v)", got, tc.wantCalls, blocks)
				}
				text := blocksText(blocks)
				if tc.wantText != "" && !strings.Contains(text, tc.wantText) {
					t.Fatalf("text = %q, want substring %q", text, tc.wantText)
				}
				if strings.Contains(text, "ccmorph_tool_call_") || strings.Contains(text, "</ccmorph_tool_call_") {
					t.Fatalf("raw tool-call XML leaked into chat text: %q", text)
				}
			})
		}
	}
}
