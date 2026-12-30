package translator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strings"
)

// chatCodec translates Anthropic Messages <-> OpenAI Chat Completions
// (/v1/chat/completions), including chat-noreason and Gemini thought_signature
// sidecar round-trips.
type chatCodec struct {
	reasoning bool
}

type chatMeta struct {
	extra   object
	details []any
}

type chatTurn struct {
	details []any
	extras  map[*block]object
}

func (chatCodec) endpoint(c *snapshot, _ ModelRoute, _ bool) string {
	return c.cfg.OpenAIBase + "/chat/completions"
}

func (c chatCodec) translate(s *sidecar, route ModelRoute, in object) (object, error) {
	out := object{"model": route.Name}
	copySharedParams(in, out)
	if e := effort(in); e != "" && c.reasoning {
		out["reasoning_effort"] = e
	}
	if n, ok := in["max_tokens"]; ok {
		out["max_tokens"] = n
	}
	if stops, ok := in["stop_sequences"]; ok {
		out["stop"] = stops
	}
	if in["stream"] == true {
		out["stream_options"] = object{"include_usage": true}
	}

	history := array(in["messages"])
	messages := make([]object, 0, len(history)+1)
	if system := textOf(in["system"]); system != "" {
		messages = append(messages, object{"role": "system", "content": system})
	}
	messages, err := collectMessages(
		messages,
		history,
		func(bs []any) []object { return chatAssistant(s, route, bs) },
		chatUser,
	)
	if err != nil {
		return nil, err
	}
	out["messages"] = messages

	translateTools(in, out, func(fn object) object {
		return object{"type": "function", "function": fn}
	})
	return out, nil
}

func chatUser(bs []any) ([]object, object, error) {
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
			for _, p := range contentParts {
				if p.kind == "image" {
					return nil, nil, fmt.Errorf("tool_result %q contains an image that the chat dialect cannot represent in an OpenAI Chat Completions tool message; use the responses or gemini dialect for this route or send the image as a user image", id)
				}
			}
			outputs = append(outputs, object{
				"role":         "tool",
				"tool_call_id": b["tool_use_id"],
				"content":      textOf(b["content"]),
			})
		case "text":
			parts = append(parts, object{"type": "text", "text": b["text"]})
		case "image":
			parts = append(parts, object{"type": "image_url", "image_url": object{"url": imageURL(b)}})
		}
	}
	if len(parts) == 0 {
		return outputs, nil, nil
	}
	m := object{"role": "user", "content": parts}
	if len(parts) == 1 && parts[0]["type"] == "text" {
		m["content"] = parts[0]["text"]
	}
	return outputs, m, nil
}

func chatAssistant(s *sidecar, route ModelRoute, bs []any) []object {
	var calls []object
	var details []any
	for _, raw := range bs {
		b := obj(raw)
		if b["type"] != "tool_use" {
			continue
		}
		id := str(b["id"])
		meta, _ := s.get(route.Name, id).(chatMeta)
		args, _ := json.Marshal(b["input"])
		call := object{
			"id":       id,
			"type":     "function",
			"function": object{"name": b["name"], "arguments": string(args)},
		}
		if meta.extra != nil {
			call["extra_content"] = meta.extra
		}
		if len(details) == 0 {
			details = meta.details
		}
		calls = append(calls, call)
	}
	text := textOf(bs)
	if text == "" && len(calls) == 0 {
		return nil
	}
	m := object{"role": "assistant", "content": text}
	if len(details) > 0 {
		m["reasoning_details"] = details
	}
	if len(calls) > 0 {
		if isGeminiModel(route.Name) {
			normalizeGeminiSignatures(calls, details)
		}
		m["tool_calls"] = calls
	}
	return []object{m}
}

func isGeminiModel(name string) bool {
	base := strings.ToLower(name[strings.LastIndexByte(name, '/')+1:])
	return base == "gemini" || strings.HasPrefix(base, "gemini-")
}

func normalizeGeminiSignatures(calls []object, details []any) {
	for _, v := range details {
		d := obj(v)
		if d["type"] == "tool" && str(d["signature"]) != "" {
			return
		}
	}
	for _, call := range calls {
		extra := obj(call["extra_content"])
		google := obj(extra["google"])
		if str(google["thought_signature"]) != "" {
			continue
		}
		// Copy on write: the cached maps may be in use by concurrent replays.
		g := object{}
		maps.Copy(g, google)
		g["thought_signature"] = unsignedGeminiCall
		x := object{}
		maps.Copy(x, extra)
		x["google"] = g
		call["extra_content"] = x
	}
}

func (ct *chatTurn) metaFor(b *block) any {
	extra := ct.extras[b]
	if extra == nil && len(ct.details) == 0 {
		return nil
	}
	return chatMeta{extra: extra, details: ct.details}
}

func (ct *chatTurn) applyChunk(t *turn, chunk object) bool {
	if t.id == "" {
		t.id = str(chunk["id"])
	}
	t.recordUsage(obj(chunk["usage"]), "prompt_tokens", "completion_tokens")
	t.start()
	choices := array(chunk["choices"])
	if len(choices) == 0 {
		return false
	}
	choice := obj(choices[0])
	m := obj(choice["delta"])
	if m == nil {
		m = obj(choice["message"])
	}
	ct.details = append(ct.details, array(m["reasoning_details"])...)
	thought := str(m["reasoning_content"])
	if thought == "" {
		thought = str(m["reasoning"])
	}
	t.text("thinking", thought)
	t.text("text", str(m["content"]))
	// Chat Completions refusals carry their text in refusal with content null.
	t.text("text", str(m["refusal"]))
	for i, v := range array(m["tool_calls"]) {
		call := obj(v)
		fn := obj(call["function"])
		if n, ok := call["index"]; ok {
			i = num(n)
		}
		b := t.call(i, str(call["id"]), str(fn["name"]), str(fn["arguments"]))
		if extra := obj(call["extra_content"]); extra != nil {
			if ct.extras == nil {
				ct.extras = make(map[*block]object)
			}
			ct.extras[b] = extra
		}
	}
	switch choice["finish_reason"] {
	case "tool_calls":
		t.stop = "tool_use"
	case "length":
		t.stop = "max_tokens"
	}
	return str(choice["finish_reason"]) != ""
}

func (chatCodec) complete(t *turn, out object) {
	if len(array(out["choices"])) == 0 {
		t.fail(nil)
		return
	}
	ct := &chatTurn{}
	ct.applyChunk(t, out)
	t.finish(ct.metaFor)
}

func (chatCodec) stream(t *turn, r io.Reader) {
	ct := &chatTurn{}
	finished := false
	stopped := false
	err := scanSSE(r, func(line []byte) bool {
		if string(line) == "[DONE]" {
			if finished {
				t.finish(ct.metaFor)
			} else {
				t.fail(nil)
			}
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
		finished = ct.applyChunk(t, event) || finished
		return false
	})
	if stopped {
		return
	}
	if finished && err == nil {
		t.finish(ct.metaFor)
	} else {
		t.fail(nil)
	}
}
