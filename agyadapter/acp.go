package agyadapter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// mediaAttachment is an inline base64 image or binary document (e.g. PDF)
// extracted from an Anthropic /v1/messages request (including nested inside
// tool_result blocks from Claude Code's Read tool). ACP natively accepts inline
// ImageContentBlock and EmbeddedResourceContentBlock payloads.
type mediaAttachment struct {
	kind      string // "image" or "resource"
	mediaType string
	payload   string // base64-encoded bytes
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string { return e.Message }

// isACPNotFoundError reports whether an ACP session/resume or session/fork
// failure indicates the session or fork messageId does not exist upstream
// (safe to evict from the local session store) rather than a transient error.
func isACPNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32602 {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, needle := range []string{
		"not found",
		"not a message",
		"does not exist",
		"unknown session",
		"no such session",
		"invalid session",
		"invalid message",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpInitResult struct {
	AgentCapabilities struct {
		SessionCapabilities struct {
			Close  json.RawMessage `json:"close"`
			Resume json.RawMessage `json:"resume"`
			Fork   json.RawMessage `json:"fork"`
		} `json:"sessionCapabilities"`
		Meta struct {
			Antigravity struct {
				SystemPrompt struct {
					Append bool `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	} `json:"agentCapabilities"`
}

type acpUpdateParams struct {
	Update struct {
		SessionUpdate string `json:"sessionUpdate"`
		MessageID     string `json:"messageId"`
		Used          int    `json:"used"`
		Size          int    `json:"size"`
		Content       struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"update"`
}

type acpPermissionParams struct {
	Options []struct {
		OptionID string `json:"optionId"`
		Kind     string `json:"kind"`
	} `json:"options"`
}

type acpUsage struct {
	InputTokens       int `json:"inputTokens"`
	OutputTokens      int `json:"outputTokens"`
	CachedReadTokens  int `json:"cachedReadTokens"`
	CachedWriteTokens int `json:"cachedWriteTokens"`
	ThoughtTokens     int `json:"thoughtTokens"`
}

type acpPromptResult struct {
	Usage acpUsage `json:"usage"`
}

type acpStreamSink struct {
	thought        strings.Builder
	resp           strings.Builder
	pendingWarning string
	msgID          string
	hasAnswerMsgID bool
	usedTokens     int
	onThought      func(string)
	onDelta        func(string)
	streamed       bool
}

// acpWarningError represents a clean upstream warning banner (such as a 429
// quota message) delivered inside a completed session/prompt response. Because
// the ACP transport and language server remain healthy, the pool keeps the
// warm worker alive instead of tearing it down and paying a cold boot.
type acpWarningError struct {
	msg string
}

func (e *acpWarningError) Error() string { return e.msg }

// acpWarningBanner detects synthetic upstream error banners (`\n⚠ <msg>\n`)
// that `agy acp` emits as a single `agent_message_chunk` followed by a
// zero-usage `end_turn` instead of a JSON-RPC error (e.g. quota reached / 429).
func acpWarningBanner(s string) (string, bool) {
	msg, ok := strings.CutPrefix(strings.TrimSpace(s), "⚠")
	msg = strings.TrimSpace(msg)
	return msg, ok && msg != ""
}

func (s *acpStreamSink) emitDelta(text string) {
	s.resp.WriteString(text)
	if s.onDelta != nil {
		s.streamed = true
		s.onDelta(text)
	}
}

func (s *acpStreamSink) flushPendingWarning() {
	if s.pendingWarning == "" {
		return
	}
	text := s.pendingWarning
	s.pendingWarning = ""
	s.emitDelta(text)
}

func (s *acpStreamSink) pushThought(text string) {
	s.flushPendingWarning()
	s.thought.WriteString(text)
	if s.onThought != nil {
		s.streamed = true
		s.onThought(text)
	}
}

func (s *acpStreamSink) pushDelta(text string) {
	if s.thought.Len() == 0 && s.resp.Len() == 0 && s.pendingWarning == "" {
		if _, ok := acpWarningBanner(text); ok {
			s.pendingWarning = text
			return
		}
	}
	s.flushPendingWarning()
	s.emitDelta(text)
}

var errACPWorkerGone = errors.New("agy acp worker closed")

func extForMIME(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "application/pdf":
		return ".pdf"
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	default:
		return ".bin"
	}
}

func acpPromptBlocks(prompt string, media []mediaAttachment) []map[string]any {
	blocks := make([]map[string]any, 0, 1+len(media))
	if prompt != "" {
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": prompt,
		})
	}
	for i, m := range media {
		switch m.kind {
		case "image":
			blocks = append(blocks, map[string]any{
				"type":     "image",
				"mimeType": m.mediaType,
				"data":     m.payload,
			})
		case "resource":
			blocks = append(blocks, map[string]any{
				"type": "resource",
				"resource": map[string]any{
					"uri":      fmt.Sprintf("file:///attachment-%d%s", i+1, extForMIME(m.mediaType)),
					"mimeType": m.mediaType,
					"blob":     m.payload,
				},
			})
		}
	}
	return blocks
}

// denyPermissionResult picks a reject option (e.g. optionId="deny", kind="reject_once")
// so ACP denies the single built-in tool call and lets the model continue answering
// instead of aborting the whole turn. Falls back to outcome="cancelled" when no
// reject option is advertised.
func denyPermissionResult(params json.RawMessage) map[string]any {
	var p acpPermissionParams
	if json.Unmarshal(params, &p) == nil {
		for _, opt := range p.Options {
			if opt.OptionID != "" && strings.HasPrefix(strings.ToLower(opt.Kind), "reject") {
				return map[string]any{
					"outcome": map[string]string{
						"outcome":  "selected",
						"optionId": opt.OptionID,
					},
				}
			}
		}
	}
	return map[string]any{
		"outcome": map[string]string{"outcome": "cancelled"},
	}
}

const (
	acpMaxIdleWorkers      = 2
	acpIdleTimeout         = 30 * time.Minute
	acpCloseSessionTimeout = 2 * time.Second
	acpStrictCLIDirName    = "ccmorph-strict"
)

// acpTurnInput carries both the full stateless fallback payload and the
// prefix-matching metadata needed to continue, fork, or resume an ACP session.
type acpTurnInput struct {
	opts           agyOpts
	sys            string
	messagesPrompt string
	fullPrompt     string
	fullMedia      []mediaAttachment
	fingerprint    [32]byte
	hasTools       bool
	tools          []toolDef
	toolDigests    map[string][32]byte
	tag            string
	msgHashes      [][32]byte
	messages       []message
	toolFooter     string
	pathLog        io.Writer
}

// acpSessionFingerprint hashes the invariant conversation identity (model,
// CLI json-schema, and base system prompt excluding the client tool list so
// monotonic ToolSearch additions keep the same sessionId, and excluding the
// ephemeral bridge workDir so sessions survive bridge restarts).
func acpSessionFingerprint(model, jsonSchema, baseSys string) [32]byte {
	h := sha256.New()
	for _, part := range []string{model, jsonSchema, baseSys} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// acpWorker holds one initialized `agy acp --stdio` subprocess so subsequent
// turns reuse the warm Antigravity language server (`session/new` takes ~10ms
// instead of paying a multi-second cold boot per turn) and, when the message
// prefix matches, continue, fork, or resume the stateful ACP session in place.
type acpWorker struct {
	cmd             *exec.Cmd
	pgid            int
	stdin           *os.File
	stdout          *os.File
	sc              *bufio.Scanner
	stderr          *syncBuffer
	nextID          int
	canSystemAppend bool
	canClose        bool
	canResume       bool
	canFork         bool
	readySessionID  string
	readyCWD        string
	session         *acpSession
	cancelAt        atomic.Int64
	closed          atomic.Bool
	waitDone        chan struct{}
	idleTimer       *time.Timer
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// prepareStrictACPDir writes settings.json with toolPermission=strict under
// ~/.gemini/antigravity-cli/<acpStrictCLIDirName> and returns the relative
// subdirectory name for `agy acp --cli_dir_name`. Passing a relative name
// matches agy's contract ("CLI subdirectory name under app_data_dir") so agy
// actually loads our strict settings without leaking absolute path trees under
// ~/.gemini/antigravity-cli, even when the user's own settings.json sets
// always-proceed.
func prepareStrictACPDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	settingsPath := filepath.Join(home, ".gemini", "antigravity-cli", acpStrictCLIDirName, "settings.json")
	if err := paths.AtomicWrite(paths.WriteIn{
		Path:  settingsPath,
		Temp:  ".settings-*.tmp",
		Data:  []byte(`{"toolPermission":"strict"}` + "\n"),
		Mode:  0o600,
		Mkdir: 0o700,
	}); err != nil {
		return "", err
	}
	return acpStrictCLIDirName, nil
}

func startACPWorker(ctx context.Context, agy, workDir string) (*acpWorker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cliDirName, err := prepareStrictACPDir()
	if err != nil {
		return nil, fmt.Errorf("prepare agy acp settings: %w", err)
	}
	var toClose []*os.File
	started := false
	defer func() {
		if !started {
			for _, f := range toClose {
				_ = f.Close()
			}
		}
	}()

	// Use explicit os.Pipe pairs instead of cmd.StdinPipe/StdoutPipe so the
	// background cmd.Wait goroutine never closes either pipe concurrently with
	// reads or writes.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open agy acp stdin: %w", err)
	}
	toClose = append(toClose, stdinR, stdinW)
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open agy acp stdout: %w", err)
	}
	toClose = append(toClose, stdoutR, stdoutW)

	args := []string{
		"acp",
		"--stdio",
		"--cli_dir_name", cliDirName,
		"--include-default-customizations=false",
	}
	cmd := exec.Command(agy, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start agy acp: %w", err)
	}
	started = true
	_ = stdinR.Close()
	_ = stdoutW.Close()

	sc := bufio.NewScanner(stdoutR)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	w := &acpWorker{
		cmd:      cmd,
		pgid:     cmd.Process.Pid,
		stdin:    stdinW,
		stdout:   stdoutR,
		sc:       sc,
		stderr:   stderr,
		nextID:   1,
		waitDone: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(w.waitDone)
	}()

	stopWatch := w.watchContext(ctx)
	initRaw, err := w.roundTrip(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, nil)
	stopWatch()
	if err != nil {
		w.close(true)
		return nil, err
	}
	var initRes acpInitResult
	if json.Unmarshal(initRaw, &initRes) == nil {
		scaps := initRes.AgentCapabilities.SessionCapabilities
		w.canClose = rawJSONSet(scaps.Close)
		w.canResume = rawJSONSet(scaps.Resume)
		w.canFork = rawJSONSet(scaps.Fork)
		w.canSystemAppend = initRes.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
	}
	return w, nil
}

func rawJSONSet(r json.RawMessage) bool {
	trimmed := bytes.TrimSpace(r)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// watchContext cancels the worker's process group if ctx ends while a turn or
// handshake is blocked reading stdout. If the group ignores SIGTERM past
// termGrace, watchContext escalates to SIGKILL so the stdout pipe closes and
// blocked reads unblock deterministically. Using context.AfterFunc guarantees
// calling the returned stop function before ctx is cancelled prevents the
// callback from running (no select race with a subsequent defer cancel()), and
// if ctx had already fired, ensures cancelAt is set synchronously before stop
// returns so alive() immediately reports false.
func (w *acpWorker) watchContext(ctx context.Context) func() {
	stop := context.AfterFunc(ctx, func() {
		w.signalTerm()
		select {
		case <-w.waitDone:
		case <-time.After(termGrace):
			reapGroup(w.pgid, w.cancelAt.Load())
		}
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			if !stop() {
				w.signalTerm()
			}
		})
	}
}

func (w *acpWorker) signalTerm() {
	if w.cancelAt.CompareAndSwap(0, time.Now().UnixNano()) {
		_ = syscall.Kill(-w.pgid, syscall.SIGTERM)
	}
}

func (w *acpWorker) close(forceReap bool) {
	if !w.closed.CompareAndSwap(false, true) {
		return
	}
	if w.idleTimer != nil {
		w.idleTimer.Stop()
	}
	_ = w.stdin.Close()
	select {
	case <-w.waitDone:
	case <-time.After(500 * time.Millisecond):
		w.signalTerm()
		select {
		case <-w.waitDone:
		case <-time.After(termGrace + killConfirm):
			reapGroup(w.pgid, w.cancelAt.Load())
		}
	}
	if forceReap || w.cancelAt.Load() != 0 {
		reapGroup(w.pgid, w.cancelAt.Load())
	}
	_ = w.stdout.Close()
}

func (w *acpWorker) alive() bool {
	if w.closed.Load() || w.cancelAt.Load() != 0 {
		return false
	}
	select {
	case <-w.waitDone:
		return false
	default:
		return true
	}
}

func (w *acpWorker) send(obj any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.stdin.Write(raw)
	return err
}

// waitStderr waits briefly for the subprocess to finish exiting so any error
// written to stderr before exit is flushed before we surface a generic pipe or
// EOF error.
func (w *acpWorker) waitStderr() string {
	select {
	case <-w.waitDone:
	case <-time.After(500 * time.Millisecond):
	}
	return strings.TrimSpace(w.stderr.String())
}

func (w *acpWorker) roundTrip(ctx context.Context, method string, params any, sink *acpStreamSink) (json.RawMessage, error) {
	id := w.nextID
	w.nextID++
	if err := w.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		if msg := w.waitStderr(); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("%w: write acp %s: %v", errACPWorkerGone, method, err)
	}
	wantID := fmt.Sprintf("%d", id)
	for w.sc.Scan() {
		line := bytes.TrimSpace(w.sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var msg acpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		// Handle server-initiated requests: deny session/request_permission so
		// agy never runs built-in tools behind Claude Code, and reject any
		// unknown client RPC with JSON-RPC -32601 (Method not found).
		if msg.Method != "" && rawJSONSet(msg.ID) {
			if msg.Method == "session/request_permission" {
				_ = w.send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  denyPermissionResult(msg.Params),
				})
			} else {
				_ = w.send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error": map[string]any{
						"code":    -32601,
						"message": "method not found: " + msg.Method,
					},
				})
			}
			continue
		}
		if msg.Method == "session/update" && sink != nil {
			var up acpUpdateParams
			if json.Unmarshal(msg.Params, &up) == nil {
				switch up.Update.SessionUpdate {
				case "agent_thought_chunk":
					if up.Update.MessageID != "" && !sink.hasAnswerMsgID {
						sink.msgID = up.Update.MessageID
					}
					if up.Update.Content.Type == "text" && up.Update.Content.Text != "" {
						sink.pushThought(up.Update.Content.Text)
					}
				case "agent_message_chunk":
					if up.Update.MessageID != "" {
						sink.msgID = up.Update.MessageID
						sink.hasAnswerMsgID = true
					}
					if up.Update.Content.Type == "text" && up.Update.Content.Text != "" {
						sink.pushDelta(up.Update.Content.Text)
					}
				case "usage_update":
					if up.Update.Used > 0 {
						sink.usedTokens = up.Update.Used
					}
				}
			}
			continue
		}
		if strings.TrimSpace(string(msg.ID)) == wantID && (len(msg.Result) > 0 || msg.Error != nil) {
			if msg.Error != nil {
				return nil, msg.Error
			}
			return msg.Result, nil
		}
	}
	if err := w.sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read acp stream: %w", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if msg := w.waitStderr(); msg != "" {
		return nil, errors.New(msg)
	}
	return nil, fmt.Errorf("%w before answering %s", errACPWorkerGone, method)
}

func cwdOrDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

func (w *acpWorker) sessionMeta(sysAppend, forkMsgID string) map[string]any {
	meta := map[string]any{
		"disableBuiltInTools": true,
	}
	if w.canSystemAppend && sysAppend != "" {
		meta["antigravity"] = map[string]any{
			"systemPrompt": map[string]any{
				"append": sysAppend,
			},
		}
	}
	if forkMsgID != "" {
		meta["jetbrains"] = map[string]any{
			"air": map[string]any{
				"fork": map[string]any{
					"version":   1,
					"messageId": forkMsgID,
				},
			},
		}
	}
	return meta
}

func (w *acpWorker) newSession(ctx context.Context, cwd, sysAppend string) (string, error) {
	newResRaw, err := w.roundTrip(ctx, "session/new", map[string]any{
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      w.sessionMeta(sysAppend, ""),
	}, nil)
	if err != nil {
		return "", err
	}
	var newRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(newResRaw, &newRes); err != nil || newRes.SessionID == "" {
		return "", fmt.Errorf("agy acp session/new returned no sessionId")
	}
	return newRes.SessionID, nil
}

func (w *acpWorker) closeSession(ctx context.Context, sessionID string) {
	if !w.canClose || sessionID == "" || ctx.Err() != nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, acpCloseSessionTimeout)
	defer cancel()
	stopWatch := w.watchContext(closeCtx)
	defer stopWatch()
	_, _ = w.roundTrip(closeCtx, "session/close", map[string]any{
		"sessionId": sessionID,
	}, nil)
}

