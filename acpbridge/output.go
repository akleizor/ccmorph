package acpbridge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

var ssePingInterval = 5 * time.Second

const (
	blockNone = iota
	blockThinking
	blockText
)

func usagePayload(res Result) map[string]int {
	u := map[string]int{"input_tokens": res.Usage.InputTokens, "output_tokens": res.Usage.OutputTokens}
	if res.Usage.CacheReadTokens > 0 {
		u["cache_read_input_tokens"] = res.Usage.CacheReadTokens
	}
	if res.Usage.CacheCreationTokens > 0 {
		u["cache_creation_input_tokens"] = res.Usage.CacheCreationTokens
	}
	return u
}

func resolveStopReason(upstream string, toolCount int, matchedStop string) (string, any) {
	switch upstream {
	case "max_tokens", "model_context_window_exceeded", "refusal":
		return upstream, nil
	case "max_turn_requests":
		if toolCount > 0 {
			return "tool_use", nil
		}
		return "pause_turn", nil
	}
	if toolCount > 0 {
		return "tool_use", nil
	}
	if matchedStop != "" {
		return "stop_sequence", matchedStop
	}
	return "end_turn", nil
}

// sseWriter emits Anthropic Messages Server-Sent Events on demand.
type sseWriter struct {
	w         http.ResponseWriter
	flush     http.Flusher
	id, model string
	open      bool
	lastWrite time.Time
}

func newSSEWriter(w http.ResponseWriter, id, model string) *sseWriter {
	flush, _ := w.(http.Flusher)
	return &sseWriter{w: w, flush: flush, id: id, model: model, lastWrite: time.Now()}
}

func (s *sseWriter) send(event string, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	s.lastWrite = time.Now()
	if s.flush != nil {
		s.flush.Flush()
	}
}

func (s *sseWriter) begin() {
	if s.open {
		return
	}
	s.open = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	s.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": s.id, "type": "message", "role": "assistant", "model": s.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (s *sseWriter) blockStart(idx int, block map[string]any) {
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": block})
}

func (s *sseWriter) blockDelta(idx int, deltaType, field, val string) {
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": deltaType, field: val}})
}

func (s *sseWriter) blockStop(idx int) {
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
}

func (s *sseWriter) pingIfDue(forceOpen bool) {
	if ssePingInterval <= 0 || time.Since(s.lastWrite) < ssePingInterval {
		return
	}
	if forceOpen {
		s.begin()
	}
	if s.open {
		s.send("ping", map[string]any{"type": "ping"})
	}
}

type turnOutputConfig struct {
	id, model, thoughtSig                         string
	classify                                      func(error) (int, string)
	emitThinking, disableParallel, stripJSONFence bool
}

type blockState struct {
	open, idx, tools int
	thought, text    strings.Builder
}

type jsonFenceState struct {
	held, done bool
	buf        strings.Builder
}

// turnOutput is the single output pipeline for both streaming SSE and batch
// Anthropic /v1/messages turns.
type turnOutput struct {
	cfg              turnOutputConfig
	parser           *responseParser
	sse              *sseWriter
	block            blockState
	fence            jsonFenceState
	sawThought       bool
	sawDelta         bool
	droppedExtraTool bool
	stopped          bool
	matchedStop      string
	postToolWS       strings.Builder
	blocks           []map[string]any
}

func newTurnOutput(w http.ResponseWriter, stream bool, id, model, tag, thoughtSig string, classify func(error) (int, string), allowed map[string]bool, stops []string, emitThinking, disableParallel, stripJSONFence bool) *turnOutput {
	if thoughtSig == "" {
		thoughtSig = "acp-thought"
	}
	if classify == nil {
		classify = ClassifyError
	}
	o := &turnOutput{
		cfg: turnOutputConfig{
			id: id, model: model, thoughtSig: thoughtSig, classify: classify,
			emitThinking: emitThinking, disableParallel: disableParallel,
			stripJSONFence: stripJSONFence,
		},
		parser: newResponseParser(tag, allowed, stops),
	}
	if stream {
		o.sse = newSSEWriter(w, id, model)
	}
	return o
}

func (o *turnOutput) isStopped() bool { return o.stopped }

func (o *turnOutput) closeBlock() {
	switch o.block.open {
	case blockNone:
		return
	case blockThinking:
		if o.block.thought.Len() > 0 {
			o.blocks = append(o.blocks, map[string]any{"type": "thinking", "thinking": o.block.thought.String(), "signature": o.cfg.thoughtSig})
			o.block.thought.Reset()
		}
		if o.sse != nil {
			o.sse.blockDelta(o.block.idx, "signature_delta", "signature", o.cfg.thoughtSig)
		}
	case blockText:
		if o.block.text.Len() > 0 || o.block.idx == 0 {
			o.blocks = append(o.blocks, map[string]any{"type": "text", "text": o.block.text.String()})
			o.block.text.Reset()
		}
	}
	if o.sse != nil {
		o.sse.blockStop(o.block.idx)
	}
	o.block.open = blockNone
	o.block.idx++
}

func (o *turnOutput) openKind(kind int, block map[string]any) {
	if o.sse != nil {
		o.sse.begin()
	}
	if o.block.open == kind {
		return
	}
	o.closeBlock()
	o.block.open = kind
	if o.sse != nil {
		o.sse.blockStart(o.block.idx, block)
	}
}

