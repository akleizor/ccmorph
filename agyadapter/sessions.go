package agyadapter

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	"unicode"
)

const acpMaxStoredSessions = 64

// acpSession records the conversation state held inside an ACP session so a
// follow-up request can either continue the session in place, fork from an
// earlier agent messageId on /rewind, resume across worker eviction or bridge
// restart, or calibrate /v1/messages/count_tokens against agy's real usage.
type acpSession struct {
	sessionID       string
	fingerprint     [32]byte
	effort          string
	hasTools        bool
	toolDigests     map[string][32]byte
	msgHashes       [][32]byte
	turnMsgIDs      map[int]string
	lastTotalTokens int
	updatedAt       int64
}

func (s *acpSession) clone() *acpSession {
	if s == nil {
		return nil
	}
	c := &acpSession{
		sessionID:       s.sessionID,
		fingerprint:     s.fingerprint,
		effort:          s.effort,
		hasTools:        s.hasTools,
		msgHashes:       slices.Clone(s.msgHashes),
		lastTotalTokens: s.lastTotalTokens,
		updatedAt:       s.updatedAt,
	}
	if len(s.toolDigests) > 0 {
		c.toolDigests = make(map[string][32]byte, len(s.toolDigests))
		for k, v := range s.toolDigests {
			c.toolDigests[k] = v
		}
	}
	if len(s.turnMsgIDs) > 0 {
		c.turnMsgIDs = make(map[int]string, len(s.turnMsgIDs))
		for k, v := range s.turnMsgIDs {
			c.turnMsgIDs[k] = v
		}
	}
	return c
}

// toolsCompatible reports whether incoming tools are a monotonic superset of
// the session's previously declared tools with unchanged definitions, returning
// only the newly added tools to inject in the delta prompt.
func (s *acpSession) toolsCompatible(hasTools bool, tools []toolDef) ([]toolDef, bool) {
	if s == nil || s.hasTools != hasTools {
		return nil, false
	}
	if !hasTools {
		return nil, true
	}
	incoming := make(map[string][32]byte, len(tools))
	for _, t := range tools {
		incoming[t.Name] = toolDefDigest(t)
	}
	for name, oldDigest := range s.toolDigests {
		if cur, ok := incoming[name]; !ok || cur != oldDigest {
			return nil, false
		}
	}
	var added []toolDef
	for _, t := range tools {
		if _, existed := s.toolDigests[t.Name]; !existed {
			added = append(added, t)
		}
	}
	return added, true
}

func (s *acpSession) matchesContinuation(fp [32]byte, hasTools bool, tools []toolDef, hashes [][32]byte) ([]toolDef, bool) {
	if s == nil || s.sessionID == "" || s.fingerprint != fp {
		return nil, false
	}
	if len(hashes) <= len(s.msgHashes) || !slices.Equal(s.msgHashes, hashes[:len(s.msgHashes)]) {
		return nil, false
	}
	return s.toolsCompatible(hasTools, tools)
}

// matchesFork checks whether hashes diverged from s after a recorded assistant
// messageId (e.g. Claude Code /rewind), returning the common prefix length,
// the fork point messageId, and any monotonically added tools.
func (s *acpSession) matchesFork(fp [32]byte, hasTools bool, tools []toolDef, hashes [][32]byte) (prefixLen int, forkMsgID string, added []toolDef, ok bool) {
	if s == nil || s.sessionID == "" || s.fingerprint != fp || len(s.turnMsgIDs) == 0 {
		return 0, "", nil, false
	}
	added, compat := s.toolsCompatible(hasTools, tools)
	if !compat {
		return 0, "", nil, false
	}
	limit := min(len(s.msgHashes), len(hashes))
	common := 0
	for common < limit && s.msgHashes[common] == hashes[common] {
		common++
	}
	// Need at least one common message ending at an assistant turn with a known
	// messageId, and at least one new/changed trailing message in hashes.
	if common == 0 || common >= len(hashes) {
		return 0, "", nil, false
	}
	// If common == len(s.msgHashes), this is a normal continuation, not a fork.
	if common == len(s.msgHashes) {
		return 0, "", nil, false
	}
	for p := common; p > 0; p-- {
		if msgID := s.turnMsgIDs[p-1]; msgID != "" {
			return p, msgID, added, true
		}
	}
	return 0, "", nil, false
}

func buildToolDigests(tools []toolDef) map[string][32]byte {
	if len(tools) == 0 {
		return nil
	}
	m := make(map[string][32]byte, len(tools))
	for _, t := range tools {
		m[t.Name] = toolDefDigest(t)
	}
	return m
}

