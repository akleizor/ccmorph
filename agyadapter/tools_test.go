package agyadapter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolRespondingAgy writes a shell stub that reads the per-turn nonce tag from
// stdin and emits the requested stream-json response shape using that tag.
func toolRespondingAgy(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + dir + `/argv"
pwd > "` + dir + `/cwd"
cat > "` + dir + `/stdin"
TAG=$(grep -oE 'ccmorph_tool_call_[0-9a-f]+' "` + dir + `/stdin" | head -n 1)
case "` + mode + `" in
  single)
    printf '%s\n' '{"event":"init","conversation_id":"c1"}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"<'"$TAG"'>{\"name\":\"Bash\",\"input\":"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"{\"command\":\"echo ok\"}}</'"$TAG"'>"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"<'"$TAG"'>{\"name\":\"Bash\",\"input\":{\"command\":\"echo ok\"}}</'"$TAG"'>","usage":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":500}}}'
    ;;
  prose_and_parallel)
    printf '%s\n' '{"event":"init","conversation_id":"c2"}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"Checking both files.\n<'"$TAG"'>{\"name\":\"Read\",\"input\":{\"path\":\"a.txt\"}}</'"$TAG"'>\n"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"<'"$TAG"'>{\"name\":\"Read\",\"input\":{\"path\":\"b.txt\"}}</'"$TAG"'>"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c2","status":"SUCCESS","response":"Checking both files.\n<'"$TAG"'>{\"name\":\"Read\",\"input\":{\"path\":\"a.txt\"}}</'"$TAG"'>\n<'"$TAG"'>{\"name\":\"Read\",\"input\":{\"path\":\"b.txt\"}}</'"$TAG"'>","usage":{"input_tokens":40,"output_tokens":30,"cache_read_tokens":200}}}'
    ;;
  split_tag)
    printf '%s\n' '{"event":"init","conversation_id":"c3"}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"Hello <ccmorph_"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"'"${TAG#ccmorph_}"'>{\"name\":\"Bash\",\"input\":{\"command\":\"pwd\"}}</'"$TAG"'>"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c3","status":"SUCCESS","response":"Hello <'"$TAG"'>{\"name\":\"Bash\",\"input\":{\"command\":\"pwd\"}}</'"$TAG"'>","usage":{"input_tokens":15,"output_tokens":12}}}'
    ;;
  stop_seq)
    printf '%s\n' '{"event":"init","conversation_id":"c4"}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"first part EN"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"D_HERE trailing ignored"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c4","status":"SUCCESS","response":"first part END_HERE trailing ignored","usage":{"input_tokens":10,"output_tokens":8}}}'
    ;;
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

	t.Run("suffixed model omits --effort so agy does not reject conflicting effort", func(t *testing.T) {
		agy, dir := toolRespondingAgy(t, "plain")
		s := &Server{Agy: agy}
		body := `{"model":"model-alpha-low","output_config":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		args := stubArgv(t, dir)
		for _, a := range args {
			if a == "--effort" {
				t.Fatalf("argv = %v, suffixed model must not also pass --effort", args)
			}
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

	// The estimate must not depend on how the text is encoded: Claude Code
	// sizes its context window from this number, so a session whose prompt
	// is not ASCII and whose estimate divides bytes believed it had room it
	// did not have, and autocompact fired late (#1309).
	t.Run("estimate is independent of text encoding", func(t *testing.T) {
		s := &Server{Agy: fakeAgy(t, okScript), Key: "test-key"}
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()
		cases := []struct {
			name  string
			text  string
			check func(t *testing.T, tokens int)
		}{
			{
				// 2000 Chinese characters are 6000 UTF-8 bytes; the byte
				// divisor answered 1500.
				"2000 Chinese characters report at least their character count",
				strings.Repeat("这是一段中文测试文本", 200),
				func(t *testing.T, n int) {
					if n < 2000 {
						t.Fatalf("input_tokens = %d, want ≥ 2000 (one per Chinese character)", n)
					}
				},
			},
			{
				// The ASCII calibration is not the bug: bytes and
				// characters agree here, so the number must not move.
				"8500 ASCII characters stay within ±20 % of the ASCII calibration 2124",
				strings.Repeat("a", 8500),
				func(t *testing.T, n int) {
					if n < 2124-2124/5 || n > 2124+2124/5 {
						t.Fatalf("input_tokens = %d, want within ±20 %% of 2124", n)
					}
				},
			},
			{
				// 100 CJK runes and 400 ASCII runes must not trade off
				// against each other: one token per CJK rune, four ASCII
				// runes per token, so ≥ 100 + 100.
				"CJK runes inside ASCII text still count one token each",
				strings.Repeat("測試", 50) + strings.Repeat("x", 400),
				func(t *testing.T, n int) {
					if n < 200 {
						t.Fatalf("input_tokens = %d, want ≥ 200 (100 CJK runes at one each plus 400 ASCII runes at four per token)", n)
					}
				},
			},
			{
				"a prompt shorter than one token keeps the floor of 1",
				"hi",
				func(t *testing.T, n int) {
					if n != 1 {
						t.Fatalf("input_tokens = %d, want the floor of 1", n)
					}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body, err := json.Marshal(map[string]any{
					"model":    "model-beta-high",
					"messages": []map[string]string{{"role": "user", "content": tc.text}},
				})
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages/count_tokens", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("x-api-key", "test-key")
				res, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusOK {
					b, _ := io.ReadAll(res.Body)
					t.Fatalf("status %d: %s", res.StatusCode, b)
				}
				var out struct {
					InputTokens int `json:"input_tokens"`
				}
				if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
					t.Fatal(err)
				}
				tc.check(t, out.InputTokens)
			})
		}
	})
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
	prompt, tag, _, hasTools, err := s.buildMessagesPrompt(req)
	if err != nil || !hasTools {
		t.Fatalf("buildMessagesPrompt err=%v hasTools=%v", err, hasTools)
	}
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
