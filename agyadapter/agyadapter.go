// Package agyadapter serves the Anthropic Messages API from the Antigravity
// `agy` CLI, so a ccmorph profile can route Claude Code, the router and Remote
// Control at agy with full tool calling, effort, token counting, streaming,
// error mapping, and model-catalogue caching.
//
// Every HTTP request runs over `agy acp --stdio` as native ACP JSON-RPC turns
// (including multimodal images and binary documents). agy's answer becomes an
// Anthropic message (with tool_use blocks when the caller supplied tools). A
// streaming client reads agy's own deltas as they are written; its terminal
// result closes the stream with the turn's usage.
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
	"maps"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// Model is one row of `agy models` in the listing's own shape: the id a
// request names, its display name, the endpoint this adapter serves, and the
// observed context window once reported by ACP usage_update.size.
type Model struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	ContextWindow      int      `json:"context_window,omitempty"`
}

// Result is the terminal result event of one agy turn.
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

// Server answers Anthropic requests from agy turns. Agy is the CLI to run,
// Key (when set) must match the caller's x-api-key or bearer token, WorkDir
// (when set) isolates agy's working directory from the bridge daemon,
// SessionStorePath persists opaque session metadata across restarts, and
// AppendClientSystem opts out of native agy system-prompt mode by forwarding
// Claude Code's built-in identity and harness prompt blocks verbatim.
type Server struct {
	Agy                string
	Key                string
	WorkDir            string
	ModelsTTL          time.Duration
	SessionStorePath   string
	PathLog            io.Writer
	BinaryID           string
	AppendClientSystem bool

	mu                 sync.Mutex
	cachedModels       []Model
	knownModels        map[string]bool
	effortVariants     map[string]string // effort-suffixed model ID -> bare base ID
	modelsAt           time.Time
	modelsInflight     chan struct{}
	modelWindows       map[string]int
	modelWindowsLoaded bool
	modelWindowsPath   string
	modelWindowsSaveMu sync.Mutex

	pool acpPool

	inFlight   atomic.Int64
	lastActive atomic.Int64
}

func (s *Server) touchActivity() {
	s.lastActive.Store(time.Now().UnixNano())
}

// Activity returns the count of active non-health requests and the last
// recorded activity timestamp (falling back to zero time if none yet).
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

// Prewarm boots the shared multiplexed ACP client through initialize and a
// warm-up session/new so the first user turn avoids agy's cold start.
func (s *Server) Prewarm(ctx context.Context) {
	s.pool.prewarm(ctx, s.Agy, s.WorkDir)
}

// BeginShutdown marks the server as shutting down so cancelled turns skip
// best-effort per-session session/close RPCs ahead of Close() reaping agy.
func (s *Server) BeginShutdown() {
	s.pool.shuttingDown.Store(true)
}

// Close shuts down the shared ACP client process owned by this Server.
func (s *Server) Close() {
	s.pool.closeAll()
}

func (s *Server) modelWindowsCachePath() string {
	if s.SessionStorePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.SessionStorePath), ".agy-model-windows.json")
}

func (s *Server) loadModelWindowsLocked() {
	path := s.modelWindowsCachePath()
	if path == "" || (s.modelWindowsLoaded && s.modelWindowsPath == path) {
		return
	}
	s.modelWindowsLoaded = true
	s.modelWindowsPath = path
	raw, err := paths.ReadRegularFile(path)
	if err != nil {
		return
	}
	var disk map[string]int
	if err := json.Unmarshal(raw, &disk); err != nil || len(disk) == 0 {
		return
	}
	if s.modelWindows == nil {
		s.modelWindows = make(map[string]int, len(disk))
	}
	for k, v := range disk {
		if k != "" && v > 0 && s.modelWindows[k] == 0 {
			s.modelWindows[k] = v
		}
	}
}

