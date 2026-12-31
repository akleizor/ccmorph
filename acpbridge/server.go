package acpbridge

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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/modelid"
)

const (
	turnTimeout      = 15 * time.Minute
	defaultModelsTTL = 5 * time.Minute
	maxRequestBytes  = 32 << 20
)

type modelCache struct {
	mu       sync.Mutex
	rows     []Model
	known    map[string]bool
	variants map[string]string
	at       time.Time
	inflight chan struct{}
	windows  map[string]int
}

type Server struct {
	Backend            Backend
	Binary             string
	Version            string
	Key, WorkDir       string
	BinaryID           string
	ModelsTTL          time.Duration
	AppendClientSystem bool

	cache      modelCache
	runner     acpRunner
	inFlight   atomic.Int64
	lastActive atomic.Int64
}

func (s *Server) touchActivity()              { s.lastActive.Store(time.Now().UnixNano()) }
func (s *Server) Prewarm(ctx context.Context) { s.runner.prewarm(ctx, s.Backend, s.Binary, s.WorkDir) }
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
	if len(s.cache.known) > 0 {
		base, ok := s.cache.variants[model]
		return base, ok
	}
	return s.Backend.fallbackEffortBase(model)
}

func (s *Server) isFixedEffortModel(model string) bool {
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	_, ok := s.effortVariantBaseLocked(model)
	return ok
}

func (s *Server) recordContextWindow(model string, size int) {
	if size <= 0 || model == "" {
		return
	}
	s.cache.mu.Lock()
	if s.cache.windows == nil {
		s.cache.windows = make(map[string]int)
	}
	s.cache.windows[model] = size
	if base, ok := s.effortVariantBaseLocked(model); ok && s.cache.windows[base] == 0 {
		s.cache.windows[base] = size
	}
	s.cache.mu.Unlock()
}

