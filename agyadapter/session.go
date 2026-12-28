package agyadapter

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
	sessionID string
	fp        [32]byte // sha256(model, jsonSchema, baseSys, toolsDigest)
	effort    string
	toolTag   string
	msgHashes [][32]byte
	lastUsed  time.Time
}

type acpTurnInput struct {
	model, effort, jsonSchema, workDir  string
	fp                                  [32]byte
	sys, messagesPrompt, fullPrompt     string
	fullMedia                           []mediaAttachment
	messages                            []message
	msgHashes                           [][32]byte
	toolTag, toolFooter, toolChoiceNote string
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

func (r *acpRunner) bestSessionLocked(fp [32]byte, msgHashes [][32]byte, needTag bool) *cachedSession {
	var best *cachedSession
	for _, s := range r.sessions {
		if s.fp != fp || (needTag && s.toolTag == "") || len(s.msgHashes) == 0 || len(s.msgHashes) >= len(msgHashes) {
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
	if best := r.bestSessionLocked(fp, msgHashes, true); best != nil {
		return best.toolTag
	}
	return ""
}

func (r *acpRunner) claimSession(fp [32]byte, msgHashes [][32]byte) *cachedSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	if best := r.bestSessionLocked(fp, msgHashes, false); best != nil {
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

func (r *acpRunner) acquire(ctx context.Context, agy, workDir string) (*acpClient, error) {
	r.mu.Lock()
	if r.client != nil && r.client.alive() {
		c := r.client
		c.active.Add(1)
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
	r.client, r.sessions = c, make(map[string]*cachedSession)
	c.active.Add(1)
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

func (r *acpRunner) prewarm(ctx context.Context, agy, workDir string) {
	if agy == "" || r.shuttingDown.Load() {
		return
	}
	if c, err := r.acquire(ctx, agy, workDir); err == nil {
		c.active.Add(-1)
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

func (r *acpRunner) run(ctx context.Context, agy string, in acpTurnInput, hooks turnHooks, finalize func(Result) ([32]byte, bool)) (Result, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c, err := r.acquire(ctx, agy, in.workDir)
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
		c.active.Add(-1)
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

func (r *acpRunner) prepareSession(ctx context.Context, c *acpClient, in acpTurnInput) (sid, prompt string, media []mediaAttachment, continued, needModel, needEffort bool, err error) {
	if prev := r.claimSession(in.fp, in.msgHashes); prev != nil {
		var dm []mediaAttachment
		dp, _, _ := flattenMessageSlice(in.messages[len(prev.msgHashes):], &dm, toolNamesByUseID(in.messages[:len(prev.msgHashes)]), true, true)
		dp = appendTurnSuffix(dp, in.toolFooter, in.toolChoiceNote, in.jsonSchema)
		if (dp != "" || len(dm) > 0) && len(dp) <= acpMaxPromptBytes {
			return prev.sessionID, dp, dm, true, false, prev.effort != in.effort, nil
		}
		c.closeSession(context.Background(), prev.sessionID)
	}

	sysAppend, prompt, media := in.sys, in.fullPrompt, in.fullMedia
	if c.canSysAppend && in.sys != "" {
		prompt = in.messagesPrompt
	}
	prompt = appendTurnSuffix(prompt, "", "", in.jsonSchema)
	seeded := false
	if len(prompt) > acpMaxPromptBytes && c.canSysAppend && len(in.messages) > 1 {
		prior, _, _ := flattenMessageSlice(in.messages[:len(in.messages)-1], nil, nil, false, false)
		var lastMedia []mediaAttachment
		last, _, _ := flattenMessageSlice(in.messages[len(in.messages)-1:], &lastMedia, toolNamesByUseID(in.messages[:len(in.messages)-1]), true, true)
		last = appendTurnSuffix(last, in.toolFooter, in.toolChoiceNote, in.jsonSchema)
		if len(last) <= acpMaxPromptBytes {
			sysAppend = appendPromptBlock(sysAppend, "[Prior conversation history (reference only; do not re-execute past tool calls):]\n"+prior)
			prompt, media, seeded = last, lastMedia, true
		}
	}
	if len(prompt) > acpMaxPromptBytes {
		if !seeded && len(in.messages) > 1 {
			return "", "", nil, false, false, false, fmt.Errorf("prompt is too long: %d tokens > %d maximum", (len(prompt)+3)/4, acpMaxPromptBytes/4)
		}
		return "", "", nil, false, false, false, fmt.Errorf("single turn or tool definitions exceed agy limit (%d bytes > %d bytes)", len(prompt), acpMaxPromptBytes)
	}
	sid, err = c.newSession(ctx, in.workDir, sysAppend)
	return sid, prompt, media, false, true, true, err
}

func (r *acpRunner) runOnClient(ctx context.Context, c *acpClient, in acpTurnInput, hooks turnHooks, finalize func(Result) ([32]byte, bool)) (Result, *cachedSession, error) {
	sessionID, prompt, media, continued, needModel, needEffort, err := r.prepareSession(ctx, c, in)
	if err != nil {
		return Result{}, nil, err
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

	q := newEventQueue()
	hooks.onStop = func() { c.cancelSession(sessionID) }
	raw, err := c.roundTrip(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID, "prompt": acpPromptBlocks(prompt, media),
	}, sessionID, q, hooks)
	if err != nil {
		if continued {
			c.closeSession(context.Background(), sessionID)
		}
		return Result{}, nil, err
	}

	var pr struct {
		StopReason string   `json:"stopReason"`
		Usage      acpUsage `json:"usage"`
	}
	_ = json.Unmarshal(raw, &pr)
	inTok, outTok, cacheRead, cacheCreate, thoughtTok := normalizeACPUsage(pr.Usage, q.used)
	res := Result{
		ConversationID: sessionID, Status: "SUCCESS", StopReason: pr.StopReason,
		Thought: q.thought.String(), Response: q.response.String(), ContextWindow: q.size,
	}
	res.Usage.InputTokens, res.Usage.OutputTokens = inTok, outTok
	res.Usage.CacheReadTokens, res.Usage.CacheCreationTokens, res.Usage.ThinkingTokens = cacheRead, cacheCreate, thoughtTok

	if finalize != nil {
		if digest, ok := finalize(res); ok && res.StopReason != "max_tokens" && res.StopReason != "cancelled" {
			hashes := append(slices.Clone(in.msgHashes), digest)
			return res, &cachedSession{sessionID: sessionID, fp: in.fp, effort: in.effort, toolTag: in.toolTag, msgHashes: hashes}, nil
		}
	}
	c.closeSession(context.Background(), sessionID)
	return res, nil, nil
}
