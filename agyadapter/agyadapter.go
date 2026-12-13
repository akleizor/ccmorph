// Package agyadapter serves the Anthropic Messages API from the Antigravity
// `agy` CLI, so a ccmorph profile can route Claude Code, the router and Remote
// Control at agy with full tool calling, effort, token counting, streaming,
// error mapping, and model-catalogue caching.
//
// One HTTP request is one agy turn: text turns ride stdin as one stream-json
// record rather than argv, and multimodal turns (base64 images or binary
// documents, including those inside tool_result blocks) ride `agy acp --stdio`
// as native ACP content blocks. agy's answer becomes an Anthropic message
// (including tool_use blocks when the caller supplied tools). A streaming
// client reads agy's own deltas as they are written; its terminal result closes
// the stream with the turn's usage.
package agyadapter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
)

// Model is one row of `agy models` in the listing's own shape: the id a
// request names, its display name, and the endpoint this adapter serves.
type Model struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints"`
}

// Result is the terminal result event of one agy turn.
type Result struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Thought        string `json:"thought,omitempty"`
	Response       string `json:"response"`
	Error          string `json:"error,omitempty"`
	Usage          struct {
		InputTokens         int `json:"input_tokens"`
		OutputTokens        int `json:"output_tokens"`
		CacheReadTokens     int `json:"cache_read_tokens"`
		CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
		ThinkingTokens      int `json:"thinking_tokens"`
	} `json:"usage"`
}

// Server answers Anthropic requests from agy turns. Agy is the CLI to run,
// Key (when set) must match the caller's x-api-key or bearer token, WorkDir
// (when set) isolates agy's working directory from the bridge daemon,
// MinWarmWorkers keeps spare prewarmed ACP workers ready for concurrent turns,
// and SessionStorePath persists opaque session metadata across restarts.
type Server struct {
	Agy              string
	Key              string
	WorkDir          string
	ModelsTTL        time.Duration
	MinWarmWorkers   int
	SessionStorePath string
	PathLog          io.Writer

	mu             sync.Mutex
	cachedModels   []Model
	modelsAt       time.Time
	modelsInflight chan struct{}

	pool acpPool

	tagOnce sync.Once
	tag     string
}

// Prewarm boots one ACP worker through initialize and its first session/new so
// the first user turn avoids agy's multi-second language-server cold start.
func (s *Server) Prewarm(ctx context.Context) {
	s.pool.prewarm(ctx, s.Agy, s.WorkDir)
}

// Close releases any idle warm ACP worker processes owned by this Server.
func (s *Server) Close() {
	s.pool.closeAll()
}

func (s *Server) toolTag() string {
	s.tagOnce.Do(func() { s.tag = newToolTag() })
	return s.tag
}

// turnTimeout bounds one turn: an agentic turn may take several minutes, and
// no caller waits forever.
const (
	turnTimeout      = 15 * time.Minute
	defaultModelsTTL = 5 * time.Minute
	maxRequestBytes  = 32 << 20 // 32 MiB: covers long Claude Code sessions with 100+ tool schemas
)

// Handler routes the Anthropic endpoints Claude Code and ccmorph's readers use.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/models", s.models)
	mux.HandleFunc("/v1/messages", s.messages)
	mux.HandleFunc("/v1/messages/count_tokens", s.countTokens)
	return mux
}

