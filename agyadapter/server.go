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
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
	turnTimeout      = 15 * time.Minute
	defaultModelsTTL = 5 * time.Minute
	maxRequestBytes  = 32 << 20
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
	Agy, Key, WorkDir, BinaryID string
	ModelsTTL                   time.Duration
	AppendClientSystem          bool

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

func (s *Server) touchActivity()              { s.lastActive.Store(time.Now().UnixNano()) }
func (s *Server) Prewarm(ctx context.Context) { s.runner.prewarm(ctx, s.Agy, s.WorkDir) }
func (s *Server) BeginShutdown()              { s.runner.shuttingDown.Store(true) }
func (s *Server) Close()                      { s.runner.closeAll() }

func (s *Server) Activity() (inFlight int64, lastActive time.Time) {
	inFlight = s.inFlight.Load()
	if ns := s.lastActive.Load(); ns > 0 {
		lastActive = time.Unix(0, ns)
	}
	return inFlight, lastActive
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

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		s.setIdentityHeaders(w)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/models", s.endpoint("", s.models))
	mux.HandleFunc("/v1/models/", s.endpoint(http.MethodGet, s.modelByID))
	mux.HandleFunc("/v1/messages", s.endpoint(http.MethodPost, s.messages))
	mux.HandleFunc("/v1/messages/count_tokens", s.endpoint(http.MethodPost, s.countTokens))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found_error", "not found: "+r.URL.Path)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("request-id", "req_"+randHex(12))
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) endpoint(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		s.touchActivity()
		defer func() { s.touchActivity(); s.inFlight.Add(-1) }()
		if method != "" && r.Method != method {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", method+" required")
			return
		}
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
			return
		}
		next(w, r)
	}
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

func newAgyModelRow(id, name string) Model {
	return Model{ID: id, Object: "model", DisplayName: name, SupportedEndpoints: []string{"/v1/messages"}}
}

func (s *Server) loadModels(ctx context.Context) ([]Model, error) {
	ttl := defaultModelsTTL
	if s.ModelsTTL > 0 {
		ttl = s.ModelsTTL
	}
	for {
		s.mu.Lock()
		if len(s.cachedModels) > 0 && time.Since(s.modelsAt) < ttl {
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
		var rows []Model
		var known map[string]bool
		var variants map[string]string
		if err == nil {
			rows, known, variants = make([]Model, 0, len(list)), make(map[string]bool, len(list)), make(map[string]string)
			counts := util.AgyEffortBaseCounts(list)
			for _, m := range list {
				known[m.ID] = true
				rows = append(rows, newAgyModelRow(m.ID, m.Name))
			}
			for _, m := range list {
				if base, ok := util.AgyEffortVariantBase(m, counts); ok {
					variants[m.ID] = base
					if !known[base] {
						known[base] = true
						rows = append(rows, newAgyModelRow(base, util.StripAgyEffortLabel(m.Name)))
					}
				}
			}
		}

		var out []Model
		s.mu.Lock()
		if err == nil {
			s.cachedModels, s.knownModels, s.effortVariants, s.modelsAt = rows, known, variants, time.Now()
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

func (s *Server) fetchModels(w http.ResponseWriter, r *http.Request) ([]Model, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rows, err := s.loadModels(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "agy models failed: "+err.Error())
		return nil, false
	}
	return rows, true
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	rows, ok := s.fetchModels(w, r)
	if !ok {
		return
	}
	s.setIdentityHeaders(w)
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "has_more": false})
}

func (s *Server) modelByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	rows, ok := s.fetchModels(w, r)
	if !ok {
		return
	}
	trimmed := modelid.TrimWindowMarker(id)
	var matched *Model
	for i := range rows {
		if rows[i].ID == id {
			matched = &rows[i]
			break
		}
		if matched == nil && trimmed != id && rows[i].ID == trimmed {
			matched = &rows[i]
		}
	}
	if matched == nil {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found: "+id)
		return
	}
	s.setIdentityHeaders(w)
	writeJSON(w, http.StatusOK, matched)
}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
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
	out := newTurnOutput(w, req.Stream, "msg_"+randHex(12), req.Model, pt.turnIn.toolTag, pt.allowed, req.StopSequences, emitThinking, pt.disableParallel, pt.hasJSONSchema)

	var hooks turnHooks
	var stopReason string
	var stopSeq any
	if req.Stream {
		hooks = turnHooks{onThought: out.thought, onDelta: out.delta, isStopped: out.isStopped, onPing: out.ping}
	}
	res, err := s.runner.run(ctx, s.Agy, pt.turnIn, hooks, func(res Result) ([32]byte, bool) {
		if res.ContextWindow > 0 {
			s.recordContextWindow(pt.turnIn.model, res.ContextWindow)
		}
		stopReason, stopSeq = out.finishBlocks(res)
		return out.digest()
	})
	if err != nil {
		out.fail(w, err)
		return
	}
	if req.Stream {
		out.finishStream(res, stopReason, stopSeq)
		return
	}
	writeJSON(w, http.StatusOK, out.message(res, stopReason, stopSeq))
}

