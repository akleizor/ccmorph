package agyadapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// toolDef is an Anthropic custom tool declaration from /v1/messages.
type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// toolChoice is Anthropic's tool_choice directive: auto, any, none, or tool.
type toolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// toolCall is one parsed client tool invocation to return as an Anthropic
// tool_use content block. Input is kept as compact raw JSON so large payloads
// (e.g. file writes) avoid map decode/re-encode round-trips.
type toolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func newToolTag() string {
	return "ccmorph_tool_call_" + randHex(4)
}

func newToolUseID() string {
	return "toolu_" + randHex(12)
}

// activeTools filters declared tools according to tool_choice and returns the
// active list plus a fast lookup set of allowed names. Returns (nil, nil, nil)
// when tools are absent or disabled by tool_choice.type == "none", and an error
// when tool_choice names a tool not present in tools.
func activeTools(tools []toolDef, choice *toolChoice) ([]toolDef, map[string]bool, error) {
	if len(tools) == 0 || (choice != nil && choice.Type == "none") {
		return nil, nil, nil
	}
	named := make([]toolDef, 0, len(tools))
	for _, t := range tools {
		if t.Name != "" {
			named = append(named, t)
		}
	}
	if len(named) == 0 {
		return nil, nil, nil
	}
	if choice != nil && choice.Type == "tool" && choice.Name != "" {
		for _, t := range named {
			if t.Name == choice.Name {
				return []toolDef{t}, map[string]bool{t.Name: true}, nil
			}
		}
		return nil, nil, fmt.Errorf("tool_choice names unknown tool %q", choice.Name)
	}
	allowed := make(map[string]bool, len(named))
	for _, t := range named {
		allowed[t.Name] = true
	}
	return named, allowed, nil
}

func toolChoiceRule(choice *toolChoice) string {
	if choice == nil {
		return ""
	}
	switch choice.Type {
	case "any":
		return "REQUIRED: You MUST invoke at least one of the available client tools in this turn."
	case "tool":
		if choice.Name != "" {
			return "REQUIRED: You MUST invoke the client tool named " + choice.Name + " in this turn."
		}
	}
	return ""
}

// formatToolInstructions builds the system preamble instructing agy to act as
// a raw Anthropic Messages API backend and emit client tool calls via <tag>.
func formatToolInstructions(tag string, tools []toolDef, choice *toolChoice) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	reqLine := ""
	if rule := toolChoiceRule(choice); rule != "" {
		reqLine = "5. " + rule + "\n"
	}
	raw, _ := json.Marshal(tools)
	return fmt.Sprintf(
		"CRITICAL PROTOCOL INSTRUCTIONS (Anthropic Messages API Bridge):\n"+
			"1. You are acting strictly as an LLM API backend for an external client harness (Claude Code).\n"+
			"2. NEVER call or execute any of your own built-in tools (never invoke run_command, view_file, write_to_file, replace_file_content, multi_replace_file_content, sed_file, grep_search, find_by_name, list_dir, search_web, call_mcp_tool, browser_*, invoke_subagent, etc.).\n"+
			"3. To call one or more of the client's tools listed below, emit one XML block per tool call in this exact raw format (no markdown code fences around the tags):\n"+
			"%s{\"name\":\"TOOL_NAME\",\"input\":{...}}%s\n"+
			"4. You may emit brief text before tool calls and multiple %s...%s blocks for parallel tool calls. After emitting tool call blocks, STOP immediately; do not guess or fabricate tool results.\n"+
			"%s\nAvailable client tools (JSON):\n%s",
		openTag, closeTag, openTag, closeTag, reqLine, raw,
	)
}

// formatToolFooter returns a brief reminder placed after the conversation so
// long system prompts do not push the client-tool protocol out of immediate
// attention. Non-MCP tools (such as Agent, Bash, Read, StructuredOutput) are
// always named even when many MCP tools are attached.
func formatToolFooter(tag string, tools []toolDef, choice *toolChoice) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		if len(names) < 25 || !strings.HasPrefix(t.Name, "mcp__") {
			names = append(names, t.Name)
		}
	}
	extra := ""
	if omitted := len(tools) - len(names); omitted > 0 {
		extra = fmt.Sprintf(" (+%d more declared above)", omitted)
	}
	req := ""
	if rule := toolChoiceRule(choice); rule != "" {
		req = " " + rule
	}
	return fmt.Sprintf(
		"[Anthropic API Bridge Reminder: Your ONLY usable tools are the client tools declared above (%s%s). "+
			"Built-in Antigravity tools are disabled. "+
			"To call a client tool, emit raw %s{\"name\":\"TOOL_NAME\",\"input\":{...}}%s and stop.%s]",
		strings.Join(names, ", "), extra, openTag, closeTag, req,
	)
}

