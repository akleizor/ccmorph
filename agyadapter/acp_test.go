package agyadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

// fakeACPAgy writes a stub `agy` script that speaks ACP JSON-RPC on `agy acp --stdio`,
// records every incoming JSON-RPC request to $AGY_ACP_LOG, injects a server-initiated
// session/request_permission request (to verify the adapter cancels it), streams two
// agent_message_chunk updates, and returns usage. It echoes each request's id, so a
// turn with or without a model sees its own response. $AGY_ACP_ACCEPT_EFFORT is a
// space-separated list of thought_level values the fake offers; `*` offers all
// and anything else is refused in agy's own words. The test pins it so a value in
// the operator's environment can never change what these tests assert.
func fakeACPAgy(t *testing.T) (agy, logPath string) {
	t.Helper()
	logPath = filepath.Join(t.TempDir(), "acp.jsonl")
	t.Setenv("AGY_ACP_LOG", logPath)
	t.Setenv("AGY_ACP_ACCEPT_EFFORT", "*")
	script := `if [ "$1" != "acp" ]; then
  echo "unexpected non-acp invocation: $*" >&2
  exit 2
fi
prompt_id=
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_ACP_LOG"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{\"protocolVersion\":1}}"
      ;;
    *'"method":"session/new"'*)
      printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{\"sessionId\":\"sid-acp-1\"}}"
      ;;
    *'"method":"session/set_model"'*)
      printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{}}"
      ;;
    *'"method":"session/set_config_option"'*)
      value=$(printf '%s' "$line" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
      case "$AGY_ACP_ACCEPT_EFFORT" in
        ''|'*')
          printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{}}"
          ;;
        *)
          case " $AGY_ACP_ACCEPT_EFFORT " in
            *" $value "*)
              printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{}}"
              ;;
            *)
              printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$id,\"error\":{\"code\":-32602,\"message\":\"Thinking level \\\"$value\\\" is not offered for model \\\"Fake Model\\\"\"}}"
              ;;
          esac
          ;;
      esac
      ;;
    *'"method":"session/prompt"'*)
      prompt_id=$id
      # Ask the client for permission to run a built-in tool; the adapter must cancel it.
      printf '%s\n' '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"tool":"run_command"}}'
      ;;
    *'"id":99'*)
      # Once permission denial arrives, stream the answer and finish the prompt.
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Red "}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"swatch"}}}}'
      printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":$prompt_id,\"result\":{\"stopReason\":\"end_turn\",\"usage\":{\"inputTokens\":120,\"outputTokens\":5,\"cachedReadTokens\":80}}}"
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

// TestACPEffortCarriesEveryLevel is probe 1 as a committed test: every effort
// value resolveEffort can return reaches the ACP session as a
// session/set_config_option value, or the turn ends with agy's own words for a
// value the model refuses. No value falls through to agy's session default in
// silence.
func TestACPEffortCarriesEveryLevel(t *testing.T) {
	media := []mediaAttachment{{kind: "image", mediaType: "image/png", payload: "iVBORw0KGgo="}}
	for _, level := range slices.Concat([]string{"none"}, profile.Efforts) {
		t.Run(level, func(t *testing.T) {
			agy, logPath := fakeACPAgy(t)
			if _, err := runAgyACP(context.Background(), agy, agyOpts{
				model: "claude-sonnet-5-5", effort: level, workDir: t.TempDir(),
			}, "Inspect", media, nil); err != nil {
				t.Fatalf("runAgyACP with effort %q: %v", level, err)
			}
			log := readACPlog(t, logPath)
			if !strings.Contains(log, `"method":"session/set_config_option"`) || !strings.Contains(log, `"value":"`+level+`"`) {
				t.Fatalf("effort %q never reached the ACP session; log:\n%s", level, log)
			}
		})
	}
	t.Run("refused value ends the turn in agy's words", func(t *testing.T) {
		agy, logPath := fakeACPAgy(t)
		t.Setenv("AGY_ACP_ACCEPT_EFFORT", "low high")
		_, err := runAgyACP(context.Background(), agy, agyOpts{
			workDir: t.TempDir(), effort: "max",
		}, "Inspect", media, nil)
		if err == nil || !strings.Contains(err.Error(), `Thinking level "max" is not offered`) {
			t.Fatalf("refused effort max = %v, want agy's own refusal", err)
		}
		if log := readACPlog(t, logPath); !strings.Contains(log, `"value":"max"`) {
			t.Fatalf("effort max was not offered to agy at all; log:\n%s", log)
		}
	})
	t.Run("no effort sends no config option", func(t *testing.T) {
		agy, logPath := fakeACPAgy(t)
		if _, err := runAgyACP(context.Background(), agy, agyOpts{workDir: t.TempDir()}, "Inspect", media, nil); err != nil {
			t.Fatalf("runAgyACP without effort: %v", err)
		}
		if log := readACPlog(t, logPath); strings.Contains(log, `"method":"session/set_config_option"`) {
			t.Fatalf("a turn with no effort set one; log:\n%s", log)
		}
	})
}

func readACPlog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeACPStderrFlood answers initialize, floods stderr through os/exec's
// copier, closes stdout before answering session/new and keeps the stderr pipe
// busy until stdin closes: the child shape probe 2 records. Reading that
// buffer before cmd.Wait() returns is a data race.
func fakeACPStderrFlood(t *testing.T) string {
	t.Helper()
	return fakeAgy(t, `if [ "$1" != "acp" ]; then
  echo "unexpected non-acp invocation: $*" >&2
  exit 2
fi
IFS= read -r line || exit 1
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
i=0
while [ "$i" -lt 4000 ]; do
  printf 'agy: session failed: model catalogue unavailable\n' >&2
  i=$((i+1))
done
exec 1>&-
( while :; do printf 'agy: still failing\n' >&2; done ) &
writer=$!
while IFS= read -r line; do :; done
kill "$writer" 2>/dev/null
wait "$writer" 2>/dev/null`)
}

func TestACPStderrReadWaitsForExit(t *testing.T) {
	agy := fakeACPStderrFlood(t)
	_, err := runAgyACP(context.Background(), agy, agyOpts{workDir: t.TempDir()}, "Inspect", nil, nil)
	if err == nil {
		t.Fatal("runAgyACP returned no error after agy closed stdout before answering session/new")
	}
	if !strings.Contains(err.Error(), "agy: session failed: model catalogue unavailable") {
		t.Fatalf("error lost agy's stderr words: %.300q", err.Error())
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