func readBounded(r io.Reader, label string) ([]byte, int, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxRequestBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("%s: %w", label, err)
	}
	if len(data) > maxRequestBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("%s exceeds maximum size", label)
	}
	return data, 0, nil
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
	plain, status, err := readBounded(r.Body, "request body")
	if err != nil {
		return status, "invalid_request_error", err
	}
	if len(codings) == 1 {
		var zr io.ReadCloser
		switch codings[0] {
		case "gzip", "x-gzip":
			if zr, err = gzip.NewReader(bytes.NewReader(plain)); err != nil {
				return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("invalid gzip request body: %w", err)
			}
		case "deflate":
			if rdr, zerr := zlib.NewReader(bytes.NewReader(plain)); zerr == nil {
				zr = rdr
			} else {
				zr = flate.NewReader(bytes.NewReader(plain))
			}
		default:
			return http.StatusUnsupportedMediaType, "invalid_request_error", fmt.Errorf("unsupported Content-Encoding %q", codings[0])
		}
		defer zr.Close()
		if plain, status, err = readBounded(zr, "decompressed request body"); err != nil {
			return status, "invalid_request_error", err
		}
	}
	if err := json.Unmarshal(plain, dst); err != nil {
		return http.StatusBadRequest, "invalid_request_error", fmt.Errorf("request is not JSON: %w", err)
	}
	return 0, "", nil
}

type errorClass struct {
	status int
	kind   string
}

var (
	rateLimit429Re    = regexp.MustCompile(`\b(?:http|status|code|error|returned|got)\s*[:=]?\s*429\b|\(429\)|\b429\s*[:,-]?\s*(?:too many|rate|quota|resource)`)
	shortErrorClasses = map[string]errorClass{
		"RESOURCE_EXHAUSTED": {http.StatusTooManyRequests, "rate_limit_error"},
		"UNAUTHENTICATED":    {http.StatusUnauthorized, "authentication_error"},
		"PERMISSION_DENIED":  {http.StatusForbidden, "permission_error"},
		"NOT_FOUND":          {http.StatusNotFound, "not_found_error"},
		"INVALID_ARGUMENT":   {http.StatusBadRequest, "invalid_request_error"},
		"UNAVAILABLE":        {529, "overloaded_error"},
	}
	errorPhraseRules = []struct {
		phrases []string
		class   errorClass
	}{
		{[]string{"unauthenticated", "not logged in"}, errorClass{http.StatusUnauthorized, "authentication_error"}},
		{[]string{"permission_denied", "permission denied"}, errorClass{http.StatusForbidden, "permission_error"}},
		{[]string{"invalid_argument", "unknown model", "invalid model", "is not available", "is not offered for", "prompt is too long", "exceed agy limit", "context length"}, errorClass{http.StatusBadRequest, "invalid_request_error"}},
		{[]string{"unavailable", "overloaded"}, errorClass{529, "overloaded_error"}},
	}
)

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
			if c, ok := shortErrorClasses[strings.ToUpper(ae.ShortError)]; ok {
				return c.status, c.kind
			}
		}
	}
	low := strings.ToLower(msg)
	for _, p := range []string{"resource_exhausted", "quota", "rate limit", "too many requests"} {
		if strings.Contains(low, p) {
			return http.StatusTooManyRequests, "rate_limit_error"
		}
	}
	if rateLimit429Re.MatchString(low) {
		return http.StatusTooManyRequests, "rate_limit_error"
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32602 {
		return http.StatusBadRequest, "invalid_request_error"
	}
	for _, rule := range errorPhraseRules {
		for _, p := range rule.phrases {
			if strings.Contains(low, p) {
				return rule.class.status, rule.class.kind
			}
		}
	}
	if !errors.Is(err, errACPWorkerGone) && (strings.Contains(low, "not_found") || strings.Contains(low, "not found")) {
		return http.StatusNotFound, "not_found_error"
	}
	return http.StatusBadGateway, "api_error"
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
