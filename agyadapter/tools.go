package agyadapter

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// toolDef is an Anthropic tool declaration from /v1/messages. Server-side built-in
// tools (such as web_search_20250305) carry a non-empty Type != "custom" and no
// client input_schema.
type toolDef struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// clientTypedToolPrefixes lists Anthropic's built-in client-executed typed
// tools that omit input_schema because their schema is fixed by type name.
// Every other non-custom typed tool without input_schema is treated as a
// server-executed tool and stripped fail-safe so future server tools never
// leak to agy as hallucinated client tool calls.
var clientTypedToolPrefixes = []string{
	"bash_",
	"text_editor_",
	"computer_",
	"memory_",
}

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

func toolDefDigest(t toolDef) [32]byte {
	h := sha256.New()
	if t.Type != "" && t.Type != "custom" {
		h.Write([]byte(t.Type))
		h.Write([]byte{0})
	}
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
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// toolChoice is Anthropic's tool_choice directive: auto, any, none, or tool,
// plus optional disable_parallel_tool_use.
type toolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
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
	return "ccmorph_tool_call_" + randHex(8)
}

func newToolUseID() string {
	return "toolu_" + randHex(12)
}

// resolveActiveTools filters declared tools according to tool_choice and also
// returns the effective tool_choice after downgrading any "any"/"tool" choice
// that targeted only stripped server-executed tools (such as web_search_*).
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
	effectiveChoice := choice
	if choice != nil && choice.Type == "tool" {
		if choice.Name == "" {
			return nil, nil, nil, fmt.Errorf("tool_choice of type \"tool\" requires a non-empty name")
		}
		for _, t := range named {
			if t.Name == choice.Name {
				// Keep the full declared tool list in pt.tools so toolDigests
				// remain stable across single-turn forced tool_choice switches
				// (avoiding unnecessary ACP session resets), while restricting
				// allowed parsing strictly to the requested tool.
				return named, map[string]bool{t.Name: true}, choice, nil
			}
		}
		if droppedServer[choice.Name] {
			if choice.DisableParallelToolUse {
				effectiveChoice = &toolChoice{Type: "auto", DisableParallelToolUse: true}
			} else {
				effectiveChoice = nil
			}
		} else {
			return nil, nil, nil, fmt.Errorf("tool_choice names unknown tool %q", choice.Name)
		}
	}
	if len(named) == 0 {
		if effectiveChoice != nil && effectiveChoice.Type == "any" {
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
	return named, allowed, effectiveChoice, nil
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

// formatToolInstructions builds the system preamble instructing agy to act as
// a raw Anthropic Messages API backend and emit client tool calls via <tag>.
// Per-turn tool_choice directives belong in toolChoiceRule (always placed in
// session/prompt, never in systemPrompt.append) so switching back to auto on a
// later turn never leaves a stale REQUIRED rule in systemPrompt.append.
func formatToolInstructions(tag string, tools []toolDef) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	raw, _ := json.Marshal(tools)
	return fmt.Sprintf(
		"CRITICAL PROTOCOL INSTRUCTIONS (Anthropic Messages API Bridge):\n"+
			"1. You are acting strictly as an LLM API backend for an external client harness (Claude Code).\n"+
			"2. NEVER call or execute any of your own built-in tools (never invoke run_command, view_file, write_to_file, replace_file_content, multi_replace_file_content, sed_file, grep_search, find_by_name, list_dir, search_web, call_mcp_tool, browser_*, invoke_subagent, etc.).\n"+
			"3. To call one or more of the client's tools listed below, emit one XML block per tool call in this exact raw format (no markdown code fences around the tags):\n"+
			"%s\n"+
			"4. You may emit brief text before tool calls and multiple %s...%s blocks for parallel tool calls. After emitting tool call blocks, STOP immediately; do not guess or fabricate tool results.\n"+
			"\nAvailable client tools (JSON):\n%s",
		toolCallSyntax(tag), openTag, closeTag, raw,
	)
}

// formatAdditionalTools renders newly added client tools (for example deferred
// tools unlocked mid-session by ToolSearch) so an active ACP session can keep
// its conversation state instead of resetting on every monotonic tool addition.
func formatAdditionalTools(tag string, added []toolDef) string {
	raw, _ := json.Marshal(added)
	return fmt.Sprintf(
		"[Newly available client tools (JSON) — invoke using the same %s format:]\n%s",
		toolCallSyntax(tag), raw,
	)
}

// formatToolFooter returns a static reminder placed after the conversation (or
// in systemPrompt.append when seeded) so long system prompts do not push the
// client-tool protocol out of immediate attention. Per-turn tool_choice rules
// are appended separately via toolChoiceRule so they never get baked into a
// seeded session's immutable systemPrompt.append.
func formatToolFooter(tag string, tools []toolDef) string {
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
	return fmt.Sprintf(
		"[Anthropic API Bridge Reminder: Your ONLY usable tools are the client tools declared above (%s%s). "+
			"Built-in Antigravity tools are disabled. "+
			"To call a client tool, emit raw %s and stop.]",
		strings.Join(names, ", "), extra, toolCallSyntax(tag),
	)
}

func decodeToolCall(payload string, allowed map[string]bool) (toolCall, bool) {
	var raw struct {
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return toolCall{}, false
	}
	if raw.Name == "" || !allowed[raw.Name] {
		return toolCall{}, false
	}
	call := toolCall{
		Name:  raw.Name,
		Input: raw.Input,
	}
	if len(bytes.TrimSpace(call.Input)) == 0 && len(bytes.TrimSpace(raw.Arguments)) > 0 {
		call.Input = raw.Arguments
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

// fenceState tracks markdown triple-backtick code-fence parity across emitted
// prose so stripTrailingFenceOpen only strips a fence line that OPENS a fence,
// never one that closes a legitimate markdown code block before a tool call.
type fenceState struct {
	inFence  bool
	lineBuf  [128]byte
	lineLen  int
	notFence bool
}

func (fs *fenceState) line() string {
	return string(fs.lineBuf[:fs.lineLen])
}

func (fs *fenceState) feed(s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\n' {
			if !fs.notFence {
				line := strings.TrimSpace(fs.line())
				if strings.HasPrefix(line, "```") {
					info := strings.TrimSpace(line[3:])
					if !fs.inFence && isFenceInfo(info) {
						fs.inFence = true
					} else if fs.inFence && info == "" {
						fs.inFence = false
					}
				}
			}
			fs.lineLen = 0
			fs.notFence = false
			continue
		}
		if fs.notFence {
			continue
		}
		if fs.lineLen >= len(fs.lineBuf) {
			fs.notFence = true
			fs.lineLen = 0
			continue
		}
		fs.lineBuf[fs.lineLen] = c
		fs.lineLen++
	}
}

// stripTrailingFenceOpen trims an empty ``` or ```json fence line immediately
// preceding an extracted tool call tag, ONLY when that line opens a fence
// (even parity before it). A ``` that closes a preceding code block is kept.
func stripTrailingFenceOpen(s string, base fenceState) string {
	trimmed := strings.TrimRight(s, " \t\r\n")
	idx := strings.LastIndex(trimmed, "\n")
	lastLine := trimmed
	prefix := ""
	if idx >= 0 {
		prefix = trimmed[:idx+1]
		lastLine = trimmed[idx+1:]
	}
	if idx < 0 && (base.notFence || strings.TrimSpace(base.line()) != "") {
		return s
	}
	line := strings.TrimSpace(lastLine)
	if !strings.HasPrefix(line, "```") || !isFenceInfo(strings.TrimSpace(line[3:])) {
		return s
	}
	sim := base
	sim.feed(prefix)
	if sim.inFence {
		return s
	}
	return prefix
}

// stripJSONCodeFence removes outer ``` or ```json markdown fences around a
// structured json_schema response when the unwrapped payload is valid JSON.
func stripJSONCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return s
	}
	info := strings.TrimSpace(trimmed[3:nl])
	if !isFenceInfo(info) {
		return s
	}
	rest := trimmed[nl+1:]
	restTrimmed := strings.TrimRight(rest, " \t\r\n")
	if !strings.HasSuffix(restTrimmed, "```") {
		return s
	}
	beforeClose := restTrimmed[:len(restTrimmed)-3]
	if lastNL := strings.LastIndexByte(beforeClose, '\n'); lastNL >= 0 {
		if strings.TrimSpace(beforeClose[lastNL+1:]) != "" {
			return s
		}
		beforeClose = beforeClose[:lastNL]
	} else if strings.TrimSpace(beforeClose) != "" {
		return s
	}
	inner := strings.TrimSpace(beforeClose)
	if !json.Valid([]byte(inner)) {
		return s
	}
	return inner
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

