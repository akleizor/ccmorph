package agyadapter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

type mediaAttachment struct {
	kind      string // "image" or "resource"
	mediaType string
	payload   string // base64
}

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
			Close json.RawMessage `json:"close"`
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

type acpConfigOption struct {
	ID      string `json:"id"`
	Options []struct {
		Value string `json:"value"`
	} `json:"options"`
}

type acpEventKind uint8

const (
	evThought acpEventKind = iota
	evDelta
	evUsage
)

type acpEvent struct {
	kind       acpEventKind
	text       string
	used, size int
}

// acpSink decouples stdout reading from HTTP SSE writes so readLoop never blocks.
type acpSink struct {
	mu        sync.Mutex
	closed    bool
	queue     []acpEvent
	notify    chan struct{}
	thought   strings.Builder
	response  strings.Builder
	used      int
	size      int
	onThought func(string)
	onDelta   func(string)
	isStopped func() bool
	onStop    func()
	stopSent  bool
	onPing    func()
}

func newACPSink(onThought, onDelta func(string), isStopped func() bool, onStop, onPing func()) *acpSink {
	return &acpSink{
		notify:    make(chan struct{}, 1),
		onThought: onThought,
		onDelta:   onDelta,
		isStopped: isStopped,
		onStop:    onStop,
		onPing:    onPing,
	}
}

func (s *acpSink) enqueue(ev acpEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.queue = append(s.queue, ev)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *acpSink) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *acpSink) drain() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		batch := s.queue
		s.queue = nil
		s.mu.Unlock()
		for _, ev := range batch {
			switch ev.kind {
			case evThought:
				if ev.text != "" {
					s.thought.WriteString(ev.text)
					if s.onThought != nil {
						s.onThought(ev.text)
					}
				}
			case evDelta:
				if ev.text != "" {
					s.response.WriteString(ev.text)
					if s.onDelta != nil {
						s.onDelta(ev.text)
						if !s.stopSent && s.isStopped != nil && s.isStopped() {
							s.stopSent = true
							if s.onStop != nil {
								s.onStop()
							}
						}
					}
				}
			case evUsage:
				if ev.used > 0 {
					s.used = ev.used
				}
				if ev.size > 0 {
					s.size = ev.size
				}
			}
		}
	}
}

var (
	errACPWorkerGone = errors.New("agy acp worker closed")
	errACPCancelHung = errors.New("agy acp ignored session/cancel")

	acpMaxPromptBytes = 160 * 1024
	acpBootTimeout    = 60 * time.Second
)

const (
	acpCloseSessionTimeout   = 2 * time.Second
	acpCancelGrace           = 500 * time.Millisecond
	acpIsolatedGeminiDirName = "ccmorph-acp"
	acpStrictCLIDirName      = "ccmorph-strict"
	acpStderrTailCap         = 16 << 10
	maxCachedSessions        = 32
)

type acpWriteError struct{ err error }

func (e *acpWriteError) Error() string { return e.err.Error() }
func (e *acpWriteError) Unwrap() error { return e.err }

