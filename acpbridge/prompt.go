package acpbridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/akleizor/ccmorph/util/modelid"
)

type mediaAttachment struct {
	kind      string // "image" or "resource"
	mediaType string
	payload   string // base64
}

type thinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *outputFormat `json:"format,omitempty"`
}

type messagesRequest struct {
	Model         string          `json:"model"`
	System        any             `json:"system"`
	Messages      []message       `json:"messages"`
	Tools         []toolDef       `json:"tools,omitempty"`
	ToolChoice    *toolChoice     `json:"tool_choice,omitempty"`
	Thinking      *thinkingConfig `json:"thinking,omitempty"`
	OutputConfig  *outputConfig   `json:"output_config,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	MaxTokens     int             `json:"max_tokens"`
	Stream        bool            `json:"stream"`
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type preparedTurn struct {
	turnIn          acpTurnInput
	allowed         map[string]bool
	disableParallel bool
	hasJSONSchema   bool
}

func resolveEffort(req messagesRequest, fixedEffortModel bool, isEffort func(string) bool) string {
	if fixedEffortModel {
		return ""
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return "none"
	}
	if req.OutputConfig != nil {
		if e := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort)); isEffort(e) {
			return e
		}
	}
	if req.Thinking != nil && req.Thinking.BudgetTokens > 0 {
		switch b := req.Thinking.BudgetTokens; {
		case b <= 4096:
			return "low"
		case b <= 16384:
			return "medium"
		case b <= 32768:
			return "high"
		default:
			return "xhigh"
		}
	}
	return ""
}

func resolveJSONSchema(req messagesRequest) string {
	if req.OutputConfig == nil || req.OutputConfig.Format == nil ||
		req.OutputConfig.Format.Type != "json_schema" || len(req.OutputConfig.Format.Schema) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if json.Compact(&compact, req.OutputConfig.Format.Schema) != nil {
		return ""
	}
	return compact.String()
}

func jsonSchemaInstruction(schema string, withTools bool) string {
	const core = "return ONLY raw JSON matching this schema (no markdown fences): "
	if withTools {
		return "When producing your final non-tool-call answer, " + core + schema
	}
	return "Return ONLY raw JSON matching this schema (no markdown fences): " + schema
}

func appendPromptBlock(base, extra string) string {
	if base == "" {
		return extra
	}
	if extra == "" {
		return base
	}
	return base + "\n\n" + extra
}

func (s *Server) buildMessagesPrompt(req messagesRequest) (preparedTurn, error) {
	tools, allowed, effectiveChoice, err := resolveActiveTools(req.Tools, req.ToolChoice)
	if err != nil {
		return preparedTurn{}, err
	}
	model := modelid.TrimWindowMarker(req.Model)
	effort := resolveEffort(req, s.isFixedEffortModel(model), s.Backend.isEffort)
	schema := resolveJSONSchema(req)
	baseSys := extractSystemText(req.System, s.AppendClientSystem, s.Backend.sanitizeSystemText)
	var media []mediaAttachment
	bare, msgHashes, singleUser := flattenMessageSlice(req.Messages, &media, nil, true, true)

	in := acpTurnInput{
		model:          model,
		effort:         effort,
		workDir:        s.WorkDir,
		barePrompt:     bare,
		messagesPrompt: bare,
		fullMedia:      media,
		messages:       req.Messages,
		msgHashes:      msgHashes,
	}
	tHash := toolsDigest(tools)
	if len(tools) > 0 {
		if schema != "" {
			baseSys = appendPromptBlock(baseSys, jsonSchemaInstruction(schema, true))
		}
		in.fp = sessionFingerprint(model, "", baseSys, tHash)
		if tag := s.runner.preferredToolTag(in.fp, msgHashes); tag != "" {
			in.toolTag = tag
		} else {
			in.toolTag = newToolTag()
		}
		in.sys = appendPromptBlock(formatToolInstructions(in.toolTag, tools), baseSys)
		in.toolFooter = formatToolFooter(in.toolTag, tools, s.Backend.displayName())
		in.toolChoiceNote = toolChoiceRule(effectiveChoice)
	} else {
		in.jsonSchema = schema
		if len(req.Tools) > 0 && effectiveChoice != nil && effectiveChoice.Type == "none" {
			baseSys = appendPromptBlock("Do not invoke any tools; answer in plain text only.", baseSys)
		}
		in.sys = baseSys
		in.fp = sessionFingerprint(model, schema, baseSys, tHash)
	}
	in.fullPrompt = appendTurnSuffix(formatFullPrompt(in.sys, bare, singleUser), in.toolFooter, in.toolChoiceNote, "")
	in.messagesPrompt = appendTurnSuffix(in.messagesPrompt, in.toolFooter, in.toolChoiceNote, "")
	return preparedTurn{
		turnIn:          in,
		allowed:         allowed,
		disableParallel: effectiveChoice != nil && effectiveChoice.DisableParallelToolUse,
		hasJSONSchema:   schema != "",
	}, nil
}

func formatFullPrompt(system, bare string, singleUser bool) string {
	if system == "" {
		return bare
	}
	if bare == "" {
		return "System instructions:\n" + system
	}
	if singleUser {
		return "System instructions:\n" + system + "\n\nuser: " + bare
	}
	return "System instructions:\n" + system + "\n\n" + bare
}

func roleOf(m message) string {
	if m.Role == "" {
		return "user"
	}
	return m.Role
}

func digestMessageParts(role, text string, media []mediaAttachment) [32]byte {
	h := sha256.New()
	h.Write([]byte(role))
	h.Write([]byte{0})
	h.Write([]byte(text))
	for _, a := range media {
		for _, s := range []string{a.kind, a.mediaType, a.payload} {
			h.Write([]byte{0})
			h.Write([]byte(s))
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func messageDigest(m message) [32]byte {
	var media []mediaAttachment
	return digestMessageParts(roleOf(m), strings.TrimSpace(flattenContent(m.Content, &media, nil)), media)
}

func flattenMessageSlice(msgs []message, media *[]mediaAttachment, toolNames map[string]string, allowSingleUserBare, markTrailingPrefill bool) (string, [][32]byte, bool) {
	var (
		b       strings.Builder
		digests [][32]byte
	)
	if toolNames == nil && allowSingleUserBare {
		digests = make([][32]byte, len(msgs))
	}
	singleUser := allowSingleUserBare && len(msgs) == 1 && roleOf(msgs[0]) == "user"
	for i, m := range msgs {
		role := roleOf(m)
		mediaStart := 0
		if media != nil {
			mediaStart = len(*media)
		}
		text := strings.TrimSpace(flattenContent(m.Content, media, toolNames))
		if digests != nil {
			var attached []mediaAttachment
			if media != nil {
				attached = (*media)[mediaStart:]
			}
			digests[i] = digestMessageParts(role, text, attached)
		}
		if text == "" {
			continue
		}
		switch {
		case singleUser:
			b.WriteString(text)
		case markTrailingPrefill && i == len(msgs)-1 && role == "assistant":
			b.WriteString("<assistant_prefill>\n" + text + "\n</assistant_prefill>\n\nContinue directly from the assistant prefill above.\n\n")
		default:
			b.WriteString(role + ": " + text + "\n\n")
		}
	}
	return strings.TrimSpace(b.String()), digests, singleUser
}

// extractSystemText flattens req.System, strips per-turn billing headers, and
// omits Claude Code's built-in identity/harness blocks by default so the CLI's
// native system prompt governs the session (unless AppendClientSystem is set).
func extractSystemText(v any, appendClientSystem bool, sanitize func(string) string) string {
	blocks, isSlice := v.([]any)
	if !isSlice {
		return stripBillingHeaderLines(flattenContent(v, nil, nil))
	}
	rawTexts := make([]string, 0, len(blocks))
	hasBilling := false
	for _, blk := range blocks {
		t := flattenContent([]any{blk}, nil, nil)
		if strings.Contains(t, "x-anthropic-billing-header:") {
			hasBilling = true
		}
		rawTexts = append(rawTexts, t)
	}
	kept := make([]string, 0, len(rawTexts))
	for _, t := range rawTexts {
		cleaned := stripBillingHeaderLines(t)
		if cleaned == "" {
			continue
		}
		if !appendClientSystem && hasBilling && (isClaudeCodeIdentityBlock(cleaned) || isClaudeCodeHarnessBlock(cleaned)) {
			continue
		}
		if appendClientSystem && hasBilling && sanitize != nil {
			cleaned = sanitize(cleaned)
		}
		kept = append(kept, cleaned)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func stripBillingHeaderLines(raw string) string {
	if !strings.Contains(raw, "x-anthropic-billing-header:") {
		return strings.TrimSpace(raw)
	}
	var kept []string
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "x-anthropic-billing-header:") {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func isClaudeCodeIdentityBlock(s string) bool {
	return len(s) < 300 && !strings.ContainsRune(s, '\n') &&
		(strings.HasPrefix(s, "You are Claude Code") || strings.HasPrefix(s, "You are a Claude agent"))
}

func isClaudeCodeHarnessBlock(s string) bool {
	if strings.Contains(s, "\n# Harness\n") {
		return true
	}
	if !strings.HasPrefix(s, "You are an interactive agent") || len(s) <= 500 {
		return false
	}
	for _, m := range []string{"# Environment", "# Context management", "# Memory", "Output Style", "# Using your tools", "# Doing tasks"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func toolNamesByUseID(msgs []message) map[string]string {
	var m map[string]string
	for _, msg := range msgs {
		blocks, ok := msg.Content.([]any)
		if !ok {
			continue
		}
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := block["type"].(string)
			if typ != "tool_use" && !strings.HasSuffix(typ, "_tool_use") {
				continue
			}
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			if id != "" && name != "" {
				if m == nil {
					m = make(map[string]string)
				}
				m[id] = name
			}
		}
	}
	return m
}

func flattenContent(v any, media *[]mediaAttachment, toolNames map[string]string) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []any:
		var parts []string
		for _, raw := range x {
			block, ok := raw.(map[string]any)
			if !ok {
				parts = append(parts, "[unknown content block omitted]")
				continue
			}
			parts = appendBlockContent(parts, block, media, toolNames)
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSON(v)
	}
}

func appendBlockContent(parts []string, block map[string]any, media *[]mediaAttachment, toolNames map[string]string) []string {
	typ, _ := block["type"].(string)
	switch typ {
	case "text":
		if t, ok := block["text"].(string); ok {
			parts = append(parts, t)
		}
	case "tool_use":
		name, _ := block["name"].(string)
		if id, _ := block["id"].(string); id != "" {
			parts = append(parts, "[tool call "+name+" id="+id+" "+compactJSON(block["input"])+"]")
		} else {
			parts = append(parts, "[tool call "+name+" "+compactJSON(block["input"])+"]")
		}
	case "tool_result":
		parts = append(parts, flattenToolResult(block, media, toolNames))
	case "image":
		if note, ok := attachBase64Media(block, "image", "image/png", "image", media); ok {
			parts = append(parts, note)
		} else if u := nestedString(block, "source", "url"); u != "" {
			parts = append(parts, "[image url: "+u+"]")
		} else {
			parts = append(parts, "[image omitted: base64 source required]")
		}
	case "document":
		parts = append(parts, flattenDocument(block, media, toolNames))
	case "compaction":
		if body := strings.TrimSpace(flattenContent(block["content"], media, toolNames)); body != "" {
			parts = append(parts, "[compaction summary]\n"+body)
		}
	case "thinking", "redacted_thinking":
	default:
		parts = appendOtherContent(parts, block, typ, media, toolNames)
	}
	return parts
}

func flattenToolResult(block map[string]any, media *[]mediaAttachment, toolNames map[string]string) string {
	id, _ := block["tool_use_id"].(string)
	isErr, _ := block["is_error"].(bool)
	var hdr strings.Builder
	hdr.WriteString("[tool result")
	if id != "" && toolNames[id] != "" {
		hdr.WriteString(" " + toolNames[id])
	}
	if id != "" {
		hdr.WriteString(" tool_use_id=" + id)
	}
	if isErr {
		hdr.WriteString(" is_error=true")
	}
	hdr.WriteString("] ")
	return hdr.String() + flattenContent(block["content"], media, toolNames)
}

func flattenDocument(block map[string]any, media *[]mediaAttachment, toolNames map[string]string) string {
	var body string
	switch nestedString(block, "source", "type") {
	case "text":
		body = nestedString(block, "source", "data")
	case "content":
		if src, ok := block["source"].(map[string]any); ok {
			body = flattenContent(src["content"], media, toolNames)
		}
	case "url":
		if u := nestedString(block, "source", "url"); u != "" {
			body = "[document url: " + u + "]"
		}
	default:
		if note, ok := attachBase64Media(block, "resource", "application/pdf", "document", media); ok {
			body = note
		} else {
			body = "[document omitted: text or base64 source required]"
		}
	}
	if title, _ := block["title"].(string); title != "" {
		body = "[document title=" + title + "]\n" + body
	}
	return body
}

func appendOtherContent(parts []string, block map[string]any, typ string, media *[]mediaAttachment, toolNames map[string]string) []string {
	if t, ok := block["text"].(string); ok && t != "" {
		parts = append(parts, "["+typ+"] "+t)
	} else if c, ok := block["content"]; ok && c != nil {
		if body := strings.TrimSpace(flattenContent(c, media, toolNames)); body != "" {
			parts = append(parts, "["+typ+"] "+body)
		}
	} else if typ != "" {
		s := compactJSON(block)
		if len(s) > 4096 {
			s = s[:4096] + "..."
		}
		parts = append(parts, "["+typ+" "+s+"]")
	}
	return parts
}

func attachBase64Media(block map[string]any, kind, defaultMT, label string, media *[]mediaAttachment) (string, bool) {
	if media == nil || nestedString(block, "source", "type") != "base64" {
		return "", false
	}
	raw := nestedString(block, "source", "data")
	if raw == "" {
		return "", false
	}
	mt := nestedString(block, "source", "media_type")
	if mt == "" {
		mt = defaultMT
	}
	*media = append(*media, mediaAttachment{kind: kind, mediaType: mt, payload: raw})
	return fmt.Sprintf("[attached %s #%d (%s)]", label, len(*media), mt), true
}

func nestedString(m map[string]any, outer, inner string) string {
	sub, ok := m[outer].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := sub[inner].(string)
	return s
}

func compactJSON(v any) string {
	if v == nil {
		return ""
	}
	if raw, ok := v.(json.RawMessage); ok {
		var canonical any
		if json.Unmarshal(raw, &canonical) == nil {
			v = canonical
		}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(out)
}

// estimateTokens estimates input tokens with higher weight for non-ASCII
// (CJK/emoji) runes and JSON punctuation than plain ASCII prose.
func estimateTokens(text string, media []mediaAttachment) int {
	quarter := 0
	for _, r := range text {
		switch {
		case r >= 0x80:
			quarter += 6 // ~1.5 tokens per CJK/non-ASCII rune
		case r == '{' || r == '}' || r == '[' || r == ']' || r == ':' || r == ',' || r == '"' || r == '\\':
			quarter += 2 // ~0.5 tokens per JSON delimiter
		default:
			quarter++ // ~0.25 tokens per plain ASCII char
		}
	}
	est := max(1, (quarter+3)/4)
	for _, m := range media {
		if m.kind == "image" {
			est += 1600
		} else {
			est += max(256, len(m.payload)/16)
		}
	}
	return est
}
