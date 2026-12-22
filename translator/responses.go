package translator

import "encoding/json"

// responsesCodec translates Anthropic Messages <-> OpenAI Responses
// (/v1/responses), keeping encrypted reasoning items inside the sidecar.
type responsesCodec struct{}

func (responsesCodec) endpoint(c *snapshot) string {
	return c.OpenAIBase + "/responses"
}

func (responsesCodec) translate(s *sidecar, route ModelRoute, in object) object {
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
	out["input"] = collectMessages(
		make([]object, 0, len(history)),
		history,
		func(bs []any) []object { return responsesAssistant(s, route, bs) },
		responsesUser,
	)

	translateTools(in, out, func(fn object) object {
		fn["type"] = "function"
		return fn
	})
	return out
}

func responsesUser(bs []any) (outputs []object, userMsg object) {
	var parts []object
	for _, raw := range bs {
		b := obj(raw)
		switch b["type"] {
		case "tool_result":
			outputs = append(outputs, object{
				"type":    "function_call_output",
				"call_id": b["tool_use_id"],
				"output":  textOf(b["content"]),
			})
		case "text":
			parts = append(parts, object{"type": "input_text", "text": b["text"]})
		case "image":
			parts = append(parts, object{"type": "input_image", "image_url": imageURL(b)})
		}
	}
	if len(parts) == 0 {
		return outputs, nil
	}
	return outputs, object{"type": "message", "role": "user", "content": parts}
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
			meta := s.get(route.Name, id)
			if len(reasoning) == 0 {
				reasoning = meta.reasoning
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

func (c responsesCodec) complete(t *turn, out object) {
	if out["status"] == "failed" {
		t.fail(nil)
		return
	}
	if t.id == "" {
		t.id = str(out["id"])
	}
	t.recordUsage(obj(out["usage"]), "input_tokens", "output_tokens")
	for i, item := range array(out["output"]) {
		c.applyItem(t, i, obj(item), true)
	}
	if obj(out["incomplete_details"])["reason"] == "max_output_tokens" {
		t.stop = "max_tokens"
	} else {
		for _, b := range t.blocks {
			if b.kind == "tool_use" {
				t.stop = "tool_use"
				break
			}
		}
	}
	t.finish()
}

func (c responsesCodec) streamEvent(t *turn, e object) (finished, stop bool) {
	i := num(e["output_index"])
	r := obj(e["response"])
	switch e["type"] {
	case "response.created":
		t.id = str(r["id"])
		t.recordUsage(obj(r["usage"]), "input_tokens", "output_tokens")
		t.start()
	case "response.output_item.added", "response.output_item.done":
		c.applyItem(t, i, obj(e["item"]), e["type"] == "response.output_item.done")
	case "response.reasoning_summary_text.delta", "response.output_text.delta":
		kind := "text"
		if e["type"] == "response.reasoning_summary_text.delta" {
			kind = "thinking"
		}
		if delta := str(e["delta"]); delta != "" {
			t.text(kind, delta)
			t.items[i] = t.blocks[len(t.blocks)-1]
		}
	case "response.function_call_arguments.delta":
		t.call(i, "", "", str(e["delta"]), nil)
	case "response.completed", "response.incomplete":
		t.complete(r)
		return true, true
	case "response.failed":
		t.fail(obj(r["error"]))
		return true, true
	case "error":
		t.fail(e)
		return true, true
	}
	return false, false
}

func (responsesCodec) onDoneMarker(t *turn) {
	t.fail(nil)
}

func (responsesCodec) streamEOF(t *turn, _ bool) {
	t.fail(nil)
}

// Done items and the completed response can repeat the deltas or be the only
// copy of an output. Consume each index once, retaining final encrypted items.
func (responsesCodec) applyItem(t *turn, i int, item object, done bool) {
	if t.seen[i] {
		return
	}
	switch item["type"] {
	case "reasoning":
		if !done {
			return
		}
		t.reasoning = append(t.reasoning, item)
		responsesItemText(t, i, "thinking", array(item["summary"]))
	case "message":
		if !done {
			return
		}
		responsesItemText(t, i, "text", array(item["content"]))
	case "function_call":
		args := str(item["arguments"])
		if b := t.items[i]; b != nil && (b.sent > 0 || b.data.Len() > 0) {
			args = ""
		}
		t.call(i, str(item["call_id"]), str(item["name"]), args, nil)
	}
	if done {
		t.seen[i] = true
		if b := t.items[i]; b != nil && t.cursor < len(t.blocks) && t.blocks[t.cursor] == b {
			t.emit(true)
		}
	}
}

func responsesItemText(t *turn, i int, kind string, parts []any) {
	if t.items[i] != nil {
		return
	}
	before := len(t.blocks)
	for _, p := range parts {
		t.text(kind, str(obj(p)["text"]))
	}
	if len(t.blocks) > before {
		t.items[i] = t.blocks[len(t.blocks)-1]
	}
}