func (o *turnOutput) thought(chunk string) {
	if !o.cfg.emitThinking || chunk == "" || o.stopped {
		return
	}
	o.sawThought = true
	o.openKind(blockThinking, map[string]any{"type": "thinking", "thinking": ""})
	o.block.thought.WriteString(chunk)
	if o.sse != nil {
		o.sse.blockDelta(o.block.idx, "thinking_delta", "thinking", chunk)
	}
}

func (o *turnOutput) writeText(text string) {
	if text == "" {
		return
	}
	o.openKind(blockText, map[string]any{"type": "text", "text": ""})
	o.block.text.WriteString(text)
	if o.sse != nil {
		o.sse.blockDelta(o.block.idx, "text_delta", "text", text)
	}
}

func (o *turnOutput) flushJSONFence(strip bool) {
	if o.fence.buf.Len() == 0 {
		return
	}
	text := o.fence.buf.String()
	o.fence.buf.Reset()
	if strip {
		text = stripJSONCodeFence(text)
	}
	o.writeText(text)
}

func (o *turnOutput) emitText(text string) {
	if text == "" {
		return
	}
	if o.block.tools > 0 && o.block.open != blockText {
		if strings.TrimSpace(text) == "" {
			o.postToolWS.WriteString(text)
			return
		}
		if o.postToolWS.Len() > 0 {
			text = o.postToolWS.String() + text
			o.postToolWS.Reset()
		}
	}
	if o.cfg.stripJSONFence && !o.fence.done && o.block.tools == 0 {
		o.fence.buf.WriteString(text)
		if o.fence.held {
			return
		}
		trimmed := strings.TrimSpace(o.fence.buf.String())
		if trimmed == "" {
			return
		}
		if trimmed[0] == '`' {
			o.fence.held = true
			return
		}
		o.fence.done = true
		o.flushJSONFence(false)
		return
	}
	o.writeText(text)
}

func (o *turnOutput) emitToolCall(c toolCall) {
	if o.cfg.disableParallel && o.block.tools > 0 {
		o.droppedExtraTool = true
		return
	}
	if o.fence.buf.Len() > 0 {
		o.fence.done = true
		o.flushJSONFence(false)
	}
	if o.sse != nil {
		o.sse.begin()
	}
	o.closeBlock()
	o.postToolWS.Reset()
	o.block.tools++
	if o.sse != nil {
		o.sse.blockStart(o.block.idx, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": map[string]any{}})
		o.sse.blockDelta(o.block.idx, "input_json_delta", "partial_json", string(c.Input))
		o.sse.blockStop(o.block.idx)
	}
	o.block.idx++
	o.blocks = append(o.blocks, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": c.Input})
}

func (o *turnOutput) handleEvent(ev parsedEvent) {
	switch ev.kind {
	case parsedEventText:
		o.emitText(ev.text)
	case parsedEventTool:
		o.emitToolCall(ev.call)
	case parsedEventStop:
		o.stopped, o.matchedStop = true, ev.stop
	}
}

func (o *turnOutput) ping() {
	if o.sse != nil && !o.stopped {
		o.sse.pingIfDue(false)
	}
}

func (o *turnOutput) delta(text string) {
	if text == "" || o.stopped {
		return
	}
	o.sawDelta = true
	o.parser.feed(text, o.handleEvent)
	if o.sse != nil && o.parser.inTag {
		o.sse.pingIfDue(true)
	}
}

func (o *turnOutput) finishBlocks(res Result) (string, any) {
	if !o.sawThought && o.cfg.emitThinking && res.Thought != "" {
		o.thought(res.Thought)
	}
	if !o.sawDelta && res.Response != "" {
		o.parser.feed(res.Response, o.handleEvent)
	}
	o.parser.finish(o.handleEvent, res.StopReason == "max_tokens")
	o.flushJSONFence(o.cfg.stripJSONFence && o.block.tools == 0)
	stopReason, stopSeq := resolveStopReason(res.StopReason, o.block.tools, o.matchedStop)
	if o.block.idx == 0 && o.block.open == blockNone {
		o.openKind(blockText, map[string]any{"type": "text", "text": ""})
	}
	o.closeBlock()
	return stopReason, stopSeq
}

func (o *turnOutput) digest() ([32]byte, bool) {
	content := make([]any, len(o.blocks))
	for i, b := range o.blocks {
		content[i] = b
	}
	return messageDigest(message{Role: "assistant", Content: content}), !o.stopped && !o.droppedExtraTool && !o.parser.droppedUnclosedTag
}

func (o *turnOutput) message(res Result, stopReason string, stopSeq any) map[string]any {
	return map[string]any{
		"id": o.cfg.id, "type": "message", "role": "assistant", "model": o.cfg.model,
		"content": o.blocks, "stop_reason": stopReason, "stop_sequence": stopSeq, "usage": usagePayload(res),
	}
}

func (o *turnOutput) finishStream(res Result, stopReason string, stopSeq any) {
	o.sse.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSeq},
		"usage": usagePayload(res),
	})
	o.sse.send("message_stop", map[string]any{"type": "message_stop"})
}

func (o *turnOutput) fail(w http.ResponseWriter, err error) {
	status, kind := o.cfg.classify(err)
	if o.sse == nil || !o.sse.open {
		writeError(w, status, kind, err.Error())
		return
	}
	o.sse.send("error", map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": err.Error()}})
}