func (w *acpWorker) resumeSession(ctx context.Context, sessionID, cwd, sysAppend string) error {
	_, err := w.roundTrip(ctx, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      w.sessionMeta(sysAppend, ""),
	}, nil)
	return err
}

func (w *acpWorker) forkSession(ctx context.Context, parentID, forkMsgID, cwd, sysAppend string) (string, error) {
	resRaw, err := w.roundTrip(ctx, "session/fork", map[string]any{
		"sessionId":  parentID,
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      w.sessionMeta(sysAppend, forkMsgID),
	}, nil)
	if err != nil {
		return "", err
	}
	var forkRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resRaw, &forkRes); err != nil || forkRes.SessionID == "" {
		return "", fmt.Errorf("agy acp session/fork returned no sessionId")
	}
	return forkRes.SessionID, nil
}

func (w *acpWorker) setModel(ctx context.Context, sessionID, model string) error {
	if model == "" {
		return nil
	}
	_, err := w.roundTrip(ctx, "session/set_model", map[string]any{
		"sessionId": sessionID,
		"modelId":   model,
	}, nil)
	return err
}

func (w *acpWorker) setEffort(ctx context.Context, sessionID, effort string) error {
	if effort == "" {
		return nil
	}
	_, err := w.roundTrip(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "thought_level",
		"value":     effort,
	}, nil)
	return err
}

