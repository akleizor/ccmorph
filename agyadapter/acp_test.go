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

// fakeACPAgy writes a stub `agy` script that speaks ACP JSON-RPC on `agy acp --stdio`,
// records every incoming JSON-RPC request to $AGY_ACP_LOG, injects a server-initiated
// session/request_permission request (to verify the adapter cancels it), streams two
// agent_message_chunk updates, and returns usage.
func fakeACPAgy(t *testing.T) (agy, logPath string) {
	t.Helper()
	logPath = filepath.Join(t.TempDir(), "acp.jsonl")
	t.Setenv("AGY_ACP_LOG", logPath)
	script := `if [ "$1" != "acp" ]; then
  echo "unexpected non-acp invocation: $*" >&2
  exit 2
fi
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_ACP_LOG"
  case "$line" in
    *'"method":"initialize"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
      ;;
    *'"method":"session/new"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sid-acp-1"}}'
      ;;
    *'"method":"session/set_model"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{}}'
      ;;
    *'"method":"session/set_config_option"'*)
      printf '%s\n' '{"jsonrpc":"2.0","id":4,"result":{}}'
      ;;
    *'"method":"session/prompt"'*)
      # Ask the client for permission to run a built-in tool; the adapter must cancel it.
      printf '%s\n' '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"tool":"run_command"}}'
      ;;
    *'"id":99'*)
      # Once permission denial arrives, stream the answer and finish the prompt.
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Red "}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"swatch"}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn","usage":{"inputTokens":120,"outputTokens":5,"cachedReadTokens":80}}}'
      ;;
  esac
done`
	return fakeAgy(t, script), logPath
}

func TestMultimodalImageAndPDFRouteThroughACP(t *testing.T) {
	agy, logPath := fakeACPAgy(t)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}

	// Include a bare model + effort, a top-level base64 PNG, and a nested base64
	// PDF inside a tool_result (the exact shape Claude Code's Read tool sends for
	// binary files/images).
	body := `{
		"model": "claude-sonnet-5-5[1m]",
		"output_config": {"effort": "high"},
		"stream": true,
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Inspect the image and PDF"},
					{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
					{"type": "tool_result", "tool_use_id": "toolu_read_1", "content": [
						{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0xLjQ="}}
					]}
				]
			}
		]
	}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	sse := rec.Body.String()
	for _, want := range []string{`"text":"Red "`, `"text":"swatch"`, `"cache_read_input_tokens":80`, `"output_tokens":5`} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE missing %q:\n%s", want, sse)
		}
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, want := range []string{
		`"method":"initialize"`,
		`"method":"session/new"`,
		`"modelId":"claude-sonnet-5-5"`,
		`"configId":"thought_level"`,
		`"value":"high"`,
		`"type":"image"`,
		`"mimeType":"image/png"`,
		`"data":"iVBORw0KGgo="`,
		`"type":"resource"`,
		`"mimeType":"application/pdf"`,
		`"blob":"JVBERi0xLjQ="`,
		`"outcome":"cancelled"`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("ACP log missing %q:\n%s", want, logText)
		}
	}
}

func TestCountTokensCountsMultimodalAttachments(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	body := `{"model":"claude-sonnet-5-5-low","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.InputTokens < 1000 {
		t.Fatalf("count_tokens for image = %s, want >= 1000", rec.Body.String())
	}
}
