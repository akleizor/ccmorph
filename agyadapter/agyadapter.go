// Package agyadapter serves the Anthropic Messages API over `agy acp --stdio`,
// keeping all traffic on the official Antigravity CLI with tool calling,
// streaming, multimodal attachments, effort mapping, and in-memory session reuse.
package agyadapter

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
)

type Model struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	ContextWindow      int      `json:"context_window,omitempty"`
}

type Result struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	StopReason     string `json:"stop_reason,omitempty"`
	Thought        string `json:"thought,omitempty"`
	Response       string `json:"response"`
	Error          string `json:"error,omitempty"`
	ContextWindow  int    `json:"context_window,omitempty"`
	Usage          struct {
		InputTokens         int `json:"input_tokens"`
		OutputTokens        int `json:"output_tokens"`
		CacheReadTokens     int `json:"cache_read_tokens"`
		CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
		ThinkingTokens      int `json:"thinking_tokens"`
	} `json:"usage"`
}

type Server struct {
	Agy                string
	Key                string
	WorkDir            string
	ModelsTTL          time.Duration
	BinaryID           string
	AppendClientSystem bool

	mu             sync.Mutex
	cachedModels   []Model
	knownModels    map[string]bool
	effortVariants map[string]string
	modelsAt       time.Time
	modelsInflight chan struct{}
	modelWindows   map[string]int

	runner     acpRunner
	inFlight   atomic.Int64
	lastActive atomic.Int64
}

func (s *Server) touchActivity() { s.lastActive.Store(time.Now().UnixNano()) }

func (s *Server) Activity() (inFlight int64, lastActive time.Time) {
	inFlight = s.inFlight.Load()
	if ns := s.lastActive.Load(); ns > 0 {
		lastActive = time.Unix(0, ns)
	}
	return inFlight, lastActive
}

func (s *Server) trackActivity(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		s.touchActivity()
		defer func() {
			s.touchActivity()
			s.inFlight.Add(-1)
		}()
		next(w, r)
	}
}

func (s *Server) Prewarm(ctx context.Context) { s.runner.prewarm(ctx, s.Agy, s.WorkDir) }
func (s *Server) BeginShutdown()              { s.runner.shuttingDown.Store(true) }
func (s *Server) Close()                      { s.runner.closeAll() }

func (s *Server) effortVariantBaseLocked(model string) (string, bool) {
	if len(s.knownModels) > 0 {
		base, ok := s.effortVariants[model]
		return base, ok
	}
	return util.StripAgyEffortSuffix(model)
}

func (s *Server) isFixedEffortModel(model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.effortVariantBaseLocked(model)
	return ok
}

func (s *Server) recordContextWindow(model string, size int) {
	if size <= 0 || model == "" {
		return
	}
	s.mu.Lock()
	if s.modelWindows == nil {
		s.modelWindows = make(map[string]int)
	}
	s.modelWindows[model] = size
	if base, ok := s.effortVariantBaseLocked(model); ok && s.modelWindows[base] == 0 {
		s.modelWindows[base] = size
	}
	s.mu.Unlock()
}

func (s *Server) applyContextWindowsLocked(rows []Model) []Model {
	out := make([]Model, len(rows))
	copy(out, rows)
	for i := range out {
		if w := s.modelWindows[out[i].ID]; w > 0 {
			out[i].ContextWindow = w
		} else if base, ok := s.effortVariantBaseLocked(out[i].ID); ok && s.modelWindows[base] > 0 {
			out[i].ContextWindow = s.modelWindows[base]
		}
	}
	return out
}