func (in acpTurnInput) matchQuery() sessionMatchQuery {
	return sessionMatchQuery{
		fingerprint: in.fingerprint,
		effort:      in.opts.effort,
		hasTools:    in.hasTools,
		toolTag:     in.tag,
		tools:       in.tools,
		toolDigests: in.toolDigests,
		msgHashes:   in.msgHashes,
	}
}

func buildDeltaPrompt(allMsgs []message, prefixLen int, tag string, addedTools []toolDef, toolFooter string) (string, []mediaAttachment) {
	deltaPrompt, deltaMedia, _, _ := flattenMessages(allMsgs[prefixLen:], toolNamesByUseID(allMsgs))
	if len(addedTools) > 0 && tag != "" {
		extra := formatAdditionalTools(tag, addedTools)
		if deltaPrompt != "" {
			deltaPrompt = extra + "\n\n" + deltaPrompt
		} else {
			deltaPrompt = extra
		}
	}
	if toolFooter != "" && deltaPrompt != "" {
		deltaPrompt += "\n\n" + toolFooter
	}
	return deltaPrompt, deltaMedia
}

type acpTurnOutcome struct {
	res         Result
	agentMsgID  string
	usedTokens  int
	baseSession *acpSession
	prefixLen   int
	streamed    bool
}