// persistedSessionRecord stores only opaque IDs, SHA-256 digests, and token
// counts on disk — never prompt text, tool payloads, or secrets.
type persistedSessionRecord struct {
	SessionID       string            `json:"session_id"`
	Fingerprint     string            `json:"fingerprint"`
	HasTools        bool              `json:"has_tools,omitempty"`
	ToolDigests     map[string]string `json:"tool_digests,omitempty"`
	MsgHashes       []string          `json:"msg_hashes"`
	TurnMsgIDs      map[int]string    `json:"turn_msg_ids,omitempty"`
	LastTotalTokens int               `json:"last_total_tokens,omitempty"`
	UpdatedAt       int64             `json:"updated_at"`
}

func encodeSessionRecord(s *acpSession) persistedSessionRecord {
	rec := persistedSessionRecord{
		SessionID:       s.sessionID,
		Fingerprint:     hex.EncodeToString(s.fingerprint[:]),
		HasTools:        s.hasTools,
		MsgHashes:       make([]string, len(s.msgHashes)),
		TurnMsgIDs:      s.turnMsgIDs,
		LastTotalTokens: s.lastTotalTokens,
		UpdatedAt:       s.updatedAt,
	}
	for i, h := range s.msgHashes {
		rec.MsgHashes[i] = hex.EncodeToString(h[:])
	}
	if len(s.toolDigests) > 0 {
		rec.ToolDigests = make(map[string]string, len(s.toolDigests))
		for k, v := range s.toolDigests {
			rec.ToolDigests[k] = hex.EncodeToString(v[:])
		}
	}
	return rec
}

func decodeHash32(s string) ([32]byte, bool) {
	var out [32]byte
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return out, false
	}
	copy(out[:], b)
	return out, true
}

func decodeSessionRecord(rec persistedSessionRecord) (*acpSession, bool) {
	if rec.SessionID == "" || len(rec.MsgHashes) == 0 {
		return nil, false
	}
	fp, ok := decodeHash32(rec.Fingerprint)
	if !ok {
		return nil, false
	}
	hashes := make([][32]byte, len(rec.MsgHashes))
	for i, hs := range rec.MsgHashes {
		h, ok := decodeHash32(hs)
		if !ok {
			return nil, false
		}
		hashes[i] = h
	}
	var toolDigests map[string][32]byte
	if len(rec.ToolDigests) > 0 {
		toolDigests = make(map[string][32]byte, len(rec.ToolDigests))
		for k, hs := range rec.ToolDigests {
			h, ok := decodeHash32(hs)
			if !ok {
				return nil, false
			}
			toolDigests[k] = h
		}
	}
	return &acpSession{
		sessionID:       rec.SessionID,
		fingerprint:     fp,
		hasTools:        rec.HasTools,
		toolDigests:     toolDigests,
		msgHashes:       hashes,
		turnMsgIDs:      rec.TurnMsgIDs,
		lastTotalTokens: rec.LastTotalTokens,
		updatedAt:       rec.UpdatedAt,
	}, true
}

// acpSessionStore tracks recent ACP sessions in memory and optionally mirrors
// them to an atomic JSON file so worker idle evictions, concurrent turns, and
// bridge restarts can resume or fork existing agy sessions cleanly.
type acpSessionStore struct {
	mu      sync.Mutex
	path    string
	loaded  bool
	entries []*acpSession
}

func (st *acpSessionStore) setPath(path string) {
	if path == "" {
		return
	}
	st.mu.Lock()
	if st.path != path {
		st.path = path
		st.loaded = false
	}
	st.mu.Unlock()
}

func (st *acpSessionStore) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	if st.path == "" {
		return
	}
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return
	}
	var recs []persistedSessionRecord
	if json.Unmarshal(raw, &recs) != nil {
		return
	}
	seen := make(map[string]bool, len(st.entries))
	for _, e := range st.entries {
		seen[e.sessionID] = true
	}
	for _, r := range recs {
		if seen[r.SessionID] {
			continue
		}
		if s, ok := decodeSessionRecord(r); ok {
			st.entries = append(st.entries, s)
			seen[s.sessionID] = true
		}
	}
	if len(st.entries) > acpMaxStoredSessions {
		st.entries = st.entries[:acpMaxStoredSessions]
	}
}

func (st *acpSessionStore) saveLocked() {
	if st.path == "" {
		return
	}
	recs := make([]persistedSessionRecord, len(st.entries))
	for i, e := range st.entries {
		recs[i] = encodeSessionRecord(e)
	}
	data, err := json.Marshal(recs)
	if err != nil {
		return
	}
	dir := filepath.Dir(st.path)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".agy-sessions-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if os.Rename(tmpPath, st.path) != nil {
		_ = os.Remove(tmpPath)
	}
}

