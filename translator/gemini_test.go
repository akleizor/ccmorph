package translator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestGeminiRoundTrip(t *testing.T) {
	const parts = `{"text":"plan","thought":true,"thoughtSignature":"hidden-thought"},{"text":"answer"},{"functionCall":{"name":"first","id":"known","args":{"n":1}},"thoughtSignature":"hidden-first"},{"functionCall":{"name":"second"},"thoughtSignature":"hidden-second"}`
	const usage = `{"promptTokenCount":12,"cachedContentTokenCount":4,"candidatesTokenCount":5,"thoughtsTokenCount":2}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			requests := make(chan object, 2)
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := decode(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				requests <- body
				if r.Header.Get("X-Goog-Api-Key") != "test-key" {
					t.Error("missing key")
				}
				if r.URL.RequestURI() == "/root/v1beta/models/team%2Fgemini-pro:streamGenerateContent?alt=sse" && stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[%s]}}]}\n\ndata: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":%s}\n\n", parts, usage)
					return
				}
				if stream || r.URL.RequestURI() != "/root/v1beta/models/team%2Fgemini-pro:generateContent" {
					t.Errorf("bad endpoint %s", r.URL)
				}
				fmt.Fprintf(w, `{"candidates":[{"content":{"parts":[%s]},"finishReason":"STOP"}],"usageMetadata":%s}`, parts, usage)
			}))
			defer gw.Close()
			s := &server{}
			publish(t, s, Config{Host: "127.0.0.1", APIKey: "test-key", Upstream: gw.URL + "/root/v1beta/", Models: []ModelRoute{{Name: "team/gemini-pro", Dialect: "gemini"}}})
			got := send(t, s, fmt.Sprintf(`{"model":"team/gemini-pro","stream":%t,"system":"guide","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}],"max_tokens":32,"top_p":0.8,"temperature":0,"stop_sequences":["stop"],"thinking":{"type":"enabled","budget_tokens":16},"tool_choice":{"type":"tool","name":"first"},"tools":[{"name":"first","input_schema":{"$schema":"unsupported","type":"object","properties":{"n":{"type":"number","additionalProperties":false}}}}]}`, stream))
			for _, want := range []string{`"thinking":"plan"`, `"text":"answer"`, `"id":"known"`, `"name":"second"`, `"stop_reason":"tool_use"`, `"input_tokens":8`, `"output_tokens":7`, `"cache_read_input_tokens":4`} {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %s: %s", want, got)
				}
			}
			if strings.Contains(got, "hidden-") || strings.Contains(got, "thoughtSignature") {
				t.Fatal("signature leaked")
			}
			generated := regexp.MustCompile(`call_[a-zA-Z0-9]+`).FindString(got)
			if generated == "" {
				t.Fatal(got)
			}
			first := <-requests
			config := obj(first["generationConfig"])
			thinking := obj(config["thinkingConfig"])
			if num(config["maxOutputTokens"]) != 32 || config["temperature"] == nil || config["topP"] == nil || len(array(config["stopSequences"])) != 1 || num(thinking["thinkingBudget"]) != 16 || thinking["includeThoughts"] != true {
				t.Fatal(config)
			}
			wire := fmt.Sprint(first)
			for _, key := range []string{"systemInstruction", "guide", "functionDeclarations", "allowedFunctionNames", "ANY", "inlineData", "image/png", "YWJj"} {
				if !strings.Contains(wire, key) {
					t.Fatalf("missing %s in %s", key, wire)
				}
			}
			if strings.Contains(wire, "$schema") || strings.Contains(wire, "additionalProperties") {
				t.Fatal(wire)
			}
			send(t, s, fmt.Sprintf(`{"model":"team/gemini-pro","stream":%t,"thinking":{"type":"disabled"},"output_config":{"effort":"high"},"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"known","name":"first"},{"type":"tool_use","id":%q,"name":"second"},{"type":"tool_use","id":"old","name":"lost"}]},{"role":"user","content":[{"type":"text","text":"next"},{"type":"tool_result","tool_use_id":%q,"content":"two","is_error":true}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"known","content":"one"},{"type":"tool_result","tool_use_id":"old","content":"three"}]}]}`, stream, generated, generated))
			replay := <-requests
			if obj(replay["generationConfig"])["thinkingConfig"] != nil {
				t.Fatal(replay)
			}
			contents := array(replay["contents"])
			if len(contents) != 2 || obj(contents[0])["role"] != "model" || obj(contents[1])["role"] != "user" {
				t.Fatal(contents)
			}
			calls := array(obj(contents[0])["parts"])
			results := array(obj(contents[1])["parts"])
			if len(calls) != 3 || len(results) != 4 || obj(results[3])["text"] != "next" {
				t.Fatal(contents)
			}
			for i, sig := range []string{"hidden-first", "hidden-second", "skip_thought_signature_validator"} {
				if obj(calls[i])["thoughtSignature"] != sig {
					t.Fatal(calls)
				}
			}
			for i, name := range []string{"second", "first", "lost"} {
				if obj(obj(results[i])["functionResponse"])["name"] != name {
					t.Fatal(results)
				}
			}
			if obj(obj(results[0])["functionResponse"])["response"].(object)["error"] != "two" {
				t.Fatalf("expected is_error tool_result under response.error: %v", results[0])
			}
		})
	}
}