type acpSessionPlan struct {
	sessionID    string
	path         string
	prompt       string
	media        []mediaAttachment
	baseSession  *acpSession
	prefixLen    int
	needModelSet bool
	needEffort   bool
}

// prepareSession resolves which ACP session to prompt in priority order:
// 1) in-memory continuation, 2) in-memory /rewind fork, 3) cross-worker or
// post-restart session/resume, 4) cross-worker or post-restart /rewind fork,
// 5) fresh session/new (reusing readySessionID when no systemPrompt.append is
// required).
//
// Any existing session chosen for mutation (paths 1 and 3) is detached from
// w.session and removed from store BEFORE session/prompt runs so a concurrent
// request, Esc cancel, 429 banner, stop-sequence truncation, or worker crash
// can never double-resume or replay a delta against a partially mutated prefix.
func (w *acpWorker) prepareSession(ctx context.Context, in acpTurnInput, store *acpSessionStore, cwd string) (acpSessionPlan, error) {
	q := in.matchQuery()
	// 1. In-memory strict continuation (same worker, same session, monotonic tools).
	if added, ok := w.session.matchesContinuation(q); ok {
		pLen := len(w.session.msgHashes)
		if dp, dm := buildDeltaPrompt(in.messages, pLen, in.tag, added, in.toolFooter); dp != "" || len(dm) > 0 {
			base := w.session
			w.session = nil
			if store != nil {
				store.delete(base.sessionID)
			}
			return acpSessionPlan{
				sessionID:   base.sessionID,
				path:        "continue",
				prompt:      dp,
				media:       dm,
				baseSession: base,
				prefixLen:   pLen,
				needEffort:  in.opts.effort != base.effort,
			}, nil
		}
	}

	tryFork := func(src *acpSession, pLen int, forkMsgID string, added []toolDef, dropFromStore bool) (acpSessionPlan, bool, error) {
		dp, dm := buildDeltaPrompt(in.messages, pLen, in.tag, added, in.toolFooter)
		if dp == "" && len(dm) == 0 {
			return acpSessionPlan{}, false, nil
		}
		forkedID, err := w.forkSession(ctx, src.sessionID, forkMsgID, cwd, in.sys)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, errACPWorkerGone) {
				return acpSessionPlan{}, false, err
			}
			if dropFromStore && store != nil && isACPNotFoundError(err) {
				store.delete(src.sessionID)
			}
			return acpSessionPlan{}, false, nil
		}
		base := src.clone()
		if w.session != nil {
			w.closeSession(ctx, w.session.sessionID)
			w.session = nil
		}
		return acpSessionPlan{
			sessionID:    forkedID,
			path:         "fork",
			prompt:       dp,
			media:        dm,
			baseSession:  base,
			prefixLen:    pLen,
			needModelSet: true,
			needEffort:   true,
		}, true, nil
	}

	// 2. In-memory /rewind fork.
	if w.canFork {
		if pLen, forkMsgID, added, ok := w.session.matchesFork(q); ok {
			plan, ok, err := tryFork(w.session, pLen, forkMsgID, added, false)
			if err != nil {
				return acpSessionPlan{}, err
			}
			if ok {
				return plan, nil
			}
		}
	}

	// 3. Cross-worker / post-eviction / post-restart continuation via session/resume.
	if w.canResume && store != nil {
		if cand, added := store.claimBestContinuation(q); cand != nil {
			pLen := len(cand.msgHashes)
			dp, dm := buildDeltaPrompt(in.messages, pLen, in.tag, added, in.toolFooter)
			if dp == "" && len(dm) == 0 {
				store.upsert(cand)
			} else if err := w.resumeSession(ctx, cand.sessionID, cwd, in.sys); err == nil {
				if w.session != nil && w.session.sessionID != cand.sessionID {
					w.closeSession(ctx, w.session.sessionID)
				}
				w.session = nil
				return acpSessionPlan{
					sessionID:    cand.sessionID,
					path:         "resume",
					prompt:       dp,
					media:        dm,
					baseSession:  cand,
					prefixLen:    pLen,
					needModelSet: true,
					needEffort:   true,
				}, nil
			} else {
				if !isACPNotFoundError(err) {
					// Transient/cancelled/worker-gone failure before session/prompt ran:
					// restore the untouched session entry to the store.
					store.upsert(cand)
				}
				if ctx.Err() != nil || errors.Is(err, errACPWorkerGone) {
					return acpSessionPlan{}, err
				}
			}
		}
	}

	// 4. Cross-worker / post-restart /rewind via session/fork.
	if w.canFork && store != nil {
		if cand, pLen, forkMsgID, added := store.findBestFork(q); cand != nil {
			plan, ok, err := tryFork(cand, pLen, forkMsgID, added, true)
			if err != nil {
				return acpSessionPlan{}, err
			}
			if ok {
				return plan, nil
			}
		}
	}

	// 5. Fresh session.
	if w.session != nil {
		w.closeSession(ctx, w.session.sessionID)
		w.session = nil
	}
	var sessionID string
	if w.readyCWD == cwd && (in.sys == "" || !w.canSystemAppend) {
		sessionID = w.readySessionID
		w.readySessionID, w.readyCWD = "", ""
	} else {
		if w.readySessionID != "" {
			w.closeSession(ctx, w.readySessionID)
			w.readySessionID, w.readyCWD = "", ""
		}
		var err error
		sessionID, err = w.newSession(ctx, cwd, in.sys)
		if err != nil {
			return acpSessionPlan{}, err
		}
	}
	prompt := in.fullPrompt
	if w.canSystemAppend && in.sys != "" {
		prompt = in.messagesPrompt
	}
	return acpSessionPlan{
		sessionID:    sessionID,
		path:         "fresh",
		prompt:       prompt,
		media:        in.fullMedia,
		needModelSet: true,
		needEffort:   true,
	}, nil
}

