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

type proseBoundary int

const (
	boundaryNone proseBoundary = iota
	boundaryStop
	boundaryTag
)

// scanProseBoundary is the one scan that orders a stop sequence against the
// tool open tag in buf. A stop sequence wins only when it begins strictly
// before openTag (or when no openTag is present); openTag wins when a stop
// begins at or inside it. When holdPartialTag is true (live streaming chunks),
// an incomplete openTag prefix at the end of buf stands in as a candidate tag
// start so a stop beginning inside an arriving tag waits until the tag either
// completes or breaks.
func scanProseBoundary(buf, openTag string, stops []string, holdPartialTag bool) (kind proseBoundary, idx int, prose string, matched string) {
	tagIdx := -1
	if openTag != "" {
		tagIdx = strings.Index(buf, openTag)
	}
	candTagIdx := tagIdx
	if candTagIdx < 0 && holdPartialTag && openTag != "" {
		if n := partialSuffixLen(buf, []string{openTag}); n > 0 {
			candTagIdx = len(buf) - n
		}
	}
	trimmed, stop := applyStopSequences(buf, stops)
	if stop != "" && (candTagIdx < 0 || len(trimmed) < candTagIdx) {
		return boundaryStop, len(trimmed), trimmed, stop
	}
	if tagIdx >= 0 {
		return boundaryTag, tagIdx, buf[:tagIdx], ""
	}
	return boundaryNone, -1, buf, ""
}

// decideTurn is the one place the stop-reason / tool-parse rule lives. From
// the final text, the tool tag, the allowed tool names and the stop
// sequences — plus the emission state that only a caller can know, entered
// here as inputs: tool calls already emitted mid-stream (emittedCalls) and a
// stop sequence already matched mid-stream (emittedStop) — it decides
// (prose, calls, stopReason, stopSeq): scanning left to right, a valid tool
// call wins over any stop sequence at or after its open tag (its payload may
// contain stop-sequence bytes as data); otherwise the earliest stop sequence
// ends the reply and its literal is never part of the prose; otherwise the
// reply ends at end_turn. Malformed or disallowed tags stay verbatim prose.
// Both emission paths consume this decision unmodified — the streaming turn
// for the tail it holds back, feeding its emitted state in as inputs, and
// the non-streaming builder for the whole turn with neither state — so no
// caller re-applies the precedence and the rule cannot drift apart.
func decideTurn(text, tag string, allowed map[string]bool, stops []string, emittedCalls int, emittedStop string) (string, []toolCall, string, string) {
	var (
		prose    strings.Builder
		calls    []toolCall
		matched  string
		openTag  string
		closeTag string
	)
	if tag != "" && len(allowed) > 0 {
		openTag = "<" + tag + ">"
		closeTag = "</" + tag + ">"
	}
	rest := text
	for {
		kind, tagIdx, before, stop := scanProseBoundary(rest, openTag, stops, false)
		switch kind {
		case boundaryStop:
			prose.WriteString(before)
			matched = stop
		case boundaryNone:
			prose.WriteString(rest)
		}
		if kind != boundaryTag {
			break
		}
		afterOpen := rest[tagIdx+len(openTag):]
		end := strings.Index(afterOpen, closeTag)
		if end < 0 {
			// Unclosed tag: leave verbatim so nothing is silently lost,
			// unless a stop sequence truncates inside it.
			trimmed, unclosedStop := applyStopSequences(rest, stops)
			prose.WriteString(trimmed)
			matched = unclosedStop
			break
		}
		if call, ok := decodeToolCall(strings.TrimSpace(afterOpen[:end]), allowed); ok {
			prose.WriteString(stripTrailingFenceOpen(before))
			calls = append(calls, call)
			var stopAfter string
			rest, stopAfter = afterToolCall(afterOpen[end+len(closeTag):], stops)
			if stopAfter != "" {
				matched = stopAfter
				break
			}
			continue
		}
		// Not a valid call, so it is not a tool boundary that could outrank
		// a stop sequence: one inside the tag text still ends the reply.
		closeIdx := tagIdx + len(openTag) + end + len(closeTag)
		if trimmed, badStop := applyStopSequences(rest, stops); badStop != "" && len(trimmed) < closeIdx {
			prose.WriteString(trimmed)
			matched = badStop
			break
		}
		prose.WriteString(rest[:closeIdx])
		rest = afterOpen[end+len(closeTag):]
	}
	if matched == "" {
		matched = emittedStop
	}
	switch {
	case len(calls) > 0 || emittedCalls > 0:
		return prose.String(), calls, "tool_use", ""
	case matched != "":
		return prose.String(), nil, "stop_sequence", matched
	default:
		return prose.String(), nil, "end_turn", ""
	}
}

