package acpbridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

type toolDef struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type toolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

type toolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

var clientTypedToolPrefixes = []string{"bash_", "text_editor_", "computer_", "memory_"}

func isUnsupportedServerTool(t toolDef) bool {
	if t.Type == "" || t.Type == "custom" || len(bytes.TrimSpace(t.InputSchema)) > 0 {
		return false
	}
	for _, pfx := range clientTypedToolPrefixes {
		if strings.HasPrefix(t.Type, pfx) {
			return false
		}
	}
	return true
}

func toolsDigest(tools []toolDef) [32]byte {
	h := sha256.New()
	for _, t := range tools {
		for _, s := range []string{t.Type, t.Name, t.Description} {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
		var compact bytes.Buffer
		if len(t.InputSchema) > 0 && json.Compact(&compact, t.InputSchema) == nil {
			h.Write(compact.Bytes())
		} else {
			h.Write(bytes.TrimSpace(t.InputSchema))
		}
		h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func newToolTag() string   { return "ccmorph_tool_call_" + randHex(8) }
func newToolUseID() string { return "toolu_" + randHex(12) }

func filterClientTools(tools []toolDef) ([]toolDef, map[string]bool) {
	named := make([]toolDef, 0, len(tools))
	droppedServer := map[string]bool{}
	for _, t := range tools {
		if t.Name == "" {
			continue
		}
		if isUnsupportedServerTool(t) {
			droppedServer[t.Name] = true
			continue
		}
		named = append(named, t)
	}
	return named, droppedServer
}

func applyNamedToolChoice(named []toolDef, droppedServer map[string]bool, choice *toolChoice) (map[string]bool, *toolChoice, bool, error) {
	if choice.Name == "" {
		return nil, nil, false, fmt.Errorf("tool_choice of type \"tool\" requires a non-empty name")
	}
	for _, t := range named {
		if t.Name == choice.Name {
			return map[string]bool{t.Name: true}, choice, true, nil
		}
	}
	if !droppedServer[choice.Name] {
		return nil, nil, false, fmt.Errorf("tool_choice names unknown tool %q", choice.Name)
	}
	if choice.DisableParallelToolUse {
		return nil, &toolChoice{Type: "auto", DisableParallelToolUse: true}, false, nil
	}
	return nil, nil, false, nil
}

func resolveActiveTools(tools []toolDef, choice *toolChoice) ([]toolDef, map[string]bool, *toolChoice, error) {
	if choice != nil {
		switch choice.Type {
		case "", "auto", "none", "any", "tool":
		default:
			return nil, nil, nil, fmt.Errorf("unsupported tool_choice type %q", choice.Type)
		}
		if choice.Type == "none" {
			return nil, nil, choice, nil
		}
	}
	named, droppedServer := filterClientTools(tools)
	effective := choice
	if choice != nil && choice.Type == "tool" {
		allowed, eff, matched, err := applyNamedToolChoice(named, droppedServer, choice)
		if err != nil {
			return nil, nil, nil, err
		}
		if matched {
			return named, allowed, eff, nil
		}
		effective = eff
	}
	if len(named) == 0 {
		if effective != nil && effective.Type == "any" && len(droppedServer) == 0 {
			return nil, nil, nil, fmt.Errorf("tool_choice of type \"any\" requires at least one declared client tool")
		}
		return nil, nil, nil, nil
	}
	allowed := make(map[string]bool, len(named))
	for _, t := range named {
		allowed[t.Name] = true
	}
	return named, allowed, effective, nil
}

func toolChoiceRule(choice *toolChoice) string {
	if choice == nil {
		return ""
	}
	var parts []string
	if choice.Type == "any" {
		parts = append(parts, "REQUIRED: You MUST invoke at least one of the available client tools in this turn.")
	} else if choice.Type == "tool" && choice.Name != "" {
		parts = append(parts, "REQUIRED: You MUST invoke the client tool named "+choice.Name+" in this turn.")
	}
	if choice.DisableParallelToolUse {
		parts = append(parts, "REQUIRED: Invoke at most ONE client tool in this turn; do not emit parallel tool calls.")
	}
	return strings.Join(parts, " ")
}

func toolCallSyntax(tag string) string {
	return "<" + tag + `>{"name":"TOOL_NAME","input":{...}}</` + tag + ">"
}

func formatToolInstructions(tag string, tools []toolDef) string {
	raw, _ := json.Marshal(tools)
	return fmt.Sprintf(
		"CRITICAL PROTOCOL INSTRUCTIONS (Anthropic Messages API Bridge):\n"+
			"1. You are acting strictly as an LLM API backend for an external client harness (Claude Code).\n"+
			"2. NEVER call or execute any of your own built-in tools.\n"+
			"3. To call client tools, emit one raw XML block per call (no markdown fences):\n%s\n"+
			"4. After emitting tool call blocks, STOP immediately; never fabricate tool results.\n"+
			"\nAvailable client tools (JSON):\n%s",
		toolCallSyntax(tag), raw,
	)
}

func formatToolFooter(tag string, tools []toolDef, displayName string) string {
	names := make([]string, 0, min(len(tools), 25))
	for _, t := range tools {
		if len(names) < 25 || !strings.HasPrefix(t.Name, "mcp__") {
			names = append(names, t.Name)
		}
	}
	extra := ""
	if omitted := len(tools) - len(names); omitted > 0 {
		extra = fmt.Sprintf(" (+%d more declared above)", omitted)
	}
	if displayName == "" {
		displayName = "CLI"
	}
	return fmt.Sprintf(
		"[Anthropic API Bridge Reminder: Your ONLY usable tools are the client tools declared above (%s%s). "+
			"Built-in %s tools are disabled. To call a client tool, emit raw %s and stop.]",
		strings.Join(names, ", "), extra, displayName, toolCallSyntax(tag),
	)
}

func decodeToolCall(payload string, allowed map[string]bool) (toolCall, bool) {
	var raw struct {
		Name             string `json:"name"`
		Input, Arguments json.RawMessage
	}
	if json.Unmarshal([]byte(payload), &raw) != nil || raw.Name == "" || !allowed[raw.Name] {
		return toolCall{}, false
	}
	in := bytes.TrimSpace(raw.Input)
	if len(in) == 0 {
		in = bytes.TrimSpace(raw.Arguments)
	}
	if len(in) == 0 || bytes.Equal(in, []byte("null")) {
		return toolCall{ID: newToolUseID(), Name: raw.Name, Input: json.RawMessage("{}")}, true
	}
	if in[0] != '{' {
		return toolCall{}, false
	}
	var compact bytes.Buffer
	if json.Compact(&compact, in) != nil {
		return toolCall{}, false
	}
	return toolCall{ID: newToolUseID(), Name: raw.Name, Input: json.RawMessage(compact.Bytes())}, true
}

func stripJSONCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	_, rest, ok := strings.Cut(trimmed, "\n")
	if !ok {
		return s
	}
	inner := strings.TrimSpace(rest)
	if body, ok := strings.CutSuffix(inner, "```"); ok {
		if body = strings.TrimSpace(body); json.Valid([]byte(body)) {
			return body
		}
	}
	return s
}

type parsedEventKind uint8

const (
	parsedEventText parsedEventKind = iota
	parsedEventTool
	parsedEventStop
)

type parsedEvent struct {
	kind parsedEventKind
	text string
	call toolCall
	stop string
}

type tagScanState struct {
	buf                 []byte
	pos, depth          int
	inStr, esc          bool
	jsonChecked, jsonOK bool
}

// responseParser incrementally splits streamed model output into prose,
// <tag>{...}</tag> client tool calls, and stop sequences, tracking JSON string
// state inside <tag> so literal closing tags in tool arguments never split early.
type responseParser struct {
	openTag, closeTag                  string
	allowed                            map[string]bool
	stops                              []string
	maxHold                            int
	inTag, stopped, droppedUnclosedTag bool

	buf  string
	scan tagScanState
}

func newResponseParser(tag string, allowed map[string]bool, stops []string) *responseParser {
	p := &responseParser{allowed: allowed}
	if tag != "" && len(allowed) > 0 {
		p.openTag, p.closeTag, p.maxHold = "<"+tag+">", "</"+tag+">", len(tag)+1
	}
	for _, st := range stops {
		if st != "" {
			p.stops = append(p.stops, st)
			p.maxHold = max(p.maxHold, len(st)-1)
		}
	}
	return p
}

func (p *responseParser) resetTag() {
	p.inTag = false
	p.scan = tagScanState{buf: p.scan.buf[:0]}
}

func (p *responseParser) ensureJSONObjectStart(b []byte) bool {
	if p.scan.jsonChecked {
		return true
	}
	for p.scan.pos < len(b) && strings.IndexByte(" \t\n\r", b[p.scan.pos]) >= 0 {
		p.scan.pos++
	}
	if p.scan.pos == len(b) {
		return false
	}
	p.scan.jsonChecked = true
	p.scan.jsonOK = b[p.scan.pos] == '{'
	return true
}

func (p *responseParser) scanJSONObject(b, closeB []byte) int {
	for p.scan.jsonOK && p.scan.pos < len(b) {
		c := b[p.scan.pos]
		if p.scan.inStr {
			if !p.scanJSONStringByte(c) {
				break
			}
			p.scan.pos++
			continue
		}
		if idx := p.stepJSONByte(b, closeB, c); idx >= -1 {
			return idx
		}
		p.scan.pos++
	}
	return -2
}

func (p *responseParser) stepJSONByte(b, closeB []byte, c byte) int {
	switch c {
	case '"':
		p.scan.inStr = true
	case '{':
		p.scan.depth++
	case '}':
		if p.scan.depth--; p.scan.depth == 0 {
			p.scan.jsonOK = false
		}
	case '<':
		if bytes.HasPrefix(b[p.scan.pos:], closeB) {
			return p.scan.pos
		}
		if len(b)-p.scan.pos < len(closeB) && bytes.HasPrefix(closeB, b[p.scan.pos:]) {
			return -1
		}
	}
	return -2
}

func (p *responseParser) scanCloseTag() int {
	b, closeB := p.scan.buf, []byte(p.closeTag)
	if !p.ensureJSONObjectStart(b) {
		return -1
	}
	if idx := p.scanJSONObject(b, closeB); idx != -2 {
		return idx
	}
	if p.scan.jsonOK {
		return -1
	}
	if idx := bytes.Index(b[p.scan.pos:], closeB); idx >= 0 {
		return p.scan.pos + idx
	}
	if keep := len(closeB) - 1; len(b)-p.scan.pos > keep {
		p.scan.pos = len(b) - keep
	}
	return -1
}

func (p *responseParser) scanJSONStringByte(c byte) bool {
	if p.scan.esc {
		p.scan.esc = false
	} else if c == '\\' {
		p.scan.esc = true
	} else if c == '"' {
		p.scan.inStr = false
	} else if c == '\n' {
		p.scan.jsonOK = false
		return false
	}
	return true
}

func (p *responseParser) emitLiteral(s string, emit func(parsedEvent)) {
	if s != "" && !p.stopped {
		emit(parsedEvent{kind: parsedEventText, text: s})
	}
}

func (p *responseParser) feedInTag(emit func(parsedEvent)) bool {
	closeIdx := p.scanCloseTag()
	if closeIdx < 0 {
		return false
	}
	payload, rest := string(p.scan.buf[:closeIdx]), string(p.scan.buf[closeIdx+len(p.closeTag):])
	p.resetTag()
	if call, ok := decodeToolCall(payload, p.allowed); ok {
		emit(parsedEvent{kind: parsedEventTool, call: call})
	} else {
		p.emitLiteral(p.openTag+payload+p.closeTag, emit)
	}
	p.buf = rest
	return true
}

func (p *responseParser) flushSafePrefix(emit func(parsedEvent)) {
	if len(p.buf) <= p.maxHold {
		return
	}
	safe := len(p.buf) - p.maxHold
	for safe > 0 && !utf8.RuneStart(p.buf[safe]) {
		safe--
	}
	if safe == 0 {
		return
	}
	p.emitLiteral(p.buf[:safe], emit)
	p.buf = p.buf[safe:]
}

func (p *responseParser) feed(chunk string, emit func(parsedEvent)) {
	if chunk == "" || p.stopped {
		return
	}
	if p.openTag == "" && len(p.stops) == 0 {
		p.emitLiteral(chunk, emit)
		return
	}
	if p.inTag {
		p.scan.buf = append(p.scan.buf, chunk...)
	} else {
		p.buf += chunk
	}
	for !p.stopped {
		if p.inTag {
			if !p.feedInTag(emit) {
				return
			}
			continue
		}
		bestIdx, bestStop, isOpen := p.nextMarker()
		if bestIdx >= 0 {
			p.emitLiteral(p.buf[:bestIdx], emit)
			if p.stopped {
				return
			}
			if isOpen {
				p.inTag = true
				p.scan.buf = append(p.scan.buf[:0], p.buf[bestIdx+len(p.openTag):]...)
				p.buf = ""
				continue
			}
			p.buf, p.stopped = "", true
			emit(parsedEvent{kind: parsedEventStop, stop: bestStop})
			return
		}
		p.flushSafePrefix(emit)
		return
	}
}

func (p *responseParser) nextMarker() (int, string, bool) {
	bestIdx, bestStop, isOpen := -1, "", false
	if p.openTag != "" {
		if idx := strings.Index(p.buf, p.openTag); idx >= 0 {
			bestIdx, isOpen = idx, true
		}
	}
	for _, st := range p.stops {
		if idx := strings.Index(p.buf, st); idx >= 0 && (bestIdx < 0 || idx < bestIdx || (idx == bestIdx && len(st) > len(bestStop))) {
			bestIdx, bestStop, isOpen = idx, st, false
		}
	}
	return bestIdx, bestStop, isOpen
}

func (p *responseParser) finish(emit func(parsedEvent), dropUnclosedTag bool) {
	if p.stopped {
		p.buf = ""
		p.resetTag()
		return
	}
	if p.inTag {
		raw := string(p.scan.buf)
		p.resetTag()
		if dropUnclosedTag {
			p.droppedUnclosedTag = true
		} else {
			p.emitLiteral(p.openTag+raw, emit)
		}
	}
	if p.buf != "" {
		rest := p.buf
		p.buf = ""
		p.emitLiteral(rest, emit)
	}
}