func (w *acpWorker) runTurn(
	ctx context.Context,
	in acpTurnInput,
	store *acpSessionStore,
	onPath func(string),
	onThought func(string),
	onDelta func(string),
) (acpTurnOutcome, error) {
	w.stderr.Reset()
	stopWatch := w.watchContext(ctx)
	defer stopWatch()

	opts := in.opts
	plan, err := w.prepareSession(ctx, in, store, cwdOrDot(opts.workDir))
	if err != nil {
		return acpTurnOutcome{}, err
	}
	if onPath != nil && plan.path != "" {
		onPath(plan.path)
	}
	if plan.needModelSet {
		if err := w.setModel(ctx, plan.sessionID, opts.model); err != nil {
			return acpTurnOutcome{}, err
		}
	}
	if plan.needEffort {
		if err := w.setEffort(ctx, plan.sessionID, opts.effort); err != nil {
			return acpTurnOutcome{}, err
		}
	}
	prompt := plan.prompt
	if opts.jsonSchema != "" {
		note := jsonSchemaInstruction(opts.jsonSchema, false)
		if prompt != "" {
			prompt += "\n\n" + note
		} else {
			prompt = note
		}
	}
	sink := &acpStreamSink{onThought: onThought, onDelta: onDelta}
	promptResRaw, err := w.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": plan.sessionID,
		"prompt":    acpPromptBlocks(prompt, plan.media),
	}, sink)
	if err != nil {
		return acpTurnOutcome{streamed: sink.streamed}, err
	}
	var pr acpPromptResult
	_ = json.Unmarshal(promptResRaw, &pr)
	if sink.pendingWarning != "" {
		if pr.Usage.OutputTokens == 0 && pr.Usage.ThoughtTokens == 0 {
			msg, _ := acpWarningBanner(sink.pendingWarning)
			// Close the detached session regardless of origin (fresh, continued,
			// resumed, or forked) so no partial prompt state leaks while keeping
			// the warm worker process alive in the pool.
			w.closeSession(ctx, plan.sessionID)
			return acpTurnOutcome{}, &acpWarningError{msg: msg}
		}
		sink.flushPendingWarning()
	}
	res := Result{
		ConversationID: plan.sessionID,
		Status:         "SUCCESS",
		Thought:        sink.thought.String(),
		Response:       sink.resp.String(),
	}
	res.Usage.InputTokens = pr.Usage.InputTokens
	res.Usage.OutputTokens = pr.Usage.OutputTokens
	res.Usage.CacheReadTokens = pr.Usage.CachedReadTokens
	res.Usage.CacheCreationTokens = pr.Usage.CachedWriteTokens
	res.Usage.ThinkingTokens = pr.Usage.ThoughtTokens
	return acpTurnOutcome{
		res:         res,
		agentMsgID:  sink.msgID,
		usedTokens:  sink.usedTokens,
		baseSession: plan.baseSession,
		prefixLen:   plan.prefixLen,
		streamed:    sink.streamed,
	}, nil
}

// acpPool caches up to acpMaxIdleWorkers initialized `agy acp --stdio` workers
// for reuse across turns. Concurrent turns each check out their own worker so
// requests never serialize behind one another, and errored or cancelled workers
// are always discarded rather than returned.
type acpPool struct {
	mu              sync.Mutex
	closed          bool
	idle            []*acpWorker
	warming         chan struct{}
	warmWaiter      bool
	minWarm         int
	lifeCtx         context.Context
	lifeBG          *sync.WaitGroup
	replenishCancel context.CancelFunc
	replenishWG     sync.WaitGroup
	pathLogMu       sync.Mutex
	store           acpSessionStore
}

func (p *acpPool) setLifecycle(ctx context.Context, bg *sync.WaitGroup, minWarm int) {
	p.mu.Lock()
	p.lifeCtx = ctx
	p.lifeBG = bg
	if minWarm >= 0 {
		p.minWarm = minWarm
	}
	p.mu.Unlock()
}

func (p *acpPool) setMinWarm(n int) {
	p.mu.Lock()
	if n > p.minWarm {
		p.minWarm = n
	}
	p.mu.Unlock()
}

