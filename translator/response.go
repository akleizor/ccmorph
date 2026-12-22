package translator

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/akleizor/ccmorph/shim"
)

// A turn uses one ordered block list for JSON and SSE. Chat may interleave
// parallel argument fragments. Stream the first block immediately and queue
// later blocks until their predecessors are complete.
type block struct {
	kind, id, name string
	extra          object
	data           strings.Builder
	sent           int
}

type turn struct {
	cache                    *sidecar
	route                    ModelRoute
	w                        http.ResponseWriter
	streaming, started, open bool
	id, stop                 string
	usage                    object
	blocks                   []*block
	cursor                   int
	calls                    map[int]*block
	seen                     map[int]bool
	reasoning, details       []any
}

func newTurn(cache *sidecar, route ModelRoute, w http.ResponseWriter, stream bool) *turn {
	w.Header().Set(shim.PreserveToolIDsHeader, "true")
	return &turn{cache: cache, route: route, w: w, streaming: stream, stop: "end_turn", usage: object{"input_tokens": 0, "output_tokens": 0}, calls: make(map[int]*block), seen: make(map[int]bool)}
}

func (t *turn) event(kind string, p object) {
	p["type"] = kind
	data, _ := json.Marshal(p)
	fmt.Fprintf(t.w, "event: %s\ndata: %s\n\n", kind, data)
	http.NewResponseController(t.w).Flush()
}

func (t *turn) message() object {
	if t.id == "" {
		t.id = "msg_" + rand.Text()
	}
	return object{"type": "message", "id": t.id, "model": t.route.Name, "role": "assistant", "content": []object{}, "stop_reason": nil, "stop_sequence": nil, "usage": t.usage}
}

func (t *turn) start() {
	if t.streaming && !t.started {
		t.started = true
		t.w.Header().Set("Content-Type", "text/event-stream")
		t.event("message_start", object{"message": t.message()})
	}
}

func (t *turn) fail(err object) {
	if err == nil {
		err = object{"type": "api_error", "message": "incomplete gateway response"}
	}
	if str(err["type"]) == "" || err["type"] == "error" {
		err = object{"type": "api_error", "message": err["message"]}
	}
	if t.streaming {
		t.w.Header().Set("Content-Type", "text/event-stream")
		t.event("error", object{"error": err})
	} else {
		sendJSON(t.w, 502, object{"type": "error", "error": err})
	}
}

func (b *block) content(full bool) object {
	if b.kind == "tool_use" {
		input := object{}
		if full && b.data.Len() > 0 {
			input, _ = decode(strings.NewReader(b.data.String()))
		}
		return object{"type": "tool_use", "id": b.id, "name": b.name, "input": input}
	}
	text := ""
	if full {
		text = b.data.String()
	}
	return object{"type": b.kind, b.kind: text}
}

func (t *turn) emit(closeBlock bool) {
	if !t.streaming || t.cursor >= len(t.blocks) {
		return
	}
	b := t.blocks[t.cursor]
	if b.kind == "tool_use" && (b.id == "" || b.name == "") {
		return
	}
	t.start()
	if !t.open {
		t.event("content_block_start", object{"index": t.cursor, "content_block": b.content(false)})
		t.open = true
	}
	if b.data.Len() > 0 {
		piece := b.data.String()
		delta := object{"type": b.kind + "_delta", b.kind: piece}
		if b.kind == "tool_use" {
			delta = object{"type": "input_json_delta", "partial_json": piece}
		}
		t.event("content_block_delta", object{"index": t.cursor, "delta": delta})
		b.sent += len(piece)
		b.data.Reset()
	}
	if closeBlock {
		t.event("content_block_stop", object{"index": t.cursor})
		t.cursor++
		t.open = false
	}
}

func (t *turn) add(b *block) {
	if t.cursor < len(t.blocks) && t.blocks[t.cursor].kind != "tool_use" {
		t.emit(true)
	}
	t.blocks = append(t.blocks, b)
}

func (t *turn) text(kind, s string) {
	if s == "" {
		return
	}
	if len(t.blocks) == 0 || t.blocks[len(t.blocks)-1].kind != kind || t.cursor == len(t.blocks) {
		t.add(&block{kind: kind})
	}
	t.blocks[len(t.blocks)-1].data.WriteString(s)
	t.emit(false)
}

func (t *turn) call(index int, id, name, args string, extra object) {
	b := t.calls[index]
	if b == nil || id != "" && b.id != "" && b.id != id {
		b = &block{kind: "tool_use"}
		t.calls[index] = b
		t.add(b)
	}
	if id != "" {
		b.id = id
	}
	if name != "" {
		b.name = name
	}
	if extra != nil {
		b.extra = extra
	}
	b.data.WriteString(args)
	t.emit(false)
}

func (t *turn) finish() {
	var content = []object{}
	for _, b := range t.blocks {
		if b.kind == "tool_use" {
			if b.id == "" || b.name == "" {
				t.fail(nil)
				return
			}
			if b.extra != nil || len(t.details) > 0 || len(t.reasoning) > 0 {
				t.cache.save(metadata{model: t.route.Name, id: b.id, extra: b.extra, details: t.details, reasoning: t.reasoning})
			}
			if t.route.Dialect == "responses" && t.stop != "max_tokens" {
				t.stop = "tool_use"
			}
		}
		if !t.streaming {
			item := b.content(true)
			if b.kind == "tool_use" && obj(item["input"]) == nil {
				if t.stop != "max_tokens" {
					t.fail(nil)
					return
				}
				continue // a truncated argument document is not an executable tool call
			}
			content = append(content, item)
		}
	}
	if !t.streaming {
		m := t.message()
		m["content"] = content
		m["stop_reason"] = t.stop
		sendJSON(t.w, 200, m)
		return
	}
	t.start()
	for t.cursor < len(t.blocks) {
		t.emit(true)
	}
	t.event("message_delta", object{"delta": object{"stop_reason": t.stop, "stop_sequence": nil}, "usage": t.usage})
	t.event("message_stop", object{})
}