const (
	turnTimeout         = 15 * time.Minute
	defaultModelsTTL    = 5 * time.Minute
	maxRequestBytes     = 32 << 20
	agyThoughtSignature = "agy-thought"
)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		s.setIdentityHeaders(w)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/models", s.trackActivity(s.models))
	mux.HandleFunc("/v1/models/", s.trackActivity(s.modelByID))
	mux.HandleFunc("/v1/messages", s.trackActivity(s.messages))
	mux.HandleFunc("/v1/messages/count_tokens", s.trackActivity(s.countTokens))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found_error", "not found: "+r.URL.Path)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("request-id", "req_"+randHex(12))
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) setIdentityHeaders(w http.ResponseWriter) {
	if s.BinaryID != "" {
		w.Header().Set(util.CoreIdentityHeader, s.BinaryID)
		w.Header().Set(util.DriverIdentityHeader, s.BinaryID)
	}
}

func (s *Server) authorized(r *http.Request) bool {
	if s.Key == "" {
		return true
	}
	want := []byte(s.Key)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("x-api-key")), want) == 1 {
		return true
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(tok), want) == 1
}

func (s *Server) modelsTTL() time.Duration {
	if s.ModelsTTL > 0 {
		return s.ModelsTTL
	}
	return defaultModelsTTL
}

func newAgyModelRow(id, name string) Model {
	return Model{ID: id, Object: "model", DisplayName: name, SupportedEndpoints: []string{"/v1/messages"}}
}

func (s *Server) loadModels(ctx context.Context) ([]Model, error) {
	for {
		s.mu.Lock()
		if len(s.cachedModels) > 0 && time.Since(s.modelsAt) < s.modelsTTL() {
			rows := s.applyContextWindowsLocked(s.cachedModels)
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

		syncExistingStrictAuthSymlinks()
		list, err := util.AgyModels(ctx, s.Agy)
		var (
			rows           []Model
			knownModels    map[string]bool
			effortVariants map[string]string
		)
		if err == nil {
			rows = make([]Model, 0, len(list))
			knownModels = make(map[string]bool, len(list))
			effortVariants = make(map[string]string)
			counts := util.AgyEffortBaseCounts(list)
			for _, m := range list {
				knownModels[m.ID] = true
				rows = append(rows, newAgyModelRow(m.ID, m.Name))
			}
			for _, m := range list {
				base, ok := util.AgyEffortVariantBase(m, counts)
				if !ok {
					continue
				}
				effortVariants[m.ID] = base
				if !knownModels[base] {
					knownModels[base] = true
					rows = append(rows, newAgyModelRow(base, util.StripAgyEffortLabel(m.Name)))
				}
			}
		}

		var out []Model
		s.mu.Lock()
		if err == nil {
			s.cachedModels = rows
			s.knownModels = knownModels
			s.effortVariants = effortVariants
			s.modelsAt = time.Now()
			out = s.applyContextWindowsLocked(rows)
		}
		s.modelsInflight = nil
		close(done)
		s.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return out, nil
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
	s.setIdentityHeaders(w)
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "has_more": false})
}

func (s *Server) modelByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "GET required")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rows, err := s.loadModels(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "agy models failed: "+err.Error())
		return
	}
	trimmed := modelid.TrimWindowMarker(id)
	var matched *Model
	for i := range rows {
		if rows[i].ID == id || (matched == nil && trimmed != id && rows[i].ID == trimmed) {
			matched = &rows[i]
			if rows[i].ID == id {
				break
			}
		}
	}
	if matched == nil {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found: "+id)
		return
	}
	s.setIdentityHeaders(w)
	writeJSON(w, http.StatusOK, matched)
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