func bootReadyACPWorker(ctx context.Context, agy, workDir string) (*acpWorker, error) {
	w, err := startACPWorker(ctx, agy, workDir)
	if err != nil {
		return nil, err
	}
	cwd := cwdOrDot(workDir)
	stopWatch := w.watchContext(ctx)
	sid, err := w.newSession(ctx, cwd, "")
	stopWatch()
	if err != nil {
		w.close(ctx.Err() != nil)
		return nil, err
	}
	w.readySessionID = sid
	w.readyCWD = cwd
	return w, nil
}

func (p *acpPool) runWarm(ctx context.Context, agy, workDir string, done chan struct{}) {
	if w, err := bootReadyACPWorker(ctx, agy, workDir); err == nil {
		p.release(w)
	}
	p.mu.Lock()
	if p.warming == done {
		p.warming = nil
		p.warmWaiter = false
	}
	close(done)
	p.mu.Unlock()
}

// prewarm boots one ACP worker through initialize + initial session/new (where
// agy's ~8-10s language-server cold boot happens) and releases it into the idle
// pool before signaling warming, so any turn waiting on the boot pops it cleanly.
func (p *acpPool) prewarm(ctx context.Context, agy, workDir string) {
	p.mu.Lock()
	if p.closed || len(p.idle) > 0 || p.warming != nil {
		p.mu.Unlock()
		return
	}
	done := make(chan struct{})
	p.warming = done
	p.mu.Unlock()

	p.runWarm(ctx, agy, workDir, done)
}

func (p *acpPool) maybeReplenish(agy, workDir string) {
	p.mu.Lock()
	if p.closed || p.minWarm <= 0 || len(p.idle) >= p.minWarm || p.warming != nil {
		p.mu.Unlock()
		return
	}
	if p.lifeCtx == nil {
		ctx, cancel := context.WithCancel(context.Background())
		p.lifeCtx = ctx
		p.replenishCancel = cancel
		p.lifeBG = &p.replenishWG
	}
	if p.lifeCtx.Err() != nil {
		p.mu.Unlock()
		return
	}
	ctx := p.lifeCtx
	bg := p.lifeBG
	done := make(chan struct{})
	p.warming = done
	if bg != nil {
		bg.Add(1)
	}
	p.mu.Unlock()

	go func() {
		if bg != nil {
			defer bg.Done()
		}
		p.runWarm(ctx, agy, workDir, done)
	}()
}

func (p *acpPool) takeIdleLocked(i int) (live, dead *acpWorker) {
	w := p.idle[i]
	copy(p.idle[i:], p.idle[i+1:])
	p.idle[len(p.idle)-1] = nil
	p.idle = p.idle[:len(p.idle)-1]
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	if w.alive() {
		return w, nil
	}
	return nil, w
}

func (p *acpPool) popMatchingIdleLocked(score func(*acpWorker) int) (live *acpWorker, dead []*acpWorker) {
	if score != nil {
		for {
			bestIdx := -1
			bestScore := 0
			for i := len(p.idle) - 1; i >= 0; i-- {
				if sc := score(p.idle[i]); sc > bestScore {
					bestScore = sc
					bestIdx = i
				}
			}
			if bestIdx < 0 {
				break
			}
			if w, d := p.takeIdleLocked(bestIdx); w != nil {
				return w, dead
			} else if d != nil {
				dead = append(dead, d)
			}
		}
	}
	for len(p.idle) > 0 {
		if w, d := p.takeIdleLocked(len(p.idle) - 1); w != nil {
			return w, dead
		} else if d != nil {
			dead = append(dead, d)
		}
	}
	return nil, dead
}

func closeDeadWorkers(dead []*acpWorker) {
	for _, w := range dead {
		w.close(false)
	}
}

func (p *acpPool) acquire(ctx context.Context, agy, workDir string, allowIdle bool, score func(*acpWorker) int) (*acpWorker, bool, error) {
	if allowIdle {
		p.mu.Lock()
		w, dead := p.popMatchingIdleLocked(score)
		var done chan struct{}
		if w == nil && p.warming != nil && !p.warmWaiter {
			p.warmWaiter = true
			done = p.warming
		}
		p.mu.Unlock()
		closeDeadWorkers(dead)
		if w != nil {
			p.maybeReplenish(agy, workDir)
			return w, true, nil
		}

		if done != nil {
			select {
			case <-done:
				p.mu.Lock()
				w, deadAfter := p.popMatchingIdleLocked(score)
				p.mu.Unlock()
				closeDeadWorkers(deadAfter)
				if w != nil {
					p.maybeReplenish(agy, workDir)
					return w, true, nil
				}
			case <-ctx.Done():
				p.mu.Lock()
				if p.warming == done {
					p.warmWaiter = false
				}
				p.mu.Unlock()
				return nil, false, ctx.Err()
			}
		}
	}
	w, err := startACPWorker(ctx, agy, workDir)
	if err == nil {
		p.maybeReplenish(agy, workDir)
	}
	return w, false, err
}

