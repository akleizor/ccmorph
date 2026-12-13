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
	"strconv"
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
	SessionID string `json:"sessionId"`
	Update    struct {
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
	StopReason string   `json:"stopReason"`
	Usage      acpUsage `json:"usage"`
}

type acpStreamSink struct {
	mu             sync.Mutex
	thought        strings.Builder
	resp           strings.Builder
	pendingWarning string
	msgID          string
	hasAnswerMsgID bool
	usedTokens     int
	onThought      func(string)
	onDelta        func(string)
	isStopped      func() bool
	onStop         func()
	stopOnce       sync.Once
	stopCanceled   atomic.Bool
	streamed       atomic.Bool
}

// acpWarningError represents a clean upstream warning banner (such as a 429
// quota message) delivered inside a completed session/prompt response.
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

func (s *acpStreamSink) emitDeltaLocked(text string) {
	s.resp.WriteString(text)
	if s.onDelta != nil {
		s.streamed.Store(true)
		s.onDelta(text)
		if s.isStopped != nil && s.isStopped() && s.onStop != nil {
			s.stopOnce.Do(func() {
				s.stopCanceled.Store(true)
				s.onStop()
			})
		}
	}
}

func (s *acpStreamSink) flushPendingWarningLocked() {
	if s.pendingWarning == "" {
		return
	}
	text := s.pendingWarning
	s.pendingWarning = ""
	s.emitDeltaLocked(text)
}

func (s *acpStreamSink) pushThought(msgID, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msgID != "" && !s.hasAnswerMsgID {
		s.msgID = msgID
	}
	if text == "" {
		return
	}
	s.flushPendingWarningLocked()
	s.thought.WriteString(text)
	if s.onThought != nil {
		s.streamed.Store(true)
		s.onThought(text)
	}
}

func (s *acpStreamSink) pushDelta(msgID, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msgID != "" {
		s.msgID = msgID
		s.hasAnswerMsgID = true
	}
	if text == "" {
		return
	}
	if s.thought.Len() == 0 && s.resp.Len() == 0 && s.pendingWarning == "" {
		if _, ok := acpWarningBanner(text); ok {
			s.pendingWarning = text
			return
		}
	}
	s.flushPendingWarningLocked()
	s.emitDeltaLocked(text)
}

func (s *acpStreamSink) setUsedTokens(used int) {
	if used <= 0 {
		return
	}
	s.mu.Lock()
	s.usedTokens = used
	s.mu.Unlock()
}

var (
	errACPWorkerGone = errors.New("agy acp worker closed")
	errACPCancelHung = errors.New("agy acp ignored session/cancel")
)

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
	acpIdleTimeout         = 30 * time.Minute
	acpCloseSessionTimeout = 2 * time.Second
	acpCancelGrace         = 500 * time.Millisecond
	acpStrictCLIDirName    = "ccmorph-strict"
	acpStderrTailCap       = 16 << 10
)