type parsedEventKind int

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

// responseParser is the single incremental parser shared by both streaming
// (streamTurn) and non-streaming (anthropicMessageWithTools) responses.
// Prose streams live while tool calls buffer inside <tag>...</tag> until the
// closing tag arrives and JSON decodes cleanly, guaranteeing streaming and
// batch produce identical blocks regardless of chunk boundaries.
type responseParser struct {
	openTag            string
	closeTag           string
	activeOpen         string
	activeClose        string
	allowed            map[string]bool
	stops              []string
	needles            []string
	buf                string
	tagBuf             []byte
	tagScan            tagScanner
	preTag             string
	inTag              bool
	afterTool          bool
	stopped            bool
	droppedUnclosedTag bool
	fences             fenceState
}

func newResponseParser(tag string, allowed map[string]bool, stops []string) *responseParser {
	p := &responseParser{
		allowed: allowed,
		stops:   stops,
	}
	if tag != "" && len(allowed) > 0 {
		p.openTag = "<" + tag + ">"
		p.closeTag = "</" + tag + ">"
		p.activeOpen = p.openTag
		p.activeClose = p.closeTag
		p.needles = append(p.needles, p.openTag)
	}
	for _, st := range stops {
		if st != "" {
			p.needles = append(p.needles, st)
		}
	}
	return p
}

