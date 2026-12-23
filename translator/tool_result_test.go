package translator

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func postMessages(t *testing.T, s *server, body string) (int, string) {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func providerReply(dialect string) string {
	switch dialect {
	case "chat", "chat-noreason":
		return `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{}}`
	case "responses":
		return `{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{}}`
	case "gemini":
		return `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
	default:
		return `{"content":[{"type":"text","text":"ok"}]}`
	}
}

type translationRun struct {
	status   int
	response string
	payload  object
	calls    int
}

func runTranslationCase(t *testing.T, dialect, model, body string) translationRun {
	t.Helper()
	var mu sync.Mutex
	var raw []byte
	calls := 0
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			return
		}
		mu.Lock()
		raw = b
		calls++
		mu.Unlock()
		io.WriteString(w, providerReply(dialect))
	}))
	defer gw.Close()
	s := &server{path: filepath.Join(t.TempDir(), "config.json")}
	publish(t, s, Config{Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL, Models: []ModelRoute{{Name: model, Dialect: dialect}}})
	status, response := postMessages(t, s, body)
	mu.Lock()
	snapshot := append([]byte(nil), raw...)
	count := calls
	mu.Unlock()
	var payload object
	if len(snapshot) > 0 {
		var err error
		payload, err = decode(bytes.NewReader(snapshot))
		if err != nil {
			t.Fatalf("decode upstream request %s: %v", snapshot, err)
		}
	}
	return translationRun{status: status, response: response, payload: payload, calls: count}
}

func anthropicBody(model, history string) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":%s}`, model, history)
}

func mustDecodeObject(t *testing.T, body string) object {
	t.Helper()
	m, err := decode(strings.NewReader(body))
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return m
}

func toolHistory(calls, content string) string {
	return fmt.Sprintf(`[{"role":"assistant","content":%s},{"role":"user","content":%s}]`, calls, content)
}

func singleToolHistory(content string) string {
	return toolHistory(`[{"type":"tool_use","id":"call_img","name":"screenshot","input":{}}]`, content)
}

func responsesItemByType(t *testing.T, payload object, typ, callID string) (int, object) {
	t.Helper()
	for i, raw := range array(payload["input"]) {
		item := obj(raw)
		if item["type"] == typ && (callID == "" || str(item["call_id"]) == callID) {
			return i, item
		}
	}
	t.Fatalf("missing responses %s item for call %q in %v", typ, callID, payload["input"])
	return -1, nil
}

func responsesOutput(t *testing.T, payload object, callID string) any {
	t.Helper()
	_, item := responsesItemByType(t, payload, "function_call_output", callID)
	out, ok := item["output"]
	if !ok {
		t.Fatalf("function_call_output %q missing output: %v", callID, item)
	}
	return out
}

func assertResponsesOutput(t *testing.T, payload object, callID string, want any) {
	t.Helper()
	got := responsesOutput(t, payload, callID)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("function_call_output %q output = %#v, want %#v", callID, got, want)
	}
}

func chatToolContent(t *testing.T, payload object, callID string) any {
	t.Helper()
	for _, raw := range array(payload["messages"]) {
		m := obj(raw)
		if m["role"] == "tool" && str(m["tool_call_id"]) == callID {
			return m["content"]
		}
	}
	t.Fatalf("missing chat tool message for %q in %v", callID, payload["messages"])
	return nil
}

func geminiFunctionResponse(t *testing.T, payload object, callID string) object {
	t.Helper()
	for _, rawContent := range array(payload["contents"]) {
		for _, rawPart := range array(obj(rawContent)["parts"]) {
			fr := obj(obj(rawPart)["functionResponse"])
			if fr != nil && str(fr["id"]) == callID {
				return fr
			}
		}
	}
	t.Fatalf("missing Gemini functionResponse for %q in %v", callID, payload["contents"])
	return nil
}

type toolResultCase struct {
	name    string
	dialect string
	model   string
	history string
	wantErr []string
	check   func(t *testing.T, payload object)
}

