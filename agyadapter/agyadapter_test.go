package agyadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeAgy writes a stand-in CLI that answers `models` and `acp --stdio`
// the way the real one does, plus one failure mode chosen by script.
func fakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const okScript = `case "$1" in
models) printf 'Fetching available models...\n'; printf 'gemini-4-carbon-low\tGemini 4 Carbon (Low)\n'; printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n';;
acp)
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"c1"}}\n' "$id" ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"c1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done
;;
*)
cat > /dev/null
printf '%s\n' '{"event":"init","conversation_id":"c1"}'
printf '%s\n' '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"OK","usage":{"input_tokens":10,"output_tokens":2}}}'
;;
esac`

// stubAgy writes a stand-in CLI that first records the argv and stdin this
// turn was given, then runs body. body can name its directory as $AGY_STUB_DIR.
func stubAgy(t *testing.T, body string) (agy, dir string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("AGY_STUB_DIR", dir)
	agy = filepath.Join(dir, "agy")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"$AGY_STUB_DIR/argv\"\n" +
		"if [ \"$1\" != \"acp\" ]; then cat > \"$AGY_STUB_DIR/stdin\"; fi\n" +
		body + "\n"
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return agy, dir
}

func readStubFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// waitForFile waits for a stub's own marker. It times the child starting,
// never the code under test.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s never appeared", path)
}

// killStubGroup ends a stub's process group after a failed or cancelled test,
// so a grandchild the turn was meant to kill cannot outlive the run.
func killStubGroup(dir string) {
	b, err := os.ReadFile(filepath.Join(dir, "pgid"))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func renderTestPrompt(system string, msgs []message) (string, []mediaAttachment) {
	bare, media, _, singleUser := flattenMessages(msgs, nil)
	return formatFullPrompt(system, bare, singleUser), media
}

// TestPromptFlattensSystemAndTurns: a single user turn stays bare; a system
// prompt and multi-turn history keep role prefixes agy can read; a caller's
// tool_use becomes a line rather than an executed tool.
func TestPromptFlattensSystemAndTurns(t *testing.T) {
	single, _ := renderTestPrompt("", []message{{Role: "user", Content: "hello"}})
	if single != "hello" {
		t.Fatalf("single turn = %q", single)
	}
	turns, _ := renderTestPrompt("be terse", []message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
		{Role: "user", Content: []any{map[string]any{"type": "tool_result", "content": "ok"}}},
	})
	for _, want := range []string{"be terse", "user: first", "assistant: second", "[tool result] ok"} {
		if !strings.Contains(turns, want) {
			t.Fatalf("prompt %q does not carry %q", turns, want)
		}
	}
	tool, _ := renderTestPrompt("", []message{{Role: "user", Content: []any{
		map[string]any{"type": "tool_use", "name": "read_file", "input": map[string]any{"path": "a"}},
	}}})
	if !strings.Contains(tool, "[tool call read_file") {
		t.Fatalf("tool_use was not described: %q", tool)
	}
}

