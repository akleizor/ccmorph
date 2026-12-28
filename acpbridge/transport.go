package acpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

var (
	errACPWorkerGone = errors.New("acp worker closed")
	errACPCancelHung = errors.New("acp ignored session/cancel")

	acpBootTimeout = 60 * time.Second
	termGrace      = 2 * time.Second
	killConfirm    = 1 * time.Second
)

const (
	acpCloseSessionTimeout = 2 * time.Second
	acpCancelGrace         = 500 * time.Millisecond
	acpStderrTailCap       = 16 << 10
)

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string {
	if rawJSONSet(e.Data) {
		var compact bytes.Buffer
		if json.Compact(&compact, e.Data) == nil && compact.Len() > 0 {
			return e.Message + ": " + compact.String()
		}
	}
	return e.Message
}

type acpUsage struct {
	InputTokens       int `json:"inputTokens"`
	OutputTokens      int `json:"outputTokens"`
	CachedReadTokens  int `json:"cachedReadTokens"`
	CachedWriteTokens int `json:"cachedWriteTokens"`
	ThoughtTokens     int `json:"thoughtTokens"`
}

type acpConfigOption struct {
	ID      string `json:"id"`
	Options []struct {
		Value string `json:"value"`
	} `json:"options"`
}

const (
	evThought uint8 = iota
	evDelta
	evUsage
)

type acpEvent struct {
	kind       uint8
	text       string
	used, size int
}

type turnHooks struct {
	onThought, onDelta func(string)
	isStopped          func() bool
	onStop, onPing     func()
}

// eventQueue decouples stdout reading from HTTP SSE writes so readLoop never blocks.
type eventQueue struct {
	mu                sync.Mutex
	closed            bool
	items             []acpEvent
	notify            chan struct{}
	thought, response strings.Builder
	used, size        int
	stopSent          bool
}

func newEventQueue() *eventQueue { return &eventQueue{notify: make(chan struct{}, 1)} }

func (q *eventQueue) push(ev acpEvent) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, ev)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *eventQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}

func (q *eventQueue) drain(h turnHooks) {
	for {
		q.mu.Lock()
		batch := q.items
		q.items = nil
		q.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, ev := range batch {
			switch ev.kind {
			case evThought:
				q.thought.WriteString(ev.text)
				if h.onThought != nil {
					h.onThought(ev.text)
				}
			case evDelta:
				q.response.WriteString(ev.text)
				if h.onDelta != nil {
					h.onDelta(ev.text)
					if !q.stopSent && h.isStopped != nil && h.isStopped() {
						q.stopSent = true
						if h.onStop != nil {
							h.onStop()
						}
					}
				}
			case evUsage:
				if ev.used > 0 {
					q.used = ev.used
				}
				if ev.size > 0 {
					q.size = ev.size
				}
			}
		}
	}
}

type acpRPCResult struct {
	result json.RawMessage
	err    error
}

type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.buf.Len() > acpStderrTailCap {
		b.buf.Next(b.buf.Len() - acpStderrTailCap)
	}
	return n, err
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type acpProc struct {
	cmd           *exec.Cmd
	pgid          int
	stdin, stdout *os.File
	stderr        *tailBuffer
}

type acpLifecycle struct {
	shuttingDown *atomic.Bool
	active       atomic.Int64
	closed       atomic.Bool
	cancelAt     atomic.Int64
	waitDone     chan struct{}
	readDone     chan struct{}
	sendWG       sync.WaitGroup
}

type acpClient struct {
	proc                   acpProc
	canClose, canSysAppend bool

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[int]chan acpRPCResult
	queues  map[string]*eventQueue
	dead    bool
	termErr error

	effortClamp  map[string]string
	modelEfforts map[string][]string
	backend      Backend

	life acpLifecycle
}