func runToolResultCases(t *testing.T, cases []toolResultCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.model
			if model == "" {
				model = "m-" + tc.dialect
			}
			body := anthropicBody(model, tc.history)
			run := runTranslationCase(t, tc.dialect, model, body)
			if len(tc.wantErr) > 0 {
				if run.status != 400 || run.calls != 0 {
					t.Fatalf("expected actionable 400 without forwarding, got status %d calls %d: %s", run.status, run.calls, run.response)
				}
				env := mustDecodeObject(t, run.response)
				apiErr := obj(env["error"])
				if env["type"] != "error" || apiErr == nil || apiErr["type"] != "invalid_request_error" {
					t.Fatalf("expected invalid_request_error envelope: %s", run.response)
				}
				msg := str(apiErr["message"])
				for _, want := range tc.wantErr {
					if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
						t.Fatalf("error message %q missing %q", msg, want)
					}
				}
				return
			}
			if run.status != 200 || run.calls != 1 {
				t.Fatalf("expected one translated 200 request, got status %d calls %d: %s", run.status, run.calls, run.response)
			}
			in := mustDecodeObject(t, body)
			if err := validateToolResultContract(in, run.payload, tc.dialect); err != nil {
				t.Fatalf("tool-result contract violation: %v\npayload: %v", err, run.payload)
			}
			if tc.check != nil {
				tc.check(t, run.payload)
			}
		})
	}
}

func basicToolResultContractCases() []toolResultCase {
	return []toolResultCase{
		{
			name:    "responses text-only string",
			dialect: "responses",
			history: toolHistory(`[{"type":"tool_use","id":"call_img","name":"screenshot","input":{}}]`, `[{"type":"tool_result","tool_use_id":"call_img","content":"plain"}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", "plain")
			},
		},
		{
			name:    "responses text and image",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"screen"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}]}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", []any{
					object{"type": "input_text", "text": "screen"},
					object{"type": "input_image", "image_url": "data:image/png;base64,c2NyZWVu"},
				})
			},
		},
		{
			name:    "chat text-only",
			dialect: "chat",
			history: toolHistory(`[{"type":"tool_use","id":"call_img","name":"screenshot","input":{}}]`, `[{"type":"tool_result","tool_use_id":"call_img","content":"plain"}]`),
			check: func(t *testing.T, payload object) {
				if got := chatToolContent(t, payload, "call_img"); got != "plain" {
					t.Fatalf("chat tool content = %#v, want plain", got)
				}
			},
		},
		{
			name:    "gemini text-only",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: toolHistory(`[{"type":"tool_use","id":"call_img","name":"screenshot","input":{}}]`, `[{"type":"tool_result","tool_use_id":"call_img","content":"plain"}]`),
			check: func(t *testing.T, payload object) {
				fr := geminiFunctionResponse(t, payload, "call_img")
				if obj(fr["response"])["result"] != "plain" || fr["parts"] != nil {
					t.Fatalf("gemini text-only functionResponse changed: %v", fr)
				}
			},
		},
		{
			name:    "gemini text and image",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"screen"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}]}]`),
			check: func(t *testing.T, payload object) {
				fr := geminiFunctionResponse(t, payload, "call_img")
				if obj(fr["response"])["result"] != "screen" {
					t.Fatalf("gemini response.result changed: %v", fr)
				}
				parts := array(fr["parts"])
				if len(parts) != 1 || !reflect.DeepEqual(obj(parts[0])["inlineData"], object{"mimeType": "image/png", "data": "c2NyZWVu"}) {
					t.Fatalf("gemini image parts changed: %v", fr)
				}
			},
		},
	}
}