// TestLargePromptTravelsOnStdin: the old 96 KiB dead end existed only because
// the prompt was one argv argument; on stdin a turn larger than it succeeds end
// to end and the whole prompt reaches agy, never the process table.
func TestLargePromptTravelsOnStdin(t *testing.T) {
	const canary = "CANARY-PROMPT-LEAK "
	for _, tc := range []struct {
		name string
		size int
	}{
		{"exactly the old 96 KiB cap", 96 << 10},
		{"one byte over the old cap", 96<<10 + 1},
		{"the issue's 200 KB probe", 200 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agy, dir := stubAgy(t, `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id" ;;
    *'"method":"session/new"'*)
      printf '%s\n' "$line" > "$AGY_STUB_DIR/new_stdin"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"c1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' "$line" > "$AGY_STUB_DIR/stdin"
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"c1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done`)
			big := canary + strings.Repeat("x", tc.size-len(canary))
			body, err := json.Marshal(map[string]any{
				"model":      "gemini-4-carbon-low",
				"max_tokens": 16,
				"messages":   []any{map[string]any{"role": "user", "content": big}},
			})
			if err != nil {
				t.Fatal(err)
			}
			s := &Server{Agy: agy}
			t.Cleanup(s.Close)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var msg struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if len(msg.Content) != 1 || msg.Content[0].Text != "OK" {
				t.Fatalf("message = %+v", msg)
			}

			if argv := readStubFile(t, dir, "argv"); strings.Contains(argv, canary) {
				t.Fatalf("prompt bytes reached argv: %q", argv)
			}
			var in struct {
				Method string `json:"method"`
				Params struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(readStubFile(t, dir, "stdin"))), &in); err != nil {
				t.Fatalf("stdin is not one ACP JSON-RPC record: %v", err)
			}
			if tc.size <= acpMaxPromptBytes {
				if in.Method != "session/prompt" || len(in.Params.Prompt) != 1 || in.Params.Prompt[0].Text != big {
					t.Fatalf("stdin carried %d bytes of content, want the prompt's %d", len(in.Params.Prompt[0].Text), len(big))
				}
			} else {
				// Prompts above agy's single-turn truncation threshold travel on stdin
				// inside session/new's systemPrompt.append, keeping session/prompt short.
				var newIn struct {
					Method string `json:"method"`
					Params struct {
						Meta struct {
							Antigravity struct {
								SystemPrompt struct {
									Append string `json:"append"`
								} `json:"systemPrompt"`
							} `json:"antigravity"`
						} `json:"_meta"`
					} `json:"params"`
				}
				if err := json.Unmarshal([]byte(strings.TrimSpace(readStubFile(t, dir, "new_stdin"))), &newIn); err != nil {
					t.Fatalf("new_stdin is not one ACP JSON-RPC record: %v", err)
				}
				if !strings.Contains(newIn.Params.Meta.Antigravity.SystemPrompt.Append, big) {
					t.Fatalf("session/new systemPrompt.append did not carry the %d-byte prompt on stdin", len(big))
				}
				if len(in.Params.Prompt) != 1 || len(in.Params.Prompt[0].Text) > acpMaxPromptBytes {
					t.Fatalf("session/prompt exceeded single-turn cap: %d bytes", len(in.Params.Prompt[0].Text))
				}
			}
		})
	}
}

// TestCancelKillsTheProcessGroup: a cancelled ACP turn sends SIGTERM to the
// whole process group, so tools agy started die with it; the child's own marker
// is the witness that the signal was not sent to the direct process alone.
func TestCancelKillsTheProcessGroup(t *testing.T) {
	agy, dir := stubAgy(t, `printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
trap 'printf term > "$AGY_STUB_DIR/term"; exit 143' TERM
sh -c 'trap "printf child > \"\$1\"; exit 0" TERM; printf ready > "$2"; while :; do sleep 1; done' sh "$AGY_STUB_DIR/child" "$AGY_STUB_DIR/ready" &
wait`)
	s := &Server{Agy: agy}
	t.Cleanup(s.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"cancel me"}]}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		done <- rec.Code
	}()
	waitForFile(t, filepath.Join(dir, "ready"))
	cancel()
	select {
	case code := <-done:
		if code == http.StatusOK {
			t.Fatal("a cancelled turn returned 200 OK, not an error")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a cancelled turn never returned")
	}
	waitForFile(t, filepath.Join(dir, "term"))
	waitForFile(t, filepath.Join(dir, "child"))
}

// TestWaitDelayBoundsASurvivingGrandchild: a grandchild that ignores SIGTERM
// and holds stdout cannot keep the turn alive past termGrace, and the handler
// escalates the whole process group to SIGKILL before returning.
func TestWaitDelayBoundsASurvivingGrandchild(t *testing.T) {
	agy, dir := stubAgy(t, `printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
sh -c 'trap "" TERM; printf ready > "$AGY_STUB_DIR/ready"; exec sleep 20' &
exec sleep 60`)
	t.Cleanup(func() { killStubGroup(dir) })
	s := &Server{Agy: agy}
	t.Cleanup(s.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"cancel me"}]}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		done <- rec.Code
	}()
	waitForFile(t, filepath.Join(dir, "ready"))
	cancel()
	select {
	case code := <-done:
		if code == http.StatusOK {
			t.Fatal("a cancelled turn with a surviving grandchild returned 200 OK")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a grandchild holding stdout outlived termGrace and held the turn")
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(readStubFile(t, dir, "pgid")))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Fatalf("process group %d still alive after handler returned: %v", pgid, err)
	}
}

