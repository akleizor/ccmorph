package translator

import (
	"container/list"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
)

type object = map[string]any

func obj(v any) object { m, _ := v.(object); return m }

func str(v any) string { s, _ := v.(string); return s }

func num(v any) int { n, _ := v.(json.Number); i, _ := n.Int64(); return int(i) }

func array(v any) []any { a, _ := v.([]any); return a }

func decode(r io.Reader) (object, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	var m object
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("expected one object")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("expected one object")
	}
	return m, nil
}

// Metadata never crosses the Messages boundary. Values are immutable after
// publication, including the turn-level reasoning shared by parallel calls.
type metadata struct {
	model, id          string
	extra              object
	details, reasoning []any
}

type sidecar struct {
	mu      sync.Mutex
	recent  list.List
	entries map[[2]string]*list.Element
}

func (s *sidecar) save(m metadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[[2]string]*list.Element)
	}
	key := [2]string{m.model, m.id}
	if e := s.entries[key]; e != nil {
		e.Value = m
		s.recent.MoveToFront(e)
		return
	}
	s.entries[key] = s.recent.PushFront(m)
	if s.recent.Len() > 4096 {
		old := s.recent.Remove(s.recent.Back()).(metadata)
		delete(s.entries, [2]string{old.model, old.id})
	}
}

func (s *sidecar) get(model, id string) metadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[[2]string{model, id}]; e != nil {
		s.recent.MoveToFront(e)
		return e.Value.(metadata)
	}
	return metadata{}
}

func blocks(v any) []any {
	if text, ok := v.(string); ok {
		return []any{object{"type": "text", "text": text}}
	}
	return array(v)
}

func textOf(v any) string {
	var texts []string
	for _, b := range blocks(v) {
		if obj(b)["type"] == "text" {
			texts = append(texts, str(obj(b)["text"]))
		}
	}
	return strings.Join(texts, "\n")
}

func effort(in object) string {
	thinking := obj(in["thinking"])
	if thinking["type"] == "disabled" {
		return ""
	}
	if e := str(obj(in["output_config"])["effort"]); e != "" {
		if e == "max" {
			return "xhigh"
		}
		return e
	}
	switch thinking["type"] {
	case "adaptive":
		return "high"
	case "enabled":
		switch n := num(thinking["budget_tokens"]); {
		case n > 0 && n <= 4096:
			return "low"
		case n > 32768:
			return "xhigh"
		case n > 16384:
			return "high"
		default:
			return "medium"
		}
	}
	return ""
}