func TestToolResultImageRegression(t *testing.T) {
	const history = `[{"role":"assistant","content":[{"type":"tool_use","id":"shot_1","name":"screenshot","input":{"target":"screen"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"shot_1","content":[{"type":"text","text":"screen"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}]}]}]`

	t.Run("responses", func(t *testing.T) {
		body := anthropicBody("m-responses", history)
		run := runTranslationCase(t, "responses", "m-responses", body)
		if run.status != 200 || run.calls != 1 {
			t.Fatalf("expected translated responses request, got status %d calls %d: %s", run.status, run.calls, run.response)
		}
		callIdx, call := responsesItemByType(t, run.payload, "function_call", "shot_1")
		outIdx, output := responsesItemByType(t, run.payload, "function_call_output", "shot_1")
		if callIdx >= outIdx {
			t.Fatalf("function_call_output precedes its function_call: %v", run.payload["input"])
		}
		if call["name"] != "screenshot" || str(call["arguments"]) == "" {
			t.Fatalf("invalid function_call shape: %v", call)
		}
		want := []any{
			object{"type": "input_text", "text": "screen"},
			object{"type": "input_image", "image_url": "data:image/png;base64,c2NyZWVu"},
		}
		if !reflect.DeepEqual(output["output"], want) {
			t.Fatalf("function_call_output.output = %#v, want %#v", output["output"], want)
		}
		if err := validateToolResultContract(mustDecodeObject(t, body), run.payload, "responses"); err != nil {
			t.Fatalf("tool-result contract violation: %v", err)
		}
	})

	t.Run("chat", func(t *testing.T) {
		body := anthropicBody("m-chat", history)
		run := runTranslationCase(t, "chat", "m-chat", body)
		if run.calls != 0 {
			t.Fatalf("chat route forwarded a tool_result image instead of rejecting it: %v", run.payload)
		}
		if run.status != 400 {
			t.Fatalf("expected HTTP 400 for unrepresentable tool_result image, got %d: %s", run.status, run.response)
		}
		env := mustDecodeObject(t, run.response)
		apiErr := obj(env["error"])
		if env["type"] != "error" || apiErr == nil || apiErr["type"] != "invalid_request_error" {
			t.Fatalf("expected invalid_request_error envelope: %s", run.response)
		}
		msg := strings.ToLower(str(apiErr["message"]))
		for _, want := range []string{"shot_1", "image", "chat", "cannot represent", "responses", "gemini"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("chat error message %q missing %q", msg, want)
			}
		}
	})

	t.Run("gemini truncated history keeps text-only part", func(t *testing.T) {
		const truncated = `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"orphan_1","content":[{"type":"text","text":"screen"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}]}]}]`
		body := anthropicBody("gemini-2.5-pro", truncated)
		run := runTranslationCase(t, "gemini", "gemini-2.5-pro", body)
		if run.status != 200 || run.calls != 1 {
			t.Fatalf("expected translated gemini request, got status %d calls %d: %s", run.status, run.calls, run.response)
		}
		contents := array(run.payload["contents"])
		if len(contents) != 1 {
			t.Fatalf("gemini contents = %v, want one user content", contents)
		}
		parts := array(obj(contents[0])["parts"])
		want := []any{object{"text": "screen"}}
		if !reflect.DeepEqual(parts, want) {
			t.Fatalf("gemini truncated-history parts = %#v, want %#v", parts, want)
		}
	})
}

