package translator

import (
	"bytes"
	"encoding/json"
	"io"
)

// responsesCodec translates Anthropic Messages <-> OpenAI Responses
// (/v1/responses), keeping encrypted reasoning items inside the sidecar.
type responsesCodec struct{}

type responsesTurn struct {
	reasoning  []object
	seen       map[int]bool
	hasArgs    map[int]bool
	itemBlocks map[int]*block
}

func newResponsesTurn() *responsesTurn {
	return &responsesTurn{
		seen:       make(map[int]bool),
		hasArgs:    make(map[int]bool),
		itemBlocks: make(map[int]*block),
	}
}

func (responsesCodec) endpoint(c *snapshot, _ ModelRoute, _ bool) string {
	return c.cfg.OpenAIBase + "/responses"
}

func (responsesCodec) translate(s *sidecar, route ModelRoute, in object) (object, error) {
	out := object{
		"model":   route.Name,
		"store":   false,
		"include": []string{"reasoning.encrypted_content"},
	}
	copySharedParams(in, out)
	if system := textOf(in["system"]); system != "" {
		out["instructions"] = system
	}
	if e := effort(in); e != "" {
		out["reasoning"] = object{"effort": e, "summary": "auto"}
	}
	if n, ok := in["max_tokens"]; ok {
		out["max_output_tokens"] = n
	}

	history := array(in["messages"])
	input, err := collectMessages(
		make([]object, 0, len(history)),
		history,
		func(bs []any) []object { return responsesAssistant(s, route, bs) },
		responsesUser,
	)
	if err != nil {
		return nil, err
	}
	out["input"] = input

	translateTools(in, out, func(fn object) object {
		fn["type"] = "function"
		return fn
	})
	return out, nil
}

func responsesUser(bs []any) ([]object, object, error) {
	var outputs []object
	var parts []object
	for _, raw := range bs {
		b := obj(raw)
		switch b["type"] {
		case "tool_result":
			id := str(b["tool_use_id"])
			contentParts, err := toolResultParts(id, b["content"])
			if err != nil {
				return nil, nil, err
			}
			hasImage := false
			for _, p := range contentParts {
				if p.kind == "image" {
					hasImage = true
					break
				}
			}
			var output any = textOf(b["content"])
			if hasImage {
				ordered := make([]object, 0, len(contentParts))
				for _, p := range contentParts {
					switch p.kind {
					case "text":
						ordered = append(ordered, object{"type": "input_text", "text": p.text})
					case "image":
						ordered = append(ordered, object{"type": "input_image", "image_url": imageURL(p.image)})
					}
				}
				output = ordered
			}
			outputs = append(outputs, object{
				"type":    "function_call_output",
				"call_id": b["tool_use_id"],
				"output":  output,
			})
		case "text":
			parts = append(parts, object{"type": "input_text", "text": b["text"]})
		case "image":
			parts = append(parts, object{"type": "input_image", "image_url": imageURL(b)})
		}
	}
	if len(parts) == 0 {
		return outputs, nil, nil
	}
	return outputs, object{"type": "message", "role": "user", "content": parts}, nil
}

func responsesAssistant(s *sidecar, route ModelRoute, bs []any) []object {
	var items []object
	var reasoning []object
	for _, raw := range bs {
		b := obj(raw)
		switch b["type"] {
		case "text":
			items = append(items, object{
				"type":    "message",
				"role":    "assistant",
				"content": []object{{"type": "output_text", "text": b["text"]}},
			})
		case "tool_use":
			id := str(b["id"])
			if len(reasoning) == 0 {
				reasoning, _ = s.get(route.Name, id).([]object)
			}
			args, _ := json.Marshal(b["input"])
			items = append(items, object{
				"type":      "function_call",
				"call_id":   id,
				"name":      b["name"],
				"arguments": string(args),
			})
		}
	}
	out := make([]object, 0, len(reasoning)+len(items))
	out = append(out, reasoning...)
	return append(out, items...)
}

func (rt *responsesTurn) metaFor(*block) any {
	if len(rt.reasoning) == 0 {
		return nil
	}
	return rt.reasoning
}

