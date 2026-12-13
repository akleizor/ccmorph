package agyadapter

import (
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/util/paths"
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
	toolTag         string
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
	return &acpSession{
		sessionID:       s.sessionID,
		fingerprint:     s.fingerprint,
		effort:          s.effort,
		hasTools:        s.hasTools,
		toolTag:         s.toolTag,
		toolDigests:     maps.Clone(s.toolDigests),
		msgHashes:       slices.Clone(s.msgHashes),
		turnMsgIDs:      maps.Clone(s.turnMsgIDs),
		lastTotalTokens: s.lastTotalTokens,
		updatedAt:       s.updatedAt,
	}
}

// sessionMatchQuery groups the per-turn matching inputs so continuation, fork,
// and tag-lookup helpers do not thread seven positional arguments (including
// adjacent string fields that could be transposed).
type sessionMatchQuery struct {
	fingerprint [32]byte
	effort      string
	hasTools    bool
	toolTag     string
	tools       []toolDef
	toolDigests map[string][32]byte
	msgHashes   [][32]byte
}

// effortCompatible reports whether s can serve a turn requesting incomingEffort.
// Switching between explicit effort levels works via session/set_config_option,
// whereas reverting from an explicit effort back to unspecified default ("")
// cannot be applied (setEffort("") is a no-op) and would leave agy stuck at the
// previous thought_level.
func (s *acpSession) effortCompatible(incomingEffort string) bool {
	return s != nil && (incomingEffort != "" || s.effort == "")
}

