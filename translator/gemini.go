package translator

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/url"
	"strings"
)

const unsignedGeminiCall = "skip_thought_signature_validator"

type geminiCodec struct{}

// GeminiEndpoint joins a gateway root or versioned base to a model action.
func GeminiEndpoint(base, model string, stream bool) string {
	base = strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1beta"), "/v1")
	action := ":generateContent"
	if stream {
		action = ":streamGenerateContent?alt=sse"
	}
	return base + "/v1beta/models/" + url.PathEscape(model) + action
}

func (geminiCodec) endpoint(c *snapshot, route ModelRoute, stream bool) string {
	return GeminiEndpoint(c.Upstream, route.Name, stream)
}

func geminiImage(b object) object {
	src := obj(b["source"])
	if src["type"] == "base64" {
		return object{"inlineData": object{"mimeType": src["media_type"], "data": src["data"]}}
	}
	if uri := str(src["url"]); uri != "" {
		return object{"fileData": object{"fileUri": uri}}
	}
	return nil
}

func geminiContents(s *sidecar, model string, history []any) ([]object, error) {
	names := map[string]string{}
	var contents []object
	var results, parts []object
	flush := func() {
		if len(results)+len(parts) > 0 {
			contents = append(contents, object{"role": "user", "parts": append(results, parts...)})
		}
		results, parts = nil, nil
	}
	for _, raw := range history {
		m := obj(raw)
		assistant := m["role"] == "assistant"
		if assistant {
			flush()
		}
		for _, v := range blocks(m["content"]) {
			b := obj(v)
			switch b["type"] {
			case "text":
				if str(b["text"]) != "" {
					parts = append(parts, object{"text": b["text"]})
				}
			case "image":
				if image := geminiImage(b); image != nil {
					parts = append(parts, image)
				}
			case "tool_use":
				id, name := str(b["id"]), str(b["name"])
				names[id] = name
				sig := str(s.get(model, id))
				if sig == "" {
					sig = unsignedGeminiCall
				}
				args := obj(b["input"])
				if args == nil {
					args = object{}
				}
				parts = append(parts, object{"functionCall": object{"id": id, "name": name, "args": args}, "thoughtSignature": sig})
			case "tool_result":
				id := str(b["tool_use_id"])
				contentParts, err := toolResultParts(id, b["content"])
				if err != nil {
					return nil, err
				}
				name := names[id]
				text := textOf(b["content"])
				if name == "" { // Truncated history: never invent a function name.
					var images []object
					for _, p := range contentParts {
						if p.kind == "image" {
							if image := geminiImage(p.image); image != nil {
								images = append(images, image)
							}
						}
					}
					if len(images) == 0 {
						if text != "" {
							parts = append(parts, object{"text": text})
						}
						continue
					}
					for _, p := range contentParts {
						switch p.kind {
						case "text":
							if p.text != "" {
								parts = append(parts, object{"text": p.text})
							}
						case "image":
							if image := geminiImage(p.image); image != nil {
								parts = append(parts, image)
							}
						}
					}
					continue
				}
				resp := object{"result": text}
				if b["is_error"] == true {
					resp = object{"error": text}
				}
				result := object{"id": id, "name": name, "response": resp}
				var images []object
				for _, p := range contentParts {
					if p.kind == "image" {
						if image := geminiImage(p.image); image != nil {
							images = append(images, image)
						}
					}
				}
				if len(images) > 0 {
					result["parts"] = images
				}
				results = append(results, object{"functionResponse": result})
			}
		}
		if assistant && len(parts) > 0 {
			contents = append(contents, object{"role": "model", "parts": parts})
			parts = nil
		}
	}
	flush()
	return contents, nil
}