func startACPClient(ctx context.Context, backend Backend, binary, workDir string) (*acpClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := backend.name()
	if workDir != "" {
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			return nil, fmt.Errorf("prepare %s workDir %s: %w", name, workDir, err)
		}
	}
	cmd, err := backend.prepareCommand(binary, workDir)
	if err != nil {
		return nil, err
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open %s acp stdin: %w", name, err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_, _ = stdinR.Close(), stdinW.Close()
		return nil, fmt.Errorf("open %s acp stdout: %w", name, err)
	}

	stderr := &tailBuffer{}
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = workDir, stdinR, stdoutW, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_, _, _, _ = stdinR.Close(), stdinW.Close(), stdoutR.Close(), stdoutW.Close()
		return nil, fmt.Errorf("start %s acp: %w", name, err)
	}
	_, _ = stdinR.Close(), stdoutW.Close()

	c := &acpClient{
		proc: acpProc{
			cmd: cmd, pgid: cmd.Process.Pid, stdin: stdinW, stdout: stdoutR, stderr: stderr,
		},
		nextID: 1, pending: make(map[int]chan acpRPCResult), queues: make(map[string]*eventQueue),
		effortClamp: make(map[string]string), modelEfforts: make(map[string][]string),
		backend: backend,
		life: acpLifecycle{
			waitDone: make(chan struct{}), readDone: make(chan struct{}),
		},
	}
	go func() { _ = cmd.Wait(); close(c.life.waitDone) }()
	go c.readLoop()

	initRaw, err := c.call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		c.close(true)
		return nil, err
	}
	var initRes struct {
		AgentCapabilities struct {
			SessionCapabilities struct {
				Close json.RawMessage `json:"close"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(initRaw, &initRes) == nil {
		c.canClose = rawJSONSet(initRes.AgentCapabilities.SessionCapabilities.Close)
	}
	c.canSysAppend = backend.canSysAppend(initRaw)
	return c, nil
}

func rawJSONSet(r json.RawMessage) bool {
	t := bytes.TrimSpace(r)
	return len(t) > 0 && !bytes.Equal(t, []byte("null"))
}

func (c *acpClient) signalTerm() {
	if c.life.cancelAt.CompareAndSwap(0, time.Now().UnixNano()) {
		_ = syscall.Kill(-c.proc.pgid, syscall.SIGTERM)
	}
}

func (c *acpClient) waitExit(d time.Duration) bool {
	select {
	case <-c.life.waitDone:
		return true
	case <-time.After(d):
		return false
	}
}

func (c *acpClient) close(forceReap bool) {
	if !c.life.closed.CompareAndSwap(false, true) {
		<-c.life.waitDone
		<-c.life.readDone
		c.life.sendWG.Wait()
		return
	}
	if forceReap {
		c.signalTerm()
	}
	_ = c.proc.stdin.Close()
	if !forceReap && !c.waitExit(500*time.Millisecond) {
		c.signalTerm()
	}
	if !c.waitExit(termGrace) || forceReap || c.life.cancelAt.Load() != 0 || proc.ProbeGroup(c.proc.pgid) != proc.Gone {
		c.signalTerm()
		reapGroup(c.proc.pgid, c.life.cancelAt.Load())
	}
	<-c.life.waitDone
	_ = c.proc.stdout.Close()
	<-c.life.readDone
	c.life.sendWG.Wait()
}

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
	for deadline := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		if proc.ProbeGroup(pgid) == proc.Gone {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}

func (c *acpClient) markDead(err error) {
	c.mu.Lock()
	if !c.dead {
		c.dead, c.termErr = true, err
	}
	c.mu.Unlock()
}

func (c *acpClient) alive() bool {
	if c.life.closed.Load() || c.life.cancelAt.Load() != 0 {
		return false
	}
	c.mu.Lock()
	dead := c.dead
	c.mu.Unlock()
	if dead {
		return false
	}
	select {
	case <-c.life.waitDone:
		return false
	default:
		return true
	}
}

func (c *acpClient) waitStderr() string {
	c.waitExit(200 * time.Millisecond)
	return strings.TrimSpace(c.proc.stderr.String())
}

func (c *acpClient) send(ctx context.Context, obj any) (writeFailed bool, err error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	_, err = c.proc.stdin.Write(append(data, '\n'))
	return err != nil, err
}

func (c *acpClient) readLoop() {
	defer close(c.life.readDone)
	br := bufio.NewReaderSize(c.proc.stdout, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			c.handleStdoutLine(trimmed)
		}
		if err != nil {
			break
		}
	}
	termErr := errACPWorkerGone
	if msg := c.waitStderr(); msg != "" {
		termErr = fmt.Errorf("%w: %s", errACPWorkerGone, msg)
	}
	c.mu.Lock()
	if !c.dead {
		c.dead, c.termErr = true, termErr
	} else if c.termErr != nil {
		termErr = c.termErr
	}
	waiters := c.pending
	c.pending = make(map[int]chan acpRPCResult)
	c.mu.Unlock()
	for _, ch := range waiters {
		ch <- acpRPCResult{err: termErr}
	}
}

func (c *acpClient) handleStdoutLine(line []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *acpRPCError    `json:"error"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return
	}
	if msg.Method != "" && rawJSONSet(msg.ID) {
		idCopy, paramsCopy, method := json.RawMessage(bytes.Clone(msg.ID)), json.RawMessage(bytes.Clone(msg.Params)), msg.Method
		c.life.sendWG.Add(1)
		go func() {
			defer c.life.sendWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), acpCloseSessionTimeout)
			defer cancel()
			reply := map[string]any{"jsonrpc": "2.0", "id": idCopy}
			if method == "session/request_permission" {
				reply["result"] = denyPermissionResult(paramsCopy)
			} else {
				reply["error"] = map[string]any{"code": -32601, "message": "method not found: " + method}
			}
			_, _ = c.send(ctx, reply)
		}()
		return
	}
	if msg.Method == "session/update" {
		c.handleSessionUpdate(msg.Params)
		return
	}
	if rawJSONSet(msg.ID) && (len(msg.Result) > 0 || msg.Error != nil) {
		id, err := strconv.Atoi(strings.TrimSpace(string(msg.ID)))
		if err != nil {
			return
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

func (c *acpClient) handleSessionUpdate(params json.RawMessage) {
	var up struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string `json:"sessionUpdate"`
			Used, Size    int
			Content       struct{ Type, Text string } `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &up) != nil {
		return
	}
	c.mu.Lock()
	q := c.queues[up.SessionID]
	c.mu.Unlock()
	if q == nil {
		return
	}
	switch up.Update.SessionUpdate {
	case "agent_thought_chunk":
		if up.Update.Content.Type == "text" && up.Update.Content.Text != "" {
			q.push(acpEvent{kind: evThought, text: up.Update.Content.Text})
		}
	case "agent_message_chunk":
		if up.Update.Content.Type == "text" && up.Update.Content.Text != "" {
			q.push(acpEvent{kind: evDelta, text: up.Update.Content.Text})
		}
	case "usage_update":
		if up.Update.Used > 0 || up.Update.Size > 0 {
			q.push(acpEvent{kind: evUsage, used: up.Update.Used, size: up.Update.Size})
		}
	}
}

func denyPermissionResult(params json.RawMessage) map[string]any {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &p) == nil {
		for _, opt := range p.Options {
			if opt.OptionID != "" && strings.HasPrefix(strings.ToLower(opt.Kind), "reject") {
				return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": opt.OptionID}}
			}
		}
	}
	return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}
}

func (c *acpClient) cancelSession(sessionID string) {
	if sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpCancelGrace)
	defer cancel()
	_, _ = c.send(ctx, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sessionID}})
}

func (c *acpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.roundTrip(ctx, method, params, "", nil, turnHooks{})
}

func (c *acpClient) registerCall(sessionID string, q *eventQueue) (int, chan acpRPCResult, error) {
	ch := make(chan acpRPCResult, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return 0, nil, c.termErr
	}
	id := c.nextID
	c.nextID++
	c.pending[id] = ch
	if q != nil && sessionID != "" {
		c.queues[sessionID] = q
	}
	return id, ch, nil
}

func startPingTicker(q *eventQueue, hooks turnHooks) (<-chan struct{}, <-chan time.Time, func()) {
	if q == nil {
		return nil, nil, func() {}
	}
	if hooks.onPing != nil && ssePingInterval > 0 {
		ticker := time.NewTicker(ssePingInterval)
		return q.notify, ticker.C, ticker.Stop
	}
	return q.notify, nil, func() {}
}

func (c *acpClient) roundTrip(ctx context.Context, method string, params any, sessionID string, q *eventQueue, hooks turnHooks) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, ch, err := c.registerCall(sessionID, q)
	if err != nil {
		return nil, err
	}
	unregister := func() {
		c.unregisterQueue(sessionID, q)
	}
	keepPending := false
	defer func() {
		unregister()
		if !keepPending {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
		}
	}()

	if err := c.sendRequest(ctx, id, method, params); err != nil {
		return nil, err
	}

	notify, pingC, stopPing := startPingTicker(q, hooks)
	defer stopPing()
	for {
		select {
		case <-notify:
			q.drain(hooks)
		case <-pingC:
			hooks.onPing()
		case res := <-ch:
			unregister()
			if q != nil {
				hooks.onStop = nil
				q.drain(hooks)
			}
			return res.result, res.err
		case <-ctx.Done():
			unregister()
			if method == "session/prompt" && sessionID != "" {
				var cancelErr error
				keepPending, cancelErr = c.cancelPrompt(ctx, sessionID, id, ch)
				return nil, cancelErr
			}
			return nil, ctx.Err()
		}
	}
}

func (c *acpClient) unregisterQueue(sessionID string, q *eventQueue) {
	if q == nil {
		return
	}
	if sessionID != "" {
		c.mu.Lock()
		if c.queues[sessionID] == q {
			delete(c.queues, sessionID)
		}
		c.mu.Unlock()
	}
	q.close()
}

func (c *acpClient) sendRequest(ctx context.Context, id int, method string, params any) error {
	if writeFailed, err := c.send(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		if !writeFailed {
			return err
		}
		writeErr := fmt.Errorf("%w: write acp %s: %v", errACPWorkerGone, method, err)
		if ctx.Err() != nil {
			writeErr = fmt.Errorf("%w: %w", errACPCancelHung, ctx.Err())
		} else if msg := c.waitStderr(); msg != "" {
			writeErr = fmt.Errorf("%w: %s", errACPWorkerGone, msg)
		}
		c.markDead(writeErr)
		return writeErr
	}
	return nil
}

func (c *acpClient) cancelPrompt(ctx context.Context, sessionID string, id int, ch <-chan acpRPCResult) (bool, error) {
	c.cancelSession(sessionID)
	select {
	case <-ch:
		return false, ctx.Err()
	case <-time.After(acpCancelGrace):
		if c.life.active.Load() > 1 {
			c.life.sendWG.Add(1)
			go func() {
				defer c.life.sendWG.Done()
				defer func() {
					c.mu.Lock()
					delete(c.pending, id)
					c.mu.Unlock()
				}()
				<-ch
				c.closeSession(context.Background(), sessionID)
			}()
			return true, ctx.Err()
		}
		hungErr := fmt.Errorf("%w: %w", errACPCancelHung, ctx.Err())
		c.markDead(hungErr)
		return false, hungErr
	}
}

func (c *acpClient) cacheConfigOptions(model string, opts []acpConfigOption) {
	if model == "" {
		return
	}
	for _, opt := range opts {
		if opt.ID != "thought_level" || len(opt.Options) == 0 {
			continue
		}
		vals := make([]string, 0, len(opt.Options))
		for _, o := range opt.Options {
			if v := strings.ToLower(strings.TrimSpace(o.Value)); v != "" {
				vals = append(vals, v)
			}
		}
		if len(vals) > 0 {
			c.mu.Lock()
			c.modelEfforts[model] = vals
			c.mu.Unlock()
		}
		return
	}
}

func (c *acpClient) newSession(ctx context.Context, cwd, sysAppend string) (string, error) {
	if cwd == "" {
		cwd = "."
	}
	meta := c.backend.sessionNewMeta(sysAppend, c.canSysAppend)
	raw, err := c.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}, "_meta": meta})
	if err != nil {
		return "", err
	}
	var res struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
		Models        struct {
			CurrentModelID string `json:"currentModelId"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &res) != nil || res.SessionID == "" {
		return "", fmt.Errorf("%s acp session/new returned no sessionId", c.backend.name())
	}
	c.cacheConfigOptions(res.Models.CurrentModelID, res.ConfigOptions)
	return res.SessionID, nil
}

func (c *acpClient) closeSession(ctx context.Context, sessionID string) {
	if !c.canClose || sessionID == "" || ctx.Err() != nil || !c.alive() || (c.life.shuttingDown != nil && c.life.shuttingDown.Load()) {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, acpCloseSessionTimeout)
	defer cancel()
	_, _ = c.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID})
}