func (s *Server) saveModelWindows(path string, snap map[string]int) {
	if path == "" || len(snap) == 0 {
		return
	}
	s.modelWindowsSaveMu.Lock()
	defer s.modelWindowsSaveMu.Unlock()
	merged := make(map[string]int, len(snap))
	if raw, err := paths.ReadRegularFile(path); err == nil {
		var disk map[string]int
		if json.Unmarshal(raw, &disk) == nil {
			for k, v := range disk {
				if k != "" && v > 0 {
					merged[k] = v
				}
			}
		}
	}
	for k, v := range snap {
		if k != "" && v > 0 {
			merged[k] = v
		}
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return
	}
	_ = paths.AtomicWrite(paths.WriteIn{
		Path:  path,
		Temp:  ".agy-model-windows-*.tmp",
		Data:  data,
		Mode:  0o600,
		Mkdir: 0o700,
	})
}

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
	s.loadModelWindowsLocked()
	if s.modelWindows == nil {
		s.modelWindows = make(map[string]int)
	}
	changed := s.modelWindows[model] != size
	s.modelWindows[model] = size
	if base, ok := s.effortVariantBaseLocked(model); ok && s.modelWindows[base] == 0 {
		s.modelWindows[base] = size
		changed = true
	}
	var (
		path string
		snap map[string]int
	)
	if changed {
		path = s.modelWindowsCachePath()
		if path != "" {
			snap = maps.Clone(s.modelWindows)
		}
	}
	s.mu.Unlock()
	if path != "" {
		s.saveModelWindows(path, snap)
	}
}

func (s *Server) applyContextWindowsLocked(rows []Model) []Model {
	s.loadModelWindowsLocked()
	out := make([]Model, len(rows))
	copy(out, rows)
	if len(s.modelWindows) == 0 {
		return out
	}
	for i := range out {
		if w := s.modelWindows[out[i].ID]; w > 0 {
			out[i].ContextWindow = w
		} else if base, ok := s.effortVariantBaseLocked(out[i].ID); ok {
			if w := s.modelWindows[base]; w > 0 {
				out[i].ContextWindow = w
			}
		}
	}
	return out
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
		if s.BinaryID != "" {
			w.Header().Set(util.CoreIdentityHeader, s.BinaryID)
			w.Header().Set(util.DriverIdentityHeader, s.BinaryID)
		}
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

// authorized is whether the caller may use this endpoint: an empty Key keeps
// the endpoint open (a loopback test server), a set Key is required on every
// request as either header Anthropic clients send.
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

// loadModels returns the cached catalogue while fresh, coalescing concurrent
// cold refreshes into one `agy models` invocation.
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
			// Also expose each effort-suffixed family's bare base id when the
			// display name carries a matching "(<Level>)" label or multiple
			// effort variants share that base id, so standalone "-max" models
			// are never split into bogus bare ids.
			for _, m := range list {
				base, ok := util.AgyEffortVariantBase(m, counts)
				if !ok {
					continue
				}
				effortVariants[m.ID] = base
				if knownModels[base] {
					continue
				}
				knownModels[base] = true
				rows = append(rows, newAgyModelRow(base, util.StripAgyEffortLabel(m.Name)))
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
	if s.BinaryID != "" {
		w.Header().Set(util.CoreIdentityHeader, s.BinaryID)
		w.Header().Set(util.DriverIdentityHeader, s.BinaryID)
	}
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
		if rows[i].ID == id {
			matched = &rows[i]
			break
		}
	}
	if matched == nil && trimmed != id {
		for i := range rows {
			if rows[i].ID == trimmed {
				matched = &rows[i]
				break
			}
		}
	}
	if matched == nil {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found: "+id)
		return
	}
	if s.BinaryID != "" {
		w.Header().Set(util.CoreIdentityHeader, s.BinaryID)
		w.Header().Set(util.DriverIdentityHeader, s.BinaryID)
	}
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
	_, fixed := util.StripAgyEffortSuffix(model)
	return resolveEffortWithFixed(req, fixed)
}

