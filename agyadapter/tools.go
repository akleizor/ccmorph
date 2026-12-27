package agyadapter

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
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
		h.Write([]byte(t.Type))
		h.Write([]byte{0})
		h.Write([]byte(t.Name))
		h.Write([]byte{0})
		h.Write([]byte(t.Description))
		h.Write([]byte{0})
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
	named := make([]toolDef, 0, len(tools))
	var droppedServer map[string]bool
	for _, t := range tools {
		if t.Name == "" {
			continue
		}
		if isUnsupportedServerTool(t) {
			if droppedServer == nil {
				droppedServer = make(map[string]bool)
			}
			droppedServer[t.Name] = true
			continue
		}
		named = append(named, t)
	}
	effective := choice
	if choice != nil && choice.Type == "tool" {
		if choice.Name == "" {
			return nil, nil, nil, fmt.Errorf("tool_choice of type \"tool\" requires a non-empty name")
		}
		for _, t := range named {
			if t.Name == choice.Name {
				return named, map[string]bool{t.Name: true}, choice, nil
			}
		}
		if droppedServer[choice.Name] {
			if choice.DisableParallelToolUse {
				effective = &toolChoice{Type: "auto", DisableParallelToolUse: true}
			} else {
				effective = nil
			}
		} else {
			return nil, nil, nil, fmt.Errorf("tool_choice names unknown tool %q", choice.Name)
		}
	}
	if len(named) == 0 {
		if effective != nil && effective.Type == "any" {
			if len(droppedServer) > 0 {
				return nil, nil, nil, nil
			}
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
	switch choice.Type {
	case "any":
		parts = append(parts, "REQUIRED: You MUST invoke at least one of the available client tools in this turn.")
	case "tool":
		if choice.Name != "" {
			parts = append(parts, "REQUIRED: You MUST invoke the client tool named "+choice.Name+" in this turn.")
		}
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

func formatToolFooter(tag string, tools []toolDef) string {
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
	return fmt.Sprintf(
		"[Anthropic API Bridge Reminder: Your ONLY usable tools are the client tools declared above (%s%s). "+
			"Built-in Antigravity tools are disabled. To call a client tool, emit raw %s and stop.]",
		strings.Join(names, ", "), extra, toolCallSyntax(tag),
	)
}

func decodeToolCall(payload string, allowed map[string]bool) (toolCall, bool) {
	var raw struct {
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil || raw.Name == "" || !allowed[raw.Name] {
		return toolCall{}, false
	}
	in := raw.Input
	if len(bytes.TrimSpace(in)) == 0 && len(bytes.TrimSpace(raw.Arguments)) > 0 {
		in = raw.Arguments
	}
	trimmed := bytes.TrimSpace(in)
	switch {
	case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
		in = json.RawMessage("{}")
	case trimmed[0] == '{':
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return toolCall{}, false
		}
		in = json.RawMessage(compact.Bytes())
	default:
		return toolCall{}, false
	}
	return toolCall{ID: newToolUseID(), Name: raw.Name, Input: in}, true
}

func stripJSONCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return s
	}
	inner := strings.TrimSpace(trimmed[nl+1:])
	if !strings.HasSuffix(inner, "```") {
		return s
	}
	body := strings.TrimSpace(strings.TrimSuffix(inner, "```"))
	if json.Valid([]byte(body)) {
		return body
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

// responseParser incrementally splits streamed model output into prose,
// <tag>{...}</tag> client tool calls, and stop sequences. Inside <tag>, a
// JSON-string-aware cursor ensures literal closing tags inside JSON string
// arguments (e.g. Write tool file contents) never prematurely close the call.
type responseParser struct {
	openTag            string
	closeTag           string
	allowed            map[string]bool
	stops              []string
	maxHold            int
	inTag              bool
	stopped            bool
	droppedUnclosedTag bool

	buf    string
	tagBuf []byte
	pos    int
	depth  int
	inStr  bool
	esc    bool
	jsonOK bool
}

func newResponseParser(tag string, allowed map[string]bool, stops []string) *responseParser {
	p := &responseParser{allowed: allowed}
	if tag != "" && len(allowed) > 0 {
		p.openTag = "<" + tag + ">"
		p.closeTag = "</" + tag + ">"
		p.maxHold = len(p.openTag) - 1
	}
	for _, st := range stops {
		if st == "" {
			continue
		}
		p.stops = append(p.stops, st)
		if len(st)-1 > p.maxHold {
			p.maxHold = len(st) - 1
		}
	}
	return p
}

func (p *responseParser) resetTag() {
	p.inTag = false
	p.tagBuf = p.tagBuf[:0]
	p.pos, p.depth = 0, 0
	p.inStr, p.esc, p.jsonOK = false, false, false
}

func (p *responseParser) scanCloseTag() int {
	b := p.tagBuf
	if p.pos == 0 {
		for p.pos < len(b) && (b[p.pos] == ' ' || b[p.pos] == '\t' || b[p.pos] == '\n' || b[p.pos] == '\r') {
			p.pos++
		}
		if p.pos == len(b) {
			return -1
		}
		p.jsonOK = b[p.pos] == '{'
	}
	if p.jsonOK {
		for p.pos < len(b) {
			c := b[p.pos]
			if p.inStr {
				if p.esc {
					p.esc = false
				} else if c == '\\' {
					p.esc = true
				} else if c == '"' {
					p.inStr = false
				} else if c == '\n' {
					p.jsonOK = false
					break
				}
				p.pos++
				continue
			}
			switch c {
			case '"':
				p.inStr = true
				p.pos++
			case '{':
				p.depth++
				p.pos++
			case '}':
				p.depth--
				p.pos++
				if p.depth == 0 {
					p.jsonOK = false
					goto scanTail
				}
			case '<':
				if bytes.HasPrefix(b[p.pos:], []byte(p.closeTag)) {
					return p.pos
				}
				if len(b)-p.pos < len(p.closeTag) && bytes.HasPrefix([]byte(p.closeTag), b[p.pos:]) {
					return -1
				}
				p.pos++
			default:
				p.pos++
			}
		}
		if p.jsonOK {
			return -1
		}
	}
scanTail:
	if idx := bytes.Index(b[p.pos:], []byte(p.closeTag)); idx >= 0 {
		return p.pos + idx
	}
	if keep := len(p.closeTag) - 1; len(b)-p.pos > keep {
		p.pos = len(b) - keep
	}
	return -1
}

func (p *responseParser) emitLiteral(s string, emit func(parsedEvent)) {
	if s == "" || p.stopped {
		return
	}
	emit(parsedEvent{kind: parsedEventText, text: s})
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
		p.tagBuf = append(p.tagBuf, chunk...)
	} else {
		p.buf += chunk
	}
	for !p.stopped {
		if p.inTag {
			closeIdx := p.scanCloseTag()
			if closeIdx < 0 {
				return
			}
			payload := string(p.tagBuf[:closeIdx])
			rest := string(p.tagBuf[closeIdx+len(p.closeTag):])
			p.resetTag()
			if call, ok := decodeToolCall(payload, p.allowed); ok {
				emit(parsedEvent{kind: parsedEventTool, call: call})
			} else {
				p.emitLiteral(p.openTag+payload+p.closeTag, emit)
			}
			p.buf = rest
			continue
		}
		// Find earliest match among openTag and stop sequences.
		bestIdx := -1
		bestStop := ""
		isOpen := false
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
		if bestIdx >= 0 {
			p.emitLiteral(p.buf[:bestIdx], emit)
			if p.stopped {
				return
			}
			if isOpen {
				p.inTag = true
				p.tagBuf = append(p.tagBuf[:0], p.buf[bestIdx+len(p.openTag):]...)
				p.buf = ""
				continue
			}
			p.buf = ""
			p.stopped = true
			emit(parsedEvent{kind: parsedEventStop, stop: bestStop})
			return
		}
		if len(p.buf) <= p.maxHold {
			return
		}
		safe := len(p.buf) - p.maxHold
		p.emitLiteral(p.buf[:safe], emit)
		p.buf = p.buf[safe:]
		return
	}
}

func (p *responseParser) finish(emit func(parsedEvent), dropUnclosedTag bool) {
	if p.stopped {
		p.buf = ""
		p.resetTag()
		return
	}
	if p.inTag {
		raw := string(p.tagBuf)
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