func (p *acpPool) release(w *acpWorker) {
	if !w.alive() {
		w.close(false)
		return
	}
	p.mu.Lock()
	if p.closed || len(p.idle) >= acpMaxIdleWorkers {
		p.mu.Unlock()
		w.close(false)
		return
	}
	w.idleTimer = time.AfterFunc(acpIdleTimeout, func() {
		p.evict(w)
	})
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *acpPool) evict(target *acpWorker) {
	p.mu.Lock()
	for i, w := range p.idle {
		if w == target {
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			p.mu.Unlock()
			w.close(false)
			return
		}
	}
	p.mu.Unlock()
}

func (p *acpPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	cancel := p.replenishCancel
	workers := p.idle
	p.idle = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
		p.replenishWG.Wait()
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(w *acpWorker) {
			defer wg.Done()
			w.close(true)
		}(w)
	}
	wg.Wait()
}

func buildUpdatedSession(in acpTurnInput, out acpTurnOutcome, assistantHash [32]byte) *acpSession {
	var turnMsgIDs map[int]string
	if out.baseSession != nil && len(out.baseSession.turnMsgIDs) > 0 {
		for idx, id := range out.baseSession.turnMsgIDs {
			if idx < out.prefixLen {
				if turnMsgIDs == nil {
					turnMsgIDs = make(map[int]string)
				}
				turnMsgIDs[idx] = id
			}
		}
	}
	if out.agentMsgID != "" {
		if turnMsgIDs == nil {
			turnMsgIDs = make(map[int]string)
		}
		turnMsgIDs[len(in.msgHashes)] = out.agentMsgID
	}
	// Prefer agy's authoritative usage_update.used context-window count when
	// present so count_tokens calibration never double-counts cached tokens if
	// prompt inputTokens already includes cachedReadTokens.
	totalTokens := 0
	if out.usedTokens > 0 {
		totalTokens = out.usedTokens
	} else if inTok := out.res.Usage.InputTokens + out.res.Usage.CacheReadTokens + out.res.Usage.CacheCreationTokens; inTok > 0 {
		totalTokens = inTok + out.res.Usage.OutputTokens
	}
	return &acpSession{
		sessionID:       out.res.ConversationID,
		fingerprint:     in.fingerprint,
		effort:          in.opts.effort,
		hasTools:        in.hasTools,
		toolTag:         in.tag,
		toolDigests:     in.toolDigests,
		msgHashes:       append(in.msgHashes[:len(in.msgHashes):len(in.msgHashes)], assistantHash),
		turnMsgIDs:      turnMsgIDs,
		lastTotalTokens: totalTokens,
		updatedAt:       time.Now().Unix(),
	}
}

func (p *acpPool) run(
	ctx context.Context,
	agy string,
	in acpTurnInput,
	onThought func(string),
	onDelta func(string),
	onResult func(Result) ([32]byte, bool),
) (Result, error) {
	q := in.matchQuery()
	score := func(w *acpWorker) int {
		if _, ok := w.session.matchesContinuation(q); ok {
			return 2
		}
		if w.canFork {
			if _, _, _, ok := w.session.matchesFork(q); ok {
				return 1
			}
		}
		return 0
	}
	var logPath func(string)
	if in.pathLog != nil {
		logPath = func(path string) {
			p.pathLogMu.Lock()
			_, _ = fmt.Fprintf(in.pathLog, "agy-acp path=%s\n", path)
			p.pathLogMu.Unlock()
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		w, reused, err := p.acquire(ctx, agy, in.opts.workDir, attempt == 0, score)
		if err != nil {
			return Result{}, err
		}
		out, err := w.runTurn(ctx, in, &p.store, logPath, onThought, onDelta)
		if err == nil {
			w.session = nil
			recorded := false
			if onResult != nil {
				if assistantHash, ok := onResult(out.res); ok && out.res.ConversationID != "" {
					sess := buildUpdatedSession(in, out, assistantHash)
					w.session = sess
					p.store.upsert(sess)
					recorded = true
				}
			}
			if !recorded && out.res.ConversationID != "" {
				w.closeSession(ctx, out.res.ConversationID)
			}
			p.release(w)
			return out.res, nil
		}
		// Clean upstream warning banners (e.g. 429 quota reached) leave the ACP
		// transport and language server healthy; keep the warm worker in the pool
		// instead of forcing an ~10s cold boot on the next request.
		var warnErr *acpWarningError
		if errors.As(err, &warnErr) && ctx.Err() == nil && w.alive() {
			p.release(w)
			return Result{}, err
		}
		w.close(ctx.Err() != nil)
		// If a pooled worker died silently before streaming anything (e.g.
		// upstream idle disconnect), retry once on a fresh worker with the full
		// flattened prompt (w.session is nil on the fresh worker).
		if reused && !out.streamed && ctx.Err() == nil && errors.Is(err, errACPWorkerGone) {
			continue
		}
		return Result{}, err
	}
	return Result{}, errACPWorkerGone
}