type acpRPCResult struct {
	result json.RawMessage
	err    error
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
		b.buf.Next(b.buf.Len() - acpStderrTailCap)
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var strictAuthRelPaths = []string{
	"oauth_creds.json",
	"google_accounts.json",
	"installation_id",
	filepath.Join("antigravity-cli", "antigravity-oauth-token"),
	filepath.Join("antigravity-cli", "installation_id"),
}

func syncStrictAuthSymlinks() (bool, error) {
	home := paths.Home()
	if home == "" {
		return false, errors.New("resolve user home directory")
	}
	userGemini := filepath.Join(home, ".gemini")
	geminiDir := filepath.Join(userGemini, acpIsolatedGeminiDirName)
	if err := os.MkdirAll(filepath.Join(geminiDir, "antigravity-cli"), 0o700); err != nil {
		return false, err
	}
	anyChanged := false
	for _, rel := range strictAuthRelPaths {
		changed, err := syncAuthSymlink(filepath.Join(userGemini, rel), filepath.Join(geminiDir, rel))
		if err != nil {
			return anyChanged, err
		}
		anyChanged = anyChanged || changed
	}
	return anyChanged, nil
}

func syncExistingStrictAuthSymlinks() {
	home := paths.Home()
	if home == "" {
		return
	}
	geminiDir := filepath.Join(home, ".gemini", acpIsolatedGeminiDirName)
	if !paths.Exists(geminiDir) {
		return
	}
	_, _ = syncStrictAuthSymlinks()
}

func prepareStrictACPDir() (string, error) {
	home := paths.Home()
	if home == "" {
		return "", errors.New("resolve user home directory")
	}
	geminiDir := filepath.Join(home, ".gemini", acpIsolatedGeminiDirName)
	if _, err := syncStrictAuthSymlinks(); err != nil {
		return "", err
	}
	const strictSettings = `{"toolPermission":"strict"}` + "\n"
	settingsPath := filepath.Join(geminiDir, "antigravity-cli", acpStrictCLIDirName, "settings.json")
	if existing, err := os.ReadFile(settingsPath); err != nil || string(existing) != strictSettings {
		if err := paths.AtomicWrite(paths.WriteIn{
			Path:  settingsPath,
			Temp:  ".settings-*.tmp",
			Data:  []byte(strictSettings),
			Mode:  0o600,
			Mkdir: 0o700,
		}); err != nil {
			return "", err
		}
	}
	return geminiDir, nil
}

func syncAuthSymlink(src, dst string) (bool, error) {
	target, lerr := os.Readlink(dst)
	linked := lerr == nil && target == src

	srcInfo, srcErr := os.Stat(src)
	if srcErr != nil {
		if !errors.Is(srcErr, os.ErrNotExist) {
			return false, srcErr
		}
		if linked {
			_ = os.Remove(dst)
			return true, nil
		}
		return false, nil
	}
	if linked {
		return false, nil
	}
	if dstInfo, err := os.Lstat(dst); err == nil && dstInfo.Mode().IsRegular() && dstInfo.ModTime().After(srcInfo.ModTime()) {
		data, rerr := os.ReadFile(dst)
		if rerr != nil {
			return false, rerr
		}
		valid := len(bytes.TrimSpace(data)) > 0 && (!strings.HasSuffix(src, ".json") || json.Valid(data))
		if valid {
			if freshSrc, serr := os.Stat(src); serr == nil && !freshSrc.ModTime().After(srcInfo.ModTime()) && os.SameFile(srcInfo, freshSrc) {
				if werr := paths.AtomicWrite(paths.WriteIn{
					Path:  src,
					Temp:  ".auth-*.tmp",
					Data:  data,
					Mode:  0o600,
					Mkdir: 0o700,
				}); werr != nil {
					return false, werr
				}
			}
		}
	}
	tmpLink := fmt.Sprintf("%s.link.%d.%d", dst, os.Getpid(), time.Now().UnixNano())
	if err := os.Symlink(src, tmpLink); err != nil {
		return false, err
	}
	if err := os.Rename(tmpLink, dst); err != nil {
		_ = os.Remove(tmpLink)
		return false, err
	}
	return true, nil
}

type acpClient struct {
	cmd          *exec.Cmd
	pgid         int
	stdin        *os.File
	stdout       *os.File
	stderr       *syncBuffer
	canClose     bool
	canSysAppend bool

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[int]chan acpRPCResult
	sinks   map[string]*acpSink
	dead    bool
	termErr error

	effortClamp  map[string]string
	modelEfforts map[string][]string

	shuttingDown *atomic.Bool
	active       atomic.Int64
	closed       atomic.Bool
	cancelAt     atomic.Int64
	waitDone     chan struct{}
	readDone     chan struct{}
	sendWG       sync.WaitGroup
}

func startACPClient(ctx context.Context, agy, workDir string) (*acpClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if workDir != "" {
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			return nil, fmt.Errorf("prepare agy workDir %s: %w", workDir, err)
		}
	}
	geminiDir, err := prepareStrictACPDir()
	if err != nil {
		return nil, fmt.Errorf("prepare agy acp settings: %w", err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open agy acp stdin: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, fmt.Errorf("open agy acp stdout: %w", err)
	}

	cmd := exec.Command(agy,
		"acp", "--stdio",
		"--gemini-dir", geminiDir,
		"--cli_dir_name", acpStrictCLIDirName,
		"--include-default-customizations=false",
	)
	cmd.Env = util.AgyChildEnv(os.Environ())
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("start agy acp: %w", err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()

	c := &acpClient{
		cmd:          cmd,
		pgid:         cmd.Process.Pid,
		stdin:        stdinW,
		stdout:       stdoutR,
		stderr:       stderr,
		nextID:       1,
		pending:      make(map[int]chan acpRPCResult),
		sinks:        make(map[string]*acpSink),
		effortClamp:  make(map[string]string),
		modelEfforts: make(map[string][]string),
		waitDone:     make(chan struct{}),
		readDone:     make(chan struct{}),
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
		c.canClose = rawJSONSet(initRes.AgentCapabilities.SessionCapabilities.Close)
		c.canSysAppend = initRes.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
	}
	return c, nil
}

func rawJSONSet(r json.RawMessage) bool {
	t := bytes.TrimSpace(r)
	return len(t) > 0 && !bytes.Equal(t, []byte("null"))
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
		c.sendWG.Wait()
		return
	}
	if forceReap {
		c.signalTerm()
		_ = c.stdin.Close()
		select {
		case <-c.waitDone:
		case <-time.After(termGrace):
			reapGroup(c.pgid, c.cancelAt.Load())
		}
		reapGroup(c.pgid, c.cancelAt.Load())
	} else {
		_ = c.stdin.Close()
		select {
		case <-c.waitDone:
		case <-time.After(500 * time.Millisecond):
			c.signalTerm()
			select {
			case <-c.waitDone:
			case <-time.After(termGrace):
				reapGroup(c.pgid, c.cancelAt.Load())
			}
		}
		if c.cancelAt.Load() != 0 || proc.ProbeGroup(c.pgid) != proc.Gone {
			c.signalTerm()
			reapGroup(c.pgid, c.cancelAt.Load())
		}
	}
	<-c.waitDone
	_ = c.stdout.Close()
	<-c.readDone
	c.sendWG.Wait()
}

func (c *acpClient) markDead(err error) {
	c.mu.Lock()
	if !c.dead {
		c.dead = true
		c.termErr = err
	}
	c.mu.Unlock()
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

func (c *acpClient) waitStderr() string {
	select {
	case <-c.waitDone:
	case <-time.After(200 * time.Millisecond):
	}
	return strings.TrimSpace(c.stderr.String())
}

func (c *acpClient) send(ctx context.Context, obj any) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if _, err := c.stdin.Write(data); err != nil {
		return &acpWriteError{err: err}
	}
	return nil
}

func (c *acpClient) readLoop() {
	defer close(c.readDone)
	br := bufio.NewReaderSize(c.stdout, 64<<10)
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
		c.dead = true
		c.termErr = termErr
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
	var msg acpMessage
	if json.Unmarshal(line, &msg) != nil {
		return
	}
	if msg.Method != "" && rawJSONSet(msg.ID) {
		idCopy := append(json.RawMessage(nil), msg.ID...)
		paramsCopy := append(json.RawMessage(nil), msg.Params...)
		method := msg.Method
		c.sendWG.Add(1)
		go func() {
			defer c.sendWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), acpCloseSessionTimeout)
			defer cancel()
			if method == "session/request_permission" {
				_ = c.send(ctx, map[string]any{"jsonrpc": "2.0", "id": idCopy, "result": denyPermissionResult(paramsCopy)})
			} else {
				_ = c.send(ctx, map[string]any{"jsonrpc": "2.0", "id": idCopy, "error": map[string]any{"code": -32601, "message": "method not found: " + method}})
			}
		}()
		return
	}
	if msg.Method == "session/update" {
		var up acpUpdateParams
		if json.Unmarshal(msg.Params, &up) != nil {
			return
		}
		c.mu.Lock()
		sink := c.sinks[up.SessionID]
		c.mu.Unlock()
		if sink == nil {
			return
		}
		switch up.Update.SessionUpdate {
		case "agent_thought_chunk":
			if up.Update.Content.Type == "text" {
				sink.enqueue(acpEvent{kind: evThought, text: up.Update.Content.Text})
			}
		case "agent_message_chunk":
			if up.Update.Content.Type == "text" {
				sink.enqueue(acpEvent{kind: evDelta, text: up.Update.Content.Text})
			}
		case "usage_update":
			if up.Update.Used > 0 || up.Update.Size > 0 {
				sink.enqueue(acpEvent{kind: evUsage, used: up.Update.Used, size: up.Update.Size})
			}
		}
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

func denyPermissionResult(params json.RawMessage) map[string]any {
	var p acpPermissionParams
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
	_ = c.send(ctx, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sessionID}})
}

