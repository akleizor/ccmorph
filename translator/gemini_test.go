package translator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
			s := &server{path: filepath.Join(t.TempDir(), "config.json")}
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

func TestGeminiThinkingConfigAndEmptySigSkip(t *testing.T) {
	sc := &sidecar{}
	in := object{"output_config": object{"effort": "high"}, "messages": []any{object{"role": "user", "content": "hi"}}}
	out25, err := translateRequestErr(geminiCodec{}, sc, ModelRoute{Name: "gemini-2.5-pro", Dialect: "gemini"}, in)
	if err != nil {
		t.Fatalf("gemini-2.5 translateRequestErr: %v", err)
	}
	tc25 := obj(obj(out25["generationConfig"])["thinkingConfig"])
	if tc25["thinkingBudget"] != 16384 || tc25["thinkingLevel"] != nil {
		t.Fatalf("gemini-2.5 must use thinkingBudget: %v", tc25)
	}
	out3, err := translateRequestErr(geminiCodec{}, sc, ModelRoute{Name: "gemini-3-pro", Dialect: "gemini"}, in)
	if err != nil {
		t.Fatalf("gemini-3 translateRequestErr: %v", err)
	}
	tc3 := obj(obj(out3["generationConfig"])["thinkingConfig"])
	if tc3["thinkingLevel"] != "HIGH" || tc3["thinkingBudget"] != nil {
		t.Fatalf("gemini-3+ must use thinkingLevel: %v", tc3)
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