func (c *acpClient) setModel(ctx context.Context, sessionID, model string) error {
	if model == "" {
		return nil
	}
	raw, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model})
	if err == nil && len(raw) > 0 {
		var res struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(raw, &res) == nil {
			c.cacheConfigOptions(model, res.ConfigOptions)
		}
	}
	return err
}

func effortCandidates(effort string, advertised []string) []string {
	var ladder []string
	if effort == "none" {
		ladder = append([]string{"none"}, profile.Efforts...)
	} else {
		idx := slices.Index(profile.Efforts, effort)
		ladder = append(ladder, effort)
		for i := idx - 1; i >= 0; i-- {
			ladder = append(ladder, profile.Efforts[i])
		}
		for i := idx + 1; idx >= 0 && i < len(profile.Efforts); i++ {
			ladder = append(ladder, profile.Efforts[i])
		}
	}
	if len(advertised) == 0 {
		return ladder
	}
	for _, cand := range ladder {
		if slices.Contains(advertised, cand) {
			return []string{cand}
		}
	}
	if effort == "none" {
		return nil
	}
	return ladder
}

func isEffortUnsupportedError(effort string, err error) bool {
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "is not offered for") || strings.Contains(low, "not supported for model") || strings.Contains(low, "thought_level") {
		return true
	}
	var rpcErr *acpRPCError
	return effort == "none" && errors.As(err, &rpcErr) && rpcErr.Code == -32602
}