// decideTurn is the one place the stop-reason / tool-parse rule lives. From
// the final text, the tool tag, the allowed tool names and the stop
// sequences it decides (prose, calls, stopReason, stopSeq): scanning left to
// right, a valid tool call wins over any stop sequence at or after its open
// tag (its payload may contain stop-sequence bytes as data); otherwise the
// earliest stop sequence ends the reply and its literal is never part of the
// prose; otherwise the reply ends at end_turn. Malformed or disallowed tags
// stay verbatim prose, and both emission paths consume this decision — the
// streaming turn for the tail it holds back, the non-streaming builder for
// the whole turn — so the rule cannot drift apart between them.
func decideTurn(text, tag string, allowed map[string]bool, stops []string) (string, []toolCall, string, string) {
	if tag == "" || len(allowed) == 0 {
		trimmed, matched := applyStopSequences(text, stops)
		if matched != "" {
			return trimmed, nil, "stop_sequence", matched
		}
		return text, nil, "end_turn", ""
	}
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	var (
		prose   strings.Builder
		calls   []toolCall
		matched string
		rest    = text
	)
	for {
		tagIdx := strings.Index(rest, openTag)
		trimmed, stop := applyStopSequences(rest, stops)
		stopIdx := len(trimmed)
		if stop != "" && (tagIdx < 0 || stopIdx < tagIdx) {
			prose.WriteString(trimmed)
			matched = stop
			break
		}
		if tagIdx < 0 {
			prose.WriteString(rest)
			break
		}
		afterOpen := rest[tagIdx+len(openTag):]
		end := strings.Index(afterOpen, closeTag)
		if end < 0 {
			// Unclosed tag: leave verbatim so nothing is silently lost,
			// unless a stop sequence truncates inside it.
			if stop != "" {
				prose.WriteString(rest[:stopIdx])
				matched = stop
			} else {
				prose.WriteString(rest)
			}
			break
		}
		if call, ok := decodeToolCall(strings.TrimSpace(afterOpen[:end]), allowed); ok {
			prose.WriteString(stripTrailingFenceOpen(rest[:tagIdx]))
			calls = append(calls, call)
			rest = stripLeadingFenceClose(afterOpen[end+len(closeTag):])
			continue
		}
		// Not a valid call, so it is not a tool boundary that could outrank
		// a stop sequence: one inside the tag text still ends the reply.
		closeIdx := tagIdx + len(openTag) + end + len(closeTag)
		if stop != "" && stopIdx < closeIdx {
			prose.WriteString(rest[:stopIdx])
			matched = stop
			break
		}
		prose.WriteString(rest[:closeIdx])
		rest = afterOpen[end+len(closeTag):]
	}
	switch {
	case len(calls) > 0:
		return prose.String(), calls, "tool_use", ""
	case matched != "":
		return prose.String(), nil, "stop_sequence", matched
	default:
		return prose.String(), nil, "end_turn", ""
	}
}

// parseToolResponse splits text into prose and any valid <tag>{...}</tag> tool
// calls whose name is in allowed. Unrecognized or malformed tags stay in text.
// It is the no-stop-sequences view of decideTurn; emission paths use decideTurn
// directly so the stop rule lives in one place.
func parseToolResponse(text, tag string, allowed map[string]bool) (string, []toolCall) {
	prose, calls, _, _ := decideTurn(text, tag, allowed, nil)
	if len(calls) == 0 {
		return text, nil
	}
	return strings.TrimSpace(prose), calls
}

func decodeToolCall(payload string, allowed map[string]bool) (toolCall, bool) {
	var call toolCall
	if err := json.Unmarshal([]byte(payload), &call); err != nil {
		return toolCall{}, false
	}
	if call.Name == "" || !allowed[call.Name] {
		return toolCall{}, false
	}
	trimmed := bytes.TrimSpace(call.Input)
	switch {
	case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
		call.Input = json.RawMessage("{}")
	case trimmed[0] == '{':
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return toolCall{}, false
		}
		call.Input = json.RawMessage(compact.Bytes())
	default:
		return toolCall{}, false
	}
	call.ID = newToolUseID()
	return call, true
}

// isFenceInfo reports whether s is an empty or identifier-only code-fence info
// string (e.g. "", "json", "xml", "text").
func isFenceInfo(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// stripTrailingFenceOpen trims an empty ``` or ```json fence line immediately
// preceding an extracted tool call tag.
func stripTrailingFenceOpen(s string) string {
	trimmed := strings.TrimRight(s, " \t\r\n")
	idx := strings.LastIndex(trimmed, "\n")
	lastLine := trimmed
	prefix := ""
	if idx >= 0 {
		prefix = trimmed[:idx+1]
		lastLine = trimmed[idx+1:]
	}
	line := strings.TrimSpace(lastLine)
	if strings.HasPrefix(line, "```") && isFenceInfo(strings.TrimSpace(line[3:])) {
		return prefix
	}
	return s
}

// stripLeadingFenceClose trims a matching closing ``` line immediately after an
// extracted tool call tag.
func stripLeadingFenceClose(s string) string {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if strings.HasPrefix(trimmed, "```") {
		rest := trimmed[3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			if strings.TrimSpace(rest[:nl]) == "" {
				return rest[nl+1:]
			}
		} else if strings.TrimSpace(rest) == "" {
			return ""
		}
	}
	return s
}

// applyStopSequences truncates text at the earliest occurrence of any stop
// sequence and returns (trimmed, matchedSequence).
func applyStopSequences(text string, stops []string) (string, string) {
	bestIdx := -1
	bestStop := ""
	for _, st := range stops {
		if st == "" {
			continue
		}
		if idx := strings.Index(text, st); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
			bestIdx = idx
			bestStop = st
		}
	}
	if bestIdx < 0 {
		return text, ""
	}
	return text[:bestIdx], bestStop
}