func resolveEffort(req messagesRequest, fixedEffortModel bool) string {
	if fixedEffortModel {
		return ""
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return "none"
	}
	if req.OutputConfig != nil {
		if e := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort)); util.IsAgyEffort(e) {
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

type preparedTurn struct {
	turnIn          acpTurnInput
	allowed         map[string]bool
	disableParallel bool
	hasJSONSchema   bool
}

func (s *Server) buildMessagesPrompt(req messagesRequest) (preparedTurn, error) {
	tools, allowed, effectiveChoice, err := resolveActiveTools(req.Tools, req.ToolChoice)
	if err != nil {
		return preparedTurn{}, err
	}
	model := modelid.TrimWindowMarker(req.Model)
	effort := resolveEffort(req, s.isFixedEffortModel(model))
	schema := resolveJSONSchema(req)
	baseSys := extractSystemText(req.System, s.AppendClientSystem)
	var media []mediaAttachment
	bare, msgHashes, singleUser := flattenMessageSlice(req.Messages, &media, nil, true, true)

	in := acpTurnInput{
		model:          model,
		effort:         effort,
		workDir:        s.WorkDir,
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
		in.toolFooter = formatToolFooter(in.toolTag, tools)
		in.toolChoiceNote = toolChoiceRule(effectiveChoice)
	} else {
		in.jsonSchema = schema
		if len(req.Tools) > 0 && effectiveChoice != nil && effectiveChoice.Type == "none" {
			baseSys = appendPromptBlock("Do not invoke any tools; answer in plain text only.", baseSys)
		}
		in.sys = baseSys
		in.fp = sessionFingerprint(model, schema, baseSys, tHash)
	}
	in.fullPrompt = formatFullPrompt(in.sys, bare, singleUser)
	if footer := appendPromptBlock(in.toolFooter, in.toolChoiceNote); footer != "" {
		if in.fullPrompt != "" {
			in.fullPrompt += "\n\n" + footer
		}
		if in.messagesPrompt != "" {
			in.messagesPrompt += "\n\n" + footer
		}
	}
	return preparedTurn{
		turnIn:          in,
		allowed:         allowed,
		disableParallel: effectiveChoice != nil && effectiveChoice.DisableParallelToolUse,
		hasJSONSchema:   schema != "",
	}, nil
}

func decodeRequestJSON(r *http.Request, dst any) (int, string, error) {
	var codings []string
	for _, v := range r.Header.Values("Content-Encoding") {
		for _, tok := range strings.Split(v, ",") {
			if tok = strings.ToLower(strings.TrimSpace(tok)); tok != "" && tok != "identity" {
				codings = append(codings, tok)
			}
		}
	}
	if len(codings) > 1 {
		return http.StatusUnsupportedMediaType, "invalid_request_error", fmt.Errorf("unsupported Content-Encoding %q", strings.Join(codings, ", "))
	}
	wire, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("read request body: %w", err)
	}
	if len(wire) > maxRequestBytes {
		return http.StatusRequestEntityTooLarge, "invalid_request_error", errors.New("request body exceeds maximum size")
	}
	plain := wire
	if len(codings) == 1 {
		var zr io.ReadCloser
		switch codings[0] {
		case "gzip", "x-gzip":
			zr, err = gzip.NewReader(bytes.NewReader(wire))
			if err != nil {
				return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("invalid gzip request body: %w", err)
			}
		case "deflate":
			if rdr, zerr := zlib.NewReader(bytes.NewReader(wire)); zerr == nil {
				zr = rdr
			} else {
				zr = flate.NewReader(bytes.NewReader(wire))
			}
		default:
			return http.StatusUnsupportedMediaType, "invalid_request_error", fmt.Errorf("unsupported Content-Encoding %q", codings[0])
		}
		defer zr.Close()
		plain, err = io.ReadAll(io.LimitReader(zr, maxRequestBytes+1))
		if err != nil {
			return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("decompress request body: %w", err)
		}
		if len(plain) > maxRequestBytes {
			return http.StatusRequestEntityTooLarge, "invalid_request_error", errors.New("decompressed request body exceeds maximum size")
		}
	}
	if err := json.Unmarshal(plain, dst); err != nil {
		return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("request is not JSON: %w", err)
	}
	return 0, "", nil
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
	if status, kind, err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, status, kind, err.Error())
		return
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	est := max(1, (len(pt.turnIn.fullPrompt)+3)/4)
	for _, m := range pt.turnIn.fullMedia {
		if m.kind == "image" {
			est += 1600
		} else {
			est += max(256, len(m.payload)/16)
		}
	}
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
	if status, kind, err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, status, kind, err.Error())
		return
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if len(req.Messages) == 0 || (pt.turnIn.messagesPrompt == "" && len(pt.turnIn.fullMedia) == 0) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request carries no messages")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
	defer cancel()
	emitThinking := req.Thinking != nil && req.Thinking.Type != "disabled" && req.Thinking.Display != "omitted"
	id := "msg_" + randHex(12)

	if req.Stream {
		turn := newStreamTurn(w, id, req.Model, pt.turnIn.toolTag, pt.allowed, req.StopSequences, emitThinking, pt.disableParallel, pt.hasJSONSchema)
		var (
			stopReason string
			stopSeq    any
		)
		res, err := s.runner.run(ctx, s.Agy, pt.turnIn, turn.thought, turn.delta, turn.isStopped, turn.ping, func(res Result) ([32]byte, bool) {
			if res.ContextWindow > 0 {
				s.recordContextWindow(pt.turnIn.model, res.ContextWindow)
			}
			stopReason, stopSeq = turn.finishBlocks(res)
			return messageDigest(message{Role: "assistant", Content: turn.emitted}), !turn.stopped && !turn.droppedExtraTool && !turn.parser.droppedUnclosedTag
		})
		if err != nil {
			turn.fail(err)
			return
		}
		turn.finishMessage(res, stopReason, stopSeq)
		return
	}

	var respMsg map[string]any
	_, err = s.runner.run(ctx, s.Agy, pt.turnIn, nil, nil, nil, nil, func(res Result) ([32]byte, bool) {
		if res.ContextWindow > 0 {
			s.recordContextWindow(pt.turnIn.model, res.ContextWindow)
		}
		var unrecordable bool
		respMsg, unrecordable = buildAnthropicMessage(id, req.Model, res, pt.turnIn.toolTag, pt.allowed, req.StopSequences, emitThinking, pt.disableParallel, pt.hasJSONSchema)
		blocks, _ := respMsg["content"].([]map[string]any)
		content := make([]any, len(blocks))
		for i, b := range blocks {
			content[i] = b
		}
		return messageDigest(message{Role: "assistant", Content: content}), !unrecordable
	})
	if err != nil {
		status, kind := classifyAgyError(err)
		writeError(w, status, kind, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, respMsg)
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
		if singleUser {
			b.WriteString(text)
			continue
		}
		if markTrailingPrefill && i == len(msgs)-1 && role == "assistant" {
			b.WriteString("<assistant_prefill>\n" + text + "\n</assistant_prefill>\n\nContinue directly from the assistant prefill above.\n\n")
			continue
		}
		b.WriteString(role + ": " + text + "\n\n")
	}
	return strings.TrimSpace(b.String()), digests, singleUser
}