// TestUnknownOnlyMessageReachesUpstream: a message whose only block type this
// adapter does not model must still reach agy with an explicit omission marker
// instead of collapsing to an empty request ("request carries no messages").
func TestUnknownOnlyMessageReachesUpstream(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	t.Cleanup(s.Close)
	body := `{"model":"adapter-test-model","max_tokens":16,"messages":[{"role":"user","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"x"}}]}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("unknown-only message status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestMessagesAnswersWithAnAnthropicMessage: the response is the shape
// Claude Code reads — content blocks, stop_reason, usage from agy's result.
func TestMessagesAnswersWithAnAnthropicMessage(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	t.Cleanup(s.Close)
	body := `{"model":"gemini-4-carbon-low","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var msg struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "message" || msg.Role != "assistant" || len(msg.Content) != 1 || msg.Content[0].Text != "OK" {
		t.Fatalf("message = %+v", msg)
	}
	if msg.Usage.InputTokens != 10 || msg.Usage.OutputTokens != 2 {
		t.Fatalf("usage = %+v", msg.Usage)
	}
}

// TestStreamEmitsTheAnthropicSequence: a streaming client reads the same
// events a real endpoint sends, in order, ending with message_stop.
func TestStreamEmitsTheAnthropicSequence(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	t.Cleanup(s.Close)
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	var events []string
	for _, chunk := range strings.Split(rec.Body.String(), "\n\n") {
		if line, ok := strings.CutPrefix(chunk, "event: "); ok {
			name, _, _ := strings.Cut(line, "\n")
			events = append(events, name)
		}
	}
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

// TestRefusalBecomesAnAnthropicError: agy's own words reach the client inside
// the error envelope, never a bare status.
func TestRefusalBecomesAnAnthropicError(t *testing.T) {
	agy := fakeAgy(t, `echo 'PERMISSION_DENIED (403): service disabled' >&2; exit 3`)
	s := &Server{Agy: agy}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"type":"permission_error"`) || !strings.Contains(rec.Body.String(), "PERMISSION_DENIED") {
		t.Fatalf("error body %q", rec.Body.String())
	}
}

// TestKeyIsRequiredWhenSet: a loopback endpoint with a key refuses a caller
// that does not present it, on every route.
func TestKeyIsRequiredWhenSet(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript), Key: "k1"}
	t.Cleanup(s.Close)
	for _, path := range []string{"/v1/models", "/v1/messages"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without key: status %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", "k1")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("models with key: status %d: %s", rec.Code, rec.Body.String())
	}
}

// TestModelsListIsTheAnthropicShape: the listing rows say object=model, carry
// the display name, and declare supported_endpoints=["/v1/messages"] so launch
// classification answers from metadata without spending an agy agent turn.
func TestModelsListIsTheAnthropicShape(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list struct {
		Data []struct {
			ID                 string   `json:"id"`
			Object             string   `json:"object"`
			DisplayName        string   `json:"display_name"`
			SupportedEndpoints []string `json:"supported_endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 4 || list.Data[0].Object != "model" || list.Data[0].DisplayName != "Gemini 4 Carbon (Low)" {
		t.Fatalf("listing = %+v", list.Data)
	}
	if list.Data[2].ID != "gemini-4-carbon" || list.Data[2].DisplayName != "Gemini 4 Carbon" ||
		list.Data[3].ID != "claude-sonnet-5-5" || list.Data[3].DisplayName != "Claude Sonnet 5.5" {
		t.Fatalf("bare model rows = %+v", list.Data[2:])
	}
	for _, row := range list.Data {
		if len(row.SupportedEndpoints) != 1 || row.SupportedEndpoints[0] != "/v1/messages" {
			t.Fatalf("row %q supported_endpoints = %v, want [\"/v1/messages\"]: "+
				"a row without supported_endpoints makes launch classify spend a real agy turn and die at the 30s abort (fix: declare /v1/messages on every row)",
				row.ID, row.SupportedEndpoints)
		}
	}
}
