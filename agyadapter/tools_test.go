package agyadapter

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolRespondingAgy writes a shell stub that handles `agy acp --stdio`,
// extracting the per-turn nonce tag from the incoming prompt and emitting the requested shape.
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

	t.Run("unclosed tag with complete payload at end of turn becomes tool_use", func(t *testing.T) {
		raw := "Let me read.\n<" + tag + `>{"name":"Read","input":{"file_path":"/tmp/a.txt","limit":150}}`
		prose, calls := parseToolResponse(raw, tag, allowed)
		if prose != "Let me read." {
			t.Fatalf("prose = %q, want %q", prose, "Let me read.")
		}
		if len(calls) != 1 || calls[0].Name != "Read" || string(calls[0].Input) != `{"file_path":"/tmp/a.txt","limit":150}` {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("unclosed tag with truncated JSON stays prose", func(t *testing.T) {
		raw := "Start <" + tag + `>{"name":"Read","input":{"file_path":"/tmp/half`
		prose, calls := parseToolResponse(raw, tag, allowed)
		if len(calls) != 0 || prose != raw {
			t.Fatalf("prose=%q calls=%+v, want untouched prose and 0 calls", prose, calls)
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
		_, _, _, err := resolveActiveTools([]toolDef{{Name: "Bash"}}, &toolChoice{Type: "tool", Name: "Missing"})
		if err == nil {
			t.Fatal("expected error for unknown tool_choice.name")
		}
	})

	t.Run("per-session tool tag has 64-bit entropy and differs across sessions", func(t *testing.T) {
		t1 := newToolTag()
		t2 := newToolTag()
		if !strings.HasPrefix(t1, "ccmorph_tool_call_") || len(t1) != len("ccmorph_tool_call_")+16 {
			t.Fatalf("unexpected tool tag shape: %q", t1)
		}
		if t1 == t2 {
			t.Fatalf("expected distinct per-session tool tags, got %q twice", t1)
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

	t.Run("ACP strips [1m] model, sets thought_level on bare model, injects json_schema prompt, and isolates WorkDir", func(t *testing.T) {
		agy, dir := toolRespondingAgy(t, "plain")
		workDir := t.TempDir()
		s := &Server{Agy: agy, WorkDir: workDir}
		t.Cleanup(s.Close)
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
		acpLog := readStubFile(t, dir, "acp.jsonl")
		if !strings.Contains(acpLog, `"modelId":"model-beta"`) {
			t.Fatalf("acp log missing stripped modelId=model-beta:\n%s", acpLog)
		}
		if !strings.Contains(acpLog, `"configId":"thought_level"`) || !strings.Contains(acpLog, `"value":"high"`) {
			t.Fatalf("acp log missing thought_level=high:\n%s", acpLog)
		}
		if !strings.Contains(acpLog, `\"type\":\"object\",\"properties\":{\"ok\":{\"type\":\"boolean\"}}`) {
			t.Fatalf("acp log missing compact json_schema instruction:\n%s", acpLog)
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

func TestSingleParserStreamingToolCallsAndKeepalive(t *testing.T) {
	toolsJSON := `[{"name":"Write","description":"Write file","input_schema":{"type":"object"}},{"name":"Bash","description":"Run shell","input_schema":{"type":"object"}}]`

	t.Run("buffers multi-chunk tool JSON with brace inside string until </tag> and emits validated tool_use", func(t *testing.T) {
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
		if len(deltas) != 1 {
			t.Fatalf("expected 1 validated input_json_delta chunk, got %d (%v)\nSSE:\n%s", len(deltas), deltas, sse)
		}
		var parsed map[string]string
		if err := json.Unmarshal([]byte(deltas[0]), &parsed); err != nil {
			t.Fatalf("partial_json %q is invalid JSON: %v", deltas[0], err)
		}
		if parsed["path"] != "a.go" || parsed["content"] != "hello } world" {
			t.Fatalf("parsed tool input = %+v", parsed)
		}
		if !strings.Contains(sse, `"stop_reason":"tool_use"`) {
			t.Fatalf("missing stop_reason tool_use:\n%s", sse)
		}
	})

	t.Run("input-before-name shape parses cleanly through the same single parser", func(t *testing.T) {
		agy, _ := toolRespondingAgy(t, "input_first_fallback")
		s := &Server{Agy: agy}
		t.Cleanup(s.Close)
		body := `{"model":"model-alpha-low","stream":true,"tools":` + toolsJSON + `,"messages":[{"role":"user","content":"ls"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		sse := rec.Body.String()
		if !strings.Contains(sse, `"name":"Bash"`) || !strings.Contains(sse, `\"command\":\"ls\"`) || !strings.Contains(sse, `"stop_reason":"tool_use"`) {
			t.Fatalf("tool call missing:\n%s", sse)
		}
	})

	t.Run("emits SSE ping keepalive while buffering inside <tag>", func(t *testing.T) {
		orig := ssePingInterval
		ssePingInterval = time.Millisecond
		t.Cleanup(func() { ssePingInterval = orig })

		rec := httptest.NewRecorder()
		tag := "ccmorph_tool_call_ping"
		turn := newStreamTurn(rec, "msg_ping", "m", tag, map[string]bool{"Write": true}, nil, false)
		turn.delta("<" + tag + `>{"name":"Write","input":{"path":"a.go","content":"part1`)
		time.Sleep(5 * time.Millisecond)
		turn.delta(`mid`)
		turn.delta(`part2"}}</` + tag + ">")
		turn.finishBlocks(Result{})
		if !strings.Contains(rec.Body.String(), "event: ping\ndata: {\"type\":\"ping\"}\n\n") {
			t.Fatalf("expected SSE ping keepalive while buffering tool call:\n%s", rec.Body.String())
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

func TestStreamTurnInterleavedThoughtDuringToolInputDoesNotCorruptTool(t *testing.T) {
	rec := httptest.NewRecorder()
	tag := "ccmorph_tool_call_test"
	turn := newStreamTurn(rec, "msg_1", "m", tag, map[string]bool{"Write": true}, nil, true)

	turn.delta(`<` + tag + `>{"name":"Write","input":{"path":"a.go",`)
	turn.thought("interleaved reasoning chunk")
	turn.delta(`"content":"hello"}}</` + tag + `>`)
	stopReason, _ := turn.finishBlocks(Result{Thought: "interleaved reasoning chunk"})

	if stopReason != "tool_use" {
		t.Fatalf("stopReason = %q, want tool_use", stopReason)
	}
	if len(turn.emitted) != 1 {
		t.Fatalf("emitted blocks = %d, want 1: %#v", len(turn.emitted), turn.emitted)
	}
	blk, _ := turn.emitted[0].(map[string]any)
	inp, _ := blk["input"].(map[string]any)
	if inp["path"] != "a.go" || inp["content"] != "hello" {
		t.Fatalf("emitted tool input = %#v, want path=a.go content=hello", inp)
	}
}

func TestStreamTurnMissingCloseTagPreservesNextToolAndTrailingProse(t *testing.T) {
	tag := "ccmorph_tool_call_test"
	allowed := map[string]bool{"Read": true, "Grep": true}

	// Case 1: unclosed first <tag> before a valid second <tag>...</tag> keeps
	// the first literal and executes the second cleanly without swallowing it.
	rec1 := httptest.NewRecorder()
	t1 := newStreamTurn(rec1, "msg_1", "m", tag, allowed, nil, false)
	t1.delta(`<` + tag + `>{"name":"Read","input":{"path":"a.go"}}}` + "\n" + `<` + tag + `>{"name":"Grep","input":{"pattern":"ok"}}</` + tag + `>`)
	sr1, _ := t1.finishBlocks(Result{})
	if sr1 != "tool_use" || t1.emittedTools != 1 || !strings.Contains(rec1.Body.String(), `"name":"Grep"`) {
		t.Fatalf("missing </tag> before 2nd tool: stopReason=%q emittedTools=%d sse=%s", sr1, t1.emittedTools, rec1.Body.String())
	}

	// Case 2: unclosed <tag> followed by trailing prose stays prose (never
	// silently drops trailing text or emits a broken tool_use).
	rec2 := httptest.NewRecorder()
	t2 := newStreamTurn(rec2, "msg_2", "m", tag, allowed, nil, false)
	t2.delta(`<` + tag + `>{"name":"Read","input":{"path":"a.go"}}}` + "\nDone!")
	sr2, _ := t2.finishBlocks(Result{})
	if sr2 != "end_turn" || t2.emittedTools != 0 {
		t.Fatalf("unclosed tag should fall back to end_turn prose: stopReason=%q emittedTools=%d", sr2, t2.emittedTools)
	}
	if !strings.Contains(rec2.Body.String(), "Done!") {
		t.Fatalf("trailing prose dropped after unclosed tag: %s", rec2.Body.String())
	}
}

func TestResponseParserIncrementalTagScannerParity(t *testing.T) {
	tag := "ccmorph_tool_call_test"
	allowed := map[string]bool{"Write": true, "Read": true, "Grep": true}

	// Build a large (~64 KiB) streamed tool call with escaped quotes and
	// embedded closing-tag text inside the JSON string value.
	bigBody := strings.Repeat(`line with \"quote\" and </`+tag+`> literal text\n`, 1200)
	bigCall := "intro <" + tag + ">  \n{\"name\":\"Write\",\"input\":{\"path\":\"big.txt\",\"content\":\"" + bigBody + "\"}}  \n</" + tag + "> outro"

	cases := []struct {
		name      string
		raw       string
		chunkSize int
		wantTools int
	}{
		{
			name:      "large payload streamed in small chunks",
			raw:       bigCall,
			chunkSize: 13,
			wantTools: 1,
		},
		{
			name:      "raw newline in JSON string falls back without matching quoted tag",
			raw:       "<" + tag + ">{\"name\":\"Write\",\"input\":{\"content\":\"</" + tag + ">\nstill broken\"}} tail <stray </" + tag + "> after",
			chunkSize: 3,
			wantTools: 0,
		},
		{
			name:      "unexpected bytes after top-level brace fall back cleanly",
			raw:       "<" + tag + ">{\"name\":\"Read\",\"input\":{\"path\":\"a.go\"}}  extra <angle </" + tag + "> after",
			chunkSize: 3,
			wantTools: 0,
		},
		{
			name:      "non-object body with stray angle brackets and nested open tag",
			raw:       "<" + tag + ">not json <x <y <" + tag + ">{\"name\":\"Grep\",\"input\":{\"pattern\":\"ok\"}}</" + tag + ">",
			chunkSize: 3,
			wantTools: 1,
		},
		{
			name:      "valid unclosed call before nested open tag resets scanner",
			raw:       "<" + tag + ">{\"name\":\"Read\",\"input\":{\"path\":\"a.go\"}}  <" + tag + ">{\"name\":\"Grep\",\"input\":{\"pattern\":\"b\"}}</" + tag + ">",
			chunkSize: 2,
			wantTools: 2,
		},
	}

	collect := func(raw string, chunkSize int) (text string, calls []toolCall) {
		p := newResponseParser(tag, allowed, nil)
		var b strings.Builder
		emit := func(ev parsedEvent) {
			switch ev.kind {
			case parsedEventText:
				b.WriteString(ev.text)
			case parsedEventTool:
				calls = append(calls, ev.call)
			}
		}
		if chunkSize <= 0 {
			p.feed(raw, emit)
		} else {
			for i := 0; i < len(raw); i += chunkSize {
				end := i + chunkSize
				if end > len(raw) {
					end = len(raw)
				}
				p.feed(raw[i:end], emit)
			}
		}
		p.finish(emit, false)
		return b.String(), calls
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			batchText, batchCalls := collect(tc.raw, 0)
			streamText, streamCalls := collect(tc.raw, tc.chunkSize)
			if streamText != batchText {
				t.Fatalf("text mismatch:\nstream=%q\nbatch =%q", streamText, batchText)
			}
			if len(streamCalls) != tc.wantTools || len(batchCalls) != tc.wantTools {
				t.Fatalf("tool count stream=%d batch=%d want=%d", len(streamCalls), len(batchCalls), tc.wantTools)
			}
			for i := range batchCalls {
				if streamCalls[i].Name != batchCalls[i].Name {
					t.Fatalf("call[%d] name stream=%q batch=%q", i, streamCalls[i].Name, batchCalls[i].Name)
				}
				sb, _ := json.Marshal(streamCalls[i].Input)
				bb, _ := json.Marshal(batchCalls[i].Input)
				if string(sb) != string(bb) {
					t.Fatalf("call[%d] input mismatch:\nstream=%s\nbatch =%s", i, sb, bb)
				}
			}
		})
	}
}

// reassembleSSE parses raw Anthropic SSE output back into content blocks,
// stop_reason, and stop_sequence the same way Claude Code reconstructs a turn.
func reassembleSSE(t *testing.T, sse string) (blocks []any, stopReason string, stopSeq any) {
	t.Helper()
	type openBlk struct {
		kind     string
		id, name string
		buf      strings.Builder
	}
	var cur *openBlk
	for _, frame := range strings.Split(sse, "\n\n") {
		var event, data string
		for _, line := range strings.Split(frame, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		if data == "" {
			continue
		}
		switch event {
		case "content_block_start":
			var ev struct {
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("decode content_block_start: %v", err)
			}
			cur = &openBlk{kind: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
		case "content_block_delta":
			var ev struct {
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("decode content_block_delta: %v", err)
			}
			if cur != nil {
				switch ev.Delta.Type {
				case "text_delta":
					cur.buf.WriteString(ev.Delta.Text)
				case "thinking_delta":
					cur.buf.WriteString(ev.Delta.Thinking)
				case "input_json_delta":
					cur.buf.WriteString(ev.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			if cur == nil {
				continue
			}
			switch cur.kind {
			case "text":
				blocks = append(blocks, map[string]any{"type": "text", "text": cur.buf.String()})
			case "thinking":
				blocks = append(blocks, map[string]any{"type": "thinking", "thinking": cur.buf.String()})
			case "tool_use":
				var inp any
				if err := json.Unmarshal([]byte(cur.buf.String()), &inp); err != nil {
					t.Fatalf("SSE tool_use JSON invalid (%q): %v", cur.buf.String(), err)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    cur.id,
					"name":  cur.name,
					"input": inp,
				})
			}
			cur = nil
		case "message_delta":
			var ev struct {
				Delta struct {
					StopReason   string `json:"stop_reason"`
					StopSequence any    `json:"stop_sequence"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("decode message_delta: %v", err)
			}
			stopReason = ev.Delta.StopReason
			stopSeq = ev.Delta.StopSequence
		}
	}
	return blocks, stopReason, stopSeq
}

// normalizeBlocks strips random toolu_ IDs and normalizes json.RawMessage so
// streaming and batch outputs can be compared structurally.
func normalizeBlocks(t *testing.T, blocks []any) string {
	t.Helper()
	var norm []any
	for _, raw := range blocks {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		cp := make(map[string]any, len(m))
		for k, v := range m {
			if k == "id" {
				cp[k] = "ID"
				continue
			}
			if rm, ok := v.(json.RawMessage); ok {
				var parsed any
				if err := json.Unmarshal(rm, &parsed); err == nil {
					v = parsed
				}
			}
			cp[k] = v
		}
		norm = append(norm, cp)
	}
	out, err := json.Marshal(norm)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestResponseParserChunkParityWithBatch(t *testing.T) {
	const tag = "ccmorph_tool_call_parity"
	allowed := map[string]bool{"Read": true, "Grep": true, "Write": true}
	stops := []string{"STOP_NOW"}

	cases := []struct {
		name string
		raw  string
	}{
		{"plain", "Just a plain answer."},
		{"empty", ""},
		{"fenced_tool", "Let me check.\n```xml\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\n"},
		{"spaced_fence", "Let me check.\n``` xml\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\n"},
		{"indented_fence", "Intro\n  ```json\n\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\nTail text"},
		{"parallel_tools", "Checking.\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n<" + tag + `>{"name":"Grep","arguments":{"pattern":"x"}}</` + tag + ">"},
		{"reversed_keys", "<" + tag + `>{"input":{"path":"b.go"},"name":"Read"}</` + tag + ">"},
		{"unclosed_before_valid", "<" + tag + `>{"name":"Read","input":{"path":"half` + "\n<" + tag + `>{"name":"Grep","input":{"pattern":"ok"}}</` + tag + ">"},
		{"unclosed_eof", "Start <" + tag + `>{"name":"Read","input":{"path":"half`},
		{"invalid_tool_name", "Before <" + tag + `>{"name":"Unknown","input":{}}</` + tag + "> after"},
		{"stop_before_tool", "Hello STOP_NOW <" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">"},
		{"stop_after_tool", "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + "> tail STOP_NOW ignored"},
		{"stop_after_fenced_tool", "```xml\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\nAFTER STOP_NOW ignored"},
		{"stop_inside_bad_tag", "Hi <" + tag + `>not-json STOP_NOW</` + tag + "> rest"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			batch, _ := buildAnthropicMessageWithToolsOpts("msg_b", "m", Result{Response: tc.raw}, tag, allowed, stops, false, false, false)
			batchRawBlocks := batch["content"].([]map[string]any)
			batchBlocks := make([]any, len(batchRawBlocks))
			for i, b := range batchRawBlocks {
				batchBlocks[i] = b
			}
			wantNorm := normalizeBlocks(t, batchBlocks)
			wantSR := batch["stop_reason"].(string)
			wantSS := batch["stop_sequence"]

			for _, step := range []int{1, 2, 7, len(tc.raw) + 1} {
				rec := httptest.NewRecorder()
				turn := newStreamTurn(rec, "msg_s", "m", tag, allowed, stops, false)
				for i := 0; i < len(tc.raw); i += step {
					end := min(i+step, len(tc.raw))
					turn.delta(tc.raw[i:end])
				}
				sr, ss := turn.finishBlocks(Result{Response: tc.raw})
				turn.finishMessage(Result{}, sr, ss)

				gotBlocks, gotSR, gotSS := reassembleSSE(t, rec.Body.String())
				gotNorm := normalizeBlocks(t, gotBlocks)
				if gotNorm != wantNorm || gotSR != wantSR || gotSS != wantSS {
					t.Fatalf("step=%d mismatch:\n  got:  blocks=%s sr=%q ss=%v\n  want: blocks=%s sr=%q ss=%v",
						step, gotNorm, gotSR, gotSS, wantNorm, wantSR, wantSS)
				}
			}
		})
	}
}

func TestStreamTurnSSEReassembledMessageDigestMatchesEmitted(t *testing.T) {
	const tag = "ccmorph_tool_call_digest"
	allowed := map[string]bool{"Read": true, "Grep": true}
	raw := "Thinking done.\n<" + tag + `>{"name":"Read","input":{"z":1,"a":"foo"}}</` + tag + ">\n<" + tag + `>{"name":"Grep","arguments":{"pattern":"bar"}}</` + tag + ">\nTrailing note."

	rec := httptest.NewRecorder()
	turn := newStreamTurn(rec, "msg_d", "m", tag, allowed, nil, true)
	turn.thought("step 1 reasoning")
	for i := 0; i < len(raw); i += 5 {
		end := min(i+5, len(raw))
		turn.delta(raw[i:end])
	}
	sr, ss := turn.finishBlocks(Result{Thought: "step 1 reasoning", Response: raw})
	turn.finishMessage(Result{}, sr, ss)

	reassembled, _, _ := reassembleSSE(t, rec.Body.String())
	gotDigest := messageDigest(message{Role: "assistant", Content: reassembled})
	wantDigest := messageDigest(message{Role: "assistant", Content: turn.emitted})
	if gotDigest != wantDigest {
		t.Fatalf("SSE reassembled messageDigest != turn.emitted digest\nreassembled=%#v\nemitted=%#v", reassembled, turn.emitted)
	}
}

func TestStreamTurnFinishBlocksAppliesStopSequencesBeforeTools(t *testing.T) {
	tag := "ccmorph_tool_call_test"
	allowed := map[string]bool{"Read": true}

	// Terminal-only response (!sawDelta) with stop sequence before tool tag.
	rec := httptest.NewRecorder()
	turn := newStreamTurn(rec, "msg_1", "m", tag, allowed, []string{"STOP"}, false)
	sr, seq := turn.finishBlocks(Result{
		Response: `hello STOP <` + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + `>`,
	})
	if sr != "stop_sequence" || seq != "STOP" || turn.emittedTools != 0 {
		t.Fatalf("got stopReason=%q stopSeq=%v emittedTools=%d, want stop_sequence/STOP/0", sr, seq, turn.emittedTools)
	}
	if strings.Contains(rec.Body.String(), `"type":"tool_use"`) {
		t.Fatalf("tool call after stop sequence should not be emitted: %s", rec.Body.String())
	}
}

// parseToolResponse is a test helper that feeds a whole response through
// responseParser and collects its prose and decoded tool calls.
func parseToolResponse(text, tag string, allowed map[string]bool) (string, []toolCall) {
	if tag == "" || len(allowed) == 0 {
		return text, nil
	}
	var (
		prose strings.Builder
		calls []toolCall
	)
	p := newResponseParser(tag, allowed, nil)
	handle := func(ev parsedEvent) {
		switch ev.kind {
		case parsedEventText:
			prose.WriteString(ev.text)
		case parsedEventTool:
			calls = append(calls, ev.call)
		}
	}
	p.feed(text, handle)
	p.finish(handle, false)
	if len(calls) == 0 {
		return text, nil
	}
	return strings.TrimSpace(prose.String()), calls
}

func TestActiveToolsRejectsEmptyToolChoiceNameAndAuthorizedRequiresBearer(t *testing.T) {
	tools := []toolDef{{Name: "Read"}}
	if _, _, _, err := resolveActiveTools(tools, &toolChoice{Type: "tool", Name: ""}); err == nil {
		t.Fatalf("resolveActiveTools accepted tool_choice type=tool with empty name")
	}

	s := &Server{Key: "secret-key"}
	reqBare := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	reqBare.Header.Set("Authorization", "secret-key")
	if s.authorized(reqBare) {
		t.Fatalf("authorized accepted Authorization without Bearer prefix")
	}
	reqBearer := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	reqBearer.Header.Set("Authorization", "Bearer secret-key")
	if !s.authorized(reqBearer) {
		t.Fatalf("authorized rejected valid Bearer token")
	}
	reqAPIKey := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	reqAPIKey.Header.Set("x-api-key", "secret-key")
	if !s.authorized(reqAPIKey) {
		t.Fatalf("authorized rejected valid x-api-key")
	}
}

func TestParserAndProtocolHardening(t *testing.T) {
	t.Run("stop_sequences checked before consumeLeadingFenceClose after tool", func(t *testing.T) {
		const tag = "ccmorph_tool_call_stop"
		allowed := map[string]bool{"Read": true}
		raw := "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\nAFTER"
		for _, seq := range []string{"\n", "```"} {
			msg, stopped := buildAnthropicMessageWithToolsOpts("msg_1", "m", Result{Response: raw}, tag, allowed, []string{seq}, false, false, false)
			rawJSON, _ := json.Marshal(msg)
			if !stopped || strings.Contains(string(rawJSON), "AFTER") {
				t.Fatalf("seq=%q: expected stopped=true and AFTER truncated, got stopped=%v msg=%s", seq, stopped, rawJSON)
			}
		}
	})

	t.Run("empty messages rejected with 400 even when system and tools present", func(t *testing.T) {
		s := &Server{Agy: fakeAgy(t, okScript)}
		body := `{"model":"claude-opus-5-5","system":"be helpful","tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty messages status = %d, want 400: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("resolveActiveTools validates tool_choice when tools empty or type unknown", func(t *testing.T) {
		if _, _, _, err := resolveActiveTools(nil, &toolChoice{Type: "any"}); err == nil {
			t.Fatal("expected error for tool_choice=any with no tools")
		}
		if _, _, _, err := resolveActiveTools(nil, &toolChoice{Type: "tool", Name: "Read"}); err == nil {
			t.Fatal("expected error for tool_choice=tool with no tools")
		}
		if _, _, _, err := resolveActiveTools([]toolDef{{Name: "Read"}}, &toolChoice{Type: "bogus"}); err == nil {
			t.Fatal("expected error for unknown tool_choice.type")
		}
		if got, allowed, _, err := resolveActiveTools(nil, &toolChoice{Type: "auto"}); err != nil || len(got) != 0 || len(allowed) != 0 {
			t.Fatalf("tool_choice=auto with no tools: got=%v allowed=%v err=%v", got, allowed, err)
		}
	})

	t.Run("classifyAgyError maps -32602 with data and trailing text after AGY_ERROR", func(t *testing.T) {
		rpcErr := &acpRPCError{Code: -32602, Message: "Invalid params", Data: json.RawMessage(`{"field":"modelId"}`)}
		if !strings.Contains(rpcErr.Error(), `"field":"modelId"`) {
			t.Fatalf("acpRPCError.Error() dropped data: %q", rpcErr.Error())
		}
		if status, typ := classifyAgyError(rpcErr); status != http.StatusBadRequest || typ != "invalid_request_error" {
			t.Fatalf("-32602 classified as %d/%s, want 400/invalid_request_error", status, typ)
		}
		trailErr := errors.New(`quota hit AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED"} (retry later)`)
		if status, typ := classifyAgyError(trailErr); status != http.StatusTooManyRequests || typ != "rate_limit_error" {
			t.Fatalf("trailing AGY_ERROR classified as %d/%s, want 429/rate_limit_error", status, typ)
		}
	})

	t.Run("streamTurn emits empty text block even after ping-only message_start", func(t *testing.T) {
		rec := httptest.NewRecorder()
		turn := newStreamTurn(rec, "msg_empty", "m", "", nil, nil, false)
		turn.beginMessage()
		sr, _ := turn.finishBlocks(Result{})
		turn.finishMessage(Result{}, sr, nil)
		sse := rec.Body.String()
		if !strings.Contains(sse, `"type":"content_block_start"`) || !strings.Contains(sse, `"type":"content_block_stop"`) {
			t.Fatalf("expected fallback empty text block after ping-only message_start:\n%s", sse)
		}
	})

	t.Run("document content-block source extracts nested text", func(t *testing.T) {
		content := []any{
			map[string]any{
				"type": "document",
				"source": map[string]any{
					"type": "content",
					"content": []any{
						map[string]any{"type": "text", "text": "nested doc line"},
					},
				},
			},
		}
		var media []mediaAttachment
		got := flattenContent(content, &media, nil)
		if !strings.Contains(got, "nested doc line") {
			t.Fatalf("document content source not flattened: %q", got)
		}
	})

	t.Run("server tool, compaction, and future content blocks render legibly while thinking stays silent", func(t *testing.T) {
		content := []any{
			map[string]any{"type": "compaction", "content": "condensed prior state"},
			map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_search", "input": map[string]any{"query": "x"}},
			map[string]any{"type": "web_search_tool_result", "tool_use_id": "srvtoolu_1", "content": []any{map[string]any{"type": "web_search_result", "title": "Docs", "url": "https://example.test"}}},
			map[string]any{"type": "future_block", "text": "future text payload"},
			map[string]any{"type": "thinking", "thinking": "internal reasoning", "signature": "sig"},
			map[string]any{"type": "text", "text": "visible answer"},
			"not-an-object",
		}
		got := flattenContent(content, nil, nil)
		for _, want := range []string{
			"[compaction summary]\ncondensed prior state",
			`[server_tool_use web_search id=srvtoolu_1 {"query":"x"}]`,
			"[web_search_tool_result tool_use_id=srvtoolu_1]",
			"https://example.test",
			"[future_block] future text payload",
			"visible answer",
			"[unknown content block omitted: not an object]",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("flattened content missing %q: %q", want, got)
			}
		}
		if strings.Contains(got, "internal reasoning") {
			t.Fatalf("thinking must stay silent, got: %q", got)
		}
	})

	t.Run("mapUpstreamStopReason maps max_tokens and refusal", func(t *testing.T) {
		if got := mapUpstreamStopReason("max_tokens"); got != "max_tokens" {
			t.Fatalf("max_tokens -> %q", got)
		}
		if got := mapUpstreamStopReason("refusal"); got != "refusal" {
			t.Fatalf("refusal -> %q", got)
		}
		if got := mapUpstreamStopReason("end_turn"); got != "end_turn" {
			t.Fatalf("end_turn -> %q", got)
		}
	})
}