// extractSystemText flattens req.System, strips per-turn billing headers, and
// omits Claude Code's built-in identity/harness blocks by default so agy's
// native system prompt governs the session (unless AppendClientSystem is set).
func extractSystemText(v any, appendClientSystem bool) string {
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
		if appendClientSystem && hasBilling {
			cleaned = util.SanitizeAntigravityText(cleaned)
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
			typ, _ := block["type"].(string)
			switch typ {
			case "text":
				if t, ok := block["text"].(string); ok {
					parts = append(parts, t)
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
				parts = append(parts, hdr.String()+body)
			case "image":
				if note, ok := attachBase64Media(block, "image", "image/png", "image", media); ok {
					parts = append(parts, note)
				} else if u := nestedString(block, "source", "url"); u != "" {
					parts = append(parts, "[image url: "+u+"]")
				} else {
					parts = append(parts, "[image omitted: base64 source required]")
				}
			case "document":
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
				parts = append(parts, body)
			case "compaction":
				if body := strings.TrimSpace(flattenContent(block["content"], media, toolNames)); body != "" {
					parts = append(parts, "[compaction summary]\n"+body)
				}
			case "thinking", "redacted_thinking":
			default:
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
			}
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSON(v)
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

var (
	termGrace       = 2 * time.Second
	killConfirm     = 1 * time.Second
	ssePingInterval = 5 * time.Second
	rateLimit429Re  = regexp.MustCompile(`\b(?:http|status|code|error|returned|got)\s*[:=]?\s*429\b|\(429\)|\b429\s*[:,-]?\s*(?:too many|rate|quota|resource)`)
)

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

func classifyAgyError(err error) (int, string) {
	if errors.Is(err, exec.ErrNotFound) {
		return http.StatusBadGateway, "api_error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "api_error"
	}
	msg := err.Error()
	if _, raw, ok := strings.Cut(msg, "AGY_ERROR:"); ok {
		var ae struct {
			ShortError string `json:"short_error"`
		}
		if json.NewDecoder(strings.NewReader(strings.TrimSpace(raw))).Decode(&ae) == nil {
			switch strings.ToUpper(ae.ShortError) {
			case "RESOURCE_EXHAUSTED":
				return http.StatusTooManyRequests, "rate_limit_error"
			case "UNAUTHENTICATED":
				return http.StatusUnauthorized, "authentication_error"
			case "PERMISSION_DENIED":
				return http.StatusForbidden, "permission_error"
			case "NOT_FOUND":
				return http.StatusNotFound, "not_found_error"
			case "INVALID_ARGUMENT":
				return http.StatusBadRequest, "invalid_request_error"
			case "UNAVAILABLE":
				return 529, "overloaded_error"
			}
		}
	}
	low := strings.ToLower(msg)
	if strings.Contains(low, "resource_exhausted") || strings.Contains(low, "quota") ||
		strings.Contains(low, "rate limit") || strings.Contains(low, "too many requests") || rateLimit429Re.MatchString(low) {
		return http.StatusTooManyRequests, "rate_limit_error"
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32602 {
		return http.StatusBadRequest, "invalid_request_error"
	}
	switch {
	case strings.Contains(low, "unauthenticated") || strings.Contains(low, "not logged in"):
		return http.StatusUnauthorized, "authentication_error"
	case strings.Contains(low, "permission_denied") || strings.Contains(low, "permission denied"):
		return http.StatusForbidden, "permission_error"
	case strings.Contains(low, "invalid_argument") || strings.Contains(low, "unknown model") ||
		strings.Contains(low, "invalid model") || strings.Contains(low, "is not available") ||
		strings.Contains(low, "is not offered for") || strings.Contains(low, "prompt is too long") ||
		strings.Contains(low, "exceed agy limit") || strings.Contains(low, "context length"):
		return http.StatusBadRequest, "invalid_request_error"
	case strings.Contains(low, "unavailable") || strings.Contains(low, "overloaded"):
		return 529, "overloaded_error"
	case errors.Is(err, errACPWorkerGone):
		return http.StatusBadGateway, "api_error"
	case strings.Contains(low, "not_found") || strings.Contains(low, "not found"):
		return http.StatusNotFound, "not_found_error"
	default:
		return http.StatusBadGateway, "api_error"
	}
}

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
	case "max_tokens", "model_context_window_exceeded":
		return upstream, nil
	case "max_turn_requests":
		if toolCount > 0 {
			return "tool_use", nil
		}
		return "pause_turn", nil
	case "refusal":
		return "refusal", nil
	}
	if toolCount > 0 {
		return "tool_use", nil
	}
	if matchedStop != "" {
		return "stop_sequence", matchedStop
	}
	return "end_turn", nil
}

func buildAnthropicMessage(id, model string, res Result, tag string, allowed map[string]bool, stops []string, emitThinking, disableParallel, stripJSONFence bool) (map[string]any, bool) {
	var (
		content          []map[string]any
		curText          strings.Builder
		toolCount        int
		droppedExtraTool bool
		matchedStop      string
	)
	if emitThinking && res.Thought != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": res.Thought, "signature": agyThoughtSignature})
	}
	flushText := func() {
		if curText.Len() == 0 {
			return
		}
		text := curText.String()
		curText.Reset()
		if stripJSONFence && toolCount == 0 {
			text = stripJSONCodeFence(text)
		}
		if toolCount > 0 && strings.TrimSpace(text) == "" {
			return
		}
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	handle := func(ev parsedEvent) {
		switch ev.kind {
		case parsedEventText:
			curText.WriteString(ev.text)
		case parsedEventTool:
			if disableParallel && toolCount > 0 {
				droppedExtraTool = true
				return
			}
			flushText()
			toolCount++
			content = append(content, map[string]any{"type": "tool_use", "id": ev.call.ID, "name": ev.call.Name, "input": ev.call.Input})
		case parsedEventStop:
			matchedStop = ev.stop
		}
	}
	p := newResponseParser(tag, allowed, stops)
	p.feed(res.Response, handle)
	p.finish(handle, res.StopReason == "max_tokens")
	flushText()
	stopReason, stopSeq := resolveStopReason(res.StopReason, toolCount, matchedStop)
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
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
	}, matchedStop != "" || droppedExtraTool || p.droppedUnclosedTag
}

const (
	blockNone = iota
	blockThinking
	blockText
)

type streamTurn struct {
	w               http.ResponseWriter
	flush           http.Flusher
	id              string
	model           string
	emitThinking    bool
	disableParallel bool
	stripJSONFence  bool
	parser          *responseParser

	msgOpen          bool
	openBlock        int
	blockIdx         int
	sawThought       bool
	sawDelta         bool
	emittedTools     int
	droppedExtraTool bool
	stopped          bool
	matchedStop      string
	lastWrite        time.Time
	postToolWS       strings.Builder
	jsonFenceBuf     strings.Builder
	jsonFenceHeld    bool
	jsonFenceDone    bool
	emitted          []any
	curText          strings.Builder
}

func newStreamTurn(w http.ResponseWriter, id, model, tag string, allowed map[string]bool, stops []string, emitThinking, disableParallel, stripJSONFence bool) *streamTurn {
	flush, _ := w.(http.Flusher)
	return &streamTurn{
		w:               w,
		flush:           flush,
		id:              id,
		model:           model,
		emitThinking:    emitThinking,
		disableParallel: disableParallel,
		stripJSONFence:  stripJSONFence,
		parser:          newResponseParser(tag, allowed, stops),
		lastWrite:       time.Now(),
	}
}

func (s *streamTurn) send(event string, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	s.lastWrite = time.Now()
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
	if s.openBlock == blockThinking {
		s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
			"delta": map[string]any{"type": "signature_delta", "signature": agyThoughtSignature}})
	} else if s.openBlock == blockText && s.curText.Len() > 0 {
		s.emitted = append(s.emitted, map[string]any{"type": "text", "text": s.curText.String()})
		s.curText.Reset()
	}
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIdx})
	s.openBlock = blockNone
	s.blockIdx++
}