func (c *acpClient) setEffort(ctx context.Context, sessionID, model, effort string) error {
	if effort == "" {
		return nil
	}
	cacheKey := model + "\x00" + effort
	c.mu.Lock()
	clamped, hasClamp := c.effortClamp[cacheKey]
	advertised := c.modelEfforts[model]
	c.mu.Unlock()
	if hasClamp {
		if clamped == "" {
			return nil
		}
		effort = clamped
	}
	cands := effortCandidates(effort, advertised)
	if len(cands) == 0 {
		return nil
	}
	var lastErr error
	for _, cand := range cands {
		_, err := c.call(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID, "configId": "thought_level", "value": cand,
		})
		if err == nil {
			if model != "" && cand != effort {
				c.mu.Lock()
				c.effortClamp[cacheKey] = cand
				c.mu.Unlock()
			}
			return nil
		}
		if !isEffortUnsupportedError(effort, err) {
			return err
		}
		lastErr = err
	}
	if effort == "none" {
		if model != "" {
			c.mu.Lock()
			c.effortClamp[cacheKey] = ""
			c.mu.Unlock()
		}
		return nil
	}
	return lastErr
}

var mimeExtensions = map[string]string{
	"application/pdf": ".pdf", "image/png": ".png", "image/jpeg": ".jpg",
	"image/jpg": ".jpg", "image/webp": ".webp", "image/gif": ".gif",
}