func (s *Server) applyContextWindowsLocked(rows []Model) []Model {
	out := make([]Model, len(rows))
	copy(out, rows)
	for i := range out {
		if w := s.cache.windows[out[i].ID]; w > 0 {
			out[i].ContextWindow = w
		} else if base, ok := s.effortVariantBaseLocked(out[i].ID); ok && s.cache.windows[base] > 0 {
			out[i].ContextWindow = s.cache.windows[base]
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
		w.Header().Set(bridge.CoreIdentityHeader, s.BinaryID)
		w.Header().Set(bridge.DriverIdentityHeader, s.BinaryID)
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

func (s *Server) loadModels(ctx context.Context) ([]Model, error) {
	if s.Backend.ListModels == nil {
		return []Model{}, nil
	}
	ttl := defaultModelsTTL
	if s.ModelsTTL > 0 {
		ttl = s.ModelsTTL
	}
	for {
		s.cache.mu.Lock()
		if len(s.cache.rows) > 0 && time.Since(s.cache.at) < ttl {
			rows := s.applyContextWindowsLocked(s.cache.rows)
			s.cache.mu.Unlock()
			return rows, nil
		}
		if wait := s.cache.inflight; wait != nil {
			s.cache.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		s.cache.inflight = done
		s.cache.mu.Unlock()

		cat, err := s.Backend.ListModels(ctx, s.Binary)
		var rows []Model
		var known map[string]bool
		var variants map[string]string
		if err == nil {
			rows = cat.Models
			known = make(map[string]bool, len(rows))
			for _, m := range rows {
				known[m.ID] = true
			}
			variants = cat.EffortVariants
			if variants == nil {
				variants = make(map[string]string)
			}
		}

		var out []Model
		s.cache.mu.Lock()
		if err == nil {
			s.cache.rows, s.cache.known, s.cache.variants, s.cache.at = rows, known, variants, time.Now()
			out = s.applyContextWindowsLocked(rows)
		}
		s.cache.inflight = nil
		close(done)
		s.cache.mu.Unlock()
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
		writeError(w, http.StatusBadGateway, "api_error", s.Backend.name()+" models failed: "+err.Error())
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
	est, ok := s.runner.estimateCalibrated(pt.turnIn)
	if !ok {
		est = estimateTokens(pt.turnIn.fullPrompt, pt.turnIn.fullMedia)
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
	out := newTurnOutput(w, req.Stream, "msg_"+randHex(12), req.Model, pt.turnIn.toolTag, s.Backend.thoughtSignature(), s.Backend.classifyError, pt.allowed, req.StopSequences, emitThinking, pt.disableParallel, pt.hasJSONSchema)

	var hooks turnHooks
	var stopReason string
	var stopSeq any
	if req.Stream {
		hooks = turnHooks{onThought: out.thought, onDelta: out.delta, isStopped: out.isStopped, onPing: out.ping}
	}
	res, err := s.runner.run(ctx, s.Backend, s.Binary, pt.turnIn, hooks, func(res Result) ([32]byte, bool) {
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

var errorPhraseRules = []struct {
	phrases []string
	class   errorClass
}{
	{[]string{"unauthenticated", "not logged in"}, errorClass{http.StatusUnauthorized, "authentication_error"}},
	{[]string{"permission_denied", "permission denied"}, errorClass{http.StatusForbidden, "permission_error"}},
	{[]string{"invalid_argument", "unknown model", "invalid model", "is not available", "is not offered for", "prompt is too long", "prompt limit", "context length"}, errorClass{http.StatusBadRequest, "invalid_request_error"}},
	{[]string{"unavailable", "overloaded"}, errorClass{529, "overloaded_error"}},
}

// mentions429 recognizes the status shapes an ACP worker surfaces without
// parsing error prose through a regexp table: a 429 next to an HTTP/status
// word, a parenthesized 429, or a 429 introducing a rate-limit phrase.
func mentions429(low string) bool {
	for i := 0; i+5 <= len(low); i++ {
		if low[i:i+5] == "(429)" {
			return true
		}
	}
	for i := 0; i+3 <= len(low); i++ {
		if low[i:i+3] != "429" {
			continue
		}
		if i > 0 && asciiWordByte(low[i-1]) {
			continue
		}
		j := skipASCIISpace(low, i+3)
		if j < len(low) && (low[j] == ':' || low[j] == ',' || low[j] == '-') {
			j++
		}
		j = skipASCIISpace(low, j)
		rest := low[j:]
		if strings.HasPrefix(rest, "too many") || strings.HasPrefix(rest, "rate") ||
			strings.HasPrefix(rest, "quota") || strings.HasPrefix(rest, "resource") {
			return true
		}
	}
	for _, keyword := range []string{"http", "status", "code", "error", "returned", "got"} {
		from := 0
		for {
			idx := strings.Index(low[from:], keyword)
			if idx < 0 {
				break
			}
			pos := from + idx
			from = pos + len(keyword)
			if pos > 0 && asciiWordByte(low[pos-1]) {
				continue
			}
			j := skipASCIISpace(low, pos+len(keyword))
			if j < len(low) && (low[j] == ':' || low[j] == '=') {
				j = skipASCIISpace(low, j+1)
			}
			if strings.HasPrefix(low[j:], "429") {
				end := j + 3
				if end == len(low) || !asciiWordByte(low[end]) {
					return true
				}
			}
		}
	}
	return false
}

func asciiWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

func skipASCIISpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\f' || s[i] == '\r') {
		i++
	}
	return i
}

// ClassifyError maps generic ACP, HTTP, and CLI errors into Anthropic status codes and error types.
func ClassifyError(err error) (int, string) {
	if errors.Is(err, exec.ErrNotFound) {
		return http.StatusBadGateway, "api_error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, "api_error"
	}
	low := strings.ToLower(err.Error())
	for _, p := range []string{"resource_exhausted", "quota", "rate limit", "too many requests"} {
		if strings.Contains(low, p) {
			return http.StatusTooManyRequests, "rate_limit_error"
		}
	}
	if mentions429(low) {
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
