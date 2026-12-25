package agyadapter

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/akleizor/ccmorph/util/paths"
)

// acpMaxStoredSessions sizes the session LRU index generously enough for high
// parallelism (e.g. 30+ concurrent Remote Control sessions plus subagents,
// sidecar summary calls, and /rewind forks) without evicting live sessions.
const acpMaxStoredSessions = 512

// sessionConfig holds every request property that determines whether an
// existing ACP session can be continued or forked for a follow-up turn.
// Keeping these fields in one struct (and classifying every messagesRequest
// field in tests) prevents compatibility checks from drifting apart.
type sessionConfig struct {
	fingerprint [32]byte
	effort      string
	hasTools    bool
	toolTag     string
	toolDigests map[string][32]byte
}

func (c sessionConfig) clone() sessionConfig {
	return sessionConfig{
		fingerprint: c.fingerprint,
		effort:      c.effort,
		hasTools:    c.hasTools,
		toolTag:     c.toolTag,
		toolDigests: maps.Clone(c.toolDigests),
	}
}

// toolsCompatibleAt reports whether want's tool set is a monotonic superset of
// the tools declared at a specific turn (activeNames, or all c.toolDigests when
// activeNames is empty for legacy records) with unchanged definitions.
func (c sessionConfig) toolsCompatibleAt(want sessionConfig, wantTools []toolDef, activeNames []string, checkTag bool) ([]toolDef, bool) {
	if c.hasTools != want.hasTools {
		return nil, false
	}
	if !want.hasTools {
		return nil, true
	}
	if checkTag && want.toolTag != "" && c.toolTag != want.toolTag {
		return nil, false
	}
	var known map[string]bool
	if len(activeNames) > 0 {
		if len(wantTools) > 0 {
			known = make(map[string]bool, len(activeNames))
		}
		for _, name := range activeNames {
			if known != nil {
				known[name] = true
			}
			oldDigest, hadDigest := c.toolDigests[name]
			cur, ok := want.toolDigests[name]
			if !ok || (hadDigest && cur != oldDigest) {
				return nil, false
			}
		}
	} else {
		for name, oldDigest := range c.toolDigests {
			if cur, ok := want.toolDigests[name]; !ok || cur != oldDigest {
				return nil, false
			}
		}
	}
	if len(wantTools) == 0 {
		return nil, true
	}
	var added []toolDef
	for _, t := range wantTools {
		var existed bool
		if known != nil {
			existed = known[t.Name]
		} else {
			_, existed = c.toolDigests[t.Name]
		}
		if !existed {
			added = append(added, t)
		}
	}
	return added, true
}

func (c sessionConfig) toolsCompatible(want sessionConfig, wantTools []toolDef, checkTag bool) ([]toolDef, bool) {
	return c.toolsCompatibleAt(want, wantTools, nil, checkTag)
}

// compatibleWith reports whether a session created with c can serve a turn
// requesting want. Switching between explicit effort levels works via
// session/set_config_option, whereas reverting from an explicit effort back to
// unspecified default ("") cannot be applied (setEffort("") is a no-op) and
// would leave agy stuck at the previous thought_level.
func (c sessionConfig) compatibleWith(want sessionConfig, wantTools []toolDef, checkTag bool) ([]toolDef, bool) {
	if c.fingerprint != want.fingerprint {
		return nil, false
	}
	if want.effort == "" && c.effort != "" {
		return nil, false
	}
	return c.toolsCompatible(want, wantTools, checkTag)
}

// acpSeedFormatVersion versions the systemPrompt.append transcript wrapper so
// persisted seeded sessions from an older wrapper format (including the plain
// "[tool call ...]" history form) start cleanly fresh instead of resuming with
// a mismatched systemPrompt.append string.
const acpSeedFormatVersion = 4

// acpSession records the conversation state held inside an ACP session so a
// follow-up request can either continue the session in place, fork from an
// earlier agent messageId on /rewind, resume across worker eviction or bridge
// restart, or calibrate /v1/messages/count_tokens against agy's real usage.
type acpSession struct {
	sessionID        string
	cfg              sessionConfig
	msgHashes        [][32]byte
	turnMsgIDs       map[int]string
	turnToolNames    map[int][]string
	seedPrefixLen    int
	seedIncludesLast bool
	seedFooter       bool
	seedDigest       string
	lastTotalTokens  int
	forkOnly         bool
	updatedAt        int64
}