// acpTurnInput carries both the full stateless fallback payload and the
// prefix-matching metadata needed to continue, fork, or resume an ACP session.
type acpTurnInput struct {
	opts           agyOpts
	cfg            sessionConfig
	sys            string
	messagesPrompt string
	fullPrompt     string
	fullMedia      []mediaAttachment
	tools          []toolDef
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

type acpRPCResult struct {
	result json.RawMessage
	err    error
}

// acpClient owns one initialized `agy acp --stdio` subprocess and multiplexes
// concurrent JSON-RPC calls and session/update streams over its stdio pipes via
// a single background stdout reader goroutine.
type acpClient struct {
	cmd      *exec.Cmd
	pgid     int
	stdin    *os.File
	stdout   *os.File
	stderr   *syncBuffer
	writeMu  sync.Mutex
	mu       sync.Mutex
	nextID   int
	pending  map[int]chan acpRPCResult
	sinks    map[string]*acpStreamSink
	loaded   map[string]bool
	dead     bool
	termErr  error
	active   atomic.Int32
	cancelAt atomic.Int64
	closed   atomic.Bool
	waitDone chan struct{}
	readDone chan struct{}

	canSystemAppend bool
	canClose        bool
	canResume       bool
	canFork         bool
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.buf.Len() > acpStderrTailCap {
		drop := b.buf.Len() - acpStderrTailCap
		b.buf.Next(drop)
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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

func startACPClient(ctx context.Context, agy, workDir string) (*acpClient, error) {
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

	c := &acpClient{
		cmd:      cmd,
		pgid:     cmd.Process.Pid,
		stdin:    stdinW,
		stdout:   stdoutR,
		stderr:   stderr,
		nextID:   1,
		pending:  make(map[int]chan acpRPCResult),
		sinks:    make(map[string]*acpStreamSink),
		loaded:   make(map[string]bool),
		waitDone: make(chan struct{}),
		readDone: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(c.waitDone)
	}()
	go c.readLoop()

	initRaw, err := c.roundTrip(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, "", nil)
	if err != nil {
		c.close(true)
		return nil, err
	}
	var initRes acpInitResult
	if json.Unmarshal(initRaw, &initRes) == nil {
		scaps := initRes.AgentCapabilities.SessionCapabilities
		c.canClose = rawJSONSet(scaps.Close)
		c.canResume = rawJSONSet(scaps.Resume)
		c.canFork = rawJSONSet(scaps.Fork)
		c.canSystemAppend = initRes.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
	}
	return c, nil
}

func rawJSONSet(r json.RawMessage) bool {
	trimmed := bytes.TrimSpace(r)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func (c *acpClient) signalTerm() {
	if c.cancelAt.CompareAndSwap(0, time.Now().UnixNano()) {
		_ = syscall.Kill(-c.pgid, syscall.SIGTERM)
	}
}

func (c *acpClient) close(forceReap bool) {
	if !c.closed.CompareAndSwap(false, true) {
		<-c.waitDone
		<-c.readDone
		return
	}
	c.writeMu.Lock()
	_ = c.stdin.Close()
	c.writeMu.Unlock()

	if forceReap {
		c.signalTerm()
		select {
		case <-c.waitDone:
		case <-time.After(termGrace):
			reapGroup(c.pgid, c.cancelAt.Load())
		}
		reapGroup(c.pgid, c.cancelAt.Load())
	} else {
		select {
		case <-c.waitDone:
		case <-time.After(500 * time.Millisecond):
			c.signalTerm()
			select {
			case <-c.waitDone:
			case <-time.After(termGrace + killConfirm):
				reapGroup(c.pgid, c.cancelAt.Load())
			}
		}
		if c.cancelAt.Load() != 0 {
			reapGroup(c.pgid, c.cancelAt.Load())
		}
	}
	_ = c.stdout.Close()
	<-c.readDone
}

func (c *acpClient) alive() bool {
	if c.closed.Load() || c.cancelAt.Load() != 0 {
		return false
	}
	c.mu.Lock()
	dead := c.dead
	c.mu.Unlock()
	if dead {
		return false
	}
	select {
	case <-c.waitDone:
		return false
	default:
		return true
	}
}

func (c *acpClient) isLoaded(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	c.mu.Lock()
	ok := c.loaded[sessionID]
	c.mu.Unlock()
	return ok
}

func (c *acpClient) markLoaded(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	c.loaded[sessionID] = true
	c.mu.Unlock()
}

func (c *acpClient) unmarkLoaded(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	delete(c.loaded, sessionID)
	c.mu.Unlock()
}

func (c *acpClient) send(obj any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(raw)
	return err
}

// waitStderr waits briefly for the subprocess to finish exiting so any error
// written to stderr before exit is captured in the terminal error.
func (c *acpClient) waitStderr() string {
	select {
	case <-c.waitDone:
	case <-time.After(500 * time.Millisecond):
	}
	return strings.TrimSpace(c.stderr.String())
}

func (c *acpClient) lookupSink(sessionID string) *acpStreamSink {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sessionID != "" {
		if sink := c.sinks[sessionID]; sink != nil {
			return sink
		}
	}
	// Single-turn fallback for minimal fake stubs that omit or hardcode
	// sessionId on session/update notifications. Concurrent turns (len > 1)
	// strictly route by exact sessionId.
	if len(c.sinks) == 1 {
		for _, sink := range c.sinks {
			return sink
		}
	}
	return nil
}

func (c *acpClient) readLoop() {
	defer close(c.readDone)
	sc := bufio.NewScanner(c.stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var msg acpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		// Handle server-initiated requests off the reader goroutine so replying
		// on stdin can never block stdout draining.
		if msg.Method != "" && rawJSONSet(msg.ID) {
			idCopy := append(json.RawMessage(nil), msg.ID...)
			paramsCopy := append(json.RawMessage(nil), msg.Params...)
			method := msg.Method
			go func() {
				if method == "session/request_permission" {
					_ = c.send(map[string]any{
						"jsonrpc": "2.0",
						"id":      idCopy,
						"result":  denyPermissionResult(paramsCopy),
					})
				} else {
					_ = c.send(map[string]any{
						"jsonrpc": "2.0",
						"id":      idCopy,
						"error": map[string]any{
							"code":    -32601,
							"message": "method not found: " + method,
						},
					})
				}
			}()
			continue
		}
		if msg.Method == "session/update" {
			var up acpUpdateParams
			if json.Unmarshal(msg.Params, &up) != nil {
				continue
			}
			sink := c.lookupSink(up.SessionID)
			if sink == nil {
				continue
			}
			switch up.Update.SessionUpdate {
			case "agent_thought_chunk":
				var text string
				if up.Update.Content.Type == "text" {
					text = up.Update.Content.Text
				}
				sink.pushThought(up.Update.MessageID, text)
			case "agent_message_chunk":
				var text string
				if up.Update.Content.Type == "text" {
					text = up.Update.Content.Text
				}
				sink.pushDelta(up.Update.MessageID, text)
			case "usage_update":
				sink.setUsedTokens(up.Update.Used)
			}
			continue
		}
		if rawJSONSet(msg.ID) && (len(msg.Result) > 0 || msg.Error != nil) {
			id, err := strconv.Atoi(strings.TrimSpace(string(msg.ID)))
			if err != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				var rpcErr error
				if msg.Error != nil {
					rpcErr = msg.Error
				}
				ch <- acpRPCResult{result: msg.Result, err: rpcErr}
			}
		}
	}

	var termErr error
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		termErr = fmt.Errorf("%w: read acp stream: %v", errACPWorkerGone, err)
	} else if msg := c.waitStderr(); msg != "" {
		// Always wrap errACPWorkerGone even when stderr is present so pre-stream
		// retry can recover cleanly while still surfacing agy's own error words.
		termErr = fmt.Errorf("%w: %s", errACPWorkerGone, msg)
	} else {
		termErr = errACPWorkerGone
	}

	c.mu.Lock()
	c.dead = true
	c.termErr = termErr
	waiters := c.pending
	c.pending = make(map[int]chan acpRPCResult)
	c.mu.Unlock()
	for _, ch := range waiters {
		ch <- acpRPCResult{err: termErr}
	}
}

func (c *acpClient) cancelSession(sessionID string) {
	if sessionID == "" {
		return
	}
	_ = c.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params": map[string]any{
			"sessionId": sessionID,
		},
	})
}