func (c *acpClient) roundTrip(ctx context.Context, method string, params any, sessionID string, sink *acpSink) (json.RawMessage, error) {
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

	unregisterSink := func() {
		if sink == nil {
			return
		}
		if sessionID != "" {
			c.mu.Lock()
			if c.sinks[sessionID] == sink {
				delete(c.sinks, sessionID)
			}
			c.mu.Unlock()
		}
		sink.close()
	}
	keepPending := false
	defer func() {
		unregisterSink()
		if !keepPending {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
		}
	}()

	if err := c.send(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		var werr *acpWriteError
		if !errors.As(err, &werr) {
			return nil, err
		}
		writeErr := fmt.Errorf("%w: write acp %s: %v", errACPWorkerGone, method, werr.err)
		if ctx.Err() != nil {
			writeErr = fmt.Errorf("%w: %w", errACPCancelHung, ctx.Err())
		} else if msg := c.waitStderr(); msg != "" {
			writeErr = fmt.Errorf("%w: %s", errACPWorkerGone, msg)
		}
		c.markDead(writeErr)
		return nil, writeErr
	}

	var (
		notify <-chan struct{}
		pingC  <-chan time.Time
	)
	if sink != nil {
		notify = sink.notify
		if sink.onPing != nil && ssePingInterval > 0 {
			ticker := time.NewTicker(ssePingInterval)
			defer ticker.Stop()
			pingC = ticker.C
		}
	}
	for {
		select {
		case <-notify:
			sink.drain()
		case <-pingC:
			sink.onPing()
		case res := <-ch:
			unregisterSink()
			if sink != nil {
				sink.onStop = nil
				sink.drain()
			}
			return res.result, res.err
		case <-ctx.Done():
			unregisterSink()
			if method == "session/prompt" && sessionID != "" {
				c.cancelSession(sessionID)
				select {
				case <-ch:
					return nil, ctx.Err()
				case <-time.After(acpCancelGrace):
					if c.active.Load() > 1 {
						keepPending = true
						c.sendWG.Add(1)
						go func() {
							defer c.sendWG.Done()
							defer func() {
								c.mu.Lock()
								delete(c.pending, id)
								c.mu.Unlock()
							}()
							<-ch
							c.closeSession(context.Background(), sessionID)
						}()
						return nil, ctx.Err()
					}
					hungErr := fmt.Errorf("%w: %w", errACPCancelHung, ctx.Err())
					c.markDead(hungErr)
					return nil, hungErr
				}
			}
			return nil, ctx.Err()
		}
	}
}

func cwdOrDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

func (c *acpClient) cacheConfigOptions(model string, opts []acpConfigOption) {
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
	meta := map[string]any{"disableBuiltInTools": true}
	if c.canSysAppend && sysAppend != "" {
		meta["antigravity"] = map[string]any{"systemPrompt": map[string]any{"append": sysAppend}}
	}
	raw, err := c.roundTrip(ctx, "session/new", map[string]any{
		"cwd":        cwdOrDot(cwd),
		"mcpServers": []any{},
		"_meta":      meta,
	}, "", nil)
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
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		return "", errors.New("agy acp session/new returned no sessionId")
	}
	if len(res.ConfigOptions) > 0 && res.Models.CurrentModelID != "" {
		c.cacheConfigOptions(res.Models.CurrentModelID, res.ConfigOptions)
	}
	return res.SessionID, nil
}

func (c *acpClient) closeSession(ctx context.Context, sessionID string) {
	if !c.canClose || sessionID == "" || ctx.Err() != nil || !c.alive() {
		return
	}
	if c.shuttingDown != nil && c.shuttingDown.Load() {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, acpCloseSessionTimeout)
	defer cancel()
	_, _ = c.roundTrip(closeCtx, "session/close", map[string]any{"sessionId": sessionID}, "", nil)
}