// authorized is whether the caller may use this endpoint: an empty Key keeps
// the endpoint open (a loopback test server), a set Key is required on every
// request as either header Anthropic clients send.
func (s *Server) authorized(r *http.Request) bool {
	if s.Key == "" {
		return true
	}
	if r.Header.Get("x-api-key") == s.Key {
		return true
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && tok == s.Key
}

func (s *Server) modelsTTL() time.Duration {
	if s.ModelsTTL > 0 {
		return s.ModelsTTL
	}
	return defaultModelsTTL
}

// loadModels returns the cached catalogue while fresh, coalescing concurrent
// cold refreshes into one `agy models` invocation.
func (s *Server) loadModels(ctx context.Context) ([]Model, error) {
	for {
		s.mu.Lock()
		if len(s.cachedModels) > 0 && time.Since(s.modelsAt) < s.modelsTTL() {
			rows := append([]Model(nil), s.cachedModels...)
			s.mu.Unlock()
			return rows, nil
		}
		if wait := s.modelsInflight; wait != nil {
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		s.modelsInflight = done
		s.mu.Unlock()

		list, err := util.AgyModels(ctx, s.Agy)
		var rows []Model
		if err == nil {
			rows = make([]Model, 0, len(list))
			seen := make(map[string]bool, len(list))
			for _, m := range list {
				seen[m.ID] = true
				rows = append(rows, newAgyModelRow(m.ID, m.Name))
			}
			// Also expose each effort-suffixed family's bare base id (e.g.
			// "gemini-4-neon") so users can pick a bare model and control effort
			// directly from Claude Code's /effort UI instead of baking a tier
			// into the model id.
			for _, m := range list {
				base, ok := util.StripAgyEffortSuffix(m.ID)
				if !ok || seen[base] {
					continue
				}
				seen[base] = true
				rows = append(rows, newAgyModelRow(base, util.StripAgyEffortLabel(m.Name)))
			}
		}

		s.mu.Lock()
		if err == nil {
			s.cachedModels = rows
			s.modelsAt = time.Now()
		}
		s.modelsInflight = nil
		close(done)
		s.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return append([]Model(nil), rows...), nil
	}
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rows, err := s.loadModels(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "agy models failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "has_more": false})
}

type thinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *outputFormat `json:"format,omitempty"`
}

// messagesRequest is the Anthropic Messages API request surface this adapter
// translates into an agy turn.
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

type agyOpts struct {
	model      string
	effort     string
	jsonSchema string
	workDir    string
}

func newAgyModelRow(id, name string) Model {
	return Model{
		ID:                 id,
		Object:             "model",
		DisplayName:        name,
		SupportedEndpoints: []string{"/v1/messages"},
	}
}

func resolveEffort(model string, req messagesRequest) string {
	// Effort-suffixed agy model ids (e.g. gemini-4-hydrogen-xhigh) already fix
	// the tier; agy rejects combining them with a conflicting --effort flag.
	if _, ok := util.StripAgyEffortSuffix(model); ok {
		return ""
	}
	if req.OutputConfig != nil {
		if e := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort)); util.IsAgyEffort(e) {
			return e
		}
	}
	if req.Thinking != nil {
		if req.Thinking.Type == "disabled" {
			return "none"
		}
		if b := req.Thinking.BudgetTokens; b > 0 {
			switch {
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
	}
	return ""
}

func resolveJSONSchema(req messagesRequest) string {
	if req.OutputConfig == nil || req.OutputConfig.Format == nil {
		return ""
	}
	if req.OutputConfig.Format.Type != "json_schema" || len(req.OutputConfig.Format.Schema) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, req.OutputConfig.Format.Schema); err != nil {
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

type preparedTurn struct {
	model          string
	effort         string
	fp             [32]byte
	baseSys        string
	sys            string
	toolFooter     string
	messagesPrompt string
	prompt         string
	tag            string
	tools          []toolDef
	toolDigests    map[string][32]byte
	allowed        map[string]bool
	hasActiveTools bool
	cliJSONSchema  string
	media          []mediaAttachment
	msgHashes      [][32]byte
}

func (s *Server) buildMessagesPrompt(req messagesRequest) (preparedTurn, error) {
	tools, allowed, err := activeTools(req.Tools, req.ToolChoice)
	if err != nil {
		return preparedTurn{}, err
	}
	s.pool.store.setPath(s.SessionStorePath)
	model := modelid.TrimWindowMarker(req.Model)
	effort := resolveEffort(model, req)
	var pt preparedTurn
	pt.model = model
	pt.effort = effort
	pt.tools = tools
	pt.toolDigests = buildToolDigests(tools)
	pt.allowed = allowed
	schema := resolveJSONSchema(req)
	pt.baseSys = extractSystemText(req.System)
	// Flatten messages once before selecting the tool tag so we can look up any
	// persisted session's tool_tag across bridge restarts without flattening twice.
	bare, media, msgHashes, singleUser := flattenMessages(req.Messages, nil)
	pt.messagesPrompt = bare
	pt.media = media
	pt.msgHashes = msgHashes
	if len(tools) > 0 {
		if schema != "" {
			schemaNote := jsonSchemaInstruction(schema, true)
			if pt.baseSys != "" {
				pt.baseSys += "\n\n" + schemaNote
			} else {
				pt.baseSys = schemaNote
			}
		}
		pt.hasActiveTools = true
		pt.fp = acpSessionFingerprint(model, pt.cliJSONSchema, pt.baseSys)
		if tag := s.pool.store.preferredToolTag(sessionMatchQuery{
			fingerprint: pt.fp,
			effort:      effort,
			hasTools:    true,
			tools:       tools,
			toolDigests: pt.toolDigests,
			msgHashes:   msgHashes,
		}); tag != "" {
			pt.tag = tag
		} else {
			pt.tag = s.toolTag()
		}
		preamble := formatToolInstructions(pt.tag, tools)
		if pt.baseSys != "" {
			pt.sys = preamble + "\n\n" + pt.baseSys
		} else {
			pt.sys = preamble
		}
		pt.toolFooter = formatToolFooter(pt.tag, tools, req.ToolChoice)
	} else {
		pt.cliJSONSchema = schema
		if len(req.Tools) > 0 && req.ToolChoice != nil && req.ToolChoice.Type == "none" {
			const noToolsNote = "Do not invoke any tools (neither client tools nor your own built-in tools); answer in plain text only."
			if pt.baseSys != "" {
				pt.baseSys = noToolsNote + "\n\n" + pt.baseSys
			} else {
				pt.baseSys = noToolsNote
			}
		}
		pt.sys = pt.baseSys
		pt.fp = acpSessionFingerprint(model, pt.cliJSONSchema, pt.baseSys)
	}
	pt.prompt = formatFullPrompt(pt.sys, pt.messagesPrompt, singleUser)
	if pt.toolFooter != "" {
		if pt.prompt != "" {
			pt.prompt += "\n\n" + pt.toolFooter
		}
		if pt.messagesPrompt != "" {
			pt.messagesPrompt += "\n\n" + pt.toolFooter
		}
	}
	return pt, nil
}

func digestMessageParts(role, text string, media []mediaAttachment) [32]byte {
	h := sha256.New()
	h.Write([]byte(role))
	h.Write([]byte{0})
	h.Write([]byte(text))
	for _, a := range media {
		h.Write([]byte{0})
		h.Write([]byte(a.kind))
		h.Write([]byte{0})
		h.Write([]byte(a.mediaType))
		h.Write([]byte{0})
		h.Write([]byte(a.payload))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func roleOf(m message) string {
	if m.Role == "" {
		return "user"
	}
	return m.Role
}

func messageDigest(m message) [32]byte {
	var media []mediaAttachment
	text := strings.TrimSpace(flattenContent(m.Content, &media, nil))
	return digestMessageParts(roleOf(m), text, media)
}

func assistantBlocksDigest(blocks []map[string]any) [32]byte {
	content := make([]any, len(blocks))
	for i, b := range blocks {
		content[i] = b
	}
	return messageDigest(message{Role: "assistant", Content: content})
}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST required")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	var req messagesRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request is not JSON: "+err.Error())
		return
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if est, ok := s.pool.store.estimateCalibrated(pt.fp, pt, req.Messages); ok {
		writeJSON(w, http.StatusOK, map[string]int{"input_tokens": est})
		return
	}
	est := estimateTokens(pt.prompt, pt.media)
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": est})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST required")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	var req messagesRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request is not JSON: "+err.Error())
		return
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if pt.prompt == "" && len(pt.media) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request carries no messages")
		return
	}
	if s.MinWarmWorkers > 0 {
		s.pool.setMinWarm(s.MinWarmWorkers)
	}
	opts := agyOpts{
		model:      pt.model,
		effort:     pt.effort,
		jsonSchema: pt.cliJSONSchema,
		workDir:    s.WorkDir,
	}
	turnIn := acpTurnInput{
		opts:           opts,
		sys:            pt.sys,
		messagesPrompt: pt.messagesPrompt,
		fullPrompt:     pt.prompt,
		fullMedia:      pt.media,
		fingerprint:    pt.fp,
		hasTools:       pt.hasActiveTools,
		tools:          pt.tools,
		toolDigests:    pt.toolDigests,
		tag:            pt.tag,
		msgHashes:      pt.msgHashes,
		messages:       req.Messages,
		toolFooter:     pt.toolFooter,
		pathLog:        s.PathLog,
	}
	ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
	defer cancel()
	emitThinking := req.Thinking == nil || req.Thinking.Type != "disabled"
	runTurn := func(onThought, onDelta func(string), onResult func(Result) ([32]byte, bool)) (Result, error) {
		if opts.jsonSchema != "" && len(pt.media) == 0 {
			res, err := runAgyWith(ctx, s.Agy, opts, pt.prompt, onThought, onDelta)
			if err == nil && onResult != nil {
				onResult(res)
			}
			return res, err
		}
		return s.pool.run(ctx, s.Agy, turnIn, onThought, onDelta, onResult)
	}
	id := "msg_" + randHex(12)
	if req.Stream {
		// One event stream written as agy produces the answer: thinking streams
		// live via thinking_delta, prose streams live, and standard tool calls
		// stream input_json_delta live as arguments are written.
		turn := newStreamTurn(w, id, req.Model, pt.tag, pt.allowed, req.StopSequences, emitThinking)
		var (
			stopReason string
			stopSeq    any
		)
		res, err := runTurn(turn.thought, turn.delta, func(res Result) ([32]byte, bool) {
			stopReason, stopSeq = turn.finishBlocks(res)
			return messageDigest(message{Role: "assistant", Content: turn.emitted}), !turn.stopped && !turn.corruptedTool
		})
		if err != nil {
			turn.fail(err)
			return
		}
		turn.finishMessage(res, stopReason, stopSeq)
		return
	}
	var respMsg map[string]any
	_, err = runTurn(nil, nil, func(res Result) ([32]byte, bool) {
		respMsg = anthropicMessageWithTools(id, req.Model, res, pt.tag, pt.allowed, req.StopSequences, emitThinking)
		blocks, _ := respMsg["content"].([]map[string]any)
		return assistantBlocksDigest(blocks), respMsg["stop_reason"] != "stop_sequence"
	})
	if err != nil {
		status, kind := classifyAgyError(err)
		writeError(w, status, kind, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, respMsg)
}

// buildPrompt renders the request's turns as one prompt. A role prefix keeps
// multi-turn context legible to agy; a single user turn with no system prompt
// stays bare.
func buildPrompt(system string, msgs []message) string {
	p, _ := buildPromptWithMedia(system, msgs)
	return p
}

// buildPromptWithMedia renders turns as text while extracting any inline base64
// images or binary documents (including ones inside tool_result blocks) so the
// adapter can send them natively over ACP.
func buildPromptWithMedia(system string, msgs []message) (string, []mediaAttachment) {
	bare, media, _, singleUser := flattenMessages(msgs, nil)
	return formatFullPrompt(system, bare, singleUser), media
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

// flattenMessages flattens msgs once into the bare messages-only prompt, any
// extracted media attachments, per-message SHA-256 digests (computed only when
// toolNames is nil), and whether msgs is a single user turn.
func flattenMessages(msgs []message, toolNames map[string]string) (bare string, media []mediaAttachment, digests [][32]byte, singleUser bool) {
	var b strings.Builder
	if toolNames == nil {
		digests = make([][32]byte, len(msgs), len(msgs)+1)
	}
	singleUser = len(msgs) == 1 && roleOf(msgs[0]) == "user"
	for i, m := range msgs {
		role := roleOf(m)
		mediaStart := len(media)
		text := strings.TrimSpace(flattenContent(m.Content, &media, toolNames))
		if digests != nil {
			digests[i] = digestMessageParts(role, text, media[mediaStart:])
		}
		if text == "" {
			continue
		}
		if singleUser {
			b.WriteString(text)
			continue
		}
		b.WriteString(role + ": " + text + "\n\n")
	}
	return strings.TrimSpace(b.String()), media, digests, singleUser
}

// extractSystemText flattens req.System while stripping Claude Code's per-turn
// x-anthropic-billing-header block (which rotates cch=/cc_turn_index= on every
// request and has no meaning to agy, otherwise breaking stateful continuation).
func extractSystemText(v any) string {
	raw := textOf(v)
	if !strings.Contains(raw, "x-anthropic-billing-header:") {
		return raw
	}
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "x-anthropic-billing-header:") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// toolNamesByUseID indexes tool_use id -> tool name across prior assistant
// messages so continued delta prompts can label parallel tool_result blocks
// with their tool name even though agy never saw the adapter-minted toolu_ id.
func toolNamesByUseID(msgs []message) map[string]string {
	var m map[string]string
	for _, msg := range msgs {
		blocks, ok := msg.Content.([]any)
		if !ok {
			continue
		}
		for _, raw := range blocks {
			block, ok := raw.(map[string]any)
			if !ok || block["type"] != "tool_use" {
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

// textOf flattens an Anthropic system value or message content — a string, or
// content blocks a client sent — into text. Prior tool_use and tool_result
// blocks preserve their names, ids, error status, and arguments so multi-turn
// tool loops stay coherent across requests.
func textOf(v any) string {
	return flattenContent(v, nil, nil)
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
				continue
			}
			switch block["type"] {
			case "text":
				if t, ok := block["text"].(string); ok {
					parts = append(parts, t)
				}
			case "tool_reference":
				if name, ok := block["tool_name"].(string); ok && name != "" {
					parts = append(parts, "[tool reference "+name+"]")
				}
			case "tool_use":
				name, _ := block["name"].(string)
				id, _ := block["id"].(string)
				if id != "" {
					parts = append(parts, "[tool call "+name+" id="+id+" "+compactJSON(block["input"])+"]")
				} else {
					parts = append(parts, "[tool call "+name+" "+compactJSON(block["input"])+"]")
				}
			case "tool_result":
				id, _ := block["tool_use_id"].(string)
				isErr, _ := block["is_error"].(bool)
				body := flattenContent(block["content"], media, toolNames)
				name := ""
				if id != "" && len(toolNames) > 0 {
					name = toolNames[id]
				}
				var hdr strings.Builder
				hdr.WriteString("[tool result")
				if name != "" {
					hdr.WriteString(" " + name)
				}
				if id != "" {
					hdr.WriteString(" tool_use_id=" + id)
				}
				if isErr {
					hdr.WriteString(" is_error=true")
				}
				hdr.WriteString("] ")
				parts = append(parts, hdr.String()+body)
			case "image":
				if note, ok := attachBase64Media(block, "image", "image/png", "image", media); ok {
					parts = append(parts, note)
					continue
				}
				if mt := nestedString(block, "source", "media_type"); mt != "" {
					parts = append(parts, "[image ("+mt+") omitted: base64 source required]")
				} else {
					parts = append(parts, "[image omitted: base64 source required]")
				}
			case "document":
				prefix := formatDocumentHeader(block)
				var body string
				switch {
				case nestedString(block, "source", "type") == "text" && nestedString(block, "source", "data") != "":
					body = nestedString(block, "source", "data")
				default:
					if note, ok := attachBase64Media(block, "resource", "application/pdf", "document", media); ok {
						body = note
					} else if mt := nestedString(block, "source", "media_type"); mt != "" {
						body = "[document (" + mt + ") omitted: text or base64 source required]"
					} else {
						body = "[document omitted: text or base64 source required]"
					}
				}
				parts = append(parts, prefix+body)
			case "thinking", "redacted_thinking":
				// Internal model reasoning from an earlier turn is not replayed
				// as user-visible prompt prose.
			}
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSON(v)
	}
}

func formatDocumentHeader(block map[string]any) string {
	title, _ := block["title"].(string)
	docCtx, _ := block["context"].(string)
	switch {
	case title != "" && docCtx != "":
		return "[document title=" + title + "] [document context=" + docCtx + "]\n"
	case title != "":
		return "[document title=" + title + "]\n"
	case docCtx != "":
		return "[document context=" + docCtx + "]\n"
	default:
		return ""
	}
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
	// Canonicalize raw JSON (e.g. non-streaming tool_use input) through an
	// untyped decode so object keys sort identically to the decoded map echoed
	// back on the follow-up request.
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

// streamMessage is the message object agy's one-record stream-json input
// carries: the turn's prompt lives in its content, on stdin.
type streamMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// streamEvent is one line of agy's `--output-format stream-json` NDJSON. The
// terminal result event carries the turn's answer; init and step_update events
// arrive first and are skipped here.
type streamEvent struct {
	Event  string          `json:"event"`
	Result json.RawMessage `json:"result"`
	// A step_update carries its payload under its own key, not `result`: that is
	// where a turn's answer arrives while it is being written.
	Step json.RawMessage `json:"step_update"`
}

// readAgyStream reads agy's event stream as it arrives. Each agent_response
// delta is handed to onDelta the moment agy emits it, so a client sees the
// answer being written instead of waiting out the whole turn; the terminal
// result event carries the turn's usage and its final words.
func readAgyStream(r io.Reader, onThought, onDelta func(string)) (Result, bool, error) {
	var (
		res        Result
		thoughtBuf strings.Builder
		found      bool
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "step_update":
			var step struct {
				TextDelta    string `json:"text_delta"`
				ThoughtDelta string `json:"thought_delta"`
			}
			if json.Unmarshal(ev.Step, &step) == nil {
				if step.ThoughtDelta != "" {
					thoughtBuf.WriteString(step.ThoughtDelta)
					if onThought != nil {
						onThought(step.ThoughtDelta)
					}
				}
				if step.TextDelta != "" && onDelta != nil {
					onDelta(step.TextDelta)
				}
			}
		case "result":
			if err := json.Unmarshal(ev.Result, &res); err != nil {
				return Result{}, false, fmt.Errorf("agy result event is not an object: %w", err)
			}
			found = true
		}
	}
	if res.Thought == "" && thoughtBuf.Len() > 0 {
		res.Thought = thoughtBuf.String()
	}
	if err := sc.Err(); err != nil {
		return res, found, fmt.Errorf("read agy's stream: %w", err)
	}
	return res, found, nil
}

// termGrace is the time a cancelled turn's agy process group gets after SIGTERM
// before escalating to SIGKILL; killConfirm bounds the wait for ESRCH after
// SIGKILL. Together they finish well inside util.bridgeStop's 5s SIGTERM window
// so a bridge retirement confirms the whole child group gone before Serve exits.
var (
	termGrace   = 2 * time.Second
	killConfirm = 1 * time.Second
)

// reapGroup ensures every process left in a cancelled turn's group is gone
// before runAgy returns: if any descendant survived SIGTERM past termGrace,
// it escalates the whole group to SIGKILL and waits for ESRCH.
func reapGroup(pgid int, cancelNano int64) {
	var grace time.Duration
	if cancelNano > 0 {
		grace = termGrace - time.Since(time.Unix(0, cancelNano))
	}
	if waitGroupGone(pgid, grace) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	waitGroupGone(pgid, killConfirm)
}

func waitGroupGone(pgid int, d time.Duration) bool {
	if pgid <= 0 {
		return true
	}
	deadline := time.Now().Add(d)
	for {
		if proc.ProbeGroup(pgid) == proc.Gone {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runAgy is one non-interactive turn with default options. Kept as a thin
// wrapper around runAgyWith for callers and tests that pass only a model.
func runAgy(ctx context.Context, agy, model, prompt string, onDelta func(string)) (Result, error) {
	return runAgyWith(ctx, agy, agyOpts{model: model}, prompt, nil, onDelta)
}

// newAgyCmd builds an agy subprocess isolated into its own process group so
// cancellation sends SIGTERM to the whole tree, WaitDelay bounds the direct
// child and pipes, and reapGroup can confirm every descendant gone.
func newAgyCmd(ctx context.Context, agy string, args []string, workDir string) (*exec.Cmd, *atomic.Int64) {
	var cancelAt atomic.Int64
	cmd := exec.CommandContext(ctx, agy, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		cancelAt.Store(time.Now().UnixNano())
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = termGrace
	return cmd, &cancelAt
}

// runAgyWith is one non-interactive agy turn. The prompt travels on stdin as
// one stream-json record: argv is visible in the process table to every local
// user for the whole turn, so conversation content never goes there. onDelta,
// when set, receives agy's answer as it is written; a non-zero exit or a
// result that is not SUCCESS carries agy's own words: the caller sees the same
// refusal the CLI printed, never a bare status code.
func runAgyWith(ctx context.Context, agy string, opts agyOpts, prompt string, onThought, onDelta func(string)) (Result, error) {
	input, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": streamMessage{Role: "user", Content: prompt},
	})
	if err != nil {
		return Result{}, fmt.Errorf("encode this turn's prompt: %w", err)
	}
	// -p= is one token: a bare -p takes the next argument as its prompt, and
	// the empty form sends print mode to stdin for its one turn. Strict
	// toolPermission overrides any user settings.json always-proceed so agy
	// cannot silently execute its own built-in tools behind the client harness.
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--settings", `{"toolPermission":"strict"}`,
	}
	if opts.model != "" {
		args = append(args, "--model", opts.model)
	}
	if opts.effort != "" {
		args = append(args, "--effort", opts.effort)
	}
	if opts.jsonSchema != "" {
		args = append(args, "--json-schema", opts.jsonSchema)
	}
	args = append(args, "-p=")
	cmd, cancelAt := newAgyCmd(ctx, agy, args, opts.workDir)
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("read agy's stream: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start agy: %w", err)
	}
	pgid := cmd.Process.Pid
	res, found, readErr := readAgyStream(stdout, onThought, onDelta)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		reapGroup(pgid, cancelAt.Load())
	}
	if readErr != nil {
		return res, readErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(res.Error)
		}
		if msg == "" {
			msg = waitErr.Error()
		}
		return Result{}, errors.New(msg)
	}
	if !found {
		return Result{}, errors.New("agy stream carried no result event")
	}
	if res.Status != "SUCCESS" {
		if res.Error != "" {
			return res, fmt.Errorf("agy reported %s: %s", res.Status, res.Error)
		}
		return res, fmt.Errorf("agy reported %s", res.Status)
	}
	return res, nil
}

// classifyAgyError maps agy CLI error text and AGY_ERROR JSON codes to the
// matching Anthropic HTTP status and error type so Claude Code handles rate
// limits, auth expiry, bad models, and overload with its native behavior.
func classifyAgyError(err error) (int, string) {
	msg := err.Error()
	if _, raw, ok := strings.Cut(msg, "AGY_ERROR:"); ok {
		var ae struct {
			ShortError string `json:"short_error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &ae) == nil {
			switch strings.ToUpper(ae.ShortError) {
			case "RESOURCE_EXHAUSTED":
				return http.StatusTooManyRequests, "rate_limit_error"
			case "UNAUTHENTICATED":
				return http.StatusUnauthorized, "authentication_error"
			case "INVALID_ARGUMENT":
				return http.StatusBadRequest, "invalid_request_error"
			case "UNAVAILABLE":
				return 529, "overloaded_error"
			}
		}
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "quota reached") ||
		strings.Contains(low, "quota exhausted") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "too many requests"):
		return http.StatusTooManyRequests, "rate_limit_error"
	case strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "not logged in"):
		return http.StatusUnauthorized, "authentication_error"
	case strings.Contains(low, "invalid_argument") ||
		strings.Contains(low, "unknown model") ||
		strings.Contains(low, "invalid model") ||
		strings.Contains(low, "is not available") ||
		strings.Contains(low, "is not offered for") ||
		strings.Contains(low, "has no \"") ||
		strings.Contains(low, "context length"):
		return http.StatusBadRequest, "invalid_request_error"
	case strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded"):
		return 529, "overloaded_error"
	default:
		return http.StatusBadGateway, "api_error"
	}
}

// agyThoughtSignature is a placeholder Anthropic thinking-block signature
// required by clients that expect signature_delta on streamed thinking blocks.
// agy does not support thinking replay, so flattenContent drops thinking blocks
// from subsequent turns.
const agyThoughtSignature = "agy-thought"

func usagePayload(res Result) map[string]int {
	u := map[string]int{
		"input_tokens":  res.Usage.InputTokens,
		"output_tokens": res.Usage.OutputTokens,
	}
	if res.Usage.CacheReadTokens > 0 {
		u["cache_read_input_tokens"] = res.Usage.CacheReadTokens
	}
	if res.Usage.CacheCreationTokens > 0 {
		u["cache_creation_input_tokens"] = res.Usage.CacheCreationTokens
	}
	return u
}

func anthropicMessageWithTools(id, model string, res Result, tag string, allowed map[string]bool, stops []string, emitThinking bool) map[string]any {
	var thoughtBlocks []map[string]any
	if emitThinking && res.Thought != "" {
		thoughtBlocks = append(thoughtBlocks, map[string]any{
			"type":      "thinking",
			"thinking":  res.Thought,
			"signature": agyThoughtSignature,
		})
	}
	raw := res.Response
	// If a stop sequence appears before the first tool open tag, stop there
	// identically to the streaming path.
	tagIdx := -1
	if tag != "" {
		tagIdx = strings.Index(raw, "<"+tag+">")
	}
	trimmed, matched := applyStopSequences(raw, stops)
	if matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
		content := append(thoughtBlocks, map[string]any{"type": "text", "text": trimmed})
		return map[string]any{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       content,
			"stop_reason":   "stop_sequence",
			"stop_sequence": matched,
			"usage":         usagePayload(res),
		}
	}

	prose, calls := parseToolResponse(raw, tag, allowed)
	content := make([]map[string]any, 0, len(thoughtBlocks)+1+len(calls))
	content = append(content, thoughtBlocks...)
	stopReason := "end_turn"
	var stopSeq any

	if len(calls) > 0 {
		if prose != "" {
			content = append(content, map[string]any{"type": "text", "text": prose})
		}
		for _, c := range calls {
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    c.ID,
				"name":  c.Name,
				"input": c.Input,
			})
		}
		stopReason = "tool_use"
	} else {
		if matched != "" {
			stopReason = "stop_sequence"
			stopSeq = matched
			raw = trimmed
		}
		content = append(content, map[string]any{"type": "text", "text": raw})
	}
	return map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": stopSeq,
		"usage":         usagePayload(res),
	}
}

const (
	blockNone = iota
	blockThinking
	blockText
	blockTool
)

const (
	toolModeProse = iota
	toolModeHeader
	toolModeInput
	toolModeTrailer
	toolModeFallback
)

// streamTurn writes one Anthropic event stream as agy produces the turn. Its
// headers go out with the first emitted block, so a turn that fails before
// writing anything still answers as a normal JSON error with the right status.
// Thinking chunks stream via thinking_delta, prose streams via text_delta, and
// standard `{"name":"...","input":{...}}` tool calls stream input_json_delta
// live as agy writes arguments while any non-standard shape falls back cleanly
// to parseToolResponse at turn end.
type streamTurn struct {
	w            http.ResponseWriter
	flush        http.Flusher
	id           string
	model        string
	tag          string
	openTag      string
	closeTag     string
	allowed      map[string]bool
	stops        []string
	needles      []string
	emitThinking bool

	msgOpen       bool
	openBlock     int
	blockIdx      int
	sawThought    bool
	sawDelta      bool
	emittedTools  int
	stopped       bool
	corruptedTool bool
	matchedStop   string

	pending    strings.Builder
	postToolWS strings.Builder

	toolMode  int
	toolBuf   strings.Builder
	jsonDepth int
	jsonInStr bool
	jsonEsc   bool

	// Emitted non-thinking content blocks recorded so stateful ACP session
	// tracking computes the exact assistant message digest Claude Code echoes
	// back on the next turn.
	emitted     []any
	curText     strings.Builder
	curToolID   string
	curToolName string
	curToolJSON strings.Builder
}

func newStreamTurn(w http.ResponseWriter, id, model, tag string, allowed map[string]bool, stops []string, emitThinking bool) *streamTurn {
	flush, _ := w.(http.Flusher)
	t := &streamTurn{
		w:            w,
		flush:        flush,
		id:           id,
		model:        model,
		tag:          tag,
		allowed:      allowed,
		stops:        stops,
		emitThinking: emitThinking,
	}
	if tag != "" {
		t.openTag = "<" + tag + ">"
		t.closeTag = "</" + tag + ">"
		t.needles = append(t.needles, t.openTag)
	}
	for _, st := range stops {
		if st != "" {
			t.needles = append(t.needles, st)
		}
	}
	return t
}

func (s *streamTurn) send(event string, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	if s.flush != nil {
		s.flush.Flush()
	}
}

func (s *streamTurn) beginMessage() {
	if s.msgOpen {
		return
	}
	s.msgOpen = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	s.send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]int{"input_tokens": 0, "output_tokens": 0},
	}})
}

func (s *streamTurn) closeBlock() {
	if s.openBlock == blockNone {
		return
	}
	switch s.openBlock {
	case blockThinking:
		s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
			"delta": map[string]any{"type": "signature_delta", "signature": agyThoughtSignature}})
	case blockText:
		if s.curText.Len() > 0 {
			s.emitted = append(s.emitted, map[string]any{"type": "text", "text": s.curText.String()})
			s.curText.Reset()
		}
	case blockTool:
		var input any = map[string]any{}
		if raw := strings.TrimSpace(s.curToolJSON.String()); raw != "" {
			var parsed any
			if json.Unmarshal([]byte(raw), &parsed) == nil {
				input = parsed
			} else {
				s.corruptedTool = true
			}
		} else if s.toolMode == toolModeInput {
			s.corruptedTool = true
		}
		s.emitted = append(s.emitted, map[string]any{
			"type":  "tool_use",
			"id":    s.curToolID,
			"name":  s.curToolName,
			"input": input,
		})
		s.curToolID, s.curToolName = "", ""
		s.curToolJSON.Reset()
	}
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIdx})
	s.openBlock = blockNone
	s.blockIdx++
}

func (s *streamTurn) openThinkingBlock() {
	s.beginMessage()
	if s.openBlock == blockThinking {
		return
	}
	s.closeBlock()
	s.openBlock = blockThinking
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": s.blockIdx,
		"content_block": map[string]any{"type": "thinking", "thinking": ""}})
}

func (s *streamTurn) thought(chunk string) {
	if !s.emitThinking || chunk == "" || s.stopped {
		return
	}
	// Never interrupt an active tool_use input stream: closing blockTool
	// mid-JSON would emit truncated invalid arguments and drop the rest.
	if s.openBlock == blockTool {
		return
	}
	s.sawThought = true
	s.openThinkingBlock()
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "thinking_delta", "thinking": chunk}})
}

func (s *streamTurn) openTextBlock() {
	s.beginMessage()
	if s.openBlock == blockText {
		return
	}
	s.closeBlock()
	s.openBlock = blockText
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": s.blockIdx,
		"content_block": map[string]any{"type": "text", "text": ""}})
}

func (s *streamTurn) emitText(text string) {
	if text == "" {
		return
	}
	if s.emittedTools > 0 && s.openBlock != blockText {
		if strings.TrimSpace(text) == "" {
			s.postToolWS.WriteString(text)
			return
		}
		if s.postToolWS.Len() > 0 {
			text = s.postToolWS.String() + text
			s.postToolWS.Reset()
		}
	}
	s.openTextBlock()
	s.curText.WriteString(text)
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": text}})
}

func (s *streamTurn) openToolBlock(id, name string) {
	s.beginMessage()
	s.closeBlock()
	s.postToolWS.Reset()
	s.openBlock = blockTool
	s.emittedTools++
	s.curToolID = id
	s.curToolName = name
	s.curToolJSON.Reset()
	s.send("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": s.blockIdx,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    id,
			"name":  name,
			"input": map[string]any{},
		},
	})
}

func (s *streamTurn) emitToolInputDelta(partial string) {
	if partial == "" || s.openBlock != blockTool {
		return
	}
	s.curToolJSON.WriteString(partial)
	s.send("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": s.blockIdx,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": partial,
		},
	})
}

func (s *streamTurn) emitToolCall(c toolCall) {
	s.openToolBlock(c.ID, c.Name)
	s.emitToolInputDelta(string(c.Input))
	s.closeBlock()
}

func (s *streamTurn) enterFallback(body string) {
	s.toolMode = toolModeFallback
	s.toolBuf.Reset()
	s.toolBuf.WriteString(s.openTag)
	s.toolBuf.WriteString(body)
}

func (s *streamTurn) advanceToolHeader() {
	buf := s.toolBuf.String()
	name, inputStart, st := matchToolStreamHeader(buf)
	switch st {
	case toolHeaderNeedMore:
		return
	case toolHeaderMismatch:
		s.enterFallback(buf)
		return
	case toolHeaderMatched:
		if !s.allowed[name] {
			s.enterFallback(buf)
			return
		}
		rest := buf[inputStart:]
		s.toolBuf.Reset()
		s.openToolBlock(newToolUseID(), name)
		s.toolMode = toolModeInput
		s.jsonDepth = 0
		s.jsonInStr = false
		s.jsonEsc = false
		s.advanceToolInput(rest)
	}
}

func (s *streamTurn) advanceToolInput(chunk string) {
	if chunk == "" {
		return
	}
	endIdx, depth, inStr, esc := scanJSONObjectChunk(chunk, s.jsonDepth, s.jsonInStr, s.jsonEsc)
	s.jsonDepth, s.jsonInStr, s.jsonEsc = depth, inStr, esc
	if endIdx < 0 {
		s.emitToolInputDelta(chunk)
		return
	}
	s.emitToolInputDelta(chunk[:endIdx+1])
	s.closeBlock()
	s.toolMode = toolModeTrailer
	s.toolBuf.Reset()
	s.toolBuf.WriteString(chunk[endIdx+1:])
	s.advanceToolTrailer()
}

func (s *streamTurn) advanceToolTrailer() {
	buf := s.toolBuf.String()
	end := strings.Index(buf, s.closeTag)
	if openIdx := strings.Index(buf, s.openTag); openIdx >= 0 && (end < 0 || openIdx < end) {
		// The model omitted </tag> before starting another <tag>: stop
		// consuming trailer bytes at the next open tag and replay from there.
		replay := buf[openIdx:]
		s.toolBuf.Reset()
		s.toolMode = toolModeProse
		s.delta(replay)
		return
	}
	if end < 0 {
		return
	}
	after := stripLeadingFenceClose(buf[end+len(s.closeTag):])
	s.toolBuf.Reset()
	s.toolMode = toolModeProse
	if after != "" {
		s.delta(after)
	}
}

func (s *streamTurn) delta(text string) {
	if text == "" || s.stopped {
		return
	}
	s.sawDelta = true
	if len(s.needles) == 0 {
		s.emitText(text)
		return
	}
	switch s.toolMode {
	case toolModeHeader:
		s.toolBuf.WriteString(text)
		s.advanceToolHeader()
		return
	case toolModeInput:
		s.advanceToolInput(text)
		return
	case toolModeTrailer:
		s.toolBuf.WriteString(text)
		s.advanceToolTrailer()
		return
	case toolModeFallback:
		s.toolBuf.WriteString(text)
		return
	}
	s.pending.WriteString(text)
	buf := s.pending.String()

	// Check for the earliest stop sequence or tool open tag in buf.
	tagIdx := -1
	if s.openTag != "" {
		tagIdx = strings.Index(buf, s.openTag)
	}
	trimmed, matched := applyStopSequences(buf, s.stops)
	if matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
		s.emitText(trimmed)
		s.pending.Reset()
		s.stopped = true
		s.matchedStop = matched
		return
	}
	if tagIdx >= 0 {
		s.emitText(stripTrailingFenceOpen(buf[:tagIdx]))
		s.pending.Reset()
		s.toolMode = toolModeHeader
		s.toolBuf.Reset()
		s.toolBuf.WriteString(buf[tagIdx+len(s.openTag):])
		s.advanceToolHeader()
		return
	}
	hold := partialSuffixLen(buf, s.needles)
	if flushLen := len(buf) - hold; flushLen > 0 {
		s.emitText(buf[:flushLen])
		s.pending.Reset()
		s.pending.WriteString(buf[flushLen:])
	}
}

func (s *streamTurn) finishBlocks(res Result) (stopReason string, stopSeq any) {
	if !s.sawThought && s.emitThinking && res.Thought != "" {
		s.thought(res.Thought)
	}
	if s.openBlock == blockThinking || s.openBlock == blockTool {
		s.closeBlock()
	}

	var rem string
	switch {
	case !s.sawDelta:
		// A turn that emitted no delta events carries its answer only in the
		// terminal result: process it now rather than close an empty block.
		rem = res.Response
	case !s.stopped:
		switch s.toolMode {
		case toolModeHeader:
			rem = s.pending.String() + s.openTag + s.toolBuf.String()
		case toolModeTrailer:
			tail := strings.TrimSpace(s.toolBuf.String())
			tail = strings.TrimSpace(strings.TrimPrefix(tail, "}"))
			if tail != "" {
				rem = stripLeadingFenceClose(tail)
			}
		case toolModeFallback:
			rem = s.pending.String() + s.toolBuf.String()
		case toolModeProse:
			rem = s.pending.String()
		}
	}

	if !s.stopped && rem != "" && len(s.stops) > 0 {
		tagIdx := -1
		if s.openTag != "" {
			tagIdx = strings.Index(rem, s.openTag)
		}
		if trimmed, matched := applyStopSequences(rem, s.stops); matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
			rem = trimmed
			s.matchedStop = matched
			s.stopped = true
		}
	}
	prose, calls := parseToolResponse(rem, s.tag, s.allowed)
	stopReason = "end_turn"

	if len(calls) > 0 {
		if prose != "" {
			s.emitText(prose)
		}
		for _, c := range calls {
			s.emitToolCall(c)
		}
		stopReason = "tool_use"
	} else {
		if !s.stopped && rem != "" {
			trimmed, matched := applyStopSequences(rem, s.stops)
			if matched != "" {
				rem = trimmed
				s.matchedStop = matched
				s.stopped = true
			}
		}
		if s.emittedTools > 0 {
			stopReason = "tool_use"
			if strings.TrimSpace(rem) != "" {
				s.emitText(rem)
			}
		} else {
			if s.matchedStop != "" {
				stopReason = "stop_sequence"
				stopSeq = s.matchedStop
			}
			if rem != "" {
				s.emitText(rem)
			} else if !s.msgOpen {
				s.openTextBlock()
			}
		}
		s.closeBlock()
	}
	return stopReason, stopSeq
}

func (s *streamTurn) finishMessage(res Result, stopReason string, stopSeq any) {
	s.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSeq},
		"usage": usagePayload(res),
	})
	s.send("message_stop", map[string]any{"type": "message_stop"})
}

// fail ends the stream with the Anthropic error event when it had begun, and
// answers a classified JSON error before that: a client reading events never
// mistakes a broken turn for an empty answer.
func (s *streamTurn) fail(err error) {
	status, kind := classifyAgyError(err)
	if !s.msgOpen {
		writeError(s.w, status, kind, err.Error())
		return
	}
	s.send("error", map[string]any{"type": "error",
		"error": map[string]string{"type": kind, "message": err.Error()}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers with the Anthropic error envelope, so a client's own
// error reader shows agy's words.
func writeError(w http.ResponseWriter, status int, kind, msg string) {
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "0"
	}
	return hex.EncodeToString(b)
}