const toolCallTagPrefix = "ccmorph_tool_call_"

func isToolTagIDChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// matchOpenTagAt reports the opening tool-call tag at the start of s: either
// the configured tag or any ccmorph_tool_call_<id> tag, because a model may
// reuse a tag id from earlier in the conversation.
func matchOpenTagAt(s, configuredOpen string) (string, bool) {
	if configuredOpen == "" {
		return "", false
	}
	if strings.HasPrefix(s, configuredOpen) {
		return configuredOpen, true
	}
	prefix := "<" + toolCallTagPrefix
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	rest := s[len(prefix):]
	j := 0
	for j < len(rest) && isToolTagIDChar(rest[j]) {
		j++
	}
	if j == 0 || j >= len(rest) || rest[j] != '>' {
		return "", false
	}
	return s[:len(prefix)+j+1], true
}

// isPartialOpenTagPrefix reports whether s is a prefix of an opening tool-call
// tag that could be completed by a later chunk.
func isPartialOpenTagPrefix(s, configuredOpen string) bool {
	if configuredOpen == "" || s == "" || s[0] != '<' {
		return false
	}
	if strings.HasPrefix(configuredOpen, s) {
		return s != configuredOpen
	}
	prefix := "<" + toolCallTagPrefix
	if !strings.HasPrefix(s, prefix) {
		return strings.HasPrefix(prefix, s)
	}
	rest := s[len(prefix):]
	for i := 0; i < len(rest); i++ {
		if !isToolTagIDChar(rest[i]) {
			return false
		}
	}
	return true
}

// partialOpenTagSuffixLen returns the trailing byte count of s that could be
// the start of an opening tool-call tag completed in a later chunk.
func partialOpenTagSuffixLen(s, configuredOpen string) int {
	if configuredOpen == "" {
		return 0
	}
	i := strings.LastIndexByte(s, '<')
	if i < 0 {
		return 0
	}
	if isPartialOpenTagPrefix(s[i:], configuredOpen) {
		return len(s) - i
	}
	return 0
}