func (t *turn) tokens(u object) {
	input, output := "prompt_tokens", "completion_tokens"
	if t.route.Dialect == "responses" {
		input, output = "input_tokens", "output_tokens"
	}
	if v, ok := u[input]; ok {
		cached := num(obj(u[input+"_details"])["cached_tokens"])
		t.usage["input_tokens"] = max(0, num(v)-cached)
		t.usage["cache_read_input_tokens"] = cached
	}
	if v, ok := u[output]; ok {
		t.usage["output_tokens"] = v
	}
}

func (t *turn) chat(chunk object) bool {
	if t.id == "" {
		t.id = str(chunk["id"])
	}
	t.tokens(obj(chunk["usage"]))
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
	t.details = append(t.details, array(m["reasoning_details"])...)
	thought := str(m["reasoning_content"])
	if thought == "" {
		thought = str(m["reasoning"])
	}
	t.text("thinking", thought)
	t.text("text", str(m["content"]))
	for i, v := range array(m["tool_calls"]) {
		call := obj(v)
		fn := obj(call["function"])
		if n, ok := call["index"]; ok {
			i = num(n)
		}
		t.call(i, str(call["id"]), str(fn["name"]), str(fn["arguments"]), obj(call["extra_content"]))
	}
	switch choice["finish_reason"] {
	case "tool_calls":
		t.stop = "tool_use"
	case "length":
		t.stop = "max_tokens"
	}
	return str(choice["finish_reason"]) != ""
}

func (t *turn) itemText(i int, kind string, parts []any) {
	if t.calls[i] != nil {
		return
	}
	before := len(t.blocks)
	for _, p := range parts {
		t.text(kind, str(obj(p)["text"]))
	}
	if len(t.blocks) > before {
		t.calls[i] = t.blocks[len(t.blocks)-1]
	}
}

// Done items and the completed response can repeat the deltas or be the only
// copy of an output. Consume each index once, retaining final encrypted items.
func (t *turn) item(i int, item object, done bool) {
	if t.seen[i] {
		return
	}
	switch item["type"] {
	case "reasoning":
		if !done {
			return
		}
		t.reasoning = append(t.reasoning, item)
		t.itemText(i, "thinking", array(item["summary"]))
	case "message":
		if !done {
			return
		}
		t.itemText(i, "text", array(item["content"]))
	case "function_call":
		args := str(item["arguments"])
		if b := t.calls[i]; b != nil && (b.sent > 0 || b.data.Len() > 0) {
			args = ""
		}
		t.call(i, str(item["call_id"]), str(item["name"]), args, nil)
	}
	if done {
		t.seen[i] = true
		if b := t.calls[i]; b != nil && t.cursor < len(t.blocks) && t.blocks[t.cursor] == b {
			t.emit(true)
		}
	}
}

func (t *turn) complete(out object) {
	if e := obj(out["error"]); e != nil {
		t.fail(e)
		return
	}
	if t.route.Dialect == "responses" {
		if out["status"] == "failed" {
			t.fail(nil)
			return
		}
		if t.id == "" {
			t.id = str(out["id"])
		}
		t.tokens(obj(out["usage"]))
		for i, item := range array(out["output"]) {
			t.item(i, obj(item), true)
		}
		if obj(out["incomplete_details"])["reason"] == "max_output_tokens" {
			t.stop = "max_tokens"
		}
	} else {
		if len(array(out["choices"])) == 0 {
			t.fail(nil)
			return
		}
		t.chat(out)
	}
	t.finish()
}

func (t *turn) responseEvent(e object) bool {
	i := num(e["output_index"])
	r := obj(e["response"])
	switch e["type"] {
	case "response.created":
		t.id = str(r["id"])
		t.tokens(obj(r["usage"]))
		t.start()
	case "response.output_item.added", "response.output_item.done":
		t.item(i, obj(e["item"]), e["type"] == "response.output_item.done")
	case "response.reasoning_summary_text.delta", "response.output_text.delta":
		kind := "text"
		if e["type"] == "response.reasoning_summary_text.delta" {
			kind = "thinking"
		}
		if delta := str(e["delta"]); delta != "" {
			t.text(kind, delta)
			t.calls[i] = t.blocks[len(t.blocks)-1]
		}
	case "response.function_call_arguments.delta":
		t.call(i, "", "", str(e["delta"]), nil)
	case "response.completed", "response.incomplete":
		t.complete(r)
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

func (t *turn) stream(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 64<<20)
	finished := false
	for scanner.Scan() {
		line, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if string(line) == "[DONE]" {
			if t.route.Dialect != "responses" {
				t.finish()
			} else {
				t.fail(nil)
			}
			return
		}
		event, err := decode(bytes.NewReader(line))
		if err != nil {
			t.fail(nil)
			return
		}
		if e := obj(event["error"]); e != nil {
			t.fail(e)
			return
		}
		if t.route.Dialect == "responses" {
			if t.responseEvent(event) {
				return
			}
		} else {
			finished = t.chat(event) || finished
		}
	}
	if finished && scanner.Err() == nil {
		t.finish()
	} else {
		t.fail(nil)
	}
}