func (c *acpClient) setModel(ctx context.Context, sessionID, model string) error {
	if model == "" {
		return nil
	}
	raw, err := c.roundTrip(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model}, "", nil)
	if err == nil && len(raw) > 0 {
		var res struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(raw, &res) == nil && len(res.ConfigOptions) > 0 {
			c.cacheConfigOptions(model, res.ConfigOptions)
		}
	}
	return err
}

func effortCandidates(effort string, advertised []string) []string {
	idx := slices.Index(profile.Efforts, effort)
	var ladder []string
	if effort == "none" {
		ladder = append([]string{"none"}, profile.Efforts...)
	} else {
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
		_, err := c.roundTrip(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID,
			"configId":  "thought_level",
			"value":     cand,
		}, "", nil)
		if err == nil {
			if model != "" && cand != effort {
				c.mu.Lock()
				c.effortClamp[cacheKey] = cand
				c.mu.Unlock()
			}
			return nil
		}
		low := strings.ToLower(err.Error())
		var rpcErr *acpRPCError
		rejected := strings.Contains(low, "is not offered for") ||
			strings.Contains(low, "not supported for model") ||
			strings.Contains(low, "thought_level") ||
			(effort == "none" && errors.As(err, &rpcErr) && rpcErr.Code == -32602)
		if !rejected {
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
	default:
		return ".bin"
	}
}