// findOpenTag returns the earliest opening tool-call tag in s, matching either
// the configured tag or a stale ccmorph_tool_call_<id> tag.
func findOpenTag(s, configuredOpen string) (int, string) {
	if configuredOpen == "" {
		return -1, ""
	}
	for i := 0; i < len(s); {
		j := strings.IndexByte(s[i:], '<')
		if j < 0 {
			return -1, ""
		}
		i += j
		if open, ok := matchOpenTagAt(s[i:], configuredOpen); ok {
			return i, open
		}
		i++
	}
	return -1, ""
}

func closeTagForOpen(open string) string {
	if len(open) < 2 || open[0] != '<' || open[len(open)-1] != '>' {
		return ""
	}
	return "</" + open[1:len(open)-1] + ">"
}

// matchCloseTagAt reports a complete closing tool-call tag at the start of s.
func matchCloseTagAt(s string) (string, bool) {
	prefix := "</" + toolCallTagPrefix
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	rest := s[len(prefix):]
	j := 0
	for j < len(rest) && isToolTagIDChar(rest[j]) {
		j++
	}
	if j == 0 || j >= len(rest) || rest[j] != '>' {
		return "", false
	}
	return s[:len(prefix)+j+1], true
}

// findCloseTag returns the earliest closing tool-call tag in s: the active
// close tag, or any ccmorph_tool_call_<id> closing tag (a mismatched id is
// still framing for a complete payload).
func findCloseTag(s, activeClose string) (int, string) {
	if activeClose == "" {
		return -1, ""
	}
	for off := 0; off < len(s); {
		j := strings.Index(s[off:], "</")
		if j < 0 {
			return -1, ""
		}
		pos := off + j
		if strings.HasPrefix(s[pos:], activeClose) {
			return pos, activeClose
		}
		if tag, ok := matchCloseTagAt(s[pos:]); ok {
			return pos, tag
		}
		off = pos + 2
	}
	return -1, ""
}

func isPartialCloseTagPrefix(s string) bool {
	prefix := "</" + toolCallTagPrefix
	if strings.HasPrefix(prefix, s) {
		return true
	}
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	rest := s[len(prefix):]
	for i := 0; i < len(rest); i++ {
		if !isToolTagIDChar(rest[i]) {
			return false
		}
	}
	return true
}

// consumeTrailingCloseTag drops tool-call closing-tag framing that follows a
// complete unclosed payload, including a stale closing tag or a turn cut off
// mid-closing-tag.
func consumeTrailingCloseTag(s string) string {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(trimmed, "</") {
		return s
	}
	if tag, ok := matchCloseTagAt(trimmed); ok {
		return trimmed[len(tag):]
	}
	if isPartialCloseTagPrefix(trimmed) {
		return ""
	}
	return s
}

// decodeToolCallPrefix decodes a complete tool-call JSON object at the start of
// buf and returns any trailing non-framing bytes. Used when a turn ends inside
// an unclosed tag: a complete valid call followed by trailing prose, another
// tag, or a closing-tag fragment is still that call, while malformed JSON (for
// example an extra trailing '}') stays prose.
func decodeToolCallPrefix(buf string, allowed map[string]bool) (toolCall, string, bool) {
	i := 0
	for i < len(buf) && isJSONSpace(buf[i]) {
		i++
	}
	if i == len(buf) || buf[i] != '{' {
		return toolCall{}, "", false
	}
	depth := 0
	inStr := false
	escaped := false
	end := -1
	for j := i; j < len(buf) && end < 0; j++ {
		c := buf[j]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inStr = false
			case '\n':
				return toolCall{}, "", false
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
				end = j + 1
			} else if depth < 0 {
				return toolCall{}, "", false
			}
		}
	}
	if end < 0 {
		return toolCall{}, "", false
	}
	call, ok := decodeToolCall(strings.TrimSpace(buf[i:end]), allowed)
	if !ok {
		return toolCall{}, "", false
	}
	rest := buf[end:]
	if rest != "" && !isJSONSpace(rest[0]) && !strings.HasPrefix(rest, "</") {
		return toolCall{}, "", false
	}
	return call, consumeTrailingCloseTag(rest), true
}