// afterToolCall decides what follows an accepted tool call before the next
// scan. The closing ``` line is envelope, consumed by stripLeadingFenceClose,
// but that consumption must never hide a stop sequence: a stop literal like
// "\n\nHuman:" can begin on the newline that ends the fence line, and once
// those bytes are consumed the next scan misses it and the text after the
// stop would reach the client. When a stop begins inside the consumed fence
// bytes it wins here: the caller gets an empty remainder and the matched
// sequence. Both emission paths route their post-call text through this one
// boundary — decideTurn for a whole-turn scan, the streaming trailer for the
// live tail — so the fence/stop boundary cannot drift between them.
func afterToolCall(raw string, stops []string) (string, string) {
	stripped := stripLeadingFenceClose(raw)
	trimmed, stop := applyStopSequences(raw, stops)
	if stop != "" && len(trimmed) < len(raw)-len(stripped) {
		return "", stop
	}
	return stripped, ""
}

// unresolvedAfterCall reports whether post-call bytes could still change the
// afterToolCall decision as more of the stream arrives: no post-call bytes have
// arrived yet, the closing fence line may still be arriving (partial backticks,
// or no line-ending newline yet), or a stop sequence that began inside the
// fence bytes may complete across the boundary. Held trailer bytes re-enter
// afterToolCall with each delta and resolve at end of turn.
func unresolvedAfterCall(raw string, stops []string) bool {
	trimmed := strings.TrimLeft(raw, " \t\r\n")
	if !strings.Contains(trimmed, "\n") {
		if strings.HasPrefix("```", trimmed) {
			return true
		}
		if strings.HasPrefix(trimmed, "```") && strings.TrimLeft(trimmed[3:], " \t\r") == "" {
			return true
		}
	}
	consumed := len(raw) - len(stripLeadingFenceClose(raw))
	for _, st := range stops {
		if st == "" {
			continue
		}
		for p := 0; p < consumed && p < len(raw); p++ {
			if strings.HasPrefix(st, raw[p:]) {
				return true
			}
		}
	}
	return false
}

// fenceLineHoldback returns how many trailing bytes of buf must stay held so a
// ``` fence line that stripTrailingFenceOpen would consume before a tool tag is
// never flushed as prose before the tag arrives or is ruled out. It holds:
//   - a completed or trailing fence-open line (``` or ```info) followed only by
//     whitespace and an optional partial prefix of openTag; and
//   - an unterminated trailing line that is still a partial ``` prefix.
// Zero means no trailing bytes can become envelope and all may be flushed.
func fenceLineHoldback(buf, openTag string) int {
	tagHold := 0
	if openTag != "" {
		tagHold = partialSuffixLen(buf, []string{openTag})
	}
	head := buf[:len(buf)-tagHold]
	if stripped := stripTrailingFenceOpen(head); len(stripped) < len(head) {
		return len(buf) - len(stripped)
	}
	if tagHold == 0 {
		ls := strings.LastIndexByte(head, '\n')
		line := head[ls+1:]
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed != "" && strings.HasPrefix("```", trimmed) {
			return len(line)
		}
	}
	return 0
}

// parseToolResponse splits text into prose and any valid <tag>{...}</tag> tool
// calls whose name is in allowed. Unrecognized or malformed tags stay in text.
// It is the no-stop-sequences view of decideTurn; emission paths use decideTurn
// directly so the stop rule lives in one place.
func parseToolResponse(text, tag string, allowed map[string]bool) (string, []toolCall) {
	prose, calls, _, _ := decideTurn(text, tag, allowed, nil, 0, "")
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
