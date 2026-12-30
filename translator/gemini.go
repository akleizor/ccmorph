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
	return GeminiEndpoint(c.cfg.Upstream, route.Name, stream)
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

type geminiContentBuilder struct {
	s        *sidecar
	model    string
	names    map[string]string
	contents []object
	results  []object
	parts    []object
}

func (gb *geminiContentBuilder) flush() {
	if len(gb.results)+len(gb.parts) > 0 {
		gb.contents = append(gb.contents, object{"role": "user", "parts": append(gb.results, gb.parts...)})
	}
	gb.results, gb.parts = nil, nil
}

func (gb *geminiContentBuilder) addToolUse(b object) {
	id, name := str(b["id"]), str(b["name"])
	gb.names[id] = name
	sig := str(gb.s.get(gb.model, id))
	if sig == "" {
		sig = unsignedGeminiCall
	}
	args := obj(b["input"])
	if args == nil {
		args = object{}
	}
	gb.parts = append(gb.parts, object{"functionCall": object{"id": id, "name": name, "args": args}, "thoughtSignature": sig})
}

func (gb *geminiContentBuilder) addToolResult(b object) error {
	id := str(b["tool_use_id"])
	name := gb.names[id]
	text := textOf(b["content"])
	if name == "" { // Truncated history: never invent a function name.
		if text != "" {
			gb.parts = append(gb.parts, object{"text": text})
		}
		return nil
	}
	result, err := buildGeminiFunctionResponse(b, id, name, text)
	if err != nil {
		return err
	}
	gb.results = append(gb.results, result)
	return nil
}

func (gb *geminiContentBuilder) addBlock(b object) error {
	switch b["type"] {
	case "text":
		if str(b["text"]) != "" {
			gb.parts = append(gb.parts, object{"text": b["text"]})
		}
	case "image":
		if image := geminiImage(b); image != nil {
			gb.parts = append(gb.parts, image)
		}
	case "tool_use":
		gb.addToolUse(b)
	case "tool_result":
		return gb.addToolResult(b)
	}
	return nil
}

func geminiContents(s *sidecar, model string, history []any) ([]object, error) {
	gb := geminiContentBuilder{s: s, model: model, names: map[string]string{}}
	for _, raw := range history {
		m := obj(raw)
		assistant := m["role"] == "assistant"
		if assistant {
			gb.flush()
		}
		for _, v := range blocks(m["content"]) {
			if err := gb.addBlock(obj(v)); err != nil {
				return nil, err
			}
		}
		if assistant && len(gb.parts) > 0 {
			gb.contents = append(gb.contents, object{"role": "model", "parts": gb.parts})
			gb.parts = nil
		}
	}
	gb.flush()
	return gb.contents, nil
}

func buildGeminiFunctionResponse(b object, id, name, text string) (object, error) {
	contentParts, err := toolResultParts(id, b["content"])
	if err != nil {
		return nil, err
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
	return object{"functionResponse": result}, nil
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

func geminiToolDeclarations(rawTools []any) []object {
	var declarations []object
	for _, raw := range rawTools {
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
	return declarations
}

func geminiToolConfig(choice object) object {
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
	return object{"functionCallingConfig": cfg}
}

func geminiGenerationConfig(model string, in object) object {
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
		} else if isGemini25Model(model) {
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
	return gen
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
	if declarations := geminiToolDeclarations(array(in["tools"])); len(declarations) > 0 {
		out["tools"] = []object{{"functionDeclarations": declarations}}
	}
	if choice := obj(in["tool_choice"]); choice != nil {
		out["toolConfig"] = geminiToolConfig(choice)
	}
	if gen := geminiGenerationConfig(route.Name, in); len(gen) > 0 {
		out["generationConfig"] = gen
	}
	return out, nil
}

type geminiTurn struct {
	signatures map[*block]string
	pending    string
	finished   bool
}

func applyGeminiUsage(t *turn, u object) {
	if _, ok := u["promptTokenCount"]; ok {
		cached := num(u["cachedContentTokenCount"])
		t.usage["input_tokens"] = max(0, num(u["promptTokenCount"])-cached)
		t.usage["cache_read_input_tokens"] = cached
	}
	if u["candidatesTokenCount"] != nil || u["thoughtsTokenCount"] != nil {
		t.usage["output_tokens"] = num(u["candidatesTokenCount"]) + num(u["thoughtsTokenCount"])
	}
}

func (g *geminiTurn) applyPart(t *turn, p object) {
	sig := str(p["thoughtSignature"])
	fc := obj(p["functionCall"])
	if fc == nil {
		kind := "text"
		if p["thought"] == true {
			kind = "thinking"
		}
		t.text(kind, str(p["text"]))
		if sig != "" {
			g.pending = sig
		}
		return
	}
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
}

func (g *geminiTurn) apply(t *turn, out object) {
	if u := obj(out["usageMetadata"]); u != nil {
		applyGeminiUsage(t, u)
	}
	candidates := array(out["candidates"])
	if len(candidates) == 0 {
		return
	}
	c := obj(candidates[0])
	for _, raw := range array(obj(c["content"])["parts"]) {
		g.applyPart(t, obj(raw))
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