func cloneTurnToolNames(src map[int][]string) map[int][]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[int][]string, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

func (s *acpSession) clone() *acpSession {
	if s == nil {
		return nil
	}
	return &acpSession{
		sessionID:        s.sessionID,
		cfg:              s.cfg.clone(),
		msgHashes:        slices.Clone(s.msgHashes),
		turnMsgIDs:       maps.Clone(s.turnMsgIDs),
		turnToolNames:    cloneTurnToolNames(s.turnToolNames),
		seedPrefixLen:    s.seedPrefixLen,
		seedIncludesLast: s.seedIncludesLast,
		seedFooter:       s.seedFooter,
		seedDigest:       s.seedDigest,
		lastTotalTokens:  s.lastTotalTokens,
		forkOnly:         s.forkOnly,
		updatedAt:        s.updatedAt,
	}
}

// sessionMatchQuery groups the per-turn matching inputs so continuation, fork,
// and tag-lookup helpers share one typed contract.
type sessionMatchQuery struct {
	cfg       sessionConfig
	tools     []toolDef
	msgHashes [][32]byte
}

func (s *acpSession) matchesPrefix(fp [32]byte, hashes [][32]byte, allowEqual bool) bool {
	if s == nil || s.sessionID == "" || s.cfg.fingerprint != fp {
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
	if s == nil || s.forkOnly {
		return nil, false
	}
	if !s.matchesPrefix(q.cfg.fingerprint, q.msgHashes, false) {
		return nil, false
	}
	return s.cfg.compatibleWith(q.cfg, q.tools, true)
}

// matchesFork checks whether hashes diverged from s after a recorded assistant
// messageId (e.g. Claude Code /rewind), or whether a forkOnly session's clean
// prefix can be forked on retry/follow-up after a cancelled or 429 turn,
// returning the common prefix length, the fork point messageId, and any tools
// added relative to the tool set active at that fork point.
func (s *acpSession) matchesFork(q sessionMatchQuery) (prefixLen int, forkMsgID string, added []toolDef, ok bool) {
	if s == nil || s.sessionID == "" || len(s.turnMsgIDs) == 0 {
		return 0, "", nil, false
	}
	if s.cfg.fingerprint != q.cfg.fingerprint {
		return 0, "", nil, false
	}
	if q.cfg.effort == "" && s.cfg.effort != "" {
		return 0, "", nil, false
	}
	limit := min(len(s.msgHashes), len(q.msgHashes))
	common := 0
	for common < limit && s.msgHashes[common] == q.msgHashes[common] {
		common++
	}
	// Need a common prefix ending at a recorded assistant messageId, plus at
	// least one trailing message in hashes. common == len(s.msgHashes) is a
	// normal continuation unless s.forkOnly is true (prior turn failed/cancelled
	// mid-flight, so the clean pre-turn prefix must be forked rather than continued).
	if common == 0 || common >= len(q.msgHashes) || (!s.forkOnly && common == len(s.msgHashes)) {
		return 0, "", nil, false
	}
	for p := common; p > 0; p-- {
		if msgID := s.turnMsgIDs[p-1]; msgID != "" {
			// Validate tool compatibility against the tools actually declared at
			// fork point p-1 so rewinding to a turn before ToolSearch unlocked
			// additional tools still forks cleanly instead of failing against
			// later turns' toolDigests.
			if forkAdded, compat := s.cfg.toolsCompatibleAt(q.cfg, q.tools, s.turnToolNames[p-1], true); compat {
				return p, msgID, forkAdded, true
			}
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
	SessionID        string            `json:"session_id"`
	Fingerprint      string            `json:"fingerprint"`
	Effort           string            `json:"effort,omitempty"`
	HasTools         bool              `json:"has_tools,omitempty"`
	ToolTag          string            `json:"tool_tag,omitempty"`
	ToolDigests      map[string]string `json:"tool_digests,omitempty"`
	MsgHashes        []string          `json:"msg_hashes"`
	TurnMsgIDs       map[int]string    `json:"turn_msg_ids,omitempty"`
	TurnToolNames    map[int][]string  `json:"turn_tool_names,omitempty"`
	SeedPrefixLen    int               `json:"seed_prefix_len,omitempty"`
	SeedIncludesLast bool              `json:"seed_includes_last,omitempty"`
	SeedFooter       bool              `json:"seed_footer,omitempty"`
	SeedDigest       string            `json:"seed_digest,omitempty"`
	SeedVersion      int               `json:"seed_version,omitempty"`
	LastTotalTokens  int               `json:"last_total_tokens,omitempty"`
	ForkOnly         bool              `json:"fork_only,omitempty"`
	UpdatedAt        int64             `json:"updated_at"`
}

func encodeSessionRecord(s *acpSession) persistedSessionRecord {
	seedVer := 0
	if s.seedPrefixLen > 0 {
		seedVer = acpSeedFormatVersion
	}
	rec := persistedSessionRecord{
		SessionID:        s.sessionID,
		Fingerprint:      hex.EncodeToString(s.cfg.fingerprint[:]),
		Effort:           s.cfg.effort,
		HasTools:         s.cfg.hasTools,
		ToolTag:          s.cfg.toolTag,
		MsgHashes:        make([]string, len(s.msgHashes)),
		TurnMsgIDs:       s.turnMsgIDs,
		TurnToolNames:    s.turnToolNames,
		SeedPrefixLen:    s.seedPrefixLen,
		SeedIncludesLast: s.seedIncludesLast,
		SeedFooter:       s.seedFooter,
		SeedDigest:       s.seedDigest,
		SeedVersion:      seedVer,
		LastTotalTokens:  s.lastTotalTokens,
		ForkOnly:         s.forkOnly,
		UpdatedAt:        s.updatedAt,
	}
	for i, h := range s.msgHashes {
		rec.MsgHashes[i] = hex.EncodeToString(h[:])
	}
	if len(s.cfg.toolDigests) > 0 {
		rec.ToolDigests = make(map[string]string, len(s.cfg.toolDigests))
		for k, v := range s.cfg.toolDigests {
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
	if rec.SeedPrefixLen < 0 || rec.SeedPrefixLen >= len(rec.MsgHashes) {
		return nil, false
	}
	if rec.SeedPrefixLen > 0 && (rec.SeedVersion != acpSeedFormatVersion || rec.SeedDigest == "") {
		return nil, false
	}
	if rec.SeedPrefixLen == 0 && (rec.SeedIncludesLast || rec.SeedFooter || rec.SeedDigest != "") {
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
		sessionID: rec.SessionID,
		cfg: sessionConfig{
			fingerprint: fp,
			effort:      rec.Effort,
			hasTools:    rec.HasTools,
			toolTag:     rec.ToolTag,
			toolDigests: toolDigests,
		},
		msgHashes:        hashes,
		turnMsgIDs:       rec.TurnMsgIDs,
		turnToolNames:    cloneTurnToolNames(rec.TurnToolNames),
		seedPrefixLen:    rec.SeedPrefixLen,
		seedIncludesLast: rec.SeedIncludesLast,
		seedFooter:       rec.SeedFooter,
		seedDigest:       rec.SeedDigest,
		lastTotalTokens:  rec.LastTotalTokens,
		forkOnly:         rec.ForkOnly,
		updatedAt:        rec.UpdatedAt,
	}, true
}

type leaseKind int

const (
	leaseFresh leaseKind = iota
	leaseContinue
	leaseFork
)

// sessionLease is the sole handle by which an in-flight turn borrows or creates
// an acpSession in acpSessionStore. Continue leases mark their entry inUse in
// memory (without deleting it from disk ahead of session/prompt) so no second
// turn can concurrently mutate the same upstream session while crashes, cancels,
// or 429s preserve prior forkable turns. Every lease settles at most once via
// Commit, Abort, or Evict.
type sessionLease struct {
	store      *acpSessionStore
	kind       leaseKind
	session    *acpSession
	addedTools []toolDef
	prefixLen  int
	forkMsgID  string
	settled    atomic.Bool
}

func (l *sessionLease) releaseInUse() {
	if l.store == nil || l.kind != leaseContinue || l.session == nil {
		return
	}
	l.store.releaseInUse(l.session.sessionID)
}

func (l *sessionLease) Commit(updated *acpSession) []string {
	if l == nil || !l.settled.CompareAndSwap(false, true) {
		return nil
	}
	l.releaseInUse()
	if l.store != nil && updated != nil && updated.sessionID != "" {
		updated.forkOnly = false
		return l.store.upsert(updated)
	}
	return nil
}

// Abort finishes a lease without committing a new turn. When mutated == false
// (the upstream session was never prompted), the untouched original entry stays
// available for continuation. When mutated == true and clean prior turnMsgIDs
// exist, the entry is retained as forkOnly so retries and post-cancel follow-ups
// can session/fork and keep upstream prompt cache; otherwise it is removed.
func (l *sessionLease) Abort(mutated bool) {
	if l == nil || !l.settled.CompareAndSwap(false, true) {
		return
	}
	if l.store == nil || l.kind != leaseContinue || l.session == nil {
		return
	}
	if !mutated {
		l.releaseInUse()
		return
	}
	if len(l.session.turnMsgIDs) > 0 {
		l.store.markForkOnly(l.session.sessionID)
		return
	}
	l.store.releaseAndDelete(l.session.sessionID)
}

// Evict settles a continue or fork lease and unconditionally deletes its record
// (used when upstream reports the session no longer exists).
func (l *sessionLease) Evict() {
	if l == nil || !l.settled.CompareAndSwap(false, true) {
		return
	}
	if l.store == nil || l.session == nil {
		return
	}
	l.store.releaseAndDelete(l.session.sessionID)
}

var deletedTombstoneTTL = 24 * time.Hour

// acpSessionStore is the single owner of recent ACP session metadata in memory
// and mirrors snapshots to an advisory-locked, merge-on-write atomic JSON file
// off the hot mutex so concurrent or upgrading bridges never clobber sessions.
type acpSessionStore struct {
	mu            sync.Mutex
	saveMu        sync.Mutex
	path          string
	loaded        bool
	loadedModTime time.Time
	loadedSize    int64
	saveSeq       uint64
	entries       []*acpSession
	inUse         map[string]bool
	deleted       map[string]int64
}

func (st *acpSessionStore) releaseInUse(sessionID string) {
	if sessionID == "" {
		return
	}
	st.mu.Lock()
	delete(st.inUse, sessionID)
	st.mu.Unlock()
}

func (st *acpSessionStore) markForkOnly(sessionID string) {
	if sessionID == "" {
		return
	}
	st.mu.Lock()
	delete(st.inUse, sessionID)
	changed := false
	for i, e := range st.entries {
		if e.sessionID == sessionID {
			if !e.forkOnly {
				cp := e.clone()
				cp.forkOnly = true
				cp.updatedAt = max(cp.updatedAt, time.Now().Unix())
				st.entries[i] = cp
				changed = true
			}
			break
		}
	}
	var (
		path    string
		seq     uint64
		snap    []*acpSession
		deleted map[string]int64
	)
	if changed {
		path, seq, snap, deleted = st.snapshotLocked()
	}
	st.mu.Unlock()
	if changed {
		st.writeSnapshot(path, seq, snap, deleted)
	}
}

func (st *acpSessionStore) releaseAndDelete(sessionID string) {
	st.deleteEntry(sessionID, true)
}

func (st *acpSessionStore) setPath(path string) {
	if path == "" {
		return
	}
	st.mu.Lock()
	if st.path != path {
		st.path = path
		st.loaded = false
		st.loadedModTime = time.Time{}
		st.loadedSize = 0
	}
	st.mu.Unlock()
}

func (st *acpSessionStore) pruneDeletedLocked(diskIDs map[string]bool, nowUnix int64) {
	if len(st.deleted) == 0 {
		return
	}
	cutoff := nowUnix - int64(deletedTombstoneTTL/time.Second)
	for id, delAt := range st.deleted {
		if delAt <= cutoff && !diskIDs[id] {
			delete(st.deleted, id)
		}
	}
}

func (st *acpSessionStore) loadLocked() {
	if st.path == "" {
		st.loaded = true
		return
	}
	fi, statErr := os.Stat(st.path)
	if statErr != nil {
		st.loaded = true
		return
	}
	if st.loaded && fi.ModTime().Equal(st.loadedModTime) && fi.Size() == st.loadedSize {
		return
	}
	st.loaded = true
	raw, err := paths.ReadRegularFile(st.path)
	if err != nil {
		return
	}
	var recs []persistedSessionRecord
	if json.Unmarshal(raw, &recs) != nil {
		return
	}
	st.loadedModTime = fi.ModTime()
	st.loadedSize = fi.Size()
	byID := make(map[string]int, len(st.entries))
	for i, e := range st.entries {
		byID[e.sessionID] = i
	}
	diskIDs := make(map[string]bool, len(recs))
	merged := false
	for _, r := range recs {
		if r.SessionID == "" {
			continue
		}
		diskIDs[r.SessionID] = true
		if delAt, wasDel := st.deleted[r.SessionID]; wasDel && r.UpdatedAt <= delAt {
			continue
		}
		s, ok := decodeSessionRecord(r)
		if !ok {
			continue
		}
		if idx, exists := byID[s.sessionID]; exists {
			if st.inUse[s.sessionID] {
				continue
			}
			cur := st.entries[idx]
			if s.updatedAt > cur.updatedAt || (s.updatedAt == cur.updatedAt && len(s.msgHashes) > len(cur.msgHashes)) {
				st.entries[idx] = s
				delete(st.deleted, s.sessionID)
				merged = true
			}
			continue
		}
		st.entries = append(st.entries, s)
		byID[s.sessionID] = len(st.entries) - 1
		delete(st.deleted, s.sessionID)
		merged = true
	}
	if merged {
		slices.SortStableFunc(st.entries, func(a, b *acpSession) int {
			return cmp.Compare(b.updatedAt, a.updatedAt)
		})
	}
	if len(st.entries) > acpMaxStoredSessions {
		st.entries = st.entries[:acpMaxStoredSessions]
	}
	st.pruneDeletedLocked(diskIDs, time.Now().Unix())
}

func (st *acpSessionStore) snapshotLocked() (string, uint64, []*acpSession, map[string]int64) {
	if st.path == "" {
		return "", 0, nil, nil
	}
	st.saveSeq++
	// Entries in st.entries are immutable once inserted (upsert clones on write),
	// so copying pointers under st.mu lets hex/JSON encoding run off the hot lock.
	return st.path, st.saveSeq, slices.Clone(st.entries), maps.Clone(st.deleted)
}

func mergeSessionRecords(snap []*acpSession, disk []persistedSessionRecord, deleted map[string]int64) []persistedSessionRecord {
	type rankedRec struct {
		rec   persistedSessionRecord
		order int
	}
	byID := make(map[string]rankedRec, len(snap)+len(disk))
	for i, e := range snap {
		byID[e.sessionID] = rankedRec{rec: encodeSessionRecord(e), order: i}
	}
	nextOrder := len(snap)
	for _, r := range disk {
		if r.SessionID == "" {
			continue
		}
		if delAt, wasDel := deleted[r.SessionID]; wasDel && r.UpdatedAt <= delAt {
			continue
		}
		if _, ok := decodeSessionRecord(r); !ok {
			continue
		}
		if cur, exists := byID[r.SessionID]; exists {
			if r.UpdatedAt > cur.rec.UpdatedAt || (r.UpdatedAt == cur.rec.UpdatedAt && len(r.MsgHashes) > len(cur.rec.MsgHashes)) {
				cur.rec = r
				byID[r.SessionID] = cur
			}
			continue
		}
		byID[r.SessionID] = rankedRec{rec: r, order: nextOrder}
		nextOrder++
	}
	merged := make([]rankedRec, 0, len(byID))
	for _, v := range byID {
		merged = append(merged, v)
	}
	slices.SortStableFunc(merged, func(a, b rankedRec) int {
		if c := cmp.Compare(b.rec.UpdatedAt, a.rec.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})
	if len(merged) > acpMaxStoredSessions {
		merged = merged[:acpMaxStoredSessions]
	}
	out := make([]persistedSessionRecord, len(merged))
	for i, v := range merged {
		out[i] = v.rec
	}
	return out
}

func (st *acpSessionStore) writeSnapshot(path string, seq uint64, snap []*acpSession, deleted map[string]int64) {
	if path == "" {
		return
	}
	st.saveMu.Lock()
	defer st.saveMu.Unlock()
	st.mu.Lock()
	stale := seq < st.saveSeq || st.path != path
	st.mu.Unlock()
	if stale {
		return
	}
	if lockF, err := paths.TakeLive(path+".lock", syscall.LOCK_EX, nil, nil); err == nil {
		defer lockF.Close()
	}
	var diskRecs []persistedSessionRecord
	if raw, err := paths.ReadRegularFile(path); err == nil {
		_ = json.Unmarshal(raw, &diskRecs)
	}
	recs := mergeSessionRecords(snap, diskRecs, deleted)
	data, err := json.Marshal(recs)
	if err != nil {
		return
	}
	if err := paths.AtomicWrite(paths.WriteIn{
		Path:  path,
		Temp:  ".agy-sessions-*.tmp",
		Data:  data,
		Mode:  0o600,
		Mkdir: 0o700,
	}); err == nil {
		fi, statErr := os.Stat(path)
		diskIDs := make(map[string]bool, len(recs))
		for _, r := range recs {
			diskIDs[r.SessionID] = true
		}
		st.mu.Lock()
		if st.path == path && seq == st.saveSeq && statErr == nil {
			st.loadedModTime = fi.ModTime()
			st.loadedSize = fi.Size()
		}
		st.pruneDeletedLocked(diskIDs, time.Now().Unix())
		st.mu.Unlock()
	}
}

func (st *acpSessionStore) upsert(s *acpSession) []string {
	if s == nil || s.sessionID == "" {
		return nil
	}
	cp := s.clone()
	if cp.updatedAt == 0 {
		cp.updatedAt = time.Now().Unix()
	}
	st.mu.Lock()
	st.loadLocked()
	delete(st.deleted, cp.sessionID)
	next := make([]*acpSession, 0, min(len(st.entries)+1, acpMaxStoredSessions))
	next = append(next, cp)
	var evicted []string
	for _, e := range st.entries {
		if e.sessionID == cp.sessionID {
			continue
		}
		if len(next) >= acpMaxStoredSessions {
			evicted = append(evicted, e.sessionID)
			continue
		}
		next = append(next, e)
	}
	st.entries = next
	path, seq, recs, deleted := st.snapshotLocked()
	st.mu.Unlock()
	st.writeSnapshot(path, seq, recs, deleted)
	return evicted
}

func (st *acpSessionStore) delete(sessionID string) {
	st.deleteEntry(sessionID, false)
}

func (st *acpSessionStore) deleteEntry(sessionID string, release bool) {
	if sessionID == "" {
		return
	}
	st.mu.Lock()
	if release {
		delete(st.inUse, sessionID)
	}
	st.loadLocked()
	before := len(st.entries)
	st.entries = slices.DeleteFunc(st.entries, func(e *acpSession) bool {
		return e.sessionID == sessionID
	})
	if st.deleted == nil {
		st.deleted = make(map[string]int64)
	}
	nowUnix := time.Now().Unix()
	st.deleted[sessionID] = nowUnix
	if st.path == "" {
		st.pruneDeletedLocked(nil, nowUnix)
	}
	var (
		path    string
		seq     uint64
		snap    []*acpSession
		deleted map[string]int64
	)
	if len(st.entries) != before {
		path, seq, snap, deleted = st.snapshotLocked()
	}
	st.mu.Unlock()
	st.writeSnapshot(path, seq, snap, deleted)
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

type sessionMatchOpts struct {
	allowContinue  bool
	allowFork      bool
	canResume      bool
	requireToolTag bool
	isLoaded       func(string) bool
}

type sessionCandidate struct {
	kind       leaseKind
	entry      *acpSession
	addedTools []toolDef
	prefixLen  int
	forkMsgID  string
}

func (c sessionCandidate) lease(st *acpSessionStore) *sessionLease {
	if c.entry == nil {
		return &sessionLease{store: st, kind: leaseFresh}
	}
	return &sessionLease{
		store:      st,
		kind:       c.kind,
		session:    c.entry.clone(),
		addedTools: c.addedTools,
		prefixLen:  c.prefixLen,
		forkMsgID:  c.forkMsgID,
	}
}

// bestMatchLocked is the single source of truth for selecting an idle stored
// session matching q. Continuations strictly outrank forks; within each class,
// longer matched prefixes win and already-loaded sessions break ties.
func (st *acpSessionStore) bestMatchLocked(q sessionMatchQuery, opts sessionMatchOpts) sessionCandidate {
	var (
		best       sessionCandidate
		bestLoaded bool
	)
	for _, e := range st.entries {
		if st.inUse[e.sessionID] {
			continue
		}
		if opts.requireToolTag && e.cfg.toolTag == "" {
			continue
		}
		if opts.allowContinue {
			loaded := false
			loadedChecked := false
			checkLoaded := func() bool {
				if !loadedChecked {
					loaded = opts.isLoaded != nil && opts.isLoaded(e.sessionID)
					loadedChecked = true
				}
				return loaded
			}
			if opts.canResume || checkLoaded() {
				if added, ok := e.matchesContinuation(q); ok {
					rank := len(e.msgHashes)
					if best.kind != leaseContinue || rank > best.prefixLen || (rank == best.prefixLen && !bestLoaded && checkLoaded()) {
						best = sessionCandidate{
							kind:       leaseContinue,
							entry:      e,
							addedTools: added,
							prefixLen:  rank,
						}
						bestLoaded = checkLoaded()
					}
					continue
				}
			}
		}
		if !opts.allowFork || best.kind == leaseContinue {
			continue
		}
		if p, msgID, added, ok := e.matchesFork(q); ok {
			loaded := opts.isLoaded != nil && opts.isLoaded(e.sessionID)
			if best.kind != leaseFork || p > best.prefixLen || (p == best.prefixLen && loaded && !bestLoaded) {
				best = sessionCandidate{
					kind:       leaseFork,
					entry:      e,
					addedTools: added,
					prefixLen:  p,
					forkMsgID:  msgID,
				}
				bestLoaded = loaded
			}
		}
	}
	return best
}

// preferredToolTag returns the persisted XML tool tag of the best idle stored
// continuation or fork candidate (continuations strictly outranking forks) so a
// restarted Server reuses the exact tag already baked into agy's history.
func (st *acpSessionStore) preferredToolTag(q sessionMatchQuery) string {
	q.cfg.hasTools = true
	q.cfg.toolTag = ""
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	cand := st.bestMatchLocked(q, sessionMatchOpts{
		allowContinue:  true,
		allowFork:      true,
		canResume:      true,
		requireToolTag: true,
	})
	if cand.entry == nil {
		return ""
	}
	return cand.entry.cfg.toolTag
}

// claim atomically selects and leases the best available session for q:
//  1. longest matching continuation (eligible when canResume or already loaded
//     in the active ACP process), marked inUse until Commit/Abort;
//  2. longest matching fork (when canFork), cloned without removing the parent;
//  3. a fresh lease when no compatible session exists.
func (st *acpSessionStore) claim(q sessionMatchQuery, canResume, canFork bool, isLoaded func(string) bool) *sessionLease {
	if st == nil {
		return &sessionLease{kind: leaseFresh}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()

	cand := st.bestMatchLocked(q, sessionMatchOpts{
		allowContinue: true,
		allowFork:     canFork,
		canResume:     canResume,
		isLoaded:      isLoaded,
	})
	if cand.kind == leaseContinue {
		if st.inUse == nil {
			st.inUse = make(map[string]bool)
		}
		st.inUse[cand.entry.sessionID] = true
	}
	return cand.lease(st)
}

func (st *acpSessionStore) claimForkLocked(q sessionMatchQuery, isLoaded func(string) bool) *sessionLease {
	return st.bestMatchLocked(q, sessionMatchOpts{
		allowFork: true,
		isLoaded:  isLoaded,
	}).lease(st)
}

// claimFork selects the best fork candidate (used as a fallback if a claimed
// continuation could not be resumed).
func (st *acpSessionStore) claimFork(q sessionMatchQuery, isLoaded func(string) bool) *sessionLease {
	if st == nil {
		return &sessionLease{kind: leaseFresh}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	return st.claimForkLocked(q, isLoaded)
}

func (st *acpSessionStore) estimateCalibrated(pt preparedTurn, msgs []message) (int, bool) {
	want := pt.sessionConfig()
	best := st.bestEntry(func(e *acpSession) (int, bool) {
		if e.lastTotalTokens <= 0 || !e.matchesPrefix(want.fingerprint, pt.msgHashes, true) {
			return 0, false
		}
		_, ok := e.cfg.toolsCompatible(want, nil, false)
		return len(e.msgHashes), ok
	})
	if best == nil {
		return 0, false
	}
	added, _ := best.cfg.toolsCompatible(want, pt.tools, false)
	est := best.lastTotalTokens
	if len(pt.msgHashes) > len(best.msgHashes) || len(added) > 0 {
		dp, dm := buildDeltaPrompt(msgs, len(best.msgHashes), pt.tag, added, appendPromptBlock(pt.toolFooter, pt.toolChoiceNote))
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