func (rt *responsesTurn) finishResponse(t *turn, out object) {
	if e := obj(out["error"]); e != nil {
		t.fail(e)
		return
	}
	if out["status"] == "failed" {
		t.fail(nil)
		return
	}
	if t.id == "" {
		t.id = str(out["id"])
	}
	t.recordUsage(obj(out["usage"]), "input_tokens", "output_tokens")
	for i, item := range array(out["output"]) {
		rt.applyItem(t, i, obj(item), true)
	}
	if obj(out["incomplete_details"])["reason"] == "max_output_tokens" {
		t.stop = "max_tokens"
	} else if t.hasToolUse() {
		t.stop = "tool_use"
	}
	t.finish(rt.metaFor)
}

func (responsesCodec) complete(t *turn, out object) {
	newResponsesTurn().finishResponse(t, out)
}

func (responsesCodec) stream(t *turn, r io.Reader) {
	rt := newResponsesTurn()
	stopped := false
	_ = scanSSE(r, func(line []byte) bool {
		if string(line) == "[DONE]" {
			t.fail(nil)
			stopped = true
			return true
		}
		event, err := decode(bytes.NewReader(line))
		if err != nil {
			t.fail(nil)
			stopped = true
			return true
		}
		if e := obj(event["error"]); e != nil {
			t.fail(e)
			stopped = true
			return true
		}
		if rt.applyEvent(t, event) {
			stopped = true
			return true
		}
		return false
	})
	if !stopped {
		t.fail(nil)
	}
}

func (rt *responsesTurn) applyEvent(t *turn, e object) bool {
	i := num(e["output_index"])
	r := obj(e["response"])
	switch e["type"] {
	case "response.created":
		t.id = str(r["id"])
		t.recordUsage(obj(r["usage"]), "input_tokens", "output_tokens")
		t.start()
	case "response.output_item.added", "response.output_item.done":
		rt.applyItem(t, i, obj(e["item"]), e["type"] == "response.output_item.done")
	case "response.reasoning_summary_text.delta", "response.output_text.delta", "response.refusal.delta":
		kind := "text"
		if e["type"] == "response.reasoning_summary_text.delta" {
			kind = "thinking"
		}
		if b := t.text(kind, str(e["delta"])); b != nil {
			rt.itemBlocks[i] = b
		}
	case "response.function_call_arguments.delta":
		delta := str(e["delta"])
		if delta != "" {
			rt.hasArgs[i] = true
		}
		rt.itemBlocks[i] = t.call(i, "", "", delta)
	case "response.completed", "response.incomplete":
		rt.finishResponse(t, r)
		return true
	case "response.failed":
		t.fail(obj(r["error"]))
		return true
	case "error":
		t.fail(e)
		return true
	}
	return false
}

// Done items and the completed response can repeat the deltas or be the only
// copy of an output. Consume each index once, retaining final encrypted items.
func (rt *responsesTurn) applyItem(t *turn, i int, item object, done bool) {
	if rt.seen[i] {
		return
	}
	switch item["type"] {
	case "reasoning":
		if !done {
			return
		}
		rt.reasoning = append(rt.reasoning, item)
		rt.applyItemText(t, i, "thinking", array(item["summary"]))
	case "message":
		if !done {
			return
		}
		rt.applyItemText(t, i, "text", array(item["content"]))
	case "function_call":
		args := str(item["arguments"])
		if rt.hasArgs[i] {
			args = ""
		} else if args != "" {
			rt.hasArgs[i] = true
		}
		rt.itemBlocks[i] = t.call(i, str(item["call_id"]), str(item["name"]), args)
	}
	if done {
		rt.seen[i] = true
		t.closeBlock(rt.itemBlocks[i])
	}
}

func (rt *responsesTurn) applyItemText(t *turn, i int, kind string, parts []any) {
	if rt.itemBlocks[i] != nil {
		return
	}
	var last *block
	for _, p := range parts {
		part := obj(p)
		text := str(part["text"])
		if kind == "text" && (text == "" || part["type"] == "refusal") {
			if refusal := str(part["refusal"]); refusal != "" {
				text = refusal
			}
		}
		if b := t.text(kind, text); b != nil {
			last = b
		}
	}
	if last != nil {
		rt.itemBlocks[i] = last
	}
}