func resolveEffortWithFixed(req messagesRequest, fixedEffortModel bool) string {
	// Effort-suffixed agy model ids already fix the tier; agy rejects combining
	// them with a conflicting --effort / thought_level setting.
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
	if req.Thinking != nil {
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
	model           string
	effort          string
	fp              [32]byte
	baseSys         string
	sys             string
	toolFooter      string
	toolChoiceNote  string
	messagesPrompt  string
	prompt          string
	tag             string
	tools           []toolDef
	toolDigests     map[string][32]byte
	allowed         map[string]bool
	hasActiveTools  bool
	disableParallel bool
	hasJSONSchema   bool
	cliJSONSchema   string
	media           []mediaAttachment
	msgHashes       [][32]byte
}

func (pt preparedTurn) sessionConfig() sessionConfig {
	return sessionConfig{
		fingerprint: pt.fp,
		effort:      pt.effort,
		hasTools:    pt.hasActiveTools,
		toolTag:     pt.tag,
		toolDigests: pt.toolDigests,
	}
}

func (s *Server) buildMessagesPrompt(req messagesRequest) (preparedTurn, error) {
	tools, allowed, effectiveChoice, err := resolveActiveTools(req.Tools, req.ToolChoice)
	if err != nil {
		return preparedTurn{}, err
	}
	s.pool.store.setPath(s.SessionStorePath)
	model := modelid.TrimWindowMarker(req.Model)
	effort := resolveEffortWithFixed(req, s.isFixedEffortModel(model))
	var pt preparedTurn
	pt.model = model
	pt.effort = effort
	pt.tools = tools
	pt.toolDigests = buildToolDigests(tools)
	pt.allowed = allowed
	pt.disableParallel = effectiveChoice != nil && effectiveChoice.DisableParallelToolUse
	schema := resolveJSONSchema(req)
	pt.hasJSONSchema = schema != ""
	pt.baseSys = extractSystemText(req.System, s.AppendClientSystem)
	// Flatten messages once before selecting the tool tag so we can look up any
	// persisted session's tool_tag across bridge restarts without flattening twice.
	bare, media, msgHashes, singleUser := flattenMessages(req.Messages, nil)
	pt.messagesPrompt = bare
	pt.media = media
	pt.msgHashes = msgHashes
	if len(tools) > 0 {
		if schema != "" {
			pt.baseSys = appendPromptBlock(pt.baseSys, jsonSchemaInstruction(schema, true))
		}
		pt.hasActiveTools = true
		pt.fp = acpSessionFingerprint(model, pt.cliJSONSchema, pt.baseSys)
		if tag := s.pool.store.preferredToolTag(sessionMatchQuery{
			cfg:       pt.sessionConfig(),
			tools:     tools,
			msgHashes: msgHashes,
		}); tag != "" {
			pt.tag = tag
		} else {
			pt.tag = newToolTag()
		}
		pt.sys = appendPromptBlock(formatToolInstructions(pt.tag, tools), pt.baseSys)
		pt.toolFooter = formatToolFooter(pt.tag, tools)
		pt.toolChoiceNote = toolChoiceRule(effectiveChoice)
	} else {
		pt.cliJSONSchema = schema
		if len(req.Tools) > 0 && effectiveChoice != nil && effectiveChoice.Type == "none" {
			const noToolsNote = "Do not invoke any tools (neither client tools nor your own built-in tools); answer in plain text only."
			pt.baseSys = appendPromptBlock(noToolsNote, pt.baseSys)
		}
		pt.sys = pt.baseSys
		pt.fp = acpSessionFingerprint(model, pt.cliJSONSchema, pt.baseSys)
	}
	pt.prompt = formatFullPrompt(pt.sys, pt.messagesPrompt, singleUser)
	fullFooter := appendPromptBlock(pt.toolFooter, pt.toolChoiceNote)
	if fullFooter != "" {
		if pt.prompt != "" {
			pt.prompt += "\n\n" + fullFooter
		}
		if pt.messagesPrompt != "" {
			pt.messagesPrompt += "\n\n" + fullFooter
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

// decodeRequestJSON reads an Anthropic JSON request body, transparently
// decompressing Content-Encoding: gzip / x-gzip / deflate (matching the codings
// agentproxy preserves and re-encodes for Remote Control) under maxRequestBytes.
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
	if est, ok := s.pool.store.estimateCalibrated(pt, req.Messages); ok {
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
	if status, kind, err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, status, kind, err.Error())
		return
	}
	pt, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if len(req.Messages) == 0 || (pt.messagesPrompt == "" && len(pt.media) == 0) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request carries no messages")
		return
	}
	opts := agyOpts{
		model:      pt.model,
		effort:     pt.effort,
		jsonSchema: pt.cliJSONSchema,
		workDir:    s.WorkDir,
	}
	turnIn := acpTurnInput{
		opts:           opts,
		cfg:            pt.sessionConfig(),
		sys:            pt.sys,
		messagesPrompt: pt.messagesPrompt,
		fullPrompt:     pt.prompt,
		fullMedia:      pt.media,
		tools:          pt.tools,
		msgHashes:      pt.msgHashes,
		messages:       req.Messages,
		toolFooter:     pt.toolFooter,
		toolChoiceNote: pt.toolChoiceNote,
		pathLog:        s.PathLog,
	}
	ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
	defer cancel()
	emitThinking := req.Thinking != nil && req.Thinking.Type != "disabled" && req.Thinking.Display != "omitted"
	id := "msg_" + randHex(12)
	if req.Stream {
		// One event stream written as agy produces the answer: thinking streams
		// live via thinking_delta, prose streams live, and tool calls buffer
		// until </tag> so only validated tool_use blocks are emitted (with
		// periodic SSE ping keepalives while buffering large arguments).
		turn := newStreamTurn(w, id, req.Model, pt.tag, pt.allowed, req.StopSequences, emitThinking)
		turn.disableParallel = pt.disableParallel
		turn.stripJSONFence = pt.hasJSONSchema
		var (
			stopReason string
			stopSeq    any
		)
		res, err := s.pool.run(ctx, s.Agy, turnIn, turn.thought, turn.delta, turn.isStopped, turn.ping, func(res Result) ([32]byte, bool) {
			if res.ContextWindow > 0 {
				s.recordContextWindow(pt.model, res.ContextWindow)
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
	_, err = s.pool.run(ctx, s.Agy, turnIn, nil, nil, nil, nil, func(res Result) ([32]byte, bool) {
		if res.ContextWindow > 0 {
			s.recordContextWindow(pt.model, res.ContextWindow)
		}
		var unrecordable bool
		respMsg, unrecordable = buildAnthropicMessageWithToolsOpts(id, req.Model, res, pt.tag, pt.allowed, req.StopSequences, emitThinking, pt.disableParallel, pt.hasJSONSchema)
		blocks, _ := respMsg["content"].([]map[string]any)
		return assistantBlocksDigest(blocks), !unrecordable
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

// flattenMessageSlice renders msgs into text while appending extracted base64
// media to *media (when non-nil). When allowSingleUserBare is true and msgs is
// one user turn, the leading "user: " prefix is omitted; seeded transcripts
// pass false so role labels stay explicit and deterministic across resume/fork.
// When markTrailingPrefill is true and the final message has role "assistant",
// it is wrapped as an explicit <assistant_prefill> continuation cue instead of
// an already-completed history line.
func flattenMessageSlice(msgs []message, media *[]mediaAttachment, toolNames map[string]string, allowSingleUserBare, markTrailingPrefill bool) (string, [][32]byte, bool) {
	var (
		b       strings.Builder
		digests [][32]byte
	)
	if toolNames == nil && allowSingleUserBare {
		digests = make([][32]byte, len(msgs), len(msgs)+1)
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
			b.WriteString(formatAssistantPrefill(text) + "\n\n")
			continue
		}
		b.WriteString(role + ": " + text + "\n\n")
	}
	return strings.TrimSpace(b.String()), digests, singleUser
}

func formatAssistantPrefill(text string) string {
	return "<assistant_prefill>\n" + text + "\n</assistant_prefill>\n\n" + assistantPrefillCue
}

// flattenMessages flattens msgs once into the bare messages-only prompt, any
// extracted media attachments, per-message SHA-256 digests (computed only when
// toolNames is nil), and whether msgs is a single user turn.
func flattenMessages(msgs []message, toolNames map[string]string) (bare string, media []mediaAttachment, digests [][32]byte, singleUser bool) {
	bare, digests, singleUser = flattenMessageSlice(msgs, &media, toolNames, true, true)
	return bare, media, digests, singleUser
}

// extractSystemText flattens req.System while stripping Claude Code's per-turn
// x-anthropic-billing-header block (which rotates cch=/cc_turn_index= on every
// request and has no meaning to agy, otherwise breaking stateful continuation).
//
// When appendClientSystem is false (the default), Claude Code's built-in client
// identity and harness system prompt blocks are omitted so agy's own native
// system prompt governs the agent without conflicting identities or duplicate
// instructions. Custom system prompts (e.g. --system-prompt, compaction, custom
// subagents, or non-Claude-Code API callers) and all user context in messages
// (CLAUDE.md, AGENTS.md, skills, MCP instructions) remain intact.
func extractSystemText(v any, appendClientSystem bool) string {
	blocks, isSlice := v.([]any)
	if !isSlice {
		return stripBillingHeaderLines(textOf(v))
	}
	rawTexts := make([]string, 0, len(blocks))
	hasBillingHeader := false
	for _, blk := range blocks {
		t := textOf([]any{blk})
		if strings.Contains(t, "x-anthropic-billing-header:") {
			hasBillingHeader = true
		}
		rawTexts = append(rawTexts, t)
	}
	kept := make([]string, 0, len(rawTexts))
	for _, t := range rawTexts {
		cleaned := stripBillingHeaderLines(t)
		if cleaned == "" {
			continue
		}
		if !appendClientSystem && hasBillingHeader && (isClaudeCodeIdentityBlock(cleaned) || isClaudeCodeHarnessBlock(cleaned)) {
			continue
		}
		if appendClientSystem && hasBillingHeader {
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

func isClaudeCodeIdentityBlock(s string) bool {
	if len(s) >= 300 || strings.ContainsRune(s, '\n') {
		return false
	}
	return strings.HasPrefix(s, "You are Claude Code") || strings.HasPrefix(s, "You are a Claude agent")
}

func isClaudeCodeHarnessBlock(s string) bool {
	if strings.Contains(s, "\n# Harness\n") {
		return true
	}
	if !strings.HasPrefix(s, "You are an interactive agent") || len(s) <= 500 {
		return false
	}
	return strings.Contains(s, "# Environment") ||
		strings.Contains(s, "# Context management") ||
		strings.Contains(s, "# Memory") ||
		strings.Contains(s, "Output Style") ||
		strings.Contains(s, "# Using your tools") ||
		strings.Contains(s, "# Doing tasks")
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

// textOf flattens an Anthropic system value or message content — a string, or
// content blocks a client sent — into text. Prior tool_use and tool_result
// blocks preserve their names, ids, error status, and arguments so multi-turn
// tool loops stay coherent across requests.
func textOf(v any) string {
	return flattenContent(v, nil, nil)
}

// flattenContent renders Anthropic system or message content into text. Prior
// tool calls stay prose records ("[tool call ...]"); the seeded/handoff
// preamble tells the model those lines are history, never invocations. Unknown
// non-thinking blocks leave an explicit omission marker instead of evaporating,
// so a message whose blocks are all unsupported never becomes an empty request.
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
				parts = append(parts, "[unknown content block omitted: not an object]")
				continue
			}
			switch block["type"] {
			case "text":
				if t, ok := block["text"].(string); ok {
					parts = append(parts, t)
				} else {
					parts = append(parts, "[text content block omitted: text is not a string]")
				}
			case "tool_reference":
				if name, ok := block["tool_name"].(string); ok && name != "" {
					parts = append(parts, "[tool reference "+name+"]")
				} else {
					parts = append(parts, "[tool reference omitted: missing tool_name]")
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
				if nestedString(block, "source", "type") == "url" {
					if u := nestedString(block, "source", "url"); u != "" {
						parts = append(parts, "[image url: "+u+"]")
						continue
					}
				}
				if mt := nestedString(block, "source", "media_type"); mt != "" {
					parts = append(parts, "[image ("+mt+") omitted: base64 source required]")
				} else {
					parts = append(parts, "[image omitted: base64 source required]")
				}
			case "document":
				prefix := formatDocumentHeader(block)
				var body string
				switch nestedString(block, "source", "type") {
				case "text":
					body = nestedString(block, "source", "data")
					if body == "" && prefix == "" {
						body = "[empty text document]"
					}
				case "content":
					if src, ok := block["source"].(map[string]any); ok {
						body = flattenContent(src["content"], media, toolNames)
					}
				case "url":
					if u := nestedString(block, "source", "url"); u != "" {
						body = "[document url: " + u + "]"
					} else {
						body = "[document omitted: url source missing url]"
					}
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
			case "compaction":
				body := strings.TrimSpace(flattenContent(block["content"], media, toolNames))
				if body != "" {
					parts = append(parts, "[compaction summary]\n"+body)
				} else {
					parts = append(parts, "[compaction content block omitted: empty content]")
				}
			case "thinking", "redacted_thinking":
				// Internal model reasoning from an earlier turn is not replayed
				// as user-visible prompt prose.
			default:
				typ, _ := block["type"].(string)
				switch {
				case typ == "":
					parts = append(parts, "[unknown content block omitted: missing type]")
				case strings.HasSuffix(typ, "_tool_use"):
					name, _ := block["name"].(string)
					id, _ := block["id"].(string)
					srv, _ := block["server_name"].(string)
					var hdr strings.Builder
					hdr.WriteString("[" + typ)
					if name != "" {
						hdr.WriteString(" " + name)
					}
					if srv != "" {
						hdr.WriteString(" server=" + srv)
					}
					if id != "" {
						hdr.WriteString(" id=" + id)
					}
					if args := compactJSON(block["input"]); args != "" {
						hdr.WriteString(" " + args)
					}
					hdr.WriteString("]")
					parts = append(parts, hdr.String())
				case strings.HasSuffix(typ, "_tool_result"):
					id, _ := block["tool_use_id"].(string)
					isErr, _ := block["is_error"].(bool)
					body := flattenContent(block["content"], media, toolNames)
					name := ""
					if id != "" && len(toolNames) > 0 {
						name = toolNames[id]
					}
					var hdr strings.Builder
					hdr.WriteString("[" + typ)
					if name != "" {
						hdr.WriteString(" " + name)
					}
					if id != "" {
						hdr.WriteString(" tool_use_id=" + id)
					}
					if isErr {
						hdr.WriteString(" is_error=true")
					}
					hdr.WriteString("]")
					if body != "" {
						parts = append(parts, hdr.String()+" "+body)
					} else {
						parts = append(parts, hdr.String())
					}
				default:
					if t, ok := block["text"].(string); ok && t != "" {
						parts = append(parts, "["+typ+"] "+t)
					} else if c, ok := block["content"]; ok && c != nil {
						if body := strings.TrimSpace(flattenContent(c, media, toolNames)); body != "" {
							parts = append(parts, "["+typ+"] "+body)
						} else {
							parts = append(parts, "["+typ+" "+boundedCompactJSON(block, 4096)+"]")
						}
					} else {
						parts = append(parts, "["+typ+" "+boundedCompactJSON(block, 4096)+"]")
					}
				}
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

func boundedCompactJSON(v any, maxBytes int) string {
	s := compactJSON(v)
	if maxBytes > 0 && len(s) > maxBytes {
		return s[:maxBytes] + "..."
	}
	return s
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
// before returning: if any descendant survived SIGTERM past termGrace, it
// escalates the whole group to SIGKILL and waits for ESRCH.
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

var rateLimit429Re = regexp.MustCompile(`\b(?:http|status|code|error|returned|got)\s*[:=]?\s*429\b|\(429\)|\b429\s*[:,-]?\s*(?:too many|rate|quota|resource)`)

// classifyAgyError maps agy CLI error text and AGY_ERROR JSON codes to the
// matching Anthropic HTTP status and error type so Claude Code handles rate
// limits, auth expiry, permissions, bad models, and overload with its native
// behavior.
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
	if strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "quota reached") ||
		strings.Contains(low, "quota exhausted") ||
		strings.Contains(low, "quota exceeded") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "too many requests") ||
		rateLimit429Re.MatchString(low) {
		return http.StatusTooManyRequests, "rate_limit_error"
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32602 {
		return http.StatusBadRequest, "invalid_request_error"
	}
	switch {
	case strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "not logged in"):
		return http.StatusUnauthorized, "authentication_error"
	case strings.Contains(low, "permission_denied") ||
		strings.Contains(low, "permission denied"):
		return http.StatusForbidden, "permission_error"
	case strings.Contains(low, "invalid_argument") ||
		strings.Contains(low, "unknown model") ||
		strings.Contains(low, "invalid model") ||
		strings.Contains(low, "is not available") ||
		strings.Contains(low, "is not offered for") ||
		strings.Contains(low, "has no \"") ||
		strings.Contains(low, "prompt is too long") ||
		strings.Contains(low, "exceed agy limit") ||
		strings.Contains(low, "context length"):
		return http.StatusBadRequest, "invalid_request_error"
	case strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded"):
		return 529, "overloaded_error"
	case errors.Is(err, errACPWorkerGone):
		return http.StatusBadGateway, "api_error"
	case strings.Contains(low, "not_found") ||
		strings.Contains(low, "not found"):
		return http.StatusNotFound, "not_found_error"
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

func mapUpstreamStopReason(upstream string) string {
	switch upstream {
	case "max_tokens":
		return "max_tokens"
	case "max_turn_requests":
		return "pause_turn"
	case "model_context_window_exceeded":
		return "model_context_window_exceeded"
	case "refusal":
		return "refusal"
	default:
		return "end_turn"
	}
}

func anthropicMessageWithTools(id, model string, res Result, tag string, allowed map[string]bool, stops []string, emitThinking bool) map[string]any {
	msg, _ := buildAnthropicMessageWithToolsOpts(id, model, res, tag, allowed, stops, emitThinking, false, false)
	return msg
}

func buildAnthropicMessageWithTools(id, model string, res Result, tag string, allowed map[string]bool, stops []string, emitThinking bool) (map[string]any, bool) {
	return buildAnthropicMessageWithToolsOpts(id, model, res, tag, allowed, stops, emitThinking, false, false)
}

func buildAnthropicMessageWithToolsOpts(id, model string, res Result, tag string, allowed map[string]bool, stops []string, emitThinking, disableParallel, stripJSONFence bool) (map[string]any, bool) {
	var (
		content          []map[string]any
		curText          strings.Builder
		postToolWS       strings.Builder
		hasTextOpen      bool
		toolCount        int
		droppedExtraTool bool
		matchedStop      string
	)
	if emitThinking && res.Thought != "" {
		content = append(content, map[string]any{
			"type":      "thinking",
			"thinking":  res.Thought,
			"signature": agyThoughtSignature,
		})
	}
	flushText := func() {
		if hasTextOpen {
			text := curText.String()
			if stripJSONFence && toolCount == 0 {
				text = stripJSONCodeFence(text)
			}
			content = append(content, map[string]any{"type": "text", "text": text})
			curText.Reset()
			hasTextOpen = false
		}
	}
	handle := func(ev parsedEvent) {
		switch ev.kind {
		case parsedEventText:
			text := ev.text
			if text == "" {
				return
			}
			if toolCount > 0 && !hasTextOpen {
				if strings.TrimSpace(text) == "" {
					postToolWS.WriteString(text)
					return
				}
				if postToolWS.Len() > 0 {
					text = postToolWS.String() + text
					postToolWS.Reset()
				}
			}
			hasTextOpen = true
			curText.WriteString(text)
		case parsedEventTool:
			if disableParallel && toolCount > 0 {
				droppedExtraTool = true
				return
			}
			flushText()
			postToolWS.Reset()
			toolCount++
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    ev.call.ID,
				"name":  ev.call.Name,
				"input": ev.call.Input,
			})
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

var ssePingInterval = 5 * time.Second

// streamTurn writes one Anthropic event stream as agy produces the turn. Its
// headers go out with the first emitted block, so a turn that fails before
// writing anything still answers as a normal JSON error with the right status.
// Thinking chunks stream via thinking_delta, prose streams via text_delta, and
// tool calls are parsed by the same incremental responseParser used for batch
// responses (emitting periodic SSE ping keepalives while buffering inside <tag>).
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

	postToolWS    strings.Builder
	jsonFenceBuf  strings.Builder
	jsonFenceHeld bool
	jsonFenceDone bool

	// Emitted non-thinking content blocks recorded so stateful ACP session
	// tracking computes the exact assistant message digest Claude Code echoes
	// back on the next turn.
	emitted []any
	curText strings.Builder
}

func newStreamTurn(w http.ResponseWriter, id, model, tag string, allowed map[string]bool, stops []string, emitThinking bool) *streamTurn {
	flush, _ := w.(http.Flusher)
	return &streamTurn{
		w:            w,
		flush:        flush,
		id:           id,
		model:        model,
		emitThinking: emitThinking,
		parser:       newResponseParser(tag, allowed, stops),
		lastWrite:    time.Now(),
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
	switch s.openBlock {
	case blockThinking:
		s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
			"delta": map[string]any{"type": "signature_delta", "signature": agyThoughtSignature}})
	case blockText:
		if s.curText.Len() > 0 {
			s.emitted = append(s.emitted, map[string]any{"type": "text", "text": s.curText.String()})
			s.curText.Reset()
		}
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

func (s *streamTurn) isStopped() bool {
	return s.stopped
}

func (s *streamTurn) thought(chunk string) {
	if !s.emitThinking || chunk == "" || s.stopped {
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

func (s *streamTurn) writeTextDelta(text string) {
	if text == "" {
		return
	}
	s.openTextBlock()
	s.curText.WriteString(text)
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": text}})
}

func (s *streamTurn) flushJSONFenceBuf(strip bool) {
	if s.jsonFenceBuf.Len() == 0 {
		return
	}
	text := s.jsonFenceBuf.String()
	s.jsonFenceBuf.Reset()
	if strip {
		text = stripJSONCodeFence(text)
	}
	s.writeTextDelta(text)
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
			// Might be an outer ```json ... ``` fence; hold until finishBlocks.
			s.jsonFenceHeld = true
			return
		}
		s.jsonFenceDone = true
		s.flushJSONFenceBuf(false)
		return
	}
	s.writeTextDelta(text)
}

func (s *streamTurn) emitToolCall(c toolCall) {
	if s.disableParallel && s.emittedTools > 0 {
		s.droppedExtraTool = true
		return
	}
	if s.jsonFenceBuf.Len() > 0 {
		s.jsonFenceDone = true
		s.flushJSONFenceBuf(false)
	}
	s.beginMessage()
	s.closeBlock()
	s.postToolWS.Reset()
	s.emittedTools++
	idx := s.blockIdx
	s.send("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": idx,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    c.ID,
			"name":  c.Name,
			"input": map[string]any{},
		},
	})
	s.send("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": idx,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": string(c.Input),
		},
	})
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	s.blockIdx++

	var parsed any = map[string]any{}
	if json.Unmarshal(c.Input, &parsed) != nil {
		parsed = map[string]any{}
	}
	s.emitted = append(s.emitted, map[string]any{
		"type":  "tool_use",
		"id":    c.ID,
		"name":  c.Name,
		"input": parsed,
	})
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

// ping emits an SSE keepalive frame once the stream has already opened (after
// message_start) if no bytes were written within ssePingInterval. It never opens
// headers prematurely so pre-stream HTTP 429/400 errors stay intact for proxy
// quota fallback.
func (s *streamTurn) ping() {
	if !s.msgOpen || s.stopped || ssePingInterval <= 0 {
		return
	}
	if time.Since(s.lastWrite) >= ssePingInterval {
		s.send("ping", map[string]any{"type": "ping"})
	}
}

func (s *streamTurn) delta(text string) {
	if text == "" || s.stopped {
		return
	}
	s.sawDelta = true
	s.parser.feed(text, s.handleEvent)
	// Keep SSE connections alive while buffering a large tool payload inside <tag>.
	if s.parser.inTag && ssePingInterval > 0 && time.Since(s.lastWrite) >= ssePingInterval {
		s.beginMessage()
		s.send("ping", map[string]any{"type": "ping"})
	}
}

func (s *streamTurn) finishBlocks(res Result) (stopReason string, stopSeq any) {
	if !s.sawThought && s.emitThinking && res.Thought != "" {
		s.thought(res.Thought)
	}
	if !s.sawDelta && res.Response != "" {
		s.parser.feed(res.Response, s.handleEvent)
	}
	s.parser.finish(s.handleEvent, res.StopReason == "max_tokens")
	s.flushJSONFenceBuf(s.stripJSONFence && s.emittedTools == 0)

	stopReason, stopSeq = resolveStopReason(res.StopReason, s.emittedTools, s.matchedStop)
	if s.blockIdx == 0 && s.openBlock == blockNone {
		s.openTextBlock()
	}
	s.closeBlock()
	return stopReason, stopSeq
}

func resolveStopReason(upstream string, toolCount int, matchedStop string) (string, any) {
	stopReason := mapUpstreamStopReason(upstream)
	var stopSeq any
	switch {
	case stopReason == "max_tokens" || stopReason == "model_context_window_exceeded":
		// Preserve upstream limit stop reasons even if an earlier tool block completed.
	case toolCount > 0:
		stopReason = "tool_use"
	case matchedStop != "":
		stopReason = "stop_sequence"
		stopSeq = matchedStop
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
// error reader shows agy's words. Retryable 429/529 errors carry a Retry-After
// header so SDK retry loops back off cleanly.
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