func (s *streamTurn) openKind(kind int, block map[string]any) {
	s.beginMessage()
	if s.openBlock == kind {
		return
	}
	s.closeBlock()
	s.openBlock = kind
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": s.blockIdx, "content_block": block})
}

func (s *streamTurn) isStopped() bool { return s.stopped }

func (s *streamTurn) thought(chunk string) {
	if !s.emitThinking || chunk == "" || s.stopped {
		return
	}
	s.sawThought = true
	s.openKind(blockThinking, map[string]any{"type": "thinking", "thinking": ""})
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "thinking_delta", "thinking": chunk}})
}

func (s *streamTurn) writeText(text string) {
	if text == "" {
		return
	}
	s.openKind(blockText, map[string]any{"type": "text", "text": ""})
	s.curText.WriteString(text)
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": text}})
}

func (s *streamTurn) flushJSONFence(strip bool) {
	if s.jsonFenceBuf.Len() == 0 {
		return
	}
	text := s.jsonFenceBuf.String()
	s.jsonFenceBuf.Reset()
	if strip {
		text = stripJSONCodeFence(text)
	}
	s.writeText(text)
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
	if s.stripJSONFence && !s.jsonFenceDone && s.emittedTools == 0 {
		s.jsonFenceBuf.WriteString(text)
		if s.jsonFenceHeld {
			return
		}
		trimmed := strings.TrimLeft(text, " \t\r\n")
		if trimmed == "" {
			return
		}
		if trimmed[0] == '`' {
			s.jsonFenceHeld = true
			return
		}
		s.jsonFenceDone = true
		s.flushJSONFence(false)
		return
	}
	s.writeText(text)
}