func (p *responseParser) emitText(s string, emit func(parsedEvent)) {
	if s == "" {
		return
	}
	p.fences.feed(s)
	emit(parsedEvent{kind: parsedEventText, text: s})
}

func (p *responseParser) matchStop(s string, emit func(parsedEvent)) bool {
	if len(p.stops) == 0 {
		return false
	}
	trimmed, matched := applyStopSequences(s, p.stops)
	if matched == "" {
		return false
	}
	if trimmed != "" {
		p.emitText(trimmed, emit)
	}
	emit(parsedEvent{kind: parsedEventStop, stop: matched})
	p.stopped = true
	p.afterTool = false
	p.buf = ""
	return true
}

func (p *responseParser) emitLiteralWithStops(s string, emit func(parsedEvent)) {
	if s == "" || p.stopped {
		return
	}
	if p.matchStop(s, emit) {
		return
	}
	p.emitText(s, emit)
}

type tagScanStatus int

const (
	tagScanNeedMore tagScanStatus = iota
	tagScanClose
	tagScanNestedOpen
)

const (
	tagPhaseLeadingSpace uint8 = iota
	tagPhaseJSON
	tagPhaseAfterJSON
	tagPhaseFallback
)

// tagScanner incrementally locates a closing tool-call tag (active or stale id)
// or a nested opening tool-call tag inside a growing []byte payload while
// respecting JSON string literals. Carrying cursor/nesting state across feed
// deltas keeps large streamed tool calls (e.g. Write arguments) O(N) instead of
// re-walking the full buffer on every chunk.
type tagScanner struct {
	phase    uint8
	pos      int
	depth    int
	inStr    bool
	escaped  bool
	scanFrom int
}

func (s *tagScanner) scan(buf []byte, activeClose, configuredOpen string) (idx int, status tagScanStatus, tag string) {
	if s.phase == tagPhaseLeadingSpace {
		for s.pos < len(buf) && isJSONSpace(buf[s.pos]) {
			s.pos++
		}
		if s.pos == len(buf) {
			return -1, tagScanNeedMore, ""
		}
		if buf[s.pos] == '{' {
			s.phase = tagPhaseJSON
		} else {
			s.phase = tagPhaseFallback
			s.scanFrom = 0
		}
	}

	if s.phase == tagPhaseJSON {
		for s.pos < len(buf) {
			c := buf[s.pos]
			if s.inStr {
				if s.escaped {
					s.escaped = false
					s.pos++
					continue
				}
				switch c {
				case '\\':
					s.escaped = true
				case '"':
					s.inStr = false
				case '\n':
					// Raw newline inside a JSON string is invalid RFC 8259 JSON;
					// scan only the tail from here so quoted tag text inside the
					// broken string is never mistaken for a nested call.
					s.phase = tagPhaseFallback
					s.scanFrom = s.pos
					goto fallback
				}
				s.pos++
				continue
			}
			switch c {
			case '"':
				s.inStr = true
				s.pos++
			case '{':
				s.depth++
				s.pos++
			case '}':
				s.depth--
				s.pos++
				if s.depth == 0 {
					s.phase = tagPhaseAfterJSON
					goto afterJSON
				}
			case '<':
				// Outside a JSON string, '<' cannot appear in valid JSON: check
				// immediately for a closing or nested opening tool-call tag (or a
				// partial prefix at a chunk boundary).
				tail := string(buf[s.pos:])
				if closeTag, ok := matchCloseTagAt(tail); ok {
					return s.pos, tagScanClose, closeTag
				}
				if activeClose != "" && strings.HasPrefix(tail, activeClose) {
					return s.pos, tagScanClose, activeClose
				}
				if open, ok := matchOpenTagAt(tail, configuredOpen); ok {
					return s.pos, tagScanNestedOpen, open
				}
				if isPartialOpenTagPrefix(tail, configuredOpen) ||
					(activeClose != "" && strings.HasPrefix(activeClose, tail)) ||
					isPartialCloseTagPrefix(tail) {
					return -1, tagScanNeedMore, ""
				}
				s.pos++
			default:
				s.pos++
			}
		}
		return -1, tagScanNeedMore, ""
	}

afterJSON:
	if s.phase == tagPhaseAfterJSON {
		// End of top-level JSON object: skip trailing whitespace and expect a
		// closing tag (any id, since a stale closer still frames the payload).
		for s.pos < len(buf) && isJSONSpace(buf[s.pos]) {
			s.pos++
		}
		if s.pos == len(buf) {
			return -1, tagScanNeedMore, ""
		}
		tail := string(buf[s.pos:])
		if closeTag, ok := matchCloseTagAt(tail); ok {
			return s.pos, tagScanClose, closeTag
		}
		if activeClose != "" && strings.HasPrefix(tail, activeClose) {
			return s.pos, tagScanClose, activeClose
		}
		if (activeClose != "" && strings.HasPrefix(activeClose, tail)) || isPartialCloseTagPrefix(tail) {
			return -1, tagScanNeedMore, ""
		}
		if open, ok := matchOpenTagAt(tail, configuredOpen); ok {
			return s.pos, tagScanNestedOpen, open
		}
		if isPartialOpenTagPrefix(tail, configuredOpen) {
			return -1, tagScanNeedMore, ""
		}
		// Unexpected bytes after closing '}': scan only the tail so quoted tag
		// text inside the JSON string is never matched.
		s.phase = tagPhaseFallback
		s.scanFrom = s.pos
	}

fallback:
	tail := string(buf[s.scanFrom:])
	closeIdx, closeTag := findCloseTag(tail, activeClose)
	if closeIdx >= 0 {
		closeIdx += s.scanFrom
	}
	openIdx, open := findOpenTag(tail, configuredOpen)
	if openIdx >= 0 {
		openIdx += s.scanFrom
	}
	if openIdx >= 0 && (closeIdx < 0 || openIdx < closeIdx) {
		return openIdx, tagScanNestedOpen, open
	}
	if closeIdx >= 0 {
		return closeIdx, tagScanClose, closeTag
	}
	// Advance past bytes that cannot start a partial tag: only the last '<'
	// (if any) can still complete into an opening or closing tag on later chunks.
	if lastLT := bytes.LastIndexByte(buf[s.scanFrom:], '<'); lastLT >= 0 {
		s.scanFrom += lastLT
	} else {
		s.scanFrom = len(buf)
	}
	return -1, tagScanNeedMore, ""
}