func acpPromptBlocks(prompt string, media []mediaAttachment) []map[string]any {
	blocks := make([]map[string]any, 0, 1+len(media))
	if prompt != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": prompt})
	}
	for i, m := range media {
		if m.kind == "image" {
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": m.mediaType, "data": m.payload})
			continue
		}
		ext := mimeExtensions[strings.ToLower(strings.TrimSpace(m.mediaType))]
		if ext == "" {
			ext = ".bin"
		}
		blocks = append(blocks, map[string]any{
			"type": "resource",
			"resource": map[string]any{
				"uri": fmt.Sprintf("file:///attachment-%d%s", i+1, ext), "mimeType": m.mediaType, "blob": m.payload,
			},
		})
	}
	return blocks
}

func thoughtAlreadyCounted(rawIn, rawOut, cached, thought, usedTokens int) bool {
	if usedTokens <= 0 || rawOut < thought {
		return false
	}
	return rawIn+rawOut == usedTokens || (cached > 0 && rawIn+cached+rawOut == usedTokens)
}

func resolveACPInputTokens(rawIn, outTok, cached, usedTokens int) int {
	if rawIn == 0 && usedTokens > 0 && usedTokens >= outTok {
		return max(0, usedTokens-outTok-cached)
	}
	if cached > 0 && rawIn > 0 && usedTokens > 0 {
		for _, usedIn := range []int{usedTokens - outTok, usedTokens} {
			if usedIn >= 0 && rawIn+cached == usedIn {
				return rawIn
			}
			if usedIn >= 0 && rawIn == usedIn {
				return max(0, rawIn-cached)
			}
		}
	}
	if cached > 0 && rawIn >= cached {
		return rawIn - cached
	}
	return rawIn
}

func normalizeACPUsage(u acpUsage, usedTokens int) (inTok, outTok, cacheRead, cacheCreate, thought int) {
	cacheRead, cacheCreate, thought = max(0, u.CachedReadTokens), max(0, u.CachedWriteTokens), max(0, u.ThoughtTokens)
	rawIn, rawOut, cached := max(0, u.InputTokens), max(0, u.OutputTokens), cacheRead+cacheCreate

	outTok = rawOut
	if thought > 0 && !thoughtAlreadyCounted(rawIn, rawOut, cached, thought, usedTokens) {
		outTok = rawOut + thought
	}
	inTok = resolveACPInputTokens(rawIn, outTok, cached, usedTokens)
	return inTok, outTok, cacheRead, cacheCreate, thought
}