func (c *acpClient) roundTrip(ctx context.Context, method string, params any, sessionID string, sink *acpStreamSink) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan acpRPCResult, 1)
	c.mu.Lock()
	if c.dead {
		err := c.termErr
		c.mu.Unlock()
		return nil, err
	}
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	if sink != nil && sessionID != "" {
		c.sinks[sessionID] = sink
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		if sink != nil && sessionID != "" && c.sinks[sessionID] == sink {
			delete(c.sinks, sessionID)
		}
		c.mu.Unlock()
	}()

	if err := c.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		if msg := c.waitStderr(); msg != "" {
			return nil, fmt.Errorf("%w: %s", errACPWorkerGone, msg)
		}
		return nil, fmt.Errorf("%w: write acp %s: %v", errACPWorkerGone, method, err)
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		if method == "session/prompt" && sessionID != "" {
			c.cancelSession(sessionID)
			select {
			case <-ch:
				return nil, ctx.Err()
			case <-time.After(acpCancelGrace):
				return nil, fmt.Errorf("%w: %w", errACPCancelHung, ctx.Err())
			}
		}
		return nil, ctx.Err()
	}
}

func cwdOrDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

func (c *acpClient) sessionMeta(sysAppend, forkMsgID string) map[string]any {
	meta := map[string]any{
		"disableBuiltInTools": true,
	}
	if c.canSystemAppend && sysAppend != "" {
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

func (c *acpClient) newSession(ctx context.Context, cwd, sysAppend string) (string, error) {
	newResRaw, err := c.roundTrip(ctx, "session/new", map[string]any{
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      c.sessionMeta(sysAppend, ""),
	}, "", nil)
	if err != nil {
		return "", err
	}
	var newRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(newResRaw, &newRes); err != nil || newRes.SessionID == "" {
		return "", fmt.Errorf("agy acp session/new returned no sessionId")
	}
	c.markLoaded(newRes.SessionID)
	return newRes.SessionID, nil
}

func (c *acpClient) closeSession(ctx context.Context, sessionID string) {
	c.unmarkLoaded(sessionID)
	if !c.canClose || sessionID == "" || ctx.Err() != nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, acpCloseSessionTimeout)
	defer cancel()
	_, _ = c.roundTrip(closeCtx, "session/close", map[string]any{
		"sessionId": sessionID,
	}, "", nil)
}

func (c *acpClient) resumeSession(ctx context.Context, sessionID, cwd, sysAppend string) error {
	_, err := c.roundTrip(ctx, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      c.sessionMeta(sysAppend, ""),
	}, "", nil)
	if err == nil {
		c.markLoaded(sessionID)
	}
	return err
}