func (p *responseParser) feed(chunk string, emit func(parsedEvent)) {
	if chunk == "" || p.stopped {
		return
	}
	if p.inTag {
		p.tagBuf = append(p.tagBuf, chunk...)
	} else {
		p.buf += chunk
	}
	if len(p.needles) == 0 {
		out := p.buf
		p.buf = ""
		p.emitText(out, emit)
		return
	}
	for !p.stopped {
		if p.inTag {
			idx, status, matchedTag := p.tagScan.scan(p.tagBuf, p.activeClose, p.openTag)
			switch status {
			case tagScanNeedMore:
				return
			case tagScanNestedOpen:
				nestedOpen := matchedTag
				prefix := string(p.tagBuf[:idx])
				// A complete valid tool call before another opening tag is still
				// that call even when the first tag never closed; malformed
				// payloads stay literal as before.
				if call, rest, ok := decodeToolCallPrefix(prefix, p.allowed); ok {
					stripped := stripTrailingFenceOpen(p.preTag, p.fences)
					p.preTag = ""
					if stripped != "" {
						p.emitLiteralWithStops(stripped, emit)
					}
					if p.stopped {
						return
					}
					emit(parsedEvent{kind: parsedEventTool, call: call})
					if rest != "" {
						p.emitLiteralWithStops(rest, emit)
					}
					if p.stopped {
						return
					}
					p.activeOpen = nestedOpen
					p.activeClose = closeTagForOpen(nestedOpen)
					n := copy(p.tagBuf, p.tagBuf[idx+len(nestedOpen):])
					p.tagBuf = p.tagBuf[:n]
					p.tagScan = tagScanner{}
					p.afterTool = false
					continue
				}
				literal := p.preTag + p.activeOpen + prefix
				p.preTag = ""
				p.activeOpen = nestedOpen
				p.activeClose = closeTagForOpen(nestedOpen)
				n := copy(p.tagBuf, p.tagBuf[idx+len(nestedOpen):])
				p.tagBuf = p.tagBuf[:n]
				p.tagScan = tagScanner{}
				p.emitLiteralWithStops(literal, emit)
				continue
			case tagScanClose:
				closeTag := matchedTag
				if closeTag == "" {
					closeTag = p.activeClose
				}
				end := idx
				payload := strings.TrimSpace(string(p.tagBuf[:end]))
				after := string(p.tagBuf[end+len(closeTag):])
				var rawTag string
				call, ok := decodeToolCall(payload, p.allowed)
				if !ok {
					rawTag = string(p.tagBuf[:end+len(closeTag)])
				}
				p.tagBuf = p.tagBuf[:0]
				p.tagScan = tagScanner{}
				p.inTag = false
				if ok {
					stripped := stripTrailingFenceOpen(p.preTag, p.fences)
					removedFence := len(stripped) < len(p.preTag)
					if stripped != "" {
						p.emitLiteralWithStops(stripped, emit)
					}
					p.preTag = ""
					if !p.stopped {
						emit(parsedEvent{kind: parsedEventTool, call: call})
						p.afterTool = removedFence
						p.buf = after
					}
					continue
				}
				literal := p.preTag + p.activeOpen + rawTag
				p.preTag = ""
				p.buf = after
				p.emitLiteralWithStops(literal, emit)
				continue
			}
		}

		if p.afterTool {
			// Run consumeLeadingFenceClose first so stop sequences appearing
			// AFTER a closing ``` line do not bypass fence stripping (preserving
			// batch/streaming parity), while still checking stop sequences inside
			// the fence-close prefix itself so "\n" or "```" are never swallowed.
			rest, status := consumeLeadingFenceClose(p.buf)
			switch status {
			case fenceNeedMore:
				p.matchStop(p.buf, emit)
				return
			case fenceMatched:
				if p.matchStop(p.buf[:len(p.buf)-len(rest)], emit) {
					return
				}
				p.afterTool = false
				p.buf = rest
			case fenceNoMatch:
				p.afterTool = false
			}
		}

		tagIdx, openTag := -1, ""
		if p.openTag != "" {
			tagIdx, openTag = findOpenTag(p.buf, p.openTag)
		}
		trimmed, matched := applyStopSequences(p.buf, p.stops)
		if matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
			if trimmed != "" {
				p.emitText(trimmed, emit)
			}
			emit(parsedEvent{kind: parsedEventStop, stop: matched})
			p.stopped = true
			p.buf = ""
			return
		}
		if tagIdx >= 0 {
			p.preTag = p.buf[:tagIdx]
			p.activeOpen = openTag
			p.activeClose = closeTagForOpen(openTag)
			p.tagBuf = append(p.tagBuf[:0], p.buf[tagIdx+len(openTag):]...)
			p.buf = ""
			p.tagScan = tagScanner{}
			p.inTag = true
			continue
		}

		hold := partialSuffixLen(p.buf, p.needles)
		if p.openTag != "" {
			if h := partialOpenTagSuffixLen(p.buf, p.openTag); h > hold {
				hold = h
			}
			hold += fenceOpenHoldback(p.buf[:len(p.buf)-hold])
		}
		if flushLen := len(p.buf) - hold; flushLen > 0 {
			p.emitText(p.buf[:flushLen], emit)
			p.buf = p.buf[flushLen:]
		}
		return
	}
}

