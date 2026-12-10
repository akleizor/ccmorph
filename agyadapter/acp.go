package agyadapter

import (
	"bufio"
	"bytes"
	"context"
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

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpUpdateParams struct {
	Update struct {
		SessionUpdate string `json:"sessionUpdate"`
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
	onThought      func(string)
	onDelta        func(string)
	streamed       bool
}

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
	acpMaxIdleWorkers = 2
	acpIdleTimeout    = 15 * time.Minute
)

// acpWorker holds one initialized `agy acp --stdio` subprocess so subsequent
// turns reuse the warm Antigravity language server (`session/new` takes ~0ms
// instead of paying a multi-second cold boot per turn).
type acpWorker struct {
	cmd            *exec.Cmd
	pgid           int
	stdin          *os.File
	stdout         *os.File
	sc             *bufio.Scanner
	stderr         *syncBuffer
	nextID         int
	cliDir         string
	cleanupDir     bool
	readySessionID string
	readyCWD       string
	cancelAt       atomic.Int64
	closed         atomic.Bool
	waitDone       chan struct{}
	idleTimer      *time.Timer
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

// prepareStrictACPDir writes settings.json with toolPermission=strict so
// `agy acp --cli_dir_name` always routes built-in tool attempts through
// session/request_permission (which this adapter denies), even when the user's
// own ~/.gemini/antigravity-cli/settings.json sets always-proceed.
func prepareStrictACPDir(workDir string) (dir string, cleanup bool, err error) {
	if workDir != "" {
		dir = filepath.Join(workDir, "acp-cli")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", false, err
		}
	} else {
		dir, err = os.MkdirTemp("", "ccmorph-agy-acp-*")
		if err != nil {
			return "", false, err
		}
		cleanup = true
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"toolPermission":"strict"}`+"\n"), 0o600); err != nil {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
		return "", false, err
	}
	return dir, cleanup, nil
}

func startACPWorker(ctx context.Context, agy, workDir string) (*acpWorker, error) {
	cliDir, cleanupDir, err := prepareStrictACPDir(workDir)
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
			if cleanupDir {
				_ = os.RemoveAll(cliDir)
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
		"--cli_dir_name", cliDir,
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
		cmd:        cmd,
		pgid:       cmd.Process.Pid,
		stdin:      stdinW,
		stdout:     stdoutR,
		sc:         sc,
		stderr:     stderr,
		nextID:     1,
		cliDir:     cliDir,
		cleanupDir: cleanupDir,
		waitDone:   make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(w.waitDone)
	}()

	stopWatch := w.watchContext(ctx)
	_, err = w.roundTrip(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, nil)
	stopWatch()
	if err != nil {
		w.close(true)
		return nil, err
	}
	return w, nil
}

// watchContext cancels the worker's process group if ctx ends while a turn or
// handshake is blocked reading stdout. If the group ignores SIGTERM past
// termGrace, watchContext escalates to SIGKILL so the stdout pipe closes and
// blocked reads unblock deterministically. Calling the returned stop function
// disarms the watcher once the operation finishes.
func (w *acpWorker) watchContext(ctx context.Context) func() {
	done := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-ctx.Done():
			w.signalTerm()
			select {
			case <-w.waitDone:
			case <-time.After(termGrace):
				reapGroup(w.pgid, w.cancelAt.Load())
			}
		case <-done:
		}
	}()
	return func() { once.Do(func() { close(done) }) }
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
	if w.cleanupDir {
		_ = os.RemoveAll(w.cliDir)
	}
}

func (w *acpWorker) alive() bool {
	if w.closed.Load() {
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
		// Deny any server-initiated request (such as session/request_permission)
		// so agy never executes its own built-in tools behind Claude Code.
		if msg.Method != "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			_ = w.send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  denyPermissionResult(msg.Params),
			})
			continue
		}
		if msg.Method == "session/update" && sink != nil {
			var up acpUpdateParams
			if json.Unmarshal(msg.Params, &up) == nil &&
				up.Update.Content.Type == "text" &&
				up.Update.Content.Text != "" {
				switch up.Update.SessionUpdate {
				case "agent_thought_chunk":
					sink.pushThought(up.Update.Content.Text)
				case "agent_message_chunk":
					sink.pushDelta(up.Update.Content.Text)
				}
			}
			continue
		}
		if strings.TrimSpace(string(msg.ID)) == wantID && (len(msg.Result) > 0 || msg.Error != nil) {
			if msg.Error != nil {
				return nil, errors.New(msg.Error.Message)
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

func (w *acpWorker) newSession(ctx context.Context, cwd string) (string, error) {
	newResRaw, err := w.roundTrip(ctx, "session/new", map[string]any{
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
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

func (w *acpWorker) runTurn(
	ctx context.Context,
	opts agyOpts,
	prompt string,
	media []mediaAttachment,
	onThought func(string),
	onDelta func(string),
) (Result, bool, error) {
	w.stderr.Reset()
	stopWatch := w.watchContext(ctx)
	defer stopWatch()

	cwd := cwdOrDot(opts.workDir)
	sessionID := ""
	if w.readyCWD == cwd {
		sessionID = w.readySessionID
	}
	w.readySessionID, w.readyCWD = "", ""
	if sessionID == "" {
		var err error
		sessionID, err = w.newSession(ctx, cwd)
		if err != nil {
			return Result{}, false, err
		}
	}
	if opts.model != "" {
		if _, err := w.roundTrip(ctx, "session/set_model", map[string]any{
			"sessionId": sessionID,
			"modelId":   opts.model,
		}, nil); err != nil {
			return Result{}, false, err
		}
	}
	if opts.effort != "" {
		if _, err := w.roundTrip(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID,
			"configId":  "thought_level",
			"value":     opts.effort,
		}, nil); err != nil {
			return Result{}, false, err
		}
	}
	if opts.jsonSchema != "" {
		note := "Return ONLY raw JSON matching this schema (no markdown fences): " + opts.jsonSchema
		if prompt != "" {
			prompt += "\n\n" + note
		} else {
			prompt = note
		}
	}
	sink := &acpStreamSink{onThought: onThought, onDelta: onDelta}
	promptResRaw, err := w.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    acpPromptBlocks(prompt, media),
	}, sink)
	if err != nil {
		return Result{}, sink.streamed, err
	}
	var pr acpPromptResult
	_ = json.Unmarshal(promptResRaw, &pr)
	if sink.pendingWarning != "" {
		if pr.Usage == (acpUsage{}) {
			msg, _ := acpWarningBanner(sink.pendingWarning)
			return Result{}, false, errors.New(msg)
		}
		sink.flushPendingWarning()
	}
	res := Result{
		ConversationID: sessionID,
		Status:         "SUCCESS",
		Thought:        sink.thought.String(),
		Response:       sink.resp.String(),
	}
	res.Usage.InputTokens = pr.Usage.InputTokens
	res.Usage.OutputTokens = pr.Usage.OutputTokens
	res.Usage.CacheReadTokens = pr.Usage.CachedReadTokens
	res.Usage.CacheCreationTokens = pr.Usage.CachedWriteTokens
	res.Usage.ThinkingTokens = pr.Usage.ThoughtTokens
	return res, sink.streamed, nil
}

// acpPool caches up to acpMaxIdleWorkers initialized `agy acp --stdio` workers
// for reuse across turns. Concurrent turns each check out their own worker so
// requests never serialize behind one another, and errored or cancelled workers
// are always discarded rather than returned.
type acpPool struct {
	mu      sync.Mutex
	closed  bool
	idle    []*acpWorker
	warming chan struct{}
}

func bootReadyACPWorker(ctx context.Context, agy, workDir string) (*acpWorker, error) {
	w, err := startACPWorker(ctx, agy, workDir)
	if err != nil {
		return nil, err
	}
	cwd := cwdOrDot(workDir)
	stopWatch := w.watchContext(ctx)
	sid, err := w.newSession(ctx, cwd)
	stopWatch()
	if err != nil {
		w.close(ctx.Err() != nil)
		return nil, err
	}
	w.readySessionID = sid
	w.readyCWD = cwd
	return w, nil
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

	if w, err := bootReadyACPWorker(ctx, agy, workDir); err == nil {
		p.release(w)
	}

	p.mu.Lock()
	if p.warming == done {
		p.warming = nil
	}
	close(done)
	p.mu.Unlock()
}

func (p *acpPool) popIdleLocked() *acpWorker {
	for len(p.idle) > 0 {
		n := len(p.idle) - 1
		w := p.idle[n]
		p.idle[n] = nil
		p.idle = p.idle[:n]
		if w.idleTimer != nil {
			w.idleTimer.Stop()
			w.idleTimer = nil
		}
		if w.alive() {
			return w
		}
		go w.close(false)
	}
	return nil
}

func (p *acpPool) acquire(ctx context.Context, agy, workDir string, allowIdle bool) (*acpWorker, bool, error) {
	if allowIdle {
		p.mu.Lock()
		if w := p.popIdleLocked(); w != nil {
			p.mu.Unlock()
			return w, true, nil
		}
		done := p.warming
		p.warming = nil
		p.mu.Unlock()

		if done != nil {
			select {
			case <-done:
				p.mu.Lock()
				w := p.popIdleLocked()
				p.mu.Unlock()
				if w != nil {
					return w, true, nil
				}
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
	}
	w, err := startACPWorker(ctx, agy, workDir)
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
	workers := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, w := range workers {
		w.close(true)
	}
}

func (p *acpPool) run(
	ctx context.Context,
	agy string,
	opts agyOpts,
	prompt string,
	media []mediaAttachment,
	onThought func(string),
	onDelta func(string),
) (Result, error) {
	for attempt := 0; attempt < 2; attempt++ {
		w, reused, err := p.acquire(ctx, agy, opts.workDir, attempt == 0)
		if err != nil {
			return Result{}, err
		}
		res, streamed, err := w.runTurn(ctx, opts, prompt, media, onThought, onDelta)
		if err == nil {
			p.release(w)
			return res, nil
		}
		w.close(ctx.Err() != nil)
		// If a pooled worker died silently before streaming anything (e.g.
		// upstream idle disconnect), retry once on a fresh worker.
		if reused && !streamed && ctx.Err() == nil && errors.Is(err, errACPWorkerGone) {
			continue
		}
		return Result{}, err
	}
	return Result{}, errACPWorkerGone
}