func acpPromptBlocks(prompt string, media []mediaAttachment) []map[string]any {
	blocks := make([]map[string]any, 0, 1+len(media))
	if prompt != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": prompt})
	}
	for i, m := range media {
		if m.kind == "image" {
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": m.mediaType, "data": m.payload})
		} else {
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

func normalizeACPUsage(u acpUsage, usedTokens int) (inputTokens, outputTokens, cacheRead, cacheCreate, thought int) {
	cacheRead = max(0, u.CachedReadTokens)
	cacheCreate = max(0, u.CachedWriteTokens)
	thought = max(0, u.ThoughtTokens)
	rawIn := max(0, u.InputTokens)
	rawOut := max(0, u.OutputTokens)
	cached := cacheRead + cacheCreate

	outputTokens = rawOut
	if thought > 0 && !(usedTokens > 0 && rawOut >= thought && (rawIn+rawOut == usedTokens || (cached > 0 && rawIn+cached+rawOut == usedTokens))) {
		outputTokens = rawOut + thought
	}
	if rawIn == 0 && usedTokens > 0 && usedTokens >= outputTokens {
		inputTokens = max(0, usedTokens-outputTokens-cached)
		return
	}
	if cached > 0 && rawIn > 0 && usedTokens > 0 {
		for _, usedIn := range []int{usedTokens - outputTokens, usedTokens} {
			if usedIn >= 0 && rawIn+cached == usedIn {
				inputTokens = rawIn
				return
			}
			if usedIn >= 0 && rawIn == usedIn {
				inputTokens = max(0, rawIn-cached)
				return
			}
		}
	}
	if cached > 0 && rawIn >= cached {
		inputTokens = rawIn - cached
	} else {
		inputTokens = rawIn
	}
	return
}

// cachedSession holds an idle in-memory ACP session that can continue an exact
// message prefix without resending prior conversation turns.
type cachedSession struct {
	sessionID string
	fp        [32]byte // sha256(model, jsonSchema, baseSys, toolsDigest)
	effort    string
	toolTag   string
	msgHashes [][32]byte
	lastUsed  time.Time
}

type acpTurnInput struct {
	model          string
	effort         string
	jsonSchema     string
	workDir        string
	fp             [32]byte
	sys            string
	messagesPrompt string
	fullPrompt     string
	fullMedia      []mediaAttachment
	messages       []message
	msgHashes      [][32]byte
	toolTag        string
	toolFooter     string
	toolChoiceNote string
}

// acpRunner owns one shared multiplexed ACP client and a bounded in-memory
// session cache for multi-turn continuation.
type acpRunner struct {
	mu           sync.Mutex
	client       *acpClient
	sessions     map[string]*cachedSession
	shuttingDown atomic.Bool
}

func sessionFingerprint(model, jsonSchema, baseSys string, toolsHash [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(jsonSchema))
	h.Write([]byte{0})
	h.Write([]byte(baseSys))
	h.Write([]byte{0})
	h.Write(toolsHash[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func (r *acpRunner) preferredToolTag(fp [32]byte, msgHashes [][32]byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	bestLen := 0
	bestTag := ""
	for _, s := range r.sessions {
		if s.fp != fp || s.toolTag == "" || len(s.msgHashes) == 0 || len(s.msgHashes) >= len(msgHashes) {
			continue
		}
		if len(s.msgHashes) > bestLen && slices.Equal(s.msgHashes, msgHashes[:len(s.msgHashes)]) {
			bestLen, bestTag = len(s.msgHashes), s.toolTag
		}
	}
	return bestTag
}

func (r *acpRunner) claimSession(fp [32]byte, msgHashes [][32]byte) *cachedSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	var best *cachedSession
	for _, s := range r.sessions {
		if s.fp != fp || len(s.msgHashes) == 0 || len(s.msgHashes) >= len(msgHashes) {
			continue
		}
		if !slices.Equal(s.msgHashes, msgHashes[:len(s.msgHashes)]) {
			continue
		}
		if best == nil || len(s.msgHashes) > len(best.msgHashes) || (len(s.msgHashes) == len(best.msgHashes) && s.lastUsed.After(best.lastUsed)) {
			best = s
		}
	}
	if best != nil {
		delete(r.sessions, best.sessionID)
	}
	return best
}

func (r *acpRunner) putSession(c *acpClient, s *cachedSession) {
	if s == nil || s.sessionID == "" {
		return
	}
	s.lastUsed = time.Now()
	var evicted []string
	r.mu.Lock()
	if r.client != c {
		r.mu.Unlock()
		return
	}
	if r.sessions == nil {
		r.sessions = make(map[string]*cachedSession)
	}
	r.sessions[s.sessionID] = s
	for len(r.sessions) > maxCachedSessions {
		var oldest *cachedSession
		for _, cand := range r.sessions {
			if oldest == nil || cand.lastUsed.Before(oldest.lastUsed) {
				oldest = cand
			}
		}
		delete(r.sessions, oldest.sessionID)
		evicted = append(evicted, oldest.sessionID)
	}
	r.mu.Unlock()
	for _, sid := range evicted {
		c.closeSession(context.Background(), sid)
	}
}

func (r *acpRunner) acquire(ctx context.Context, agy, workDir string) (*acpClient, error) {
	r.mu.Lock()
	if r.client != nil && r.client.alive() {
		c := r.client
		c.active.Add(1)
		r.mu.Unlock()
		return c, nil
	}
	stale := r.client
	r.client = nil
	r.sessions = nil
	r.mu.Unlock()
	if stale != nil {
		stale.close(true)
	}

	bootCtx, cancel := context.WithTimeout(ctx, acpBootTimeout)
	defer cancel()
	c, err := startACPClient(bootCtx, agy, workDir)
	if err != nil {
		return nil, err
	}
	c.shuttingDown = &r.shuttingDown

	r.mu.Lock()
	if r.shuttingDown.Load() {
		r.mu.Unlock()
		c.close(true)
		return nil, errACPWorkerGone
	}
	if r.client != nil && r.client.alive() {
		existing := r.client
		existing.active.Add(1)
		r.mu.Unlock()
		c.close(false)
		return existing, nil
	}
	r.client = c
	r.sessions = make(map[string]*cachedSession)
	c.active.Add(1)
	r.mu.Unlock()
	return c, nil
}

func (r *acpRunner) dropClient(c *acpClient) {
	r.mu.Lock()
	if r.client == c {
		r.client = nil
		r.sessions = nil
	}
	r.mu.Unlock()
	c.close(true)
}

func (r *acpRunner) prewarm(ctx context.Context, agy, workDir string) {
	if agy == "" || r.shuttingDown.Load() {
		return
	}
	c, err := r.acquire(ctx, agy, workDir)
	if err == nil {
		c.active.Add(-1)
	}
}

func (r *acpRunner) closeAll() {
	r.shuttingDown.Store(true)
	r.mu.Lock()
	c := r.client
	r.client = nil
	r.sessions = nil
	r.mu.Unlock()
	if c != nil {
		c.close(true)
	}
}

func appendJSONSchema(prompt, schema string) string {
	if schema == "" {
		return prompt
	}
	return appendPromptBlock(prompt, jsonSchemaInstruction(schema, false))
}

func (r *acpRunner) run(
	ctx context.Context,
	agy string,
	in acpTurnInput,
	onThought, onDelta func(string),
	isStopped func() bool,
	onPing func(),
	finalize func(Result) ([32]byte, bool),
) (Result, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c, err := r.acquire(ctx, agy, in.workDir)
		if err != nil {
			return Result{}, err
		}
		var streamed atomic.Bool
		wrapThought := onThought
		if onThought != nil {
			wrapThought = func(s string) { streamed.Store(true); onThought(s) }
		}
		wrapDelta := onDelta
		if onDelta != nil {
			wrapDelta = func(s string) { streamed.Store(true); onDelta(s) }
		}
		res, updated, err := r.runOnClient(ctx, c, in, wrapThought, wrapDelta, isStopped, onPing, finalize)
		c.active.Add(-1)
		if err == nil {
			if updated != nil {
				r.putSession(c, updated)
			}
			return res, nil
		}
		if errors.Is(err, errACPWorkerGone) || errors.Is(err, errACPCancelHung) {
			r.dropClient(c)
		}
		if attempt == 0 && errors.Is(err, errACPWorkerGone) && !streamed.Load() && ctx.Err() == nil && !r.shuttingDown.Load() {
			continue
		}
		return Result{}, err
	}
	return Result{}, errACPWorkerGone
}

func (r *acpRunner) runOnClient(
	ctx context.Context,
	c *acpClient,
	in acpTurnInput,
	onThought, onDelta func(string),
	isStopped func() bool,
	onPing func(),
	finalize func(Result) ([32]byte, bool),
) (Result, *cachedSession, error) {
	var (
		sessionID  string
		prompt     string
		media      []mediaAttachment
		continued  *cachedSession
		needModel  = true
		needEffort = true
	)

	// 1. Try continuing an exact in-memory prefix session.
	if prev := r.claimSession(in.fp, in.msgHashes); prev != nil {
		deltaMsgs := in.messages[len(prev.msgHashes):]
		var dm []mediaAttachment
		dp, _, _ := flattenMessageSlice(deltaMsgs, &dm, toolNamesByUseID(in.messages[:len(prev.msgHashes)]), true, true)
		footer := appendPromptBlock(in.toolFooter, in.toolChoiceNote)
		if footer != "" && dp != "" {
			dp += "\n\n" + footer
		}
		dp = appendJSONSchema(dp, in.jsonSchema)
		if (dp != "" || len(dm) > 0) && len(dp) <= acpMaxPromptBytes {
			sessionID = prev.sessionID
			prompt, media = dp, dm
			continued = prev
			needModel = false
			needEffort = prev.effort != in.effort
		} else {
			c.closeSession(context.Background(), prev.sessionID)
		}
	}

	// 2. Otherwise open a fresh ACP session (seeding prior history into systemPrompt.append if needed).
	if sessionID == "" {
		sysAppend := in.sys
		prompt, media = in.fullPrompt, in.fullMedia
		if c.canSysAppend && in.sys != "" {
			prompt = in.messagesPrompt
		}
		prompt = appendJSONSchema(prompt, in.jsonSchema)
		seeded := false
		if len(prompt) > acpMaxPromptBytes && c.canSysAppend && len(in.messages) > 1 {
			prior, _, _ := flattenMessageSlice(in.messages[:len(in.messages)-1], nil, nil, false, false)
			var lastMedia []mediaAttachment
			last, _, _ := flattenMessageSlice(in.messages[len(in.messages)-1:], &lastMedia, toolNamesByUseID(in.messages[:len(in.messages)-1]), true, true)
			footer := appendPromptBlock(in.toolFooter, in.toolChoiceNote)
			if footer != "" && last != "" {
				last += "\n\n" + footer
			}
			last = appendJSONSchema(last, in.jsonSchema)
			if len(last) <= acpMaxPromptBytes {
				sysAppend = appendPromptBlock(sysAppend, "[Prior conversation history (reference only; do not re-execute past tool calls):]\n"+prior)
				prompt, media = last, lastMedia
				seeded = true
			}
		}
		if len(prompt) > acpMaxPromptBytes {
			if !seeded && len(in.messages) > 1 {
				return Result{}, nil, fmt.Errorf("prompt is too long: %d tokens > %d maximum", (len(prompt)+3)/4, acpMaxPromptBytes/4)
			}
			return Result{}, nil, fmt.Errorf("single turn or tool definitions exceed agy limit (%d bytes > %d bytes)", len(prompt), acpMaxPromptBytes)
		}
		sid, err := c.newSession(ctx, in.workDir, sysAppend)
		if err != nil {
			return Result{}, nil, err
		}
		sessionID = sid
	}

	if needModel {
		if err := c.setModel(ctx, sessionID, in.model); err != nil {
			c.closeSession(context.Background(), sessionID)
			return Result{}, nil, err
		}
	}
	if needEffort {
		if err := c.setEffort(ctx, sessionID, in.model, in.effort); err != nil {
			c.closeSession(context.Background(), sessionID)
			return Result{}, nil, err
		}
	}

	sink := newACPSink(onThought, onDelta, isStopped, func() { c.cancelSession(sessionID) }, onPing)
	raw, err := c.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    acpPromptBlocks(prompt, media),
	}, sessionID, sink)
	if err != nil {
		if continued != nil {
			c.closeSession(context.Background(), sessionID)
		}
		return Result{}, nil, err
	}

	var pr acpPromptResult
	_ = json.Unmarshal(raw, &pr)
	inTok, outTok, cacheRead, cacheCreate, thoughtTok := normalizeACPUsage(pr.Usage, sink.used)
	res := Result{
		ConversationID: sessionID,
		Status:         "SUCCESS",
		StopReason:     pr.StopReason,
		Thought:        sink.thought.String(),
		Response:       sink.response.String(),
		ContextWindow:  sink.size,
	}
	res.Usage.InputTokens = inTok
	res.Usage.OutputTokens = outTok
	res.Usage.CacheReadTokens = cacheRead
	res.Usage.CacheCreationTokens = cacheCreate
	res.Usage.ThinkingTokens = thoughtTok

	var next *cachedSession
	if finalize != nil {
		if digest, recordable := finalize(res); recordable && res.StopReason != "max_tokens" && res.StopReason != "cancelled" {
			hashes := make([][32]byte, len(in.msgHashes)+1)
			copy(hashes, in.msgHashes)
			hashes[len(in.msgHashes)] = digest
			next = &cachedSession{
				sessionID: sessionID,
				fp:        in.fp,
				effort:    in.effort,
				toolTag:   in.toolTag,
				msgHashes: hashes,
			}
		}
	}
	if next == nil {
		c.closeSession(context.Background(), sessionID)
	}
	return res, next, nil
}