func (p *responseParser) finish(emit func(parsedEvent), dropUnclosedTag bool) {
	if p.stopped {
		return
	}
	for p.inTag && !p.stopped {
		rawTag := string(p.tagBuf)
		p.tagBuf = p.tagBuf[:0]
		p.tagScan = tagScanner{}
		p.inTag = false
		if dropUnclosedTag {
			// Truncated by max_tokens mid-tool-call: emit prose before <tag>
			// and drop the incomplete XML fragment instead of leaking it.
			p.droppedUnclosedTag = true
			p.buf = p.preTag
			p.preTag = ""
			break
		}
		if call, rest, ok := decodeToolCallPrefix(rawTag, p.allowed); ok {
			// The model sometimes drops the closing tag at the end of a turn
			// (agy gemini-4-neon-medium): a complete, valid tool-call payload
			// with no close tag is still that call, not prose.
			stripped := stripTrailingFenceOpen(p.preTag, p.fences)
			p.preTag = ""
			p.buf = ""
			if stripped != "" {
				p.emitLiteralWithStops(stripped, emit)
			}
			if p.stopped {
				return
			}
			emit(parsedEvent{kind: parsedEventTool, call: call})
			p.afterTool = true
			if rest != "" {
				p.feed(rest, emit)
			}
			continue
		}
		p.buf = p.preTag + p.activeOpen + rawTag
		p.preTag = ""
		break
	}
	if p.stopped {
		return
	}
	if p.afterTool {
		p.afterTool = false
		if rest := stripLeadingFenceClose(p.buf); len(rest) < len(p.buf) {
			consumed := p.buf[:len(p.buf)-len(rest)]
			if _, matched := applyStopSequences(consumed, p.stops); matched == "" {
				p.buf = rest
			}
		}
	}
	if p.buf != "" {
		rem := p.buf
		p.buf = ""
		p.emitLiteralWithStops(rem, emit)
	}
}

