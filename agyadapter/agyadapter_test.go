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

// fakeAgy writes a stand-in CLI that answers `models` and one stream-json turn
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

// streamOKBody is the turn half of a recording stub: agy's stream-json event
// stream for one SUCCESS turn, where the answer is only in the terminal result.
const streamOKBody = `printf '%s\n' '{"event":"init","conversation_id":"c1"}'
printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"OK"}}'
printf '%s\n' '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"OK","usage":{"input_tokens":10,"output_tokens":2}}}'`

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

func stubArgv(t *testing.T, dir string) []string {
	t.Helper()
	return strings.Split(strings.TrimSuffix(readStubFile(t, dir, "argv"), "\n"), "\n")
}

func hasPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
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

// TestPromptFlattensSystemAndTurns: a single user turn stays bare; a system
// prompt and multi-turn history keep role prefixes agy can read; a caller's
// tool_use becomes a line rather than an executed tool.
func TestPromptFlattensSystemAndTurns(t *testing.T) {
	single := buildPrompt("", []message{{Role: "user", Content: "hello"}})
	if single != "hello" {
		t.Fatalf("single turn = %q", single)
	}
	turns := buildPrompt("be terse", []message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
		{Role: "user", Content: []any{map[string]any{"type": "tool_result", "content": "ok"}}},
	})
	for _, want := range []string{"be terse", "user: first", "assistant: second", "[tool result] ok"} {
		if !strings.Contains(turns, want) {
			t.Fatalf("prompt %q does not carry %q", turns, want)
		}
	}
	tool := buildPrompt("", []message{{Role: "user", Content: []any{
		map[string]any{"type": "tool_use", "name": "read_file", "input": map[string]any{"path": "a"}},
	}}})
	if !strings.Contains(tool, "[tool call read_file") {
		t.Fatalf("tool_use was not described: %q", tool)
	}
}

// TestPromptNeverAppearsInArgv: the turn's conversation rides stdin as one
// stream-json record; argv — which the process table shows to every local user
// for the whole turn — carries only flags and the model.
func TestPromptNeverAppearsInArgv(t *testing.T) {
	agy, dir := stubAgy(t, streamOKBody)
	prompt := buildPrompt("be terse CANARY-SYSTEM", []message{
		{Role: "user", Content: "first CANARY-USER"},
		{Role: "assistant", Content: "second CANARY-ASSISTANT"},
		{Role: "user", Content: "third CANARY-QUESTION"},
	})
	res, err := runAgy(context.Background(), agy, "gemini-4-carbon-low", prompt, nil)
	if err != nil {
		t.Fatalf("runAgy: %v", err)
	}
	if res.Status != "SUCCESS" || res.Response != "OK" {
		t.Fatalf("result = %+v", res)
	}

	argv := readStubFile(t, dir, "argv")
	for _, canary := range []string{"CANARY-SYSTEM", "CANARY-USER", "CANARY-ASSISTANT", "CANARY-QUESTION"} {
		if strings.Contains(argv, canary) {
			t.Fatalf("conversation content %q reached argv, which ps shows for the whole turn: %q", canary, argv)
		}
	}
	if strings.Contains(argv, prompt) {
		t.Fatalf("the whole prompt reached argv: %q", argv)
	}

	var in struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(readStubFile(t, dir, "stdin"))), &in); err != nil {
		t.Fatalf("stdin is not one stream-json record: %v", err)
	}
	if in.Event != "user" || in.Message.Content != prompt {
		t.Fatalf("stdin record = %+v, want event user carrying the prompt", in)
	}

	args := stubArgv(t, dir)
	if !hasPair(args, "--input-format", "stream-json") || !hasPair(args, "--output-format", "stream-json") {
		t.Fatalf("argv = %q, want stream-json input and output", args)
	}
	if !hasPair(args, "--model", "gemini-4-carbon-low") {
		t.Fatalf("argv = %q, want the model", args)
	}
	if len(args) == 0 || args[len(args)-1] != "-p=" {
		t.Fatalf("argv = %q, want -p= as the last token", args)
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
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"c1"}}\n' "$id" ;;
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
			if in.Method != "session/prompt" || len(in.Params.Prompt) != 1 || in.Params.Prompt[0].Text != big {
				t.Fatalf("stdin carried %d bytes of content, want the prompt's %d", len(in.Params.Prompt[0].Text), len(big))
			}
		})
	}
}