func (s *sidecar) translate(route ModelRoute, in object) object {
	if route.MaxTokens > 0 && num(in["max_tokens"]) > route.MaxTokens {
		in["max_tokens"] = route.MaxTokens
	}
	for _, raw := range array(in["messages"]) {
		m := obj(raw)
		if m["role"] == "system" {
			m["role"] = "user"
		}
	}
	if route.Dialect == "anthropic" {
		if route.Nothink {
			in["thinking"] = object{"type": "disabled"}
		}
		return in
	}
	responses := route.Dialect == "responses"
	out := object{"model": route.Name}
	for _, k := range []string{"temperature", "top_p", "stream"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	system := textOf(in["system"])
	e := effort(in)
	var messages = []object{}
	if responses {
		if system != "" {
			out["instructions"] = system
		}
		out["store"] = false
		out["include"] = []string{"reasoning.encrypted_content"}
		if e != "" {
			out["reasoning"] = object{"effort": e, "summary": "auto"}
		}
		if n, ok := in["max_tokens"]; ok {
			out["max_output_tokens"] = n
		}
	} else {
		if system != "" {
			messages = append(messages, object{"role": "system", "content": system})
		}
		if e != "" && route.Dialect == "chat" {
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
	}
	// Clients can send each parallel tool result as a separate user turn.
	// Keep every result contiguous with the calls even when user text comes first.
	history := array(in["messages"])
	for i := 0; i < len(history); {
		m := obj(history[i])
		i++
		bs := blocks(m["content"])
		if m["role"] == "assistant" {
			messages = append(messages, s.assistant(route, bs)...)
			continue
		}
		var pending []object
		for {
			for _, part := range user(bs, responses) {
				if part["role"] == "user" {
					pending = append(pending, part)
				} else {
					messages = append(messages, part)
				}
			}
			if i == len(history) || obj(history[i])["role"] == "assistant" {
				break
			}
			bs = blocks(obj(history[i])["content"])
			i++
		}
		messages = append(messages, pending...)
	}
	if responses {
		out["input"] = messages
	} else {
		out["messages"] = messages
	}
	var tools []object
	for _, raw := range array(in["tools"]) {
		t := obj(raw)
		if str(t["name"]) == "" {
			continue
		}
		fn := object{"name": t["name"], "parameters": t["input_schema"]}
		if d, ok := t["description"]; ok {
			fn["description"] = d
		}
		tools = append(tools, function(fn, responses))
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	choice := obj(in["tool_choice"])
	switch choice["type"] {
	case "auto", "none":
		out["tool_choice"] = choice["type"]
	case "any":
		out["tool_choice"] = "required"
	case "tool":
		out["tool_choice"] = function(object{"name": choice["name"]}, responses)
	}
	return out
}

func function(fn object, responses bool) object {
	if responses {
		fn["type"] = "function"
		return fn
	}
	return object{"type": "function", "function": fn}
}

func user(bs []any, responses bool) []object {
	var result, parts []object
	for _, raw := range bs {
		b := obj(raw)
		switch b["type"] {
		case "tool_result":
			text := textOf(b["content"])
			id := b["tool_use_id"]
			if responses {
				result = append(result, object{"type": "function_call_output", "call_id": id, "output": text})
			} else {
				result = append(result, object{"role": "tool", "tool_call_id": id, "content": text})
			}
		case "text":
			kind := "text"
			if responses {
				kind = "input_text"
			}
			parts = append(parts, object{"type": kind, "text": b["text"]})
		case "image":
			src := obj(b["source"])
			url := str(src["url"])
			if src["type"] == "base64" {
				url = "data:" + str(src["media_type"]) + ";base64," + str(src["data"])
			}
			if responses {
				parts = append(parts, object{"type": "input_image", "image_url": url})
			} else {
				parts = append(parts, object{"type": "image_url", "image_url": object{"url": url}})
			}
		}
	}
	if len(parts) > 0 {
		m := object{"role": "user", "content": parts}
		if responses {
			m["type"] = "message"
		} else if len(parts) == 1 && parts[0]["type"] == "text" {
			m["content"] = parts[0]["text"]
		}
		result = append(result, m)
	}
	return result
}

func (s *sidecar) assistant(route ModelRoute, bs []any) []object {
	var calls, items []object
	var details, reasoning []any
	for _, raw := range bs {
		b := obj(raw)
		if b["type"] == "text" && route.Dialect == "responses" {
			items = append(items, object{"type": "message", "role": "assistant", "content": []object{{"type": "output_text", "text": b["text"]}}})
		}
		if b["type"] != "tool_use" {
			continue
		}
		id := str(b["id"])
		meta := s.get(route.Name, id)
		args, _ := json.Marshal(b["input"])
		if route.Dialect == "responses" {
			if len(reasoning) == 0 {
				reasoning = meta.reasoning
			}
			items = append(items, object{"type": "function_call", "call_id": id, "name": b["name"], "arguments": string(args)})
			continue
		}
		call := object{"id": id, "type": "function", "function": object{"name": b["name"], "arguments": string(args)}}
		if meta.extra != nil {
			call["extra_content"] = meta.extra
		}
		if len(details) == 0 {
			details = meta.details
		}
		calls = append(calls, call)
	}
	if route.Dialect == "responses" {
		out := make([]object, 0, len(items)+len(reasoning))
		for _, v := range reasoning {
			out = append(out, obj(v))
		}
		return append(out, items...)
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
			normalizeSignatures(calls, details)
		}
		m["tool_calls"] = calls
	}
	return []object{m}
}

func isGeminiModel(name string) bool {
	base := strings.ToLower(name[strings.LastIndexByte(name, '/')+1:])
	return base == "gemini" || strings.HasPrefix(base, "gemini-")
}

func normalizeSignatures(calls []object, details []any) {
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
		g["thought_signature"] = "skip_thought_signature_validator"
		x := object{}
		maps.Copy(x, extra)
		x["google"] = g
		call["extra_content"] = x
	}
}