func TestToolResultImageContract(t *testing.T) {
	const base64Image = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}`
	const urlImage = `{"type":"image","source":{"type":"url","url":"https://example.test/shot.png"}}`
	const unsupportedImage = `{"type":"image","source":{"type":"file_id","file_id":"file_1"}}`
	cases := append(basicToolResultContractCases(), []toolResultCase{
		{
			name:    "responses text-only blocks stay a string",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", "one\ntwo")
			},
		},
		{
			name:    "responses text-image-text ordering",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"before"},` + base64Image + `,{"type":"text","text":"after"}]}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", []any{
					object{"type": "input_text", "text": "before"},
					object{"type": "input_image", "image_url": "data:image/png;base64,c2NyZWVu"},
					object{"type": "input_text", "text": "after"},
				})
			},
		},
		{
			name:    "responses image-only tool_result",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[` + base64Image + `]}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", []any{
					object{"type": "input_image", "image_url": "data:image/png;base64,c2NyZWVu"},
				})
			},
		},
		{
			name:    "responses url image",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"remote"},` + urlImage + `]}]`),
			check: func(t *testing.T, payload object) {
				assertResponsesOutput(t, payload, "call_img", []any{
					object{"type": "input_text", "text": "remote"},
					object{"type": "input_image", "image_url": "https://example.test/shot.png"},
				})
			},
		},
		{
			name:    "responses parallel call association and order",
			dialect: "responses",
			history: toolHistory(
				`[{"type":"tool_use","id":"call_b","name":"b","input":{}},{"type":"tool_use","id":"call_a","name":"a","input":{}}]`,
				`[{"type":"tool_result","tool_use_id":"call_b","content":[{"type":"text","text":"b"},`+base64Image+`]},{"type":"tool_result","tool_use_id":"call_a","content":"a"}]`,
			),
			check: func(t *testing.T, payload object) {
				var ids []string
				for _, raw := range array(payload["input"]) {
					item := obj(raw)
					if item["type"] == "function_call_output" {
						ids = append(ids, str(item["call_id"]))
					}
				}
				if !reflect.DeepEqual(ids, []string{"call_b", "call_a"}) {
					t.Fatalf("function_call_output order = %v, want [call_b call_a]", ids)
				}
				assertResponsesOutput(t, payload, "call_b", []any{
					object{"type": "input_text", "text": "b"},
					object{"type": "input_image", "image_url": "data:image/png;base64,c2NyZWVu"},
				})
				assertResponsesOutput(t, payload, "call_a", "a")
			},
		},
		{
			name:    "chat text-only blocks stay a string",
			dialect: "chat",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}]`),
			check: func(t *testing.T, payload object) {
				if got := chatToolContent(t, payload, "call_img"); got != "one\ntwo" {
					t.Fatalf("chat tool content = %#v, want one\\ntwo", got)
				}
			},
		},
		{
			name:    "chat-noreason text-only",
			dialect: "chat-noreason",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":"plain"}]`),
			check: func(t *testing.T, payload object) {
				if got := chatToolContent(t, payload, "call_img"); got != "plain" {
					t.Fatalf("chat tool content = %#v, want plain", got)
				}
			},
		},
		{
			name:    "chat base64 image boundary",
			dialect: "chat",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"screen"},` + base64Image + `]}]`),
			wantErr: []string{"call_img", "image", "chat", "cannot represent", "responses", "gemini"},
		},
		{
			name:    "chat-noreason base64 image boundary",
			dialect: "chat-noreason",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"screen"},` + base64Image + `]}]`),
			wantErr: []string{"call_img", "image", "chat", "cannot represent", "responses", "gemini"},
		},
		{
			name:    "chat unsupported image source",
			dialect: "chat",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[` + unsupportedImage + `]}]`),
			wantErr: []string{"call_img", "image", "unsupported", "file_id"},
		},
		{
			name:    "responses unsupported image source",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[` + unsupportedImage + `]}]`),
			wantErr: []string{"call_img", "image", "unsupported", "file_id"},
		},
		{
			name:    "gemini unsupported image source",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[` + unsupportedImage + `]}]`),
			wantErr: []string{"call_img", "image", "unsupported", "file_id"},
		},
		{
			name:    "chat incomplete base64 image source",
			dialect: "chat",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"image","source":{"type":"base64","media_type":"image/png"}}]}]`),
			wantErr: []string{"call_img", "base64", "missing media_type or data"},
		},
		{
			name:    "responses url image source missing url",
			dialect: "responses",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"image","source":{"type":"url"}}]}]`),
			wantErr: []string{"call_img", "url", "no url"},
		},
		{
			name:    "gemini incomplete base64 image source",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"image","source":{"type":"base64","data":"c2NyZWVu"}}]}]`),
			wantErr: []string{"call_img", "base64", "missing media_type or data"},
		},
		{
			name:    "gemini url image",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"remote"},` + urlImage + `]}]`),
			check: func(t *testing.T, payload object) {
				fr := geminiFunctionResponse(t, payload, "call_img")
				parts := array(fr["parts"])
				if len(parts) != 1 || !reflect.DeepEqual(obj(parts[0])["fileData"], object{"fileUri": "https://example.test/shot.png"}) {
					t.Fatalf("gemini fileData parts = %v", fr)
				}
			},
		},
		{
			name:    "gemini image ordering",
			dialect: "gemini",
			model:   "gemini-2.5-pro",
			history: singleToolHistory(`[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}},{"type":"text","text":"middle"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"Yg=="}}]}]`),
			check: func(t *testing.T, payload object) {
				fr := geminiFunctionResponse(t, payload, "call_img")
				parts := array(fr["parts"])
				if len(parts) != 2 {
					t.Fatalf("gemini image parts = %v", fr)
				}
				for i, want := range []string{"YQ==", "Yg=="} {
					if obj(parts[i])["inlineData"].(object)["data"] != want {
						t.Fatalf("gemini image %d = %v, want data %q", i, parts[i], want)
					}
				}
			},
		},
	}...)
	runToolResultCases(t, cases)
}

func TestToolResultContract(t *testing.T) {
	cases := []toolResultCase{
		basicToolResultContractCases()[0],
		basicToolResultContractCases()[1],
		basicToolResultContractCases()[2],
		basicToolResultContractCases()[3],
		basicToolResultContractCases()[4],
	}
	runToolResultCases(t, cases)

	const request = `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_img","name":"screenshot","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_img","content":[{"type":"text","text":"screen"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c2NyZWVu"}}]}]}]}`
	in := mustDecodeObject(t, request)
	for _, tc := range []struct {
		name, dialect, payload string
	}{
		{
			"responses old text-only output",
			"responses",
			`{"input":[{"type":"function_call","call_id":"call_img","name":"screenshot","arguments":"{}"},{"type":"function_call_output","call_id":"call_img","output":"screen"}]}`,
		},
		{
			"chat old text-only tool message",
			"chat",
			`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_img","type":"function","function":{"name":"screenshot","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_img","content":"screen"}]}`,
		},
		{
			"gemini functionResponse without image parts",
			"gemini",
			`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_img","name":"screenshot","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call_img","name":"screenshot","response":{"result":"screen"}}}]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateToolResultContract(in, mustDecodeObject(t, tc.payload), tc.dialect)
			if err == nil {
				t.Fatal("guard accepted a payload with a dropped tool_result image")
			}
			msg := strings.ToLower(err.Error())
			if !strings.Contains(msg, "image") || !strings.Contains(msg, "drop") {
				t.Fatalf("guard error does not identify the dropped image: %v", err)
			}
		})
	}
}

type contractPart struct {
	kind      string
	text      string
	srcType   string
	mediaType string
	data      string
	url       string
}

type contractCall struct {
	id, name string
}

type contractToolResult struct {
	id      string
	name    string
	isError bool
	text    string
	parts   []contractPart
}

type contractInput struct {
	calls   []contractCall
	byID    map[string]string
	results []contractToolResult
}

func contractInputFrom(req object) *contractInput {
	ci := &contractInput{byID: make(map[string]string)}
	for _, rawMsg := range array(req["messages"]) {
		for _, raw := range blocks(obj(rawMsg)["content"]) {
			b := obj(raw)
			switch b["type"] {
			case "tool_use":
				id, name := str(b["id"]), str(b["name"])
				ci.calls = append(ci.calls, contractCall{id: id, name: name})
				ci.byID[id] = name
			case "tool_result":
				id := str(b["tool_use_id"])
				result := contractToolResult{id: id, name: ci.byID[id], isError: b["is_error"] == true}
				var texts []string
				for _, rawPart := range blocks(b["content"]) {
					part := obj(rawPart)
					switch part["type"] {
					case "text":
						text := str(part["text"])
						result.parts = append(result.parts, contractPart{kind: "text", text: text})
						texts = append(texts, text)
					case "image":
						src := obj(part["source"])
						result.parts = append(result.parts, contractPart{
							kind:      "image",
							srcType:   str(src["type"]),
							mediaType: str(src["media_type"]),
							data:      str(src["data"]),
							url:       str(src["url"]),
						})
					}
				}
				result.text = strings.Join(texts, "\n")
				ci.results = append(ci.results, result)
			}
		}
	}
	return ci
}

func (p contractPart) imageURL() string {
	if p.srcType == "base64" {
		return "data:" + p.mediaType + ";base64," + p.data
	}
	return p.url
}

func validateToolResultContract(in object, payload object, dialect string) error {
	ci := contractInputFrom(in)
	switch dialect {
	case "responses":
		return checkResponsesToolResultContract(ci, payload)
	case "chat", "chat-noreason":
		return checkChatToolResultContract(ci, payload)
	case "gemini":
		return checkGeminiToolResultContract(ci, payload)
	default:
		return fmt.Errorf("unsupported dialect %q", dialect)
	}
}

func checkResponsesToolResultContract(ci *contractInput, payload object) error {
	input := array(payload["input"])
	callIndex := make(map[string]int)
	callNames := make(map[string]string)
	type outputItem struct {
		index int
		item  object
	}
	var outputs []outputItem
	for i, raw := range input {
		item := obj(raw)
		switch item["type"] {
		case "function_call":
			id := str(item["call_id"])
			if id == "" || str(item["name"]) == "" {
				return fmt.Errorf("responses function_call missing call_id or name: %v", item)
			}
			if _, dup := callIndex[id]; dup {
				return fmt.Errorf("responses duplicate function_call for %q", id)
			}
			if _, ok := item["arguments"].(string); !ok {
				return fmt.Errorf("responses function_call %q arguments must be a string: %v", id, item)
			}
			callIndex[id] = i
			callNames[id] = str(item["name"])
		case "function_call_output":
			outputs = append(outputs, outputItem{index: i, item: item})
		}
	}
	for _, call := range ci.calls {
		if _, ok := callIndex[call.id]; !ok {
			return fmt.Errorf("responses dropped function_call association for %q", call.id)
		}
		if callNames[call.id] != call.name {
			return fmt.Errorf("responses function_call %q name = %q, want %q", call.id, callNames[call.id], call.name)
		}
	}
	if len(outputs) != len(ci.results) {
		return fmt.Errorf("responses has %d function_call_output items for %d tool_results", len(outputs), len(ci.results))
	}
	for i, result := range ci.results {
		entry := outputs[i]
		item := entry.item
		if str(item["call_id"]) != result.id {
			return fmt.Errorf("responses function_call_output order/association = %q, want %q at index %d", str(item["call_id"]), result.id, i)
		}
		callPos, ok := callIndex[result.id]
		if !ok {
			return fmt.Errorf("responses function_call_output %q has no function_call", result.id)
		}
		if callPos >= entry.index {
			return fmt.Errorf("responses function_call_output %q precedes its function_call", result.id)
		}
		hasImage := false
		for _, part := range result.parts {
			if part.kind == "image" {
				hasImage = true
			}
		}
		switch output := item["output"].(type) {
		case string:
			if hasImage {
				return fmt.Errorf("responses function_call_output %q dropped image: output is text-only %q", result.id, output)
			}
			if output != result.text {
				return fmt.Errorf("responses function_call_output %q text = %q, want %q", result.id, output, result.text)
			}
		case []any:
			if len(output) != len(result.parts) {
				return fmt.Errorf("responses function_call_output %q has %d parts for %d blocks (dropped image if image block missing)", result.id, len(output), len(result.parts))
			}
			for j, raw := range output {
				got := obj(raw)
				want := result.parts[j]
				switch want.kind {
				case "text":
					if got["type"] != "input_text" || str(got["text"]) != want.text {
						return fmt.Errorf("responses function_call_output %q part %d = %v, want input_text %q", result.id, j, got, want.text)
					}
				case "image":
					if got["type"] != "input_image" || str(got["image_url"]) != want.imageURL() {
						return fmt.Errorf("responses function_call_output %q part %d = %v, want input_image %q", result.id, j, got, want.imageURL())
					}
				}
			}
		default:
			return fmt.Errorf("responses function_call_output %q output has invalid shape %T", result.id, item["output"])
		}
	}
	return nil
}

func chatToolText(content any) (string, error) {
	switch c := content.(type) {
	case string:
		return c, nil
	case []any:
		var texts []string
		for _, raw := range c {
			part := obj(raw)
			if part["type"] != "text" {
				return "", fmt.Errorf("chat tool content part type %v is not allowed by the Chat Completions schema", part["type"])
			}
			text, ok := part["text"].(string)
			if !ok {
				return "", fmt.Errorf("chat tool content text part missing string text: %v", part)
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "\n"), nil
	default:
		return "", fmt.Errorf("chat tool content has invalid shape %T", content)
	}
}

func checkChatToolResultContract(ci *contractInput, payload object) error {
	callNames := make(map[string]string)
	type toolItem struct {
		index   int
		id      string
		content any
	}
	var tools []toolItem
	for i, raw := range array(payload["messages"]) {
		m := obj(raw)
		switch m["role"] {
		case "assistant":
			for _, rawCall := range array(m["tool_calls"]) {
				call := obj(rawCall)
				id := str(call["id"])
				fn := obj(call["function"])
				if call["type"] != "function" || id == "" || str(fn["name"]) == "" {
					return fmt.Errorf("chat assistant tool_call has invalid shape: %v", call)
				}
				if _, ok := fn["arguments"].(string); !ok {
					return fmt.Errorf("chat assistant tool_call %q arguments must be a string: %v", id, call)
				}
				callNames[id] = str(fn["name"])
			}
		case "tool":
			id := str(m["tool_call_id"])
			if id == "" {
				return fmt.Errorf("chat tool message missing tool_call_id: %v", m)
			}
			tools = append(tools, toolItem{index: i, id: id, content: m["content"]})
		}
	}
	for _, call := range ci.calls {
		if name, ok := callNames[call.id]; !ok || name != call.name {
			return fmt.Errorf("chat tool_call association for %q = %q, want %q", call.id, name, call.name)
		}
	}
	if len(tools) != len(ci.results) {
		return fmt.Errorf("chat has %d tool messages for %d tool_results", len(tools), len(ci.results))
	}
	for i, result := range ci.results {
		tool := tools[i]
		if tool.id != result.id {
			return fmt.Errorf("chat tool message order/association = %q, want %q at index %d", tool.id, result.id, i)
		}
		text, err := chatToolText(tool.content)
		if err != nil {
			return fmt.Errorf("chat tool message %q: %w", result.id, err)
		}
		for _, part := range result.parts {
			if part.kind == "image" {
				return fmt.Errorf("chat tool message %q dropped image: Chat Completions tool content cannot carry images (got %q)", result.id, text)
			}
		}
		if text != result.text {
			return fmt.Errorf("chat tool message %q content = %q, want %q", result.id, text, result.text)
		}
	}
	return nil
}

func checkGeminiToolResultContract(ci *contractInput, payload object) error {
	callNames := make(map[string]string)
	type resultItem struct {
		id     string
		name   string
		fr     object
		parts  []any
		rawObj object
	}
	var results []resultItem
	for _, rawContent := range array(payload["contents"]) {
		for _, rawPart := range array(obj(rawContent)["parts"]) {
			part := obj(rawPart)
			if fc := obj(part["functionCall"]); fc != nil {
				id, name := str(fc["id"]), str(fc["name"])
				if name == "" {
					return fmt.Errorf("gemini functionCall missing name: %v", fc)
				}
				if id != "" {
					callNames[id] = name
				}
			}
			if fr := obj(part["functionResponse"]); fr != nil {
				results = append(results, resultItem{
					id:     str(fr["id"]),
					name:   str(fr["name"]),
					fr:     fr,
					parts:  array(fr["parts"]),
					rawObj: fr,
				})
			}
		}
	}
	for _, call := range ci.calls {
		if name, ok := callNames[call.id]; !ok || name != call.name {
			return fmt.Errorf("gemini functionCall association for %q = %q, want %q", call.id, name, call.name)
		}
	}
	var expected []contractToolResult
	for _, result := range ci.results {
		if result.name != "" {
			expected = append(expected, result)
		}
	}
	if len(results) != len(expected) {
		return fmt.Errorf("gemini has %d functionResponse items for %d named tool_results", len(results), len(expected))
	}
	for i, result := range expected {
		got := results[i]
		if got.id != result.id || got.name != result.name {
			return fmt.Errorf("gemini functionResponse order/association = (%q,%q), want (%q,%q) at index %d", got.id, got.name, result.id, result.name, i)
		}
		field := "result"
		if result.isError {
			field = "error"
		}
		response := obj(got.fr["response"])
		if response == nil || response[field] != result.text {
			return fmt.Errorf("gemini functionResponse %q response.%s = %v, want %q", result.id, field, response, result.text)
		}
		var wantImages []contractPart
		for _, part := range result.parts {
			if part.kind == "image" {
				wantImages = append(wantImages, part)
			}
		}
		if len(wantImages) == 0 {
			if len(got.parts) != 0 {
				return fmt.Errorf("gemini functionResponse %q has unexpected parts %v", result.id, got.parts)
			}
			continue
		}
		if len(got.parts) != len(wantImages) {
			return fmt.Errorf("gemini functionResponse %q dropped image: got %d parts, want %d images", result.id, len(got.parts), len(wantImages))
		}
		for j, part := range got.parts {
			gotPart := obj(part)
			want := wantImages[j]
			switch want.srcType {
			case "base64":
				inline := obj(gotPart["inlineData"])
				if inline == nil || str(inline["mimeType"]) != want.mediaType || str(inline["data"]) != want.data {
					return fmt.Errorf("gemini functionResponse %q image %d inlineData = %v, want mimeType %q data %q", result.id, j, gotPart, want.mediaType, want.data)
				}
			case "url":
				file := obj(gotPart["fileData"])
				if file == nil || str(file["fileUri"]) != want.url {
					return fmt.Errorf("gemini functionResponse %q image %d fileData = %v, want fileUri %q", result.id, j, gotPart, want.url)
				}
			default:
				return fmt.Errorf("gemini functionResponse %q image %d has unsupported source %q", result.id, j, want.srcType)
			}
		}
	}
	return nil
}