func (s *streamTurn) emitToolCall(c toolCall) {
	if s.disableParallel && s.emittedTools > 0 {
		s.droppedExtraTool = true
		return
	}
	if s.jsonFenceBuf.Len() > 0 {
		s.jsonFenceDone = true
		s.flushJSONFence(false)
	}
	s.beginMessage()
	s.closeBlock()
	s.postToolWS.Reset()
	s.emittedTools++
	idx := s.blockIdx
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": idx,
		"content_block": map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": map[string]any{}}})
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": string(c.Input)}})
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	s.blockIdx++

	var parsed any = map[string]any{}
	if json.Unmarshal(c.Input, &parsed) != nil {
		parsed = map[string]any{}
	}
	s.emitted = append(s.emitted, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": parsed})
}

func (s *streamTurn) handleEvent(ev parsedEvent) {
	switch ev.kind {
	case parsedEventText:
		s.emitText(ev.text)
	case parsedEventTool:
		s.emitToolCall(ev.call)
	case parsedEventStop:
		s.stopped = true
		s.matchedStop = ev.stop
	}
}

func (s *streamTurn) ping() {
	if s.msgOpen && !s.stopped && ssePingInterval > 0 && time.Since(s.lastWrite) >= ssePingInterval {
		s.send("ping", map[string]any{"type": "ping"})
	}
}

func (s *streamTurn) delta(text string) {
	if text == "" || s.stopped {
		return
	}
	s.sawDelta = true
	s.parser.feed(text, s.handleEvent)
	if s.parser.inTag && ssePingInterval > 0 && time.Since(s.lastWrite) >= ssePingInterval {
		s.beginMessage()
		s.send("ping", map[string]any{"type": "ping"})
	}
}

func (s *streamTurn) finishBlocks(res Result) (string, any) {
	if !s.sawThought && s.emitThinking && res.Thought != "" {
		s.thought(res.Thought)
	}
	if !s.sawDelta && res.Response != "" {
		s.parser.feed(res.Response, s.handleEvent)
	}
	s.parser.finish(s.handleEvent, res.StopReason == "max_tokens")
	s.flushJSONFence(s.stripJSONFence && s.emittedTools == 0)
	stopReason, stopSeq := resolveStopReason(res.StopReason, s.emittedTools, s.matchedStop)
	if s.blockIdx == 0 && s.openBlock == blockNone {
		s.openKind(blockText, map[string]any{"type": "text", "text": ""})
	}
	s.closeBlock()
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

func (s *streamTurn) fail(err error) {
	status, kind := classifyAgyError(err)
	if !s.msgOpen {
		writeError(s.w, status, kind, err.Error())
		return
	}
	s.send("error", map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": err.Error()}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, kind, msg string) {
	if (status == http.StatusTooManyRequests || status == 529) && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", "5")
	}
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "0"
	}
	return hex.EncodeToString(b)
}