func (c *acpClient) forkSession(ctx context.Context, parentID, forkMsgID, cwd, sysAppend string) (string, error) {
	resRaw, err := c.roundTrip(ctx, "session/fork", map[string]any{
		"sessionId":  parentID,
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      c.sessionMeta(sysAppend, forkMsgID),
	}, "", nil)
	if err != nil {
		return "", err
	}
	var forkRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resRaw, &forkRes); err != nil || forkRes.SessionID == "" {
		return "", fmt.Errorf("agy acp session/fork returned no sessionId")
	}
	c.markLoaded(forkRes.SessionID)
	return forkRes.SessionID, nil
}

func (c *acpClient) setModel(ctx context.Context, sessionID, model string) error {
	if model == "" {
		return nil
	}
	_, err := c.roundTrip(ctx, "session/set_model", map[string]any{
		"sessionId": sessionID,
		"modelId":   model,
	}, "", nil)
	return err
}

func (c *acpClient) setEffort(ctx context.Context, sessionID, effort string) error {
	if effort == "" {
		return nil
	}
	_, err := c.roundTrip(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "thought_level",
		"value":     effort,
	}, "", nil)
	return err
}

func (in acpTurnInput) matchQuery() sessionMatchQuery {
	return sessionMatchQuery{
		cfg:       in.cfg,
		tools:     in.tools,
		msgHashes: in.msgHashes,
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
	res        Result
	agentMsgID string
	usedTokens int
	lease      *sessionLease
	streamed   bool
}

type acpSessionPlan struct {
	sessionID    string
	path         string
	prompt       string
	media        []mediaAttachment
	lease        *sessionLease
	needModelSet bool
	needEffort   bool
}

// prepareSession claims a single-owner sessionLease from store and resolves
// the ACP session across three uniform paths:
//  1. continue (in-memory if loaded in c, else session/resume),
//  2. fork (via session/fork from a recorded assistant messageId),
//  3. fresh (via session/new).
//
// Any continue lease returned in acpSessionPlan has already been removed from
// store so no concurrent request can double-resume or mutate it.
func (c *acpClient) prepareSession(ctx context.Context, in acpTurnInput, store *acpSessionStore, cwd string) (acpSessionPlan, error) {
	q := in.matchQuery()
	lease := store.claim(q, c.canResume, c.canFork, c.isLoaded)

	// 1. Continue (already loaded in c, or resumed via session/resume).
	if lease.kind == leaseContinue {
		dp, dm := buildDeltaPrompt(in.messages, lease.prefixLen, in.cfg.toolTag, lease.addedTools, in.toolFooter)
		switch {
		case dp == "" && len(dm) == 0:
			lease.Abort(false)
		case c.isLoaded(lease.session.sessionID):
			return acpSessionPlan{
				sessionID:  lease.session.sessionID,
				path:       "continue",
				prompt:     dp,
				media:      dm,
				lease:      lease,
				needEffort: in.cfg.effort != lease.session.cfg.effort,
			}, nil
		default:
			if err := c.resumeSession(ctx, lease.session.sessionID, cwd, in.sys); err == nil {
				return acpSessionPlan{
					sessionID:    lease.session.sessionID,
					path:         "resume",
					prompt:       dp,
					media:        dm,
					lease:        lease,
					needModelSet: true,
					needEffort:   true,
				}, nil
			} else {
				lease.Abort(isACPNotFoundError(err))
				if ctx.Err() != nil || errors.Is(err, errACPWorkerGone) {
					return acpSessionPlan{}, err
				}
				if c.canFork && store != nil {
					lease = store.claimFork(q, c.isLoaded)
				} else {
					lease = &sessionLease{store: store, kind: leaseFresh}
				}
			}
		}
	}

	// 2. Fork from a recorded assistant messageId (/rewind or branch).
	if lease.kind == leaseFork && c.canFork {
		dp, dm := buildDeltaPrompt(in.messages, lease.prefixLen, in.cfg.toolTag, lease.addedTools, in.toolFooter)
		if dp != "" || len(dm) > 0 {
			forkedID, err := c.forkSession(ctx, lease.session.sessionID, lease.forkMsgID, cwd, in.sys)
			if err == nil {
				return acpSessionPlan{
					sessionID:    forkedID,
					path:         "fork",
					prompt:       dp,
					media:        dm,
					lease:        lease,
					needModelSet: true,
					needEffort:   true,
				}, nil
			}
			if ctx.Err() != nil || errors.Is(err, errACPWorkerGone) {
				return acpSessionPlan{}, err
			}
			if store != nil && isACPNotFoundError(err) {
				store.delete(lease.session.sessionID)
			}
		}
	}

	// 3. Fresh session.
	sessionID, err := c.newSession(ctx, cwd, in.sys)
	if err != nil {
		return acpSessionPlan{}, err
	}
	prompt := in.fullPrompt
	if c.canSystemAppend && in.sys != "" {
		prompt = in.messagesPrompt
	}
	return acpSessionPlan{
		sessionID:    sessionID,
		path:         "fresh",
		prompt:       prompt,
		media:        in.fullMedia,
		lease:        &sessionLease{store: store, kind: leaseFresh},
		needModelSet: true,
		needEffort:   true,
	}, nil
}

func (c *acpClient) runTurn(
	ctx context.Context,
	in acpTurnInput,
	store *acpSessionStore,
	onPath func(string),
	onThought func(string),
	onDelta func(string),
	isStopped func() bool,
) (acpTurnOutcome, error) {
	opts := in.opts
	plan, err := c.prepareSession(ctx, in, store, cwdOrDot(opts.workDir))
	if err != nil {
		return acpTurnOutcome{}, err
	}
	mutated := false
	handedOff := false
	defer func() {
		if !handedOff {
			plan.lease.Abort(mutated)
		}
	}()
	if onPath != nil && plan.path != "" {
		onPath(plan.path)
	}
	if plan.needModelSet {
		if err := c.setModel(ctx, plan.sessionID, opts.model); err != nil {
			return acpTurnOutcome{}, err
		}
	}
	if plan.needEffort {
		if err := c.setEffort(ctx, plan.sessionID, opts.effort); err != nil {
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
	sid := plan.sessionID
	sink := &acpStreamSink{
		onThought: onThought,
		onDelta:   onDelta,
		isStopped: isStopped,
		onStop:    func() { go c.cancelSession(sid) },
	}
	mutated = true
	promptResRaw, err := c.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    acpPromptBlocks(prompt, plan.media),
	}, sid, sink)
	if err != nil {
		// If we ourselves sent session/cancel after matching a client stop
		// sequence, treat a resulting JSON-RPC cancellation error as a clean
		// stop so the already-emitted SSE stream finishes with stop_sequence.
		var rpcErr *acpRPCError
		if sink.stopCanceled.Load() && errors.As(err, &rpcErr) {
			err = nil
			promptResRaw = nil
		} else {
			c.unmarkLoaded(sid)
			return acpTurnOutcome{streamed: sink.streamed.Load()}, err
		}
	}
	var pr acpPromptResult
	if len(promptResRaw) > 0 {
		_ = json.Unmarshal(promptResRaw, &pr)
	}
	sink.mu.Lock()
	if sink.pendingWarning != "" {
		if pr.Usage.OutputTokens == 0 && pr.Usage.ThoughtTokens == 0 {
			msg, _ := acpWarningBanner(sink.pendingWarning)
			sink.mu.Unlock()
			c.closeSession(ctx, sid)
			return acpTurnOutcome{}, &acpWarningError{msg: msg}
		}
		sink.flushPendingWarningLocked()
	}
	res := Result{
		ConversationID: sid,
		Status:         "SUCCESS",
		Thought:        sink.thought.String(),
		Response:       sink.resp.String(),
	}
	msgID := sink.msgID
	usedTokens := sink.usedTokens
	sink.mu.Unlock()

	res.Usage.InputTokens = pr.Usage.InputTokens
	res.Usage.OutputTokens = pr.Usage.OutputTokens
	res.Usage.CacheReadTokens = pr.Usage.CachedReadTokens
	res.Usage.CacheCreationTokens = pr.Usage.CachedWriteTokens
	res.Usage.ThinkingTokens = pr.Usage.ThoughtTokens
	handedOff = true
	return acpTurnOutcome{
		res:        res,
		agentMsgID: msgID,
		usedTokens: usedTokens,
		lease:      plan.lease,
		streamed:   sink.streamed.Load(),
	}, nil
}

// acpPool manages a single shared multiplexed `agy acp --stdio` client across
// all concurrent turns, evicting it on idle timeout and respawning on crash.
type acpPool struct {
	mu         sync.Mutex
	closed     bool
	client     *acpClient
	booting    chan struct{}
	idleTimer  *time.Timer
	teardownWG sync.WaitGroup
	pathLogMu  sync.Mutex
	store      acpSessionStore
}

func (p *acpPool) retireAsync(c *acpClient, forceReap bool) {
	if c == nil {
		return
	}
	p.teardownWG.Add(1)
	go func() {
		defer p.teardownWG.Done()
		c.close(forceReap)
	}()
}

func (p *acpPool) armIdleLocked(c *acpClient) {
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	if p.closed || p.client != c || c == nil || c.active.Load() > 0 {
		return
	}
	p.idleTimer = time.AfterFunc(acpIdleTimeout, func() {
		p.evictIdle(c)
	})
}

func (p *acpPool) evictIdle(target *acpClient) {
	p.mu.Lock()
	if p.client != target || target.active.Load() > 0 {
		p.mu.Unlock()
		return
	}
	p.client = nil
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	p.mu.Unlock()
	p.retireAsync(target, false)
}

func (p *acpPool) evictClient(target *acpClient, syncReap bool) {
	p.mu.Lock()
	if p.client == target {
		p.client = nil
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
	}
	p.mu.Unlock()
	if syncReap {
		target.close(true)
	} else {
		p.retireAsync(target, false)
	}
}

func bootWarmACPClient(ctx context.Context, agy, workDir string) (*acpClient, error) {
	c, err := startACPClient(ctx, agy, workDir)
	if err != nil {
		return nil, err
	}
	// Run one warm-up session/new so agy's ~8s language-server cold boot finishes
	// during Prewarm, then immediately close the throwaway session.
	sid, err := c.newSession(ctx, cwdOrDot(workDir), "")
	if err != nil {
		c.close(ctx.Err() != nil)
		return nil, err
	}
	c.closeSession(ctx, sid)
	return c, nil
}

// prewarm boots the shared multiplexed ACP client through initialize and a
// warm-up session/new so the first user turn skips agy's cold boot.
func (p *acpPool) prewarm(ctx context.Context, agy, workDir string) {
	p.mu.Lock()
	if p.closed || (p.client != nil && p.client.alive()) || p.booting != nil {
		p.mu.Unlock()
		return
	}
	done := make(chan struct{})
	p.booting = done
	old := p.client
	p.client = nil
	p.mu.Unlock()

	p.retireAsync(old, false)
	c, err := bootWarmACPClient(ctx, agy, workDir)

	var discard *acpClient
	p.mu.Lock()
	if err == nil {
		if p.closed {
			discard = c
		} else {
			p.client = c
			p.armIdleLocked(c)
		}
	}
	if p.booting == done {
		p.booting = nil
	}
	close(done)
	p.mu.Unlock()

	if discard != nil {
		discard.close(true)
	}
}

func (p *acpPool) acquire(ctx context.Context, agy, workDir string, avoid *acpClient) (*acpClient, bool, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, false, errACPWorkerGone
		}
		if p.client != nil && p.client != avoid && p.client.alive() {
			c := p.client
			c.active.Add(1)
			if p.idleTimer != nil {
				p.idleTimer.Stop()
				p.idleTimer = nil
			}
			p.mu.Unlock()
			return c, true, nil
		}
		if p.booting != nil {
			done := p.booting
			p.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		done := make(chan struct{})
		p.booting = done
		old := p.client
		p.client = nil
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
		p.mu.Unlock()

		p.retireAsync(old, false)
		c, err := startACPClient(ctx, agy, workDir)

		var discard *acpClient
		p.mu.Lock()
		if err == nil {
			if p.closed {
				discard = c
				err = errACPWorkerGone
			} else {
				c.active.Add(1)
				p.client = c
			}
		}
		if p.booting == done {
			p.booting = nil
		}
		close(done)
		p.mu.Unlock()

		if discard != nil {
			discard.close(true)
		}
		if err != nil {
			return nil, false, err
		}
		return c, false, nil
	}
}

