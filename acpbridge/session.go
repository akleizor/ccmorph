package acpbridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var acpMaxPromptBytes = 160 * 1024

const maxCachedSessions = 32

type cachedSession struct {
	sessionID  string
	fp         [32]byte // sha256(model, jsonSchema, baseSys, toolsDigest)
	effort     string
	toolTag    string
	msgHashes  [][32]byte
	usedTokens int
	lastUsed   time.Time
}

type acpTurnInput struct {
	model, effort, jsonSchema, workDir          string
	fp                                          [32]byte
	sys, barePrompt, messagesPrompt, fullPrompt string
	fullMedia                                   []mediaAttachment
	messages                                    []message
	msgHashes                                   [][32]byte
	toolTag, toolFooter, toolChoiceNote         string
}

// acpRunner owns one shared multiplexed ACP client and a bounded in-memory
// prefix-matched session cache for multi-turn continuation.
type acpRunner struct {
	mu           sync.Mutex
	client       *acpClient
	sessions     map[string]*cachedSession
	shuttingDown atomic.Bool
}

func sessionFingerprint(model, jsonSchema, baseSys string, toolsHash [32]byte) [32]byte {
	h := sha256.New()
	for _, s := range []string{model, jsonSchema, baseSys} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	h.Write(toolsHash[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func appendTurnSuffix(prompt, footer, choiceNote, jsonSchema string) string {
	if note := appendPromptBlock(footer, choiceNote); note != "" && prompt != "" {
		prompt += "\n\n" + note
	}
	if jsonSchema != "" {
		prompt = appendPromptBlock(prompt, jsonSchemaInstruction(jsonSchema, false))
	}
	return prompt
}

func (r *acpRunner) bestSessionLocked(fp [32]byte, msgHashes [][32]byte, needTag bool, wantTag string) *cachedSession {
	var best *cachedSession
	for _, s := range r.sessions {
		if s.fp != fp || (needTag && s.toolTag == "") || (wantTag != "" && s.toolTag != wantTag) || len(s.msgHashes) == 0 || len(s.msgHashes) >= len(msgHashes) {
			continue
		}
		if !slices.Equal(s.msgHashes, msgHashes[:len(s.msgHashes)]) {
			continue
		}
		if best == nil || len(s.msgHashes) > len(best.msgHashes) || (len(s.msgHashes) == len(best.msgHashes) && s.lastUsed.After(best.lastUsed)) {
			best = s
		}
	}
	return best
}

func (r *acpRunner) preferredToolTag(fp [32]byte, msgHashes [][32]byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if best := r.bestSessionLocked(fp, msgHashes, true, ""); best != nil {
		return best.toolTag
	}
	return ""
}

// estimateCalibrated anchors count_tokens on the longest matching cached
// session's real upstream usedTokens plus an estimate of only the new delta.
func (r *acpRunner) estimateCalibrated(in acpTurnInput) (int, bool) {
	r.mu.Lock()
	var best *cachedSession
	for _, s := range r.sessions {
		if s.fp != in.fp || s.usedTokens <= 0 || len(s.msgHashes) == 0 || len(s.msgHashes) > len(in.msgHashes) {
			continue
		}
		if !slices.Equal(s.msgHashes, in.msgHashes[:len(s.msgHashes)]) {
			continue
		}
		if best == nil || len(s.msgHashes) > len(best.msgHashes) || (len(s.msgHashes) == len(best.msgHashes) && s.lastUsed.After(best.lastUsed)) {
			best = s
		}
	}
	if best == nil {
		r.mu.Unlock()
		return 0, false
	}
	baseTokens, prefixLen := best.usedTokens, len(best.msgHashes)
	r.mu.Unlock()

	if prefixLen == len(in.msgHashes) {
		return baseTokens, true
	}
	var dm []mediaAttachment
	dp, _, _ := flattenMessageSlice(in.messages[prefixLen:], &dm, toolNamesByUseID(in.messages[:prefixLen]), true, true)
	dp = appendTurnSuffix(dp, in.toolFooter, in.toolChoiceNote, in.jsonSchema)
	if dp == "" && len(dm) == 0 {
		return baseTokens, true
	}
	return baseTokens + estimateTokens(dp, dm), true
}

func (r *acpRunner) claimSession(fp [32]byte, msgHashes [][32]byte, wantTag string) *cachedSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	if best := r.bestSessionLocked(fp, msgHashes, false, wantTag); best != nil {
		delete(r.sessions, best.sessionID)
		return best
	}
	return nil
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

func (r *acpRunner) acquire(ctx context.Context, backend Backend, binary, workDir string) (*acpClient, error) {
	r.mu.Lock()
	if r.client != nil && r.client.alive() {
		c := r.client
		c.life.active.Add(1)
		r.mu.Unlock()
		return c, nil
	}
	stale := r.client
	r.client, r.sessions = nil, nil
	r.mu.Unlock()
	if stale != nil {
		stale.close(true)
	}

	bootCtx, cancel := context.WithTimeout(ctx, acpBootTimeout)
	defer cancel()
	c, err := startACPClient(bootCtx, backend, binary, workDir)
	if err != nil {
		return nil, err
	}
	c.life.shuttingDown = &r.shuttingDown

	r.mu.Lock()
	if r.shuttingDown.Load() {
		r.mu.Unlock()
		c.close(true)
		return nil, errACPWorkerGone
	}
	if r.client != nil && r.client.alive() {
		existing := r.client
		existing.life.active.Add(1)
		r.mu.Unlock()
		c.close(false)
		return existing, nil
	}
	r.client, r.sessions = c, make(map[string]*cachedSession)
	c.life.active.Add(1)
	r.mu.Unlock()
	return c, nil
}

func (r *acpRunner) dropClient(c *acpClient) {
	r.mu.Lock()
	if r.client == c {
		r.client, r.sessions = nil, nil
	}
	r.mu.Unlock()
	c.close(true)
}

func (r *acpRunner) prewarm(ctx context.Context, backend Backend, binary, workDir string) {
	if binary == "" || r.shuttingDown.Load() {
		return
	}
	if c, err := r.acquire(ctx, backend, binary, workDir); err == nil {
		c.life.active.Add(-1)
	}
}

func (r *acpRunner) closeAll() {
	r.shuttingDown.Store(true)
	r.mu.Lock()
	c := r.client
	r.client, r.sessions = nil, nil
	r.mu.Unlock()
	if c != nil {
		c.close(true)
	}
}

func (r *acpRunner) run(ctx context.Context, backend Backend, binary string, in acpTurnInput, hooks turnHooks, finalize func(Result) ([32]byte, bool)) (Result, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c, err := r.acquire(ctx, backend, binary, in.workDir)
		if err != nil {
			return Result{}, err
		}
		var streamed atomic.Bool
		h := hooks
		if h.onThought != nil {
			orig := h.onThought
			h.onThought = func(s string) { streamed.Store(true); orig(s) }
		}
		if h.onDelta != nil {
			orig := h.onDelta
			h.onDelta = func(s string) { streamed.Store(true); orig(s) }
		}
		res, updated, err := r.runOnClient(ctx, c, in, h, finalize)
		c.life.active.Add(-1)
		if err == nil {
			r.putSession(c, updated)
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

type sessionLease struct {
	id, prompt            string
	media                 []mediaAttachment
	needModel, needEffort bool
}

func (r *acpRunner) openSessionLease(ctx context.Context, c *acpClient, in acpTurnInput) (sessionLease, error) {
	if prev := r.claimSession(in.fp, in.msgHashes, in.toolTag); prev != nil {
		if lease, ok := resumeSessionLease(prev, in); ok {
			return lease, nil
		}
		c.closeSession(context.Background(), prev.sessionID)
	}

	sysAppend, prompt, media, err := prepareNewSessionPrompt(c, in)
	if err != nil {
		return sessionLease{}, err
	}
	sid, err := c.newSession(ctx, in.workDir, sysAppend)
	if err != nil {
		return sessionLease{}, err
	}
	return sessionLease{id: sid, prompt: prompt, media: media, needModel: true, needEffort: true}, nil
}

func prepareNewSessionPrompt(c *acpClient, in acpTurnInput) (sysAppend, prompt string, media []mediaAttachment, err error) {
	sysAppend, prompt, media = in.sys, in.fullPrompt, in.fullMedia
	if c.canSysAppend && in.sys != "" {
		prompt = in.messagesPrompt
	}
	prompt = appendTurnSuffix(prompt, "", "", in.jsonSchema)
	seeded := false
	if len(prompt) > acpMaxPromptBytes && c.canSysAppend && in.toolFooter != "" {
		if noFooter := appendTurnSuffix(in.barePrompt, "", in.toolChoiceNote, in.jsonSchema); len(noFooter) <= acpMaxPromptBytes {
			sysAppend = appendPromptBlock(sysAppend, in.toolFooter)
			prompt = noFooter
		}
	}
	if len(prompt) > acpMaxPromptBytes && c.canSysAppend && len(in.messages) > 1 {
		if prior, last, lastMedia, ok := seedPriorHistory(in, sysAppend); ok {
			sysAppend, prompt, media, seeded = prior, last, lastMedia, true
		}
	}
	if len(prompt) > acpMaxPromptBytes {
		if !seeded && len(in.messages) > 1 {
			return "", "", nil, fmt.Errorf("prompt is too long: %d tokens > %d maximum", (len(prompt)+3)/4, acpMaxPromptBytes/4)
		}
		return "", "", nil, fmt.Errorf("single turn or tool definitions exceed %s prompt limit (%d bytes > %d bytes)", c.backend.name(), len(prompt), acpMaxPromptBytes)
	}
	return sysAppend, prompt, media, nil
}

func resumeSessionLease(prev *cachedSession, in acpTurnInput) (sessionLease, bool) {
	// Cannot clear a previously set effort back to default on an existing session.
	if !(prev.effort != "" && in.effort == "") {
		var dm []mediaAttachment
		deltaBare, _, _ := flattenMessageSlice(in.messages[len(prev.msgHashes):], &dm, toolNamesByUseID(in.messages[:len(prev.msgHashes)]), true, true)
		dp := appendTurnSuffix(deltaBare, in.toolFooter, in.toolChoiceNote, in.jsonSchema)
		if len(dp) > acpMaxPromptBytes && in.toolFooter != "" {
			dp = appendTurnSuffix(deltaBare, "", in.toolChoiceNote, in.jsonSchema)
		}
		if (dp != "" || len(dm) > 0) && len(dp) <= acpMaxPromptBytes {
			return sessionLease{id: prev.sessionID, prompt: dp, media: dm, needEffort: prev.effort != in.effort}, true
		}
	}
	return sessionLease{}, false
}

func seedPriorHistory(in acpTurnInput, sysAppend string) (string, string, []mediaAttachment, bool) {
	prior, _, _ := flattenMessageSlice(in.messages[:len(in.messages)-1], nil, nil, false, false)
	var lastMedia []mediaAttachment
	lastBare, _, _ := flattenMessageSlice(in.messages[len(in.messages)-1:], &lastMedia, toolNamesByUseID(in.messages[:len(in.messages)-1]), true, true)
	last := appendTurnSuffix(lastBare, in.toolFooter, in.toolChoiceNote, in.jsonSchema)
	spilledFooter := false
	if len(last) > acpMaxPromptBytes && in.toolFooter != "" {
		if noFooter := appendTurnSuffix(lastBare, "", in.toolChoiceNote, in.jsonSchema); len(noFooter) <= acpMaxPromptBytes {
			last, spilledFooter = noFooter, true
		}
	}
	if len(last) <= acpMaxPromptBytes {
		sysAppend = appendPromptBlock(sysAppend, "[Prior conversation history (reference only; do not re-execute past tool calls):]\n"+prior)
		if spilledFooter {
			sysAppend = appendPromptBlock(sysAppend, in.toolFooter)
		}
		return sysAppend, last, lastMedia, true
	}
	return "", "", nil, false
}

func (r *acpRunner) runOnClient(ctx context.Context, c *acpClient, in acpTurnInput, hooks turnHooks, finalize func(Result) ([32]byte, bool)) (Result, *cachedSession, error) {
	lease, err := r.openSessionLease(ctx, c, in)
	if err != nil {
		return Result{}, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			c.closeSession(context.Background(), lease.id)
		}
	}()

	if lease.needModel {
		if err := c.setModel(ctx, lease.id, in.model); err != nil {
			return Result{}, nil, err
		}
	}
	if lease.needEffort {
		if err := c.setEffort(ctx, lease.id, in.model, in.effort); err != nil {
			return Result{}, nil, err
		}
	}

	q := newEventQueue()
	hooks.onStop = func() { c.cancelSession(lease.id) }
	raw, err := c.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": lease.id, "prompt": acpPromptBlocks(lease.prompt, lease.media),
	}, lease.id, q, hooks)
	if err != nil {
		return Result{}, nil, err
	}

	var pr struct {
		StopReason string   `json:"stopReason"`
		Usage      acpUsage `json:"usage"`
	}
	_ = json.Unmarshal(raw, &pr)
	inTok, outTok, cacheRead, cacheCreate, thoughtTok := normalizeACPUsage(pr.Usage, q.used)
	res := Result{
		ConversationID: lease.id, Status: "SUCCESS", StopReason: pr.StopReason,
		Thought: q.thought.String(), Response: q.response.String(), ContextWindow: q.size,
	}
	res.Usage.InputTokens, res.Usage.OutputTokens = inTok, outTok
	res.Usage.CacheReadTokens, res.Usage.CacheCreationTokens, res.Usage.ThinkingTokens = cacheRead, cacheCreate, thoughtTok

	if finalize != nil {
		if digest, ok := finalize(res); ok && res.StopReason != "max_tokens" && res.StopReason != "cancelled" {
			committed = true
			used := q.used
			if used <= 0 {
				used = inTok + cacheRead + cacheCreate + outTok
			}
			hashes := append(slices.Clone(in.msgHashes), digest)
			return res, &cachedSession{sessionID: lease.id, fp: in.fp, effort: in.effort, toolTag: in.toolTag, msgHashes: hashes, usedTokens: used}, nil
		}
	}
	return res, nil, nil
}
