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

// codec translates between Anthropic Messages and one outbound wire format.
// Adding a new upstream wire format means implementing one codec file and
// registering it in dialectCodec — no shared state or sidecar schema changes.
type codec interface {
	endpoint(c *snapshot, _ ModelRoute, _ bool) string
	translate(s *sidecar, route ModelRoute, in object) (object, error)
	complete(t *turn, out object)
	stream(t *turn, r io.Reader)
}

func dialectCodec(dialect string) codec {
	switch dialect {
	case "chat":
		return chatCodec{reasoning: true}
	case "chat-noreason":
		return chatCodec{reasoning: false}
	case "gemini":
		return geminiCodec{}
	case "responses":
		return responsesCodec{}
	default:
		return nil
	}
}

type object = map[string]any

func obj(v any) object  { m, _ := v.(object); return m }
func str(v any) string  { s, _ := v.(string); return s }
func num(v any) int     { n, _ := v.(json.Number); i, _ := n.Int64(); return int(i) }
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

func decodeTop(raw []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	var m map[string]json.RawMessage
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

// nativePassthroughUnchanged reports whether a native Anthropic request needs
// no route-level rewrite (Nothink, MaxTokens cap, or mid-conversation system
// role) so ServeHTTP can forward the original JSON bytes verbatim.
func nativePassthroughUnchanged(route ModelRoute, top map[string]json.RawMessage) bool {
	if route.Nothink {
		return false
	}
	if route.MaxTokens > 0 {
		rawMT := bytes.TrimSpace(top["max_tokens"])
		if len(rawMT) > 0 && rawMT[0] != '"' {
			if n, err := json.Number(rawMT).Int64(); err == nil && int(n) > route.MaxTokens {
				return false
			}
		}
	}
	rawMsgs := top["messages"]
	if len(rawMsgs) == 0 || (!bytes.Contains(rawMsgs, []byte(`"system"`)) && !bytes.Contains(rawMsgs, []byte(`\u`))) {
		return true
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
		return false
	}
	for _, m := range msgs {
		var role string
		if json.Unmarshal(m["role"], &role) == nil && role == "system" {
			return false
		}
	}
	return true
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

func imageURL(b object) string {
	src := obj(b["source"])
	if src["type"] == "base64" {
		return "data:" + str(src["media_type"]) + ";base64," + str(src["data"])
	}
	return str(src["url"])
}

type toolResultPart struct {
	kind  string
	text  string
	image object
}

// toolResultParts reads Anthropic tool_result content in order. Unlike textOf
// it keeps images, rejecting sources the outbound dialects cannot encode so a
// tool result never silently loses one.
func toolResultParts(id string, content any) ([]toolResultPart, error) {
	var parts []toolResultPart
	for _, raw := range blocks(content) {
		b := obj(raw)
		switch b["type"] {
		case "text":
			parts = append(parts, toolResultPart{kind: "text", text: str(b["text"])})
		case "image":
			src := obj(b["source"])
			switch src["type"] {
			case "base64":
				if str(src["media_type"]) == "" || str(src["data"]) == "" {
					return nil, fmt.Errorf("tool_result %q contains a base64 image missing media_type or data", id)
				}
			case "url":
				if str(src["url"]) == "" {
					return nil, fmt.Errorf("tool_result %q contains a url image with no url", id)
				}
			default:
				return nil, fmt.Errorf("tool_result %q contains an image with unsupported source type %q; supported tool_result image sources are base64 and url", id, str(src["type"]))
			}
			parts = append(parts, toolResultPart{kind: "image", image: b})
		}
	}
	return parts, nil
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

// prepareInbound applies route-wide normalization (max_tokens cap and
// mid-conversation system-role rewrite) before dialect translation or
// Anthropic passthrough.
func prepareInbound(route ModelRoute, in object) {
	if route.MaxTokens > 0 && num(in["max_tokens"]) > route.MaxTokens {
		in["max_tokens"] = route.MaxTokens
	}
	for _, raw := range array(in["messages"]) {
		m := obj(raw)
		if m["role"] == "system" {
			m["role"] = "user"
		}
	}
}

func translateRequestErr(cd codec, s *sidecar, route ModelRoute, in object) (object, error) {
	prepareInbound(route, in)
	if cd != nil {
		return cd.translate(s, route, in)
	}
	if route.Nothink {
		in["thinking"] = object{"type": "disabled"}
	}
	return in, nil
}

// collectMessages walks Anthropic messages and keeps consecutive user/tool
// turns contiguous so every tool_result immediately follows its assistant call.
func collectMessages(
	out []object,
	history []any,
	onAssistant func(bs []any) []object,
	onUser func(bs []any) (outputs []object, userMsg object, err error),
) ([]object, error) {
	var pending []object
	flush := func() {
		out = append(out, pending...)
		pending = pending[:0]
	}
	for _, raw := range history {
		m := obj(raw)
		bs := blocks(m["content"])
		if m["role"] == "assistant" {
			flush()
			out = append(out, onAssistant(bs)...)
			continue
		}
		outputs, msg, err := onUser(bs)
		if err != nil {
			return nil, err
		}
		out = append(out, outputs...)
		if msg != nil {
			pending = append(pending, msg)
		}
	}
	flush()
	return out, nil
}

func copySharedParams(in, out object) {
	for _, k := range []string{"temperature", "top_p", "stream"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
}

func translateTools(in, out object, wrap func(fn object) object) {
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
		tools = append(tools, wrap(fn))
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
		out["tool_choice"] = wrap(object{"name": choice["name"]})
	}
}

// scanSSE accumulates the `data:` field values of each SSE event, joins them
// with "\n", and feeds the payload to onData at an empty-line event boundary
// (or EOF) until onData returns true. Empty `data:` fields remain part of a
// multi-line event; a single empty data event preserves the old skip.
func scanSSE(r io.Reader, onData func(line []byte) (stop bool)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 64<<20)
	var payload []byte
	hasData := false
	flush := func() bool {
		if !hasData {
			return false
		}
		hasData = false
		if len(payload) == 0 {
			payload = payload[:0]
			return false
		}
		if onData(payload) {
			return true
		}
		payload = payload[:0]
		return false
	}
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(raw) == 0 {
			if flush() {
				return nil
			}
			continue
		}
		line, ok := bytes.CutPrefix(raw, []byte("data:"))
		if !ok {
			continue
		}
		line = bytes.TrimSpace(line)
		if hasData {
			payload = append(payload, '\n')
		}
		payload = append(payload, line...)
		hasData = true
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	flush()
	return nil
}

// --- Shared Anthropic Messages response emitter (JSON & SSE) -----------------

// A turn uses one ordered block list for JSON and SSE. Chat may interleave
// parallel argument fragments. Stream the first block immediately and queue
// later blocks until their predecessors are complete.
type block struct {
	kind, id, name string
	data           strings.Builder
}

type turn struct {
	cache                    *sidecar
	route                    ModelRoute
	codec                    codec
	w                        http.ResponseWriter
	streaming, started, open bool
	id, stop                 string
	usage                    object
	blocks                   []*block
	cursor                   int
	calls                    map[int]*block
}

func newTurn(cd codec, cache *sidecar, route ModelRoute, w http.ResponseWriter, stream bool) *turn {
	w.Header().Set(shim.PreserveToolIDsHeader, "true")
	return &turn{
		cache:     cache,
		route:     route,
		codec:     cd,
		w:         w,
		streaming: stream,
		stop:      "end_turn",
		usage:     object{"input_tokens": 0, "output_tokens": 0},
		calls:     make(map[int]*block),
	}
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
	return object{
		"type":          "message",
		"id":            t.id,
		"model":         t.route.Name,
		"role":          "assistant",
		"content":       []object{},
		"stop_reason":   nil,
		"stop_sequence": nil,
		"usage":         t.usage,
	}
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
		b.data.Reset()
	}
	if closeBlock {
		t.event("content_block_stop", object{"index": t.cursor})
		t.cursor++
		t.open = false
	}
}

func (t *turn) closeBlock(b *block) {
	if b != nil && t.cursor < len(t.blocks) && t.blocks[t.cursor] == b {
		t.emit(true)
	}
}

func (t *turn) hasToolUse() bool {
	for _, b := range t.blocks {
		if b.kind == "tool_use" {
			return true
		}
	}
	return false
}

func (t *turn) add(b *block) {
	if t.cursor < len(t.blocks) && t.blocks[t.cursor].kind != "tool_use" {
		t.emit(true)
	}
	t.blocks = append(t.blocks, b)
}

func (t *turn) text(kind, s string) *block {
	if s == "" {
		return nil
	}
	if len(t.blocks) == 0 || t.blocks[len(t.blocks)-1].kind != kind || t.cursor == len(t.blocks) {
		t.add(&block{kind: kind})
	}
	b := t.blocks[len(t.blocks)-1]
	b.data.WriteString(s)
	t.emit(false)
	return b
}

func (t *turn) call(index int, id, name, args string) *block {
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
	b.data.WriteString(args)
	t.emit(false)
	return b
}

func (t *turn) recordUsage(u object, inputKey, outputKey string) {
	if v, ok := u[inputKey]; ok {
		cached := num(obj(u[inputKey+"_details"])["cached_tokens"])
		t.usage["input_tokens"] = max(0, num(v)-cached)
		t.usage["cache_read_input_tokens"] = cached
	}
	if v, ok := u[outputKey]; ok {
		t.usage["output_tokens"] = v
	}
}

func (t *turn) finish(metaFor func(b *block) any) {
	content := []object{}
	for _, b := range t.blocks {
		if b.kind == "tool_use" {
			if b.id == "" || b.name == "" {
				t.fail(nil)
				return
			}
			if metaFor != nil {
				t.cache.save(t.route.Name, b.id, metaFor(b))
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

func (t *turn) complete(out object) {
	if e := obj(out["error"]); e != nil {
		t.fail(e)
		return
	}
	t.codec.complete(t, out)
}

func (t *turn) stream(r io.Reader) {
	t.codec.stream(t, r)
}
