package translator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/shim"
)

func TestBridgeNativeEndpoints(t *testing.T) {
	const listing = `{"data":[{"id":"code","owned_by":"openai","context_length":9007199254740993,"max_completion_tokens":100},{"id":"gemini-pro","owned_by":"antigravity"},{"id":"claude-test","owned_by":"antigravity"},{"id":"grok-model","owned_by":"xai"},{"id":"other","type":"kimi-ai"}]}`
	for _, tc := range []struct{ model, path, field, answer string }{
		{"code", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
		{"gemini-pro", "/v1beta/models/gemini-pro:streamGenerateContent?alt=sse", "contents", `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`},
		{"claude-test", "/v1/messages", "messages", `{"content":[{"type":"text","text":"ok"}]}`},
		{"grok-model", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
		{"other", "/v1/chat/completions", "messages", `{"choices":[{"message":{"content":"ok"}}]}`},
		{"unlisted", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
	} {
		t.Run(tc.model, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/v1/models" {
					if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Anthropic-Version") != "" {
						t.Errorf("unexpected listing headers %v", r.Header)
					}
					io.WriteString(w, listing)
					return
				}
				body, err := decode(r.Body)
				if r.Method != "POST" || r.URL.RequestURI() != tc.path || err != nil || len(array(body[tc.field])) != 1 {
					t.Errorf("unexpected provider request: %s %s %v %v", r.Method, r.URL, body, err)
				}
				if tc.field == "contents" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", tc.answer)
					return
				}
				io.WriteString(w, tc.answer)
			}))
			defer gw.Close()
			s := newBridge(gw.URL, "test-key", "codex")
			r := httptest.NewRequest("GET", "/v1/models", nil)
			r.Header.Set("X-Api-Key", "test-key")
			r.Header.Set("Anthropic-Version", "2023-06-01")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != listing {
				t.Fatalf("listing changed: %s", w.Body)
			}
			r = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, tc.model, tc.field == "contents")))
			r.Header.Set("X-Api-Key", "test-key")
			w = httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok"`) || w.Header().Get(shim.PreserveToolIDsHeader) != "true" {
				t.Fatalf("response %d %v %s", w.Code, w.Header(), w.Body)
			}
		})
	}
}

func TestBridgeRefreshOnMiss(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"alias","type":"gemini"}]}`)
		case "/v1beta/models/alias:generateContent":
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"fresh"}]}}]}`)
		default:
			t.Errorf("wrong route: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer gw.Close()
	if got := send(t, newBridge(gw.URL, "test-key", "codex"), `{"model":"alias"}`); !strings.Contains(got, "fresh") {
		t.Fatal(got)
	}
}