func TestGemini25EffortWireFormat(t *testing.T) {
	requests := make(chan object, 8)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := decode(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- body
		thinking := obj(obj(body["generationConfig"])["thinkingConfig"])
		if strings.Contains(strings.ToLower(r.URL.Path), "gemini-2.5") {
			if _, hasLevel := thinking["thinkingLevel"]; hasLevel {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"message":"thinkingLevel is not supported on Gemini 2.5"}}`)
				return
			}
		}
		fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer gw.Close()

	s := &server{}
	publish(t, s, Config{
		Host:     "127.0.0.1",
		APIKey:   "test-key",
		Upstream: gw.URL + "/root/v1beta/",
		Models: []ModelRoute{
			{Name: "gemini-2.5-pro", Dialect: "gemini"},
			{Name: "team/gemini-2.5-pro", Dialect: "gemini"},
			{Name: "gemini-3-pro", Dialect: "gemini"},
		},
	})

	post := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	for _, tc := range []struct {
		name, model, thinking, effort string
		wantStatus                    int
		wantBudget                    int
		wantLevel                     string
		wantErr                       []string
		wantRequests                  bool
	}{
		{
			name:         "gemini-2.5 explicit high uses thinkingBudget",
			model:        "gemini-2.5-pro",
			thinking:     `{"type":"adaptive"}`,
			effort:       "high",
			wantStatus:   http.StatusOK,
			wantBudget:   16384,
			wantRequests: true,
		},
		{
			name:         "gemini-2.5 namespaced model uses thinkingBudget",
			model:        "team/gemini-2.5-pro",
			thinking:     `{"type":"adaptive"}`,
			effort:       "high",
			wantStatus:   http.StatusOK,
			wantBudget:   16384,
			wantRequests: true,
		},
		{
			name:         "gemini-2.5 adaptive default uses thinkingBudget",
			model:        "gemini-2.5-pro",
			thinking:     `{"type":"adaptive"}`,
			wantStatus:   http.StatusOK,
			wantBudget:   16384,
			wantRequests: true,
		},
		{
			name:         "gemini-2.5 low maps to budget",
			model:        "gemini-2.5-pro",
			thinking:     `{"type":"adaptive"}`,
			effort:       "low",
			wantStatus:   http.StatusOK,
			wantBudget:   4096,
			wantRequests: true,
		},
		{
			name:         "gemini-2.5 medium maps to budget",
			model:        "gemini-2.5-pro",
			thinking:     `{"type":"adaptive"}`,
			effort:       "medium",
			wantStatus:   http.StatusOK,
			wantBudget:   8192,
			wantRequests: true,
		},
		{
			name:         "gemini-3 control keeps thinkingLevel",
			model:        "gemini-3-pro",
			thinking:     `{"type":"adaptive"}`,
			effort:       "high",
			wantStatus:   http.StatusOK,
			wantLevel:    "HIGH",
			wantRequests: true,
		},
		{
			name:         "gemini-2.5 explicit budget_tokens is preserved",
			model:        "gemini-2.5-pro",
			thinking:     `{"type":"enabled","budget_tokens":32769}`,
			wantStatus:   http.StatusOK,
			wantBudget:   32769,
			wantRequests: true,
		},
		{
			name:       "gemini-2.5 rejects xhigh",
			model:      "gemini-2.5-pro",
			thinking:   `{"type":"adaptive"}`,
			effort:     "xhigh",
			wantStatus: http.StatusBadRequest,
			wantErr:    []string{"xhigh", "gemini-2.5-pro", "low, medium"},
		},
		{
			name:       "gemini-2.5 rejects max",
			model:      "gemini-2.5-pro",
			thinking:   `{"type":"adaptive"}`,
			effort:     "max",
			wantStatus: http.StatusBadRequest,
			wantErr:    []string{"max", "gemini-2.5-pro", "low, medium"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for len(requests) > 0 {
				<-requests
			}
			fields := fmt.Sprintf(`"model":%q,"messages":[{"role":"user","content":"hi"}]`, tc.model)
			if tc.thinking != "" {
				fields += `,"thinking":` + tc.thinking
			}
			if tc.effort != "" {
				fields += fmt.Sprintf(`,"output_config":{"effort":%q}`, tc.effort)
			}
			w := post(t, "{"+fields+"}")
			if w.Code != tc.wantStatus {
				t.Fatalf("HTTP %d, want %d: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if !tc.wantRequests {
				if len(requests) != 0 {
					t.Fatalf("unsupported effort must not reach upstream: %v", <-requests)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(w.Body.String(), want) {
						t.Fatalf("error %q missing %q", w.Body.String(), want)
					}
				}
				return
			}
			if !strings.Contains(w.Body.String(), `"text":"ok"`) || !strings.Contains(w.Body.String(), `"stop_reason":"end_turn"`) {
				t.Fatalf("request did not complete: %s", w.Body.String())
			}
			var wire object
			select {
			case wire = <-requests:
			default:
				t.Fatal("expected an upstream request")
			}
			thinking := obj(obj(wire["generationConfig"])["thinkingConfig"])
			if tc.wantLevel != "" {
				if thinking["thinkingLevel"] != tc.wantLevel || thinking["thinkingBudget"] != nil {
					t.Fatalf("want thinkingLevel=%s and no budget, got %v", tc.wantLevel, thinking)
				}
				return
			}
			if num(thinking["thinkingBudget"]) != tc.wantBudget || thinking["thinkingLevel"] != nil {
				t.Fatalf("want thinkingBudget=%d and no level, got %v", tc.wantBudget, thinking)
			}
		})
	}
}

func TestGeminiThinkingConfigAndEmptySigSkip(t *testing.T) {
	sc := &sidecar{}
	for _, tc := range []struct {
		model, effort      string
		wantBudget         int
		wantLevel, wantErr string
	}{
		{"gemini-2.5-pro", "high", 16384, "", ""},
		{"gemini-3-pro", "xhigh", 0, "XHIGH", ""},
		{"gemini-3-pro", "max", 0, "MAX", ""},
		{"gemini-2.5-pro", "xhigh", 0, "", "unsupported effort"},
		{"gemini-2.5-pro", "max", 0, "", "unsupported effort"},
	} {
		in := object{"output_config": object{"effort": tc.effort}, "messages": []any{object{"role": "user", "content": "hi"}}}
		out, err := translateRequestErr(geminiCodec{}, sc, ModelRoute{Name: tc.model, Dialect: "gemini"}, in)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s/%s want error containing %q, got out=%v err=%v", tc.model, tc.effort, tc.wantErr, out, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s/%s translateRequestErr: %v", tc.model, tc.effort, err)
		}
		got := obj(obj(out["generationConfig"])["thinkingConfig"])
		if tc.wantLevel != "" {
			if got["thinkingLevel"] != tc.wantLevel || got["thinkingBudget"] != nil {
				t.Fatalf("%s/%s must pass thinkingLevel=%s verbatim without clamping: %v", tc.model, tc.effort, tc.wantLevel, got)
			}
			continue
		}
		if fmt.Sprint(got["thinkingBudget"]) != fmt.Sprint(tc.wantBudget) || got["thinkingLevel"] != nil {
			t.Fatalf("%s/%s must use thinkingBudget=%d without thinkingLevel: %v", tc.model, tc.effort, tc.wantBudget, got)
		}
	}
	w := httptest.NewRecorder()
	turn := newTurn(geminiCodec{}, sc, ModelRoute{Name: "gemini-3-pro", Dialect: "gemini"}, w, false)
	turn.complete(object{"candidates": []any{object{
		"content":      object{"parts": []any{object{"functionCall": object{"id": "unsigned", "name": "f", "args": object{}}}}},
		"finishReason": "STOP",
	}}})
	if sc.get("gemini-3-pro", "unsigned") != nil {
		t.Fatalf("empty signature must not be saved to sidecar")
	}
}

func TestGeminiTerminalEvents(t *testing.T) {
	for _, tc := range []struct{ name, wire, want string }{
		{"error", `{"error":{"message":"rejected"}}`, `"message":"rejected"`},
		{"limit", `{"candidates":[{"finishReason":"MAX_TOKENS"}]}`, `"stop_reason":"max_tokens"`},
		{"normal", `{"candidates":[{"finishReason":"STOP"}]}`, `"stop_reason":"end_turn"`},
		{"truncated", `{"candidates":[{"content":{"parts":[{"text":"part"}]}}]}`, `"type":"error"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			turn := newTurn(geminiCodec{}, &sidecar{}, ModelRoute{}, w, true)
			turn.stream(strings.NewReader("data: " + tc.wire + "\n\n"))
			got, _ := io.ReadAll(w.Body)
			if !strings.Contains(string(got), tc.want) {
				t.Fatal(string(got))
			}
		})
	}
}