// TestStreamResultParsesIntoResult: this layer reads the terminal result event
// out of agy's event stream, and a stream that never reaches one is an error.
func TestStreamResultParsesIntoResult(t *testing.T) {
	t.Run("init and step events then a SUCCESS result", func(t *testing.T) {
		agy, _ := stubAgy(t, `printf '%s\n' '{"event":"init","conversation_id":"c9"}'
printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"don"}}'
printf '%s\n' '{"event":"result","result":{"conversation_id":"c9","status":"SUCCESS","response":"done","usage":{"input_tokens":12,"output_tokens":3}}}'`)
		res, err := runAgy(context.Background(), agy, "", "hi", nil)
		if err != nil {
			t.Fatalf("runAgy: %v", err)
		}
		if res.ConversationID != "c9" || res.Status != "SUCCESS" || res.Response != "done" {
			t.Fatalf("result = %+v", res)
		}
		if res.Usage.InputTokens != 12 || res.Usage.OutputTokens != 3 {
			t.Fatalf("usage = %+v", res.Usage)
		}
	})

	t.Run("a stream with no result event is an error", func(t *testing.T) {
		agy, _ := stubAgy(t, `printf '%s\n' '{"event":"init","conversation_id":"c9"}'`)
		res, err := runAgy(context.Background(), agy, "", "hi", nil)
		if err == nil {
			t.Fatalf("runAgy returned %+v, want an error", res)
		}
		if !strings.Contains(err.Error(), "no result") {
			t.Fatalf("error %q does not name the missing result event", err)
		}
	})
}

// TestLiveDeltasReachTheCaller: agy's agent_response deltas are handed over as
// they arrive, so a streaming client writes the answer instead of waiting out
// the whole turn.
func TestLiveDeltasReachTheCaller(t *testing.T) {
	agy, _ := stubAgy(t, `printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","state":"ACTIVE","text_delta":"don"}}'
printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","state":"DONE","text_delta":"e"}}'
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"done","usage":{"input_tokens":5,"output_tokens":2}}}'`)
	var got []string
	res, err := runAgy(context.Background(), agy, "", "hi", func(s string) { got = append(got, s) })
	if err != nil {
		t.Fatalf("runAgy: %v", err)
	}
	if strings.Join(got, "") != "done" {
		t.Fatalf("deltas = %v, want don then e", got)
	}
	if res.Response != "done" || res.Usage.OutputTokens != 2 {
		t.Fatalf("result = %+v", res)
	}
}

// TestResultErrorWordsReachTheCaller: a failed turn carries agy's own words,
// whether they arrive on stderr or only inside the result event.
func TestResultErrorWordsReachTheCaller(t *testing.T) {
	t.Run("an error result with empty stderr and a non-zero exit", func(t *testing.T) {
		agy, _ := stubAgy(t, `printf '%s\n' '{"event":"result","result":{"status":"ERROR","error":"model \"gemini-9\" is not available"}}'
exit 3`)
		_, err := runAgy(context.Background(), agy, "", "hi", nil)
		if err == nil || !strings.Contains(err.Error(), `model "gemini-9" is not available`) {
			t.Fatalf("error = %v, want agy's words from the result event", err)
		}
	})

	t.Run("an error result with a zero exit", func(t *testing.T) {
		agy, _ := stubAgy(t, `printf '%s\n' '{"event":"result","result":{"status":"ERROR","error":"quota exhausted for this profile"}}'`)
		res, err := runAgy(context.Background(), agy, "", "hi", nil)
		if err == nil || !strings.Contains(err.Error(), "quota exhausted for this profile") {
			t.Fatalf("error = %v, want agy's words from the result event", err)
		}
		if res.Status != "ERROR" {
			t.Fatalf("result = %+v, want the ERROR status kept", res)
		}
	})
}

// TestCancelKillsTheProcessGroup: a cancelled turn sends SIGTERM to the whole
// process group, so the tools agy started die with it; the child's own marker
// is the witness that the signal was not sent to the direct process alone.
func TestCancelKillsTheProcessGroup(t *testing.T) {
	agy, dir := stubAgy(t, `printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
trap 'printf term > "$AGY_STUB_DIR/term"; exit 143' TERM
sh -c 'trap "printf child > \"\$1\"; exit 0" TERM; printf ready > "$2"; while :; do sleep 1; done' sh "$AGY_STUB_DIR/child" "$AGY_STUB_DIR/ready" &
wait`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runAgy(ctx, agy, "", "a cancelled prompt", nil)
		done <- err
	}()
	waitForFile(t, filepath.Join(dir, "ready"))
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled turn returned a result, not an error")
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runAgy(ctx, agy, "", "a cancelled prompt", nil)
		done <- err
	}()
	waitForFile(t, filepath.Join(dir, "ready"))
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled turn with a surviving grandchild returned a result, not an error")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a grandchild holding stdout outlived termGrace and held the turn")
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(readStubFile(t, dir, "pgid")))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Fatalf("process group %d still alive after runAgy returned: %v", pgid, err)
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
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "PERMISSION_DENIED") {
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