// Only filter schema keywords. A user property named e.g. "additionalProperties"
// is an argument name and must survive.
func geminiSchema(v any) any {
	switch x := v.(type) {
	case object:
		out := object{}
		for key, value := range x {
			switch key {
			case "$schema", "additionalProperties", "$id", "$comment", "examples", "patternProperties", "unevaluatedProperties":
				continue
			case "properties", "$defs", "definitions":
				fields := object{}
				for name, field := range obj(value) {
					fields[name] = geminiSchema(field)
				}
				out[key] = fields
			default:
				out[key] = geminiSchema(value)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = geminiSchema(item)
		}
		return out
	}
	return v
}

func (geminiCodec) translate(s *sidecar, route ModelRoute, in object) (object, error) {
	contents, err := geminiContents(s, route.Name, array(in["messages"]))
	if err != nil {
		return nil, err
	}
	out := object{"contents": contents}
	if system := textOf(in["system"]); system != "" {
		out["systemInstruction"] = object{"parts": []object{{"text": system}}}
	}
	var declarations []object
	for _, raw := range array(in["tools"]) {
		tool := obj(raw)
		if str(tool["name"]) == "" {
			continue
		}
		fn := object{"name": tool["name"], "description": str(tool["description"])}
		if schema := obj(tool["input_schema"]); schema != nil {
			fn["parameters"] = geminiSchema(schema)
		}
		declarations = append(declarations, fn)
	}
	if len(declarations) > 0 {
		out["tools"] = []object{{"functionDeclarations": declarations}}
	}
	if choice := obj(in["tool_choice"]); choice != nil {
		cfg := object{"mode": "AUTO"}
		switch choice["type"] {
		case "none":
			cfg["mode"] = "NONE"
		case "any":
			cfg["mode"] = "ANY"
		case "tool":
			cfg["mode"] = "ANY"
			cfg["allowedFunctionNames"] = []string{str(choice["name"])}
		}
		out["toolConfig"] = object{"functionCallingConfig": cfg}
	}
	gen := object{}
	for src, dst := range map[string]string{"max_tokens": "maxOutputTokens", "temperature": "temperature", "top_p": "topP", "stop_sequences": "stopSequences"} {
		if v, ok := in[src]; ok {
			gen[dst] = v
		}
	}
	if e := effort(in); e != "" {
		thinking := object{"includeThoughts": true}
		if budget := num(obj(in["thinking"])["budget_tokens"]); budget > 0 && obj(in["output_config"])["effort"] == nil {
			thinking["thinkingBudget"] = budget
		} else if isGemini25Model(route.Name) {
			thinking["thinkingBudget"] = gemini25Budget(e)
		} else {
			level := strings.ToUpper(e)
			if level == "XHIGH" {
				level = "HIGH"
			}
			thinking["thinkingLevel"] = level
		}
		gen["thinkingConfig"] = thinking
	}
	if len(gen) > 0 {
		out["generationConfig"] = gen
	}
	return out, nil
}

type geminiTurn struct {
	signatures map[*block]string
	pending    string
	finished   bool
}

func (g *geminiTurn) apply(t *turn, out object) {
	if u := obj(out["usageMetadata"]); u != nil {
		if _, ok := u["promptTokenCount"]; ok {
			cached := num(u["cachedContentTokenCount"])
			t.usage["input_tokens"] = max(0, num(u["promptTokenCount"])-cached)
			t.usage["cache_read_input_tokens"] = cached
		}
		if u["candidatesTokenCount"] != nil || u["thoughtsTokenCount"] != nil {
			t.usage["output_tokens"] = num(u["candidatesTokenCount"]) + num(u["thoughtsTokenCount"])
		}
	}
	candidates := array(out["candidates"])
	if len(candidates) == 0 {
		return
	}
	c := obj(candidates[0])
	for _, raw := range array(obj(c["content"])["parts"]) {
		p := obj(raw)
		sig := str(p["thoughtSignature"])
		if fc := obj(p["functionCall"]); fc != nil {
			id := str(fc["id"])
			if id == "" {
				id = "call_" + rand.Text()
			}
			args := "{}"
			if input := obj(fc["args"]); input != nil {
				b, _ := json.Marshal(input)
				args = string(b)
			}
			call := t.call(len(t.calls), id, str(fc["name"]), args)
			t.closeBlock(call)
			if sig == "" {
				sig = g.pending
			}
			g.pending = ""
			if g.signatures == nil {
				g.signatures = map[*block]string{}
			}
			g.signatures[call] = sig
		} else {
			kind := "text"
			if p["thought"] == true {
				kind = "thinking"
			}
			t.text(kind, str(p["text"]))
			if sig != "" {
				g.pending = sig
			}
		}
	}
	if reason := str(c["finishReason"]); reason != "" {
		g.finished = true
		if reason == "MAX_TOKENS" {
			t.stop = "max_tokens"
		}
	}
}

func isGemini25Model(name string) bool {
	base := strings.ToLower(name[strings.LastIndexByte(name, '/')+1:])
	return strings.HasPrefix(base, "gemini-2.5")
}

func gemini25Budget(e string) int {
	switch strings.ToLower(e) {
	case "low":
		return 4096
	case "medium":
		return 8192
	default:
		return 16384
	}
}

func (g *geminiTurn) finish(t *turn) {
	if t.stop != "max_tokens" && t.hasToolUse() {
		t.stop = "tool_use"
	}
	t.finish(func(b *block) any {
		if sig := g.signatures[b]; sig != "" {
			return sig
		}
		return nil
	})
}

func (geminiCodec) complete(t *turn, out object) {
	if len(array(out["candidates"])) == 0 {
		t.fail(nil)
		return
	}
	var g geminiTurn
	g.apply(t, out)
	g.finish(t)
}

func (geminiCodec) stream(t *turn, r io.Reader) {
	var g geminiTurn
	var failure object
	err := scanSSE(r, func(line []byte) bool {
		if string(line) == "[DONE]" {
			g.finished = true
			return true
		}
		out, err := decode(bytes.NewReader(line))
		if err != nil {
			g.finished = false
			return true
		}
		if failure = obj(out["error"]); failure != nil {
			return true
		}
		g.apply(t, out)
		return false
	})
	if err != nil || failure != nil || !g.finished {
		t.fail(failure)
		return
	}
	g.finish(t)
}