func (st *acpSessionStore) upsert(s *acpSession) {
	if s == nil || s.sessionID == "" {
		return
	}
	cp := s.clone()
	if cp.updatedAt == 0 {
		cp.updatedAt = time.Now().Unix()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	next := make([]*acpSession, 0, min(len(st.entries)+1, acpMaxStoredSessions))
	next = append(next, cp)
	for _, e := range st.entries {
		if e.sessionID == cp.sessionID {
			continue
		}
		if len(next) >= acpMaxStoredSessions {
			break
		}
		next = append(next, e)
	}
	st.entries = next
	st.saveLocked()
}

func (st *acpSessionStore) delete(sessionID string) {
	if sessionID == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	filtered := st.entries[:0]
	changed := false
	for _, e := range st.entries {
		if e.sessionID == sessionID {
			changed = true
			continue
		}
		filtered = append(filtered, e)
	}
	if changed {
		st.entries = filtered
		st.saveLocked()
	}
}

func (st *acpSessionStore) findBestContinuation(fp [32]byte, hasTools bool, tools []toolDef, hashes [][32]byte) (*acpSession, []toolDef) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	var (
		best      *acpSession
		bestAdded []toolDef
	)
	for _, e := range st.entries {
		added, ok := e.matchesContinuation(fp, hasTools, tools, hashes)
		if !ok {
			continue
		}
		if best == nil || len(e.msgHashes) > len(best.msgHashes) {
			best = e
			bestAdded = added
		}
	}
	return best.clone(), bestAdded
}

func (st *acpSessionStore) findBestFork(fp [32]byte, hasTools bool, tools []toolDef, hashes [][32]byte) (*acpSession, int, string, []toolDef) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	var (
		best       *acpSession
		bestPrefix int
		bestMsgID  string
		bestAdded  []toolDef
	)
	for _, e := range st.entries {
		p, msgID, added, ok := e.matchesFork(fp, hasTools, tools, hashes)
		if !ok {
			continue
		}
		if best == nil || p > bestPrefix {
			best = e
			bestPrefix = p
			bestMsgID = msgID
			bestAdded = added
		}
	}
	return best.clone(), bestPrefix, bestMsgID, bestAdded
}

func (st *acpSessionStore) estimateCalibrated(fp [32]byte, hasTools bool, tools []toolDef, hashes [][32]byte, msgs []message) (int, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	var (
		best      *acpSession
		bestAdded []toolDef
	)
	for _, e := range st.entries {
		if e.lastTotalTokens <= 0 || e.fingerprint != fp {
			continue
		}
		if len(hashes) < len(e.msgHashes) || !slices.Equal(e.msgHashes, hashes[:len(e.msgHashes)]) {
			continue
		}
		added, ok := e.toolsCompatible(hasTools, tools)
		if !ok {
			continue
		}
		if best == nil || len(e.msgHashes) > len(best.msgHashes) {
			best = e
			bestAdded = added
		}
	}
	if best == nil {
		return 0, false
	}
	est := best.lastTotalTokens
	if len(hashes) > len(best.msgHashes) {
		deltaPrompt, deltaMedia := buildPromptWithMedia("", msgs[len(best.msgHashes):])
		est += estimateTokens(deltaPrompt, deltaMedia)
	}
	if len(bestAdded) > 0 {
		if raw, err := json.Marshal(bestAdded); err == nil {
			est += estimateTextTokens(string(raw))
		}
	}
	if est < 1 {
		est = 1
	}
	return est, true
}

// estimateTextTokens provides a zero-dependency script-aware token estimate:
// CJK/fullwidth characters average ~1.3 tokens each, other non-ASCII ~1.0,
// JSON/code punctuation ~0.35, and ASCII prose ~0.25.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	var hundredths int
	for _, r := range s {
		switch {
		case r < 0x80:
			switch r {
			case '{', '}', '[', ']', '"', ':', ',', ';', '(', ')', '<', '>', '=', '\n':
				hundredths += 35
			default:
				hundredths += 25
			}
		case isCJKOrWide(r):
			hundredths += 130
		default:
			hundredths += 100
		}
	}
	return (hundredths + 99) / 100
}

func isCJKOrWide(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		(r >= 0x3000 && r <= 0x303F) || // CJK symbols and punctuation
		(r >= 0xFF00 && r <= 0xFFEF) // Fullwidth forms
}

func estimateMediaTokens(media []mediaAttachment) int {
	total := 0
	for _, m := range media {
		switch m.kind {
		case "image":
			total += 1600
		case "resource":
			decoded := len(m.payload) * 3 / 4
			tok := decoded / 100
			if tok < 1500 {
				tok = 1500
			}
			if tok > 100000 {
				tok = 100000
			}
			total += tok
		default:
			total += 1000
		}
	}
	return total
}

func estimateTokens(text string, media []mediaAttachment) int {
	est := estimateTextTokens(text) + estimateMediaTokens(media)
	if est < 1 {
		return 1
	}
	return est
}
