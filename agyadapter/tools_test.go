package agyadapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolRespondingAgy writes a shell stub that handles both `agy acp --stdio`
// (default) and stream-json print mode (`--json-schema`), extracting the
// per-turn nonce tag from the incoming prompt and emitting the requested shape.
func toolRespondingAgy(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + dir + `/argv"
pwd > "` + dir + `/cwd"
if [ "$1" = "acp" ]; then
  while IFS= read -r line; do
    printf '%s\n' "$line" >> "` + dir + `/acp.jsonl"
    id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
    case "$line" in
      *'"method":"initialize"'*)
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
        ;;
      *'"method":"session/new"'*)
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-tool"}}\n' "$id"
        ;;
      *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
        ;;
      *'"method":"session/prompt"'*)
        printf '%s\n' "$line" > "` + dir + `/stdin"
        TAG=$(grep -oE 'ccmorph_tool_call_[0-9a-f]+' "` + dir + `/stdin" | head -n 1)
        emit_msg() {
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-tool","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$1"
        }
        case "` + mode + `" in
          single)
            emit_msg "<${TAG}>{\\\"name\\\":\\\"Bash\\\",\\\"input\\\":"
            emit_msg "{\\\"command\\\":\\\"echo ok\\\"}}</${TAG}>"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":20,"cachedReadTokens":500}}}\n' "$id"
            ;;
          stream_chunks)
            emit_msg "<${TAG}>{\\\"name\\\":\\\"Write\\\",\\\"input\\\":{\\\"path\\\":\\\"a.go\\\",\\\"con"
            emit_msg "tent\\\":\\\"hello } world\\\"}}</${TAG}>"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":50,"outputTokens":25}}}\n' "$id"
            ;;
          input_first_fallback)
            emit_msg "<${TAG}>{\\\"input\\\":{\\\"command\\\":\\\"ls\\\"},\\\"name\\\":\\\"Bash\\\"}</${TAG}>"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":30,"outputTokens":10}}}\n' "$id"
            ;;
          prose_and_parallel)
            emit_msg "Checking both files.\n<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"a.txt\\\"}}</${TAG}>\n"
            emit_msg "<${TAG}>{\\\"name\\\":\\\"Read\\\",\\\"input\\\":{\\\"path\\\":\\\"b.txt\\\"}}</${TAG}>"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":40,"outputTokens":30,"cachedReadTokens":200}}}\n' "$id"
            ;;
          split_tag)
            emit_msg "Hello <ccmorph_"
            emit_msg "${TAG#ccmorph_}>{\\\"name\\\":\\\"Bash\\\",\\\"input\\\":{\\\"command\\\":\\\"pwd\\\"}}</${TAG}>"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":15,"outputTokens":12}}}\n' "$id"
            ;;
          stop_seq)
            emit_msg "first part EN"
            emit_msg "D_HERE trailing ignored"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":8}}}\n' "$id"
            ;;
          plain)
            emit_msg "Plain answer"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":3,"cachedReadTokens":90}}}\n' "$id"
            ;;
        esac
        ;;
    esac
  done
  exit 0
fi
cat > "` + dir + `/stdin"
TAG=$(grep -oE 'ccmorph_tool_call_[0-9a-f]+' "` + dir + `/stdin" | head -n 1)
case "` + mode + `" in
  plain)
    printf '%s\n' '{"event":"init","conversation_id":"c5"}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"Plain answer"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c5","status":"SUCCESS","response":"Plain answer","usage":{"input_tokens":10,"output_tokens":3,"cache_read_tokens":90}}}'
    ;;
esac
`
	p := filepath.Join(dir, "agy")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p, dir
}