// partialSuffixLen returns the length of the longest suffix of s that is a
// non-empty proper prefix of any entry in needles. Used by streaming holdback
// so partial delimiters never flush prematurely.
func partialSuffixLen(s string, needles []string) int {
	best := 0
	for _, needle := range needles {
		if len(needle) <= 1 {
			continue
		}
		maxCheck := len(needle) - 1
		if len(s) < maxCheck {
			maxCheck = len(s)
		}
		for n := maxCheck; n > best; n-- {
			if strings.HasSuffix(s, needle[:n]) {
				best = n
				break
			}
		}
	}
	return best
}

type toolHeaderStatus int

const (
	toolHeaderNeedMore toolHeaderStatus = iota
	toolHeaderMatched
	toolHeaderMismatch
)

type headerCursor struct {
	s string
	i int
}

func (c *headerCursor) skipWS() {
	for c.i < len(c.s) && (c.s[c.i] == ' ' || c.s[c.i] == '\t' || c.s[c.i] == '\r' || c.s[c.i] == '\n') {
		c.i++
	}
}

func (c *headerCursor) expect(ch byte) toolHeaderStatus {
	c.skipWS()
	if c.i >= len(c.s) {
		return toolHeaderNeedMore
	}
	if c.s[c.i] != ch {
		return toolHeaderMismatch
	}
	c.i++
	return toolHeaderMatched
}

func (c *headerCursor) readString() (string, toolHeaderStatus) {
	c.skipWS()
	if c.i >= len(c.s) {
		return "", toolHeaderNeedMore
	}
	if c.s[c.i] != '"' {
		return "", toolHeaderMismatch
	}
	start := c.i
	esc := false
	for i := start + 1; i < len(c.s); i++ {
		if esc {
			esc = false
			continue
		}
		if c.s[i] == '\\' {
			esc = true
			continue
		}
		if c.s[i] == '"' {
			var val string
			if err := json.Unmarshal([]byte(c.s[start:i+1]), &val); err != nil {
				return "", toolHeaderMismatch
			}
			c.i = i + 1
			return val, toolHeaderMatched
		}
	}
	return "", toolHeaderNeedMore
}

// matchToolStreamHeader inspects the bytes immediately following <toolTag> to
// recognize the standard `{"name":"<tool>","input":{` prefix so streamTurn can
// emit content_block_start and stream input_json_delta live as agy writes large
// tool arguments. Any other valid shape (e.g. "input" before "name" or omitted
// "input") returns toolHeaderMismatch and falls back to parseToolResponse.
func matchToolStreamHeader(s string) (name string, inputStart int, st toolHeaderStatus) {
	c := headerCursor{s: s}
	if st = c.expect('{'); st != toolHeaderMatched {
		return "", 0, st
	}
	key, st := c.readString()
	if st != toolHeaderMatched {
		return "", 0, st
	}
	if key != "name" {
		return "", 0, toolHeaderMismatch
	}
	if st = c.expect(':'); st != toolHeaderMatched {
		return "", 0, st
	}
	name, st = c.readString()
	if st != toolHeaderMatched {
		return "", 0, st
	}
	if st = c.expect(','); st != toolHeaderMatched {
		return "", 0, st
	}
	key, st = c.readString()
	if st != toolHeaderMatched {
		return "", 0, st
	}
	if key != "input" {
		return "", 0, toolHeaderMismatch
	}
	if st = c.expect(':'); st != toolHeaderMatched {
		return "", 0, st
	}
	c.skipWS()
	if c.i >= len(c.s) {
		return "", 0, toolHeaderNeedMore
	}
	if c.s[c.i] != '{' {
		return "", 0, toolHeaderMismatch
	}
	return name, c.i, toolHeaderMatched
}

// scanJSONObjectChunk advances a balanced JSON object brace tracker across
// chunk starting from depth/inStr/esc. It returns the index of the closing '}'
// that brings depth back to 0, or -1 if the object continues past chunk.
func scanJSONObjectChunk(chunk string, depth int, inStr, esc bool) (endIdx int, newDepth int, newInStr, newEsc bool) {
	for i := 0; i < len(chunk); i++ {
		c := chunk[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, 0, false, false
			}
		}
	}
	return -1, depth, inStr, esc
}