func (p *acpPool) release(c *acpClient) {
	if c == nil {
		return
	}
	p.mu.Lock()
	if c.active.Add(-1) == 0 && p.client == c {
		p.armIdleLocked(c)
	}
	p.mu.Unlock()
}

func (p *acpPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	c := p.client
	p.client = nil
	p.mu.Unlock()
	if c != nil {
		c.close(true)
	}
	p.teardownWG.Wait()
}

func buildUpdatedSession(in acpTurnInput, out acpTurnOutcome, assistantHash [32]byte) *acpSession {
	var turnMsgIDs map[int]string
	if out.lease != nil && out.lease.session != nil && len(out.lease.session.turnMsgIDs) > 0 {
		for idx, id := range out.lease.session.turnMsgIDs {
			if idx < out.lease.prefixLen {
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
		cfg:             in.cfg.clone(),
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
	isStopped func() bool,
	onResult func(Result) ([32]byte, bool),
) (Result, error) {
	var logPath func(string)
	if in.pathLog != nil {
		logPath = func(path string) {
			p.pathLogMu.Lock()
			_, _ = fmt.Fprintf(in.pathLog, "agy-acp path=%s\n", path)
			p.pathLogMu.Unlock()
		}
	}
	var avoid *acpClient
	for attempt := 0; attempt < 2; attempt++ {
		c, reused, err := p.acquire(ctx, agy, in.opts.workDir, avoid)
		if err != nil {
			return Result{}, err
		}
		out, err := c.runTurn(ctx, in, &p.store, logPath, onThought, onDelta, isStopped)
		if err == nil {
			recorded := false
			if onResult != nil {
				if assistantHash, ok := onResult(out.res); ok && out.res.ConversationID != "" {
					sess := buildUpdatedSession(in, out, assistantHash)
					out.lease.Commit(sess)
					recorded = true
				}
			}
			if !recorded {
				out.lease.Abort(true)
				if out.res.ConversationID != "" {
					c.closeSession(ctx, out.res.ConversationID)
				}
			}
			p.release(c)
			return out.res, nil
		}
		p.release(c)
		// If session/cancel hung past acpCancelGrace, the subprocess is wedged:
		// evict and synchronously reap its process group before returning.
		if errors.Is(err, errACPCancelHung) {
			p.evictClient(c, true)
			return Result{}, err
		}
		// Clean JSON-RPC errors, 429 warning banners, and clean session/cancel
		// aborts leave the multiplexed ACP client healthy for concurrent and
		// subsequent turns; only evict when the transport itself died.
		if !c.alive() {
			p.evictClient(c, ctx.Err() != nil)
			if reused && !out.streamed && ctx.Err() == nil && errors.Is(err, errACPWorkerGone) {
				avoid = c
				continue
			}
		}
		return Result{}, err
	}
	return Result{}, errACPWorkerGone
}