func TestParseToolResponseVariants(t *testing.T) {
	allowed := map[string]bool{"Bash": true, "Read": true}
	const tag = "ccmorph_tool_call_deadbeef"

	t.Run("fenced single tool call strips fences and returns tool_use", func(t *testing.T) {
		raw := "Let me check.\n```json\n<" + tag + `>{"name":"Bash","input":{"command":"ls"}}</` + tag + ">\n```\n"
		prose, calls := parseToolResponse(raw, tag, allowed)
		if prose != "Let me check." {
			t.Fatalf("prose = %q, want %q", prose, "Let me check.")
		}
		if len(calls) != 1 || calls[0].Name != "Bash" || string(calls[0].Input) != `{"command":"ls"}` || !strings.HasPrefix(calls[0].ID, "toolu_") {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("unknown tool name is ignored and left as prose", func(t *testing.T) {
		raw := "<" + tag + `>{"name":"NotDeclared","input":{}}</` + tag + ">"
		prose, calls := parseToolResponse(raw, tag, allowed)
		if len(calls) != 0 || prose != raw {
			t.Fatalf("prose=%q calls=%+v, want untouched prose and 0 calls", prose, calls)
		}
	})

	t.Run("missing input defaults to empty object", func(t *testing.T) {
		raw := "<" + tag + `>{"name":"Read"}</` + tag + ">"
		_, calls := parseToolResponse(raw, tag, allowed)
		if len(calls) != 1 || string(calls[0].Input) != "{}" {
			t.Fatalf("calls = %+v, want empty JSON object", calls)
		}
	})

	t.Run("unknown tool_choice.name is rejected", func(t *testing.T) {
		_, _, err := activeTools([]toolDef{{Name: "Bash"}}, &toolChoice{Type: "tool", Name: "Missing"})
		if err == nil {
			t.Fatal("expected error for unknown tool_choice.name")
		}
	})

	t.Run("server toolTag is stable across turns for prompt caching", func(t *testing.T) {
		s := &Server{}
		t1 := s.toolTag()
		t2 := s.toolTag()
		if t1 == "" || t1 != t2 {
			t.Fatalf("toolTag drifted across turns: %q vs %q", t1, t2)
		}
	})
}

func TestMessagesToolCallingNonStreamingAndStreaming(t *testing.T) {
	toolsJSON := `[{"name":"Bash","description":"Run shell","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

	t.Run("non-streaming single tool_use with cache_read_input_tokens", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "single")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low[1m]","max_tokens":64,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"run echo ok"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Model      string `json:"model"`
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type  string         `json:"type"`
				ID    string         `json:"id"`
				Name  string         `json:"name"`
				Input map[string]any `json:"input"`
			} `json:"content"`
			Usage struct {
				InputTokens          int `json:"input_tokens"`
				OutputTokens         int `json:"output_tokens"`
				CacheReadInputTokens int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Model != "model-alpha-low[1m]" {
			t.Fatalf("echoed model = %q, want original requested id", resp.Model)
		}
		if resp.StopReason != "tool_use" {
			t.Fatalf("stop_reason = %q, want tool_use", resp.StopReason)
		}
		if len(resp.Content) != 1 || resp.Content[0].Type != "tool_use" || resp.Content[0].Name != "Bash" || resp.Content[0].Input["command"] != "echo ok" {
			t.Fatalf("content = %+v", resp.Content)
		}
		if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 || resp.Usage.CacheReadInputTokens != 500 {
			t.Fatalf("usage = %+v", resp.Usage)
		}
	})

	t.Run("streaming split tool tag never leaks tag markup into text_delta", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "split_tag")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"max_tokens":64,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"pwd"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		sse := rec.Body.String()
		if strings.Contains(sse, "ccmorph_tool_call_") {
			t.Fatalf("internal tool tag leaked into SSE stream:\n%s", sse)
		}
		if !strings.Contains(sse, `"type":"tool_use"`) || !strings.Contains(sse, `"name":"Bash"`) {
			t.Fatalf("missing tool_use block in SSE:\n%s", sse)
		}
		if !strings.Contains(sse, `"stop_reason":"tool_use"`) {
			t.Fatalf("missing stop_reason tool_use in SSE:\n%s", sse)
		}
		if !strings.Contains(sse, `"text":"Hello "`) {
			t.Fatalf("expected leading prose text_delta in SSE:\n%s", sse)
		}
	})

	t.Run("streaming prose + parallel tool calls emit indexed blocks", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "prose_and_parallel")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"max_tokens":64,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"read both"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		sse := rec.Body.String()
		if strings.Count(sse, `"type":"tool_use"`) != 2 {
			t.Fatalf("expected 2 parallel tool_use blocks, got:\n%s", sse)
		}
		if !strings.Contains(sse, `"cache_read_input_tokens":200`) {
			t.Fatalf("expected cache_read_input_tokens in message_delta:\n%s", sse)
		}
	})
}

// TestStopRuleGoldenParityStreamingAndNonStreaming pins the single
// stop-reason / tool-parse rule: the same upstream text, tools and stop
// sequences driven through the streaming turn (chunked deltas and a
// result-only turn) and through the non-streaming builder must yield the
// same ordered visible blocks and the same stop_reason/stop_sequence.
// Rows include tool-call-then-stop-sequence, stop-before-tool, stop-only,
// unclosed-tag, and a plain end_turn baseline (issue #1338).
func TestStopRuleGoldenParityStreamingAndNonStreaming(t *testing.T) {
	const tag = "ccmorph_tool_call_golden"
	allowed := map[string]bool{"Read": true, "Bash": true}
	open := "<" + tag + ">"
	closed := func(payload string) string { return open + payload + "</" + tag + ">" }

	type golden struct {
		text       string
		blocks     []string
		stopReason string
		stopSeq    string
	}

	type turnCase struct {
		name     string
		tag      string
		response string
		stops    []string
		forbid   []string // substrings that must never reach the client
		want     golden
	}
	cases := []turnCase{
		{
			name:     "tool call then stop sequence",
			tag:      tag,
			response: "working\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n\nHuman: trailing\n",
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"Human:", "trailing"},
			want: golden{
				text:       "working\n",
				blocks:     []string{"text:working\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "stop sequence before tool tag",
			tag:      tag,
			response: "hello STOP then " + closed(`{"name":"Read","input":{}}`),
			stops:    []string{"STOP"},
			forbid:   []string{"STOP", "then"},
			want: golden{
				text:       "hello ",
				blocks:     []string{"text:hello "},
				stopReason: "stop_sequence",
				stopSeq:    "STOP",
			},
		},
		{
			name:     "stop sequence only",
			tag:      tag,
			response: "first part STOP trailing ignored",
			stops:    []string{"STOP"},
			forbid:   []string{"STOP", "ignored"},
			want: golden{
				text:       "first part ",
				blocks:     []string{"text:first part "},
				stopReason: "stop_sequence",
				stopSeq:    "STOP",
			},
		},
		{
			name:     "unclosed tag stays verbatim prose",
			tag:      tag,
			response: "trailing " + open + `{"name":"Read"`,
			stops:    nil,
			want: golden{
				text:       "trailing " + open + `{"name":"Read"`,
				blocks:     []string{"text:trailing " + open + `{"name":"Read"`},
				stopReason: "end_turn",
			},
		},
		{
			name:     "plain end_turn",
			tag:      tag,
			response: "no tools here",
			stops:    nil,
			want: golden{
				text:       "no tools here",
				blocks:     []string{"text:no tools here"},
				stopReason: "end_turn",
			},
		},
		{
			name:     "stop sequence with no tool tag declared",
			tag:      "",
			response: "first STOP rest",
			stops:    []string{"STOP"},
			forbid:   []string{"STOP", "rest"},
			want: golden{
				text:       "first ",
				blocks:     []string{"text:first "},
				stopReason: "stop_sequence",
				stopSeq:    "STOP",
			},
		},
		{
			name:     "earliest of several stop sequences wins",
			tag:      "",
			response: "x AA y STOP z",
			stops:    []string{"STOP", "AA"},
			forbid:   []string{"AA", "STOP", "y", "z"},
			want: golden{
				text:       "x ",
				blocks:     []string{"text:x "},
				stopReason: "stop_sequence",
				stopSeq:    "AA",
			},
		},
		{
			name:     "stop sequence inside a malformed tag truncates there",
			tag:      tag,
			response: open + "bad STOP json}</" + tag + ">",
			stops:    []string{"STOP"},
			forbid:   []string{"STOP", "json"},
			want: golden{
				text:       open + "bad ",
				blocks:     []string{"text:" + open + "bad "},
				stopReason: "stop_sequence",
				stopSeq:    "STOP",
			},
		},
		{
			// The stop "\n\nHuman:" begins on the newline that ends the
			// closing ``` line, so stripping the fence line first hides
			// the stop from the next scan. Regression: the trailing text
			// must never reach the client on any path.
			name:     "closing fence then stop straddling the fence newline",
			tag:      tag,
			response: "working\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n\nHuman: trailing",
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"Human:", "trailing", "```"},
			want: golden{
				text:       "working\n",
				blocks:     []string{"text:working\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "stop starts just after a consumed closing fence",
			tag:      tag,
			response: "working\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\nSTOP tail",
			stops:    []string{"STOP"},
			forbid:   []string{"STOP", "tail", "```"},
			want: golden{
				text:       "working\n",
				blocks:     []string{"text:working\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "closing fence alone is consumed after the call",
			tag:      tag,
			response: "working\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n",
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"```"},
			want: golden{
				text:       "working\n",
				blocks:     []string{"text:working\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			// Backticks that can never become a closing fence line (text
			// follows them without a line break) must not be held back:
			// the next tool call still streams.
			name:     "backtick noise between two calls is not a fence",
			tag:      tag,
			response: "a " + closed(`{"name":"Read","input":{}}`) + "```" + closed(`{"name":"Bash","input":{"cmd":"ls"}}`),
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"```"},
			want: golden{
				text:       "a ",
				blocks:     []string{"text:a ", `tool:Read:{}`, `tool:Bash:{"cmd":"ls"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "stop inside a valid call payload",
			tag:      tag,
			response: "checking\n" + closed(`{"name":"Read","input":{"path":"STOP.txt"}}`),
			stops:    []string{"STOP"},
			want: golden{
				text:       "checking\n",
				blocks:     []string{"text:checking\n", `tool:Read:{"path":"STOP.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "stop begins inside the open tag",
			tag:      tag,
			response: "hi " + closed(`{"name":"Read","input":{"path":"a.txt"}}`),
			stops:    []string{"<cc"},
			want: golden{
				text:       "hi ",
				blocks:     []string{"text:hi ", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "stop strictly inside the open tag",
			tag:      tag,
			response: "hi " + closed(`{"name":"Read","input":{"path":"a.txt"}}`),
			stops:    []string{"morph"},
			want: golden{
				text:       "hi ",
				blocks:     []string{"text:hi ", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "empty stop-sequence entries are skipped",
			tag:      tag,
			response: "keep STOP drop",
			stops:    []string{"", "STOP", ""},
			forbid:   []string{"STOP", "drop"},
			want: golden{
				text:       "keep ",
				blocks:     []string{"text:keep "},
				stopReason: "stop_sequence",
				stopSeq:    "STOP",
			},
		},
		{
			name:     "disallowed tag stays verbatim prose and scanning continues",
			tag:      tag,
			response: "pre " + closed(`{"name":"Unknown","input":{}}`) + " mid " + closed(`{"name":"Read","input":{"path":"a.txt"}}`),
			stops:    nil,
			want: golden{
				text:       "pre " + closed(`{"name":"Unknown","input":{}}`) + " mid ",
				blocks:     []string{"text:pre " + closed(`{"name":"Unknown","input":{}}`) + " mid ", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "completed empty fence line before tool tag",
			tag:      tag,
			response: "a\n```\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n",
			stops:    nil,
			forbid:   []string{"```"},
			want: golden{
				text:       "a\n",
				blocks:     []string{"text:a\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "completed info fence line before tool tag",
			tag:      tag,
			response: "a\n```json\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n",
			stops:    nil,
			forbid:   []string{"```", "json"},
			want: golden{
				text:       "a\n",
				blocks:     []string{"text:a\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "completed empty fence line before tool tag then stop",
			tag:      tag,
			response: "a\n```\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n\nHuman: trailing",
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"```", "Human:", "trailing"},
			want: golden{
				text:       "a\n",
				blocks:     []string{"text:a\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "completed info fence line before tool tag then stop",
			tag:      tag,
			response: "a\n```json\n" + closed(`{"name":"Read","input":{"path":"a.txt"}}`) + "\n```\n\nHuman: trailing",
			stops:    []string{"\n\nHuman:"},
			forbid:   []string{"```", "json", "Human:", "trailing"},
			want: golden{
				text:       "a\n",
				blocks:     []string{"text:a\n", `tool:Read:{"path":"a.txt"}`},
				stopReason: "tool_use",
			},
		},
		{
			name:     "fence line followed by ordinary prose is not lost",
			tag:      tag,
			response: "before\n```json\n{\"k\":1}\n```\nafter",
			stops:    nil,
			want: golden{
				text:       "before\n```json\n{\"k\":1}\n```\nafter",
				blocks:     []string{"text:before\n```json\n{\"k\":1}\n```\nafter"},
				stopReason: "end_turn",
			},
		},
		{
			name:     "trailing fence line at end of prose is not lost",
			tag:      tag,
			response: "before\n```json\n",
			stops:    nil,
			want: golden{
				text:       "before\n```json\n",
				blocks:     []string{"text:before\n```json\n"},
				stopReason: "end_turn",
			},
		},
	}

	// sseGolden rebuilds visible blocks from the SSE events a streamTurn wrote.
	sseGolden := func(t *testing.T, sse string) golden {
		t.Helper()
		var g golden
		kinds := map[int]string{}
		names := map[int]string{}
		texts := map[int]*strings.Builder{}
		inputs := map[int]*strings.Builder{}
		maxIdx := -1
		for _, chunk := range strings.Split(sse, "\n\n") {
			_, data, ok := strings.Cut(chunk, "\ndata: ")
			if !ok {
				continue
			}
			var ev struct {
				Type         string `json:"type"`
				Index        *int   `json:"index"`
				ContentBlock *struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta struct {
					Type         string `json:"type"`
					Text         string `json:"text"`
					PartialJSON  string `json:"partial_json"`
					StopReason   string `json:"stop_reason"`
					StopSequence any    `json:"stop_sequence"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("undecodable SSE data %q: %v", data, err)
			}
			switch ev.Type {
			case "content_block_start":
				idx := *ev.Index
				if idx > maxIdx {
					maxIdx = idx
				}
				kinds[idx] = ev.ContentBlock.Type
				names[idx] = ev.ContentBlock.Name
				texts[idx] = &strings.Builder{}
				inputs[idx] = &strings.Builder{}
			case "content_block_delta":
				idx := *ev.Index
				switch ev.Delta.Type {
				case "text_delta":
					texts[idx].WriteString(ev.Delta.Text)
				case "input_json_delta":
					inputs[idx].WriteString(ev.Delta.PartialJSON)
				}
			case "message_delta":
				g.stopReason = ev.Delta.StopReason
				switch seq := ev.Delta.StopSequence.(type) {
				case nil:
					g.stopSeq = ""
				case string:
					g.stopSeq = seq
				default:
					t.Fatalf("stop_sequence = %#v", ev.Delta.StopSequence)
				}
			}
		}
		var all strings.Builder
		for idx := 0; idx <= maxIdx; idx++ {
			switch kinds[idx] {
			case "text":
				txt := texts[idx].String()
				if txt == "" {
					continue
				}
				all.WriteString(txt)
				g.blocks = append(g.blocks, "text:"+txt)
			case "tool_use":
				g.blocks = append(g.blocks, "tool:"+names[idx]+":"+inputs[idx].String())
			}
		}
		g.text = all.String()
		return g
	}

	streamGolden := func(t *testing.T, tc turnCase, chunked bool) golden {
		t.Helper()
		rec := httptest.NewRecorder()
		s := newStreamTurn(rec, "msg_parity", "model-parity", tc.tag, allowed, tc.stops, false)
		if chunked {
			for i := 0; i < len(tc.response); i += 3 {
				end := min(i+3, len(tc.response))
				s.delta(tc.response[i:end])
			}
		}
		s.done(Result{Response: tc.response})
		return sseGolden(t, rec.Body.String())
	}

	nonStreamGolden := func(t *testing.T, tc turnCase) golden {
		t.Helper()
		msg := anthropicMessageWithTools("msg_parity", "model-parity", Result{Response: tc.response}, tc.tag, allowed, tc.stops, false)
		var g golden
		blocks, _ := msg["content"].([]map[string]any)
		var all strings.Builder
		for _, b := range blocks {
			switch b["type"] {
			case "text":
				txt, _ := b["text"].(string)
				if txt == "" {
					continue
				}
				all.WriteString(txt)
				g.blocks = append(g.blocks, "text:"+txt)
			case "tool_use":
				input, _ := b["input"].(json.RawMessage)
				g.blocks = append(g.blocks, "tool:"+b["name"].(string)+":"+string(input))
			}
		}
		g.text = all.String()
		g.stopReason, _ = msg["stop_reason"].(string)
		switch seq := msg["stop_sequence"].(type) {
		case nil:
			g.stopSeq = ""
		case string:
			g.stopSeq = seq
		default:
			t.Fatalf("stop_sequence = %#v", msg["stop_sequence"])
		}
		return g
	}

	eq := func(a, b golden) bool {
		return a.text == b.text && strings.Join(a.blocks, "\x00") == strings.Join(b.blocks, "\x00") &&
			a.stopReason == b.stopReason && a.stopSeq == b.stopSeq
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunked := streamGolden(t, tc, true)
			resultOnly := streamGolden(t, tc, false)
			nonStream := nonStreamGolden(t, tc)
			if !eq(chunked, tc.want) {
				t.Errorf("chunked streaming = %+v, want %+v", chunked, tc.want)
			}
			if !eq(resultOnly, tc.want) {
				t.Errorf("result-only streaming = %+v, want %+v", resultOnly, tc.want)
			}
			if !eq(nonStream, tc.want) {
				t.Errorf("non-streaming = %+v, want %+v", nonStream, tc.want)
			}
			if !eq(chunked, nonStream) {
				t.Errorf("streaming and non-streaming diverge: chunked=%+v non-stream=%+v", chunked, nonStream)
			}
			for _, want := range tc.forbid {
				if strings.Contains(chunked.text, want) {
					t.Errorf("chunked streaming leaked %q into %q", want, chunked.text)
				}
				if strings.Contains(nonStream.text, want) {
					t.Errorf("non-streaming leaked %q into %q", want, nonStream.text)
				}
			}
		})
	}
}

func TestStopSequencesAndCLIOptions(t *testing.T) {
	t.Run("streaming stop_sequences truncates cleanly", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "stop_seq")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"stop_sequences":["END_HERE"],"messages":[{"role":"user","content":"go"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		sse := rec.Body.String()
		if strings.Contains(sse, "trailing ignored") || strings.Contains(sse, "END_HERE\",\"type\"") {
			t.Fatalf("stop sequence text leaked into stream:\n%s", sse)
		}
		if !strings.Contains(sse, `"stop_reason":"stop_sequence"`) || !strings.Contains(sse, `"stop_sequence":"END_HERE"`) {
			t.Fatalf("missing stop_sequence metadata:\n%s", sse)
		}
	})

	t.Run("argv passes --disable-slash-commands, stripped [1m] model, --effort on bare model, --json-schema, and isolated WorkDir", func(t *testing.T) {
		agy, dir := toolRespondingAgy(t, "plain")
		workDir := t.TempDir()
		s := &Server{Agy: agy, WorkDir: workDir}
		body := `{
			"model":"model-beta[1m]",
			"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}},
			"messages":[{"role":"user","content":"/status check"}]
		}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		args := stubArgv(t, dir)
		if !hasPair(args, "--model", "model-beta") {
			t.Fatalf("argv = %v, want [1m] stripped from --model", args)
		}
		if !hasPair(args, "--effort", "high") {
			t.Fatalf("argv = %v, want --effort high for bare model", args)
		}
		if !hasPair(args, "--json-schema", `{"type":"object","properties":{"ok":{"type":"boolean"}}}`) {
			t.Fatalf("argv = %v, want compact --json-schema", args)
		}
		foundDisableSlash := false
		for _, a := range args {
			if a == "--disable-slash-commands" {
				foundDisableSlash = true
			}
		}
		if !foundDisableSlash {
			t.Fatalf("argv = %v, want --disable-slash-commands", args)
		}
		if !hasPair(args, "--settings", `{"toolPermission":"strict"}`) {
			t.Fatalf("argv = %v, want --settings strict toolPermission", args)
		}
		gotCwd, err := filepath.EvalSymlinks(strings.TrimSpace(readStubFile(t, dir, "cwd")))
		if err != nil {
			t.Fatal(err)
		}
		wantCwd, err := filepath.EvalSymlinks(workDir)
		if err != nil {
			t.Fatal(err)
		}
		if gotCwd != wantCwd {
			t.Fatalf("agy cwd = %q, want isolated WorkDir %q", gotCwd, wantCwd)
		}
	})

	t.Run("suffixed model omits effort so agy does not reject conflicting effort", func(t *testing.T) {
		agy, dir := toolRespondingAgy(t, "plain")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","output_config":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if acpLog := readStubFile(t, dir, "acp.jsonl"); strings.Contains(acpLog, "thought_level") {
			t.Fatalf("acp log = %s, suffixed model must not set thought_level", acpLog)
		}
	})
}

func TestLiveToolInputJSONDeltaStreaming(t *testing.T) {
	toolsJSON := `[{"name":"Write","description":"Write file","input_schema":{"type":"object"}},{"name":"Bash","description":"Run shell","input_schema":{"type":"object"}}]`

	t.Run("streams input_json_delta incrementally across chunks with brace inside string", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "stream_chunks")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"write"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		sse := rec.Body.String()
		var deltas []string
		for _, chunk := range strings.Split(sse, "\n\n") {
			for _, line := range strings.Split(chunk, "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				var ev struct {
					Delta struct {
						Type        string `json:"type"`
						PartialJSON string `json:"partial_json"`
					} `json:"delta"`
				}
				if json.Unmarshal([]byte(data), &ev) == nil && ev.Delta.Type == "input_json_delta" {
					deltas = append(deltas, ev.Delta.PartialJSON)
				}
			}
		}
		if len(deltas) < 2 {
			t.Fatalf("expected >= 2 incremental input_json_delta chunks, got %d (%v)\nSSE:\n%s", len(deltas), deltas, sse)
		}
		var parsed map[string]string
		joined := strings.Join(deltas, "")
		if err := json.Unmarshal([]byte(joined), &parsed); err != nil {
			t.Fatalf("joined partial_json %q is invalid JSON: %v", joined, err)
		}
		if parsed["path"] != "a.go" || parsed["content"] != "hello } world" {
			t.Fatalf("parsed tool input = %+v", parsed)
		}
		if !strings.Contains(sse, `"stop_reason":"tool_use"`) {
			t.Fatalf("missing stop_reason tool_use:\n%s", sse)
		}
	})

	t.Run("input-before-name shape falls back cleanly to parseToolResponse", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "input_first_fallback")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"ls"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		sse := rec.Body.String()
		if !strings.Contains(sse, `"name":"Bash"`) || !strings.Contains(sse, `\"command\":\"ls\"`) || !strings.Contains(sse, `"stop_reason":"tool_use"`) {
			t.Fatalf("fallback tool call missing:\n%s", sse)
		}
	})
}

func TestCountTokensEndpoint(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript), Key: "test-key"}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"model-beta-high","messages":[{"role":"user","content":"hello world"}]}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("without key: status %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"model-beta-high","system":"be brief","messages":[{"role":"user","content":"hello world"}],"tools":[{"name":"Bash"}]}`))
	req.Header.Set("x-api-key", "test-key")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("with key: status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.InputTokens <= 0 {
		t.Fatalf("count_tokens response = %s", rec.Body.String())
	}
}

func TestErrorClassificationMapsToAnthropicStatuses(t *testing.T) {
	cases := []struct {
		name       string
		stderr     string
		wantStatus int
		wantType   string
	}{
		{
			"RESOURCE_EXHAUSTED becomes 429 rate_limit_error",
			`error: Individual quota reached. AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED"}`,
			http.StatusTooManyRequests, "rate_limit_error",
		},
		{
			"UNAUTHENTICATED becomes 401 authentication_error",
			`You are not logged into Antigravity. AGY_ERROR: {"short_error":"UNAUTHENTICATED"}`,
			http.StatusUnauthorized, "authentication_error",
		},
		{
			"unknown model becomes 400 invalid_request_error",
			`error: unknown model "does-not-exist"`,
			http.StatusBadRequest, "invalid_request_error",
		},
		{
			"unsupported ACP thought_level becomes 400 invalid_request_error",
			`Thinking level "max" is not offered for model "Claude Sonnet 5.5"`,
			http.StatusBadRequest, "invalid_request_error",
		},
		{
			"UNAVAILABLE becomes 529 overloaded_error",
			`AGY_ERROR: {"short_error":"UNAVAILABLE"}`,
			529, "overloaded_error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agy := fakeAgy(t, "printf '%s\\n' '"+tc.stderr+"' >&2; exit 1")
			s := &Server{Agy: agy}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"type":"`+tc.wantType+`"`) {
				t.Fatalf("body = %s, want error type %q", rec.Body.String(), tc.wantType)
			}
		})
	}
}

func TestModelsEndpointCachesWithinTTL(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	agy := fakeAgy(t, `printf x >> "`+counter+`"; printf 'model-alpha-high\tModel Alpha (High)\n'`)
	s := &Server{Agy: agy, ModelsTTL: time.Minute}
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d status %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	b, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 1 {
		t.Fatalf("agy models invoked %d times within TTL, want 1", len(b))
	}
}

func TestBuildMessagesPromptAppendsToolFooter(t *testing.T) {
	s := &Server{}
	tools := make([]toolDef, 0, 32)
	for i := 0; i < 30; i++ {
		tools = append(tools, toolDef{Name: "mcp__srv__tool_" + string(rune('a'+(i%26)))})
	}
	tools = append(tools, toolDef{Name: "Agent"}, toolDef{Name: "StructuredOutput"})
	req := messagesRequest{
		System:   "long system prompt",
		Messages: []message{{Role: "user", Content: "compute 6*7"}},
		Tools:    tools,
		ToolChoice: &toolChoice{
			Type: "any",
		},
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil || !pt.hasActiveTools {
		t.Fatalf("buildMessagesPrompt err=%v hasTools=%v", err, pt.hasActiveTools)
	}
	prompt, tag := pt.prompt, pt.tag
	idxMsg := strings.Index(prompt, "compute 6*7")
	idxFooter := strings.Index(prompt, "[Anthropic API Bridge Reminder:")
	if idxMsg < 0 || idxFooter <= idxMsg {
		t.Fatalf("footer must appear after user message; msg=%d footer=%d", idxMsg, idxFooter)
	}
	footer := prompt[idxFooter:]
	for _, want := range []string{"Agent", "StructuredOutput", "<" + tag + ">", "+5 more declared above", "REQUIRED: You MUST invoke at least one of the available client tools"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("footer missing %q: %s", want, footer)
		}
	}
}