type fenceMatchStatus int

const (
	fenceNoMatch fenceMatchStatus = iota
	fenceMatched
	fenceNeedMore
)

// consumeLeadingFenceClose mirrors stripLeadingFenceClose incrementally so
// chunk boundaries right after </tag> strip closing ``` lines identically.
func consumeLeadingFenceClose(s string) (string, fenceMatchStatus) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	if i == len(s) {
		return s, fenceNeedMore
	}
	rem := s[i:]
	if len(rem) < 3 {
		if strings.HasPrefix("```", rem) {
			return s, fenceNeedMore
		}
		return s, fenceNoMatch
	}
	if !strings.HasPrefix(rem, "```") {
		return s, fenceNoMatch
	}
	j := 3
	for j < len(rem) && (rem[j] == ' ' || rem[j] == '\t' || rem[j] == '\r') {
		j++
	}
	if j == len(rem) {
		return s, fenceNeedMore
	}
	if rem[j] == '\n' {
		return rem[j+1:], fenceMatched
	}
	return s, fenceNoMatch
}

// fenceOpenHoldback returns the trailing byte count of s that could still be
// stripped by stripTrailingFenceOpen if <openTag> arrives in the next chunk.
func fenceOpenHoldback(s string) int {
	if s == "" {
		return 0
	}
	trimmedRight := strings.TrimRight(s, " \t\r\n")
	// Check whether the final non-blank line is a fence open line (or prefix).
	lineStart := 0
	if idx := strings.LastIndexByte(trimmedRight, '\n'); idx >= 0 {
		lineStart = idx + 1
	}
	if lineStart < len(s) && isPotentialFenceOpen(s[lineStart:]) {
		return len(s) - lineStart
	}
	// If there is a trailing incomplete line containing only horizontal spaces
	// (e.g. "Hello\n  "), hold those spaces in case "```" arrives next.
	if nl := strings.LastIndexByte(s, '\n'); nl >= 0 {
		tail := s[nl+1:]
		if tail != "" && strings.Trim(tail, " \t") == "" {
			return len(tail)
		}
	} else if strings.Trim(s, " \t") == "" {
		return len(s)
	}
	return 0
}

func isPotentialFenceOpen(s string) bool {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i == len(s) {
		return false
	}
	ticks := 0
	for i < len(s) && s[i] == '`' && ticks < 3 {
		ticks++
		i++
	}
	if ticks == 0 {
		return false
	}
	if ticks < 3 {
		return i == len(s)
	}
	// Matched ```: allow optional horizontal spaces, fence info chars, and trailing WS/newlines.
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	infoStart := i
	for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
		i++
	}
	if !isFenceInfo(s[infoStart:i]) {
		return false
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i == len(s)
}