// toolsCompatible reports whether incoming tools are a monotonic superset of
// the session's previously declared tools with unchanged definitions (and, when
// tools are active, a matching XML tool tag), returning only the newly added
// tools to inject in the delta prompt.
func (s *acpSession) toolsCompatible(hasTools bool, tag string, tools []toolDef, incoming map[string][32]byte) ([]toolDef, bool) {
	if s == nil || s.hasTools != hasTools {
		return nil, false
	}
	if !hasTools {
		return nil, true
	}
	if tag != "" && s.toolTag != tag {
		return nil, false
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

func (s *acpSession) matchesPrefix(fp [32]byte, hashes [][32]byte, allowEqual bool) bool {
	if s == nil || s.sessionID == "" || s.fingerprint != fp {
		return false
	}
	if allowEqual {
		if len(hashes) < len(s.msgHashes) {
			return false
		}
	} else if len(hashes) <= len(s.msgHashes) {
		return false
	}
	return slices.Equal(s.msgHashes, hashes[:len(s.msgHashes)])
}

func (s *acpSession) matchesContinuation(q sessionMatchQuery) ([]toolDef, bool) {
	if !s.effortCompatible(q.effort) || !s.matchesPrefix(q.fingerprint, q.msgHashes, false) {
		return nil, false
	}
	return s.toolsCompatible(q.hasTools, q.toolTag, q.tools, q.toolDigests)
}

// matchesFork checks whether hashes diverged from s after a recorded assistant
// messageId (e.g. Claude Code /rewind), returning the common prefix length,
// the fork point messageId, and any monotonically added tools.
func (s *acpSession) matchesFork(q sessionMatchQuery) (prefixLen int, forkMsgID string, added []toolDef, ok bool) {
	if s == nil || s.sessionID == "" || s.fingerprint != q.fingerprint || len(s.turnMsgIDs) == 0 || !s.effortCompatible(q.effort) {
		return 0, "", nil, false
	}
	added, compat := s.toolsCompatible(q.hasTools, q.toolTag, q.tools, q.toolDigests)
	if !compat {
		return 0, "", nil, false
	}
	limit := min(len(s.msgHashes), len(q.msgHashes))
	common := 0
	for common < limit && s.msgHashes[common] == q.msgHashes[common] {
		common++
	}
	// Need a strict common prefix ending at a recorded assistant messageId, plus
	// at least one trailing message in hashes. common == len(s.msgHashes) is a
	// normal continuation rather than a fork.
	if common == 0 || common >= len(q.msgHashes) || common == len(s.msgHashes) {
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
	Effort          string            `json:"effort,omitempty"`
	HasTools        bool              `json:"has_tools,omitempty"`
	ToolTag         string            `json:"tool_tag,omitempty"`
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
		Effort:          s.effort,
		HasTools:        s.hasTools,
		ToolTag:         s.toolTag,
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
	// Drop legacy tool-bearing records that lack tool_tag at the load boundary:
	// without the original XML tag baked into agy's history, resuming would leak
	// unparsed tool XML as prose.
	if rec.HasTools && rec.ToolTag == "" {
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
		effort:          rec.Effort,
		hasTools:        rec.HasTools,
		toolTag:         rec.ToolTag,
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
	raw, err := paths.ReadRegularFile(st.path)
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
	_ = paths.AtomicWrite(paths.WriteIn{
		Path:  st.path,
		Temp:  ".agy-sessions-*.tmp",
		Data:  data,
		Mode:  0o600,
		Mkdir: 0o700,
	})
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
	before := len(st.entries)
	st.entries = slices.DeleteFunc(st.entries, func(e *acpSession) bool {
		return e.sessionID == sessionID
	})
	if len(st.entries) != before {
		st.saveLocked()
	}
}

// bestEntry returns a clone of the stored session with the highest positive
// rank returned by rankFn.
func (st *acpSessionStore) bestEntry(rankFn func(*acpSession) (int, bool)) *acpSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	var (
		best     *acpSession
		bestRank int
	)
	for _, e := range st.entries {
		rank, ok := rankFn(e)
		if !ok {
			continue
		}
		if best == nil || rank > bestRank {
			best = e
			bestRank = rank
		}
	}
	return best.clone()
}

// preferredToolTag returns the persisted XML tool tag of the best stored
// continuation or fork candidate (continuations strictly outranking forks) so a
// restarted Server reuses the exact tag already baked into agy's history.
func (st *acpSessionStore) preferredToolTag(q sessionMatchQuery) string {
	q.hasTools = true
	q.toolTag = ""
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	var (
		bestTag    string
		bestIsCont bool
		bestRank   int
	)
	for _, e := range st.entries {
		if e.toolTag == "" {
			continue
		}
		if _, ok := e.matchesContinuation(q); ok {
			if !bestIsCont || len(e.msgHashes) > bestRank {
				bestTag = e.toolTag
				bestIsCont = true
				bestRank = len(e.msgHashes)
			}
			continue
		}
		if bestIsCont {
			continue
		}
		if p, _, _, ok := e.matchesFork(q); ok && (bestTag == "" || p > bestRank) {
			bestTag = e.toolTag
			bestRank = p
		}
	}
	return bestTag
}

// claimBestContinuation atomically finds and removes the longest matching
// session from the store so only one in-flight turn can resume and mutate it.
// Callers re-upsert it on recorded success (or if session/resume fails with a
// transient error before session/prompt runs).
func (st *acpSessionStore) claimBestContinuation(q sessionMatchQuery) (*acpSession, []toolDef) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	bestIdx := -1
	bestRank := 0
	var bestAdded []toolDef
	for i, e := range st.entries {
		added, ok := e.matchesContinuation(q)
		if !ok {
			continue
		}
		if rank := len(e.msgHashes); bestIdx < 0 || rank > bestRank {
			bestIdx = i
			bestRank = rank
			bestAdded = added
		}
	}
	if bestIdx < 0 {
		return nil, nil
	}
	best := st.entries[bestIdx]
	st.entries = slices.Delete(st.entries, bestIdx, bestIdx+1)
	st.saveLocked()
	return best.clone(), bestAdded
}

func (st *acpSessionStore) findBestFork(q sessionMatchQuery) (*acpSession, int, string, []toolDef) {
	best := st.bestEntry(func(e *acpSession) (int, bool) {
		p, _, _, ok := e.matchesFork(q)
		return p, ok
	})
	if best == nil {
		return nil, 0, "", nil
	}
	p, msgID, added, _ := best.matchesFork(q)
	return best, p, msgID, added
}

func (st *acpSessionStore) estimateCalibrated(fp [32]byte, pt preparedTurn, msgs []message) (int, bool) {
	best := st.bestEntry(func(e *acpSession) (int, bool) {
		if e.lastTotalTokens <= 0 || !e.matchesPrefix(fp, pt.msgHashes, true) {
			return 0, false
		}
		_, ok := e.toolsCompatible(pt.hasActiveTools, "", pt.tools, pt.toolDigests)
		return len(e.msgHashes), ok
	})
	if best == nil {
		return 0, false
	}
	added, _ := best.toolsCompatible(pt.hasActiveTools, "", pt.tools, pt.toolDigests)
	est := best.lastTotalTokens
	if len(pt.msgHashes) > len(best.msgHashes) || len(added) > 0 {
		dp, dm := buildDeltaPrompt(msgs, len(best.msgHashes), pt.tag, added, pt.toolFooter)
		if dp != "" || len(dm) > 0 {
			est += estimateTokens(dp, dm)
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
