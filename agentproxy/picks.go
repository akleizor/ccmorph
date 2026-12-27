package agentproxy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

type agentLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	agentLocksMu sync.Mutex
	agentLocks   = map[string]*agentLockEntry{}
)

// lockAgent serializes Bound/Claim transitions for one (dir, agent) pair within
// the proxy process so concurrent first requests of a fork subagent cannot
// observe the window between renaming pending -> .claim-*.tmp and publishing
// <agent>.json.
func lockAgent(dir, agent string) func() {
	key := dir + "\x00" + agent
	agentLocksMu.Lock()
	e := agentLocks[key]
	if e == nil {
		e = &agentLockEntry{}
		agentLocks[key] = e
	}
	e.refs++
	agentLocksMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		agentLocksMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(agentLocks, key)
		}
		agentLocksMu.Unlock()
	}
}

// The pick protocol the router's PreToolUse hook and a proxy share: the hook
// writes {word, model} to <dir>/pending/<session id>/<sha256 of the agent's
// prompt>.json, in the folder of the session that left it; the proxy binds it to
// the agent whose first request carries that prompt by renaming it to
// <dir>/<agent id>.json. The binding outlives SubagentStop (a stopped agent can
// be resumed under its id) and goes with the run dir, or is swept. The Remote Control
// proxy (agentproxy.Claim) keeps the same layout in the edge's bridge dir.

// AgentHeader names the subagent a request comes from.
const AgentHeader = "x-claude-code-agent-id"

// SessionHeader names the Claude Code session a request belongs to: every request
// carries it, and the PreToolUse event carries the same value as session_id.
const SessionHeader = "x-claude-code-session-id"

// DirEnv names the pick dir of the agent proxy a session runs behind.
const DirEnv = "CCMORPH_AGENT_PROXY"

var (
	agentID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	sessionID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	switchWord  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	pinMarkerRe = regexp.MustCompile(`\[ccmorph-pin:([0-9a-f]{16})\]`)
)

const (
	pendingTTL       = 600 * time.Second  // an auto-routed pick waits this long for its agent's first request
	markedPendingTTL = 24 * time.Hour     // a marker-keyed strict pin cannot collide and survives queued approvals
	boundTTL         = 7 * 24 * time.Hour // a binding is swept this long after its agent was bound
)

// NewPinMarker returns a fresh 16-hex correlation ID for an explicit strict pin.
func NewPinMarker() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// AppendPinMarker appends the strict correlation marker to prompt.
func AppendPinMarker(prompt, id string) string {
	return strings.TrimRight(prompt, "\r\n") + "\n\n[ccmorph-pin:" + id + "]"
}

// LeaveMarkedPick stages a strict pick under a disjoint `pin-<id>.json` key in
// the session's pending folder so neither parallel identical prompts nor
// auto-router picks can ever collide with or overwrite it.
func LeaveMarkedPick(dir, session, id string, p Pick) error {
	if len(id) != 16 {
		return errors.New("invalid pin marker id")
	}
	folder, ok := pendingDir(dir, session)
	if !ok {
		return errors.New("no session id for the pick")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	p.Strict = true
	b, _ := json.Marshal(pickRecord{Pick: p})
	return paths.AtomicWrite(paths.WriteIn{
		Path:      filepath.Join(folder, "pin-"+id+".json"),
		Temp:      ".pick.*.tmp",
		Data:      b,
		NoChmod:   true,
		Exclusive: true,
	})
}

func findMarkerInTexts(texts []string) (string, bool) {
	var found string
	for _, t := range texts {
		matches := pinMarkerRe.FindAllStringSubmatch(t, -1)
		if len(matches) > 0 {
			found = matches[len(matches)-1][1]
		}
	}
	return found, found != ""
}

// resolveAgentPick reads the prompt outside lockAgent, then rechecks the binding
// under the claim lock. A marker without its pick must never use a default route.
func resolveAgentPick(dir, session, agent string, checkMarker bool, read func() ([]byte, error)) (Pick, bool, error) {
	if agent == "" {
		return Pick{}, false, nil
	}
	var plain []byte
	pending := false
	if dir != "" {
		if pick, ok := Bound(dir, agent); ok {
			return pick, true, nil
		}
		pending = HasPending(dir, session)
		if pending {
			var err error
			plain, err = read()
			if err != nil {
				return Pick{}, false, fmt.Errorf("a pick waits for this session and the request body cannot be read: %w", err)
			}
		}
		if pick, ok := boundOrClaim(dir, session, agent, plain, time.Now()); ok {
			return pick, true, nil
		}
	}
	if checkMarker {
		if !pending {
			plain, _ = read()
		}
		if id, ok := FindPinMarker(plain); ok {
			return Pick{}, false, errOrphanPinMarker(id)
		}
	}
	return Pick{}, false, nil
}

// boundOrClaim serializes the Bound -> Claim transition for one (dir, agent)
// pair so concurrent first requests of a fork subagent cannot observe the
// window between pending removal and bound publication.
func boundOrClaim(dir, session, agent string, plain []byte, now time.Time) (Pick, bool) {
	unlock := lockAgent(dir, agent)
	defer unlock()
	if pick, ok := Bound(dir, agent); ok {
		return pick, true
	}
	if plain != nil {
		return Claim(dir, session, agent, plain, now)
	}
	return Pick{}, false
}

func checkBoundBody(pick Pick, body *ordjson.Obj, method, path string) error {
	if body == nil && pick.Word != "" && method == http.MethodPost && path == "/v1/messages" {
		return fmt.Errorf("explicit or bound pick %s cannot rewrite undecodable request body", pick.Word)
	}
	return nil
}

func errOrphanPinMarker(id string) error {
	return fmt.Errorf("explicit pin marker %s has no pending pick (expired or already claimed)", id)
}

func bodyPromptTexts(body []byte) (first, last []string, msgCount int, ok bool) {
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil || len(payload.Messages) == 0 {
		return nil, nil, 0, false
	}
	n := len(payload.Messages)
	last = messageTexts(payload.Messages[n-1].Content)
	if n == 1 {
		return last, last, 1, true
	}
	return messageTexts(payload.Messages[0].Content), last, n, true
}

// FindPinMarker reports the explicit strict pin marker carried by the agent
// request body (Messages[len-1] first for forks, then Messages[0] for fresh or
// resumed subagents whose bound file was cleaned up).
func FindPinMarker(body []byte) (string, bool) {
	if !bytes.Contains(body, []byte("[ccmorph-pin:")) {
		return "", false
	}
	first, last, msgCount, ok := bodyPromptTexts(body)
	if !ok {
		return "", false
	}
	if id, found := findMarkerInTexts(last); found {
		return id, true
	}
	if msgCount > 1 {
		return findMarkerInTexts(first)
	}
	return "", false
}

// Pick is where one subagent's requests go: a switch word (a profile name for
// this proxy), the model to serve ("" to keep the request's own), whether the
// pick is an explicit caller pin that must never silently fall back to another
// profile or model, and (once bound on a multi-message fork request) the number
// of inherited parent messages at the front of the fork's history.
type Pick struct {
	Word        string `json:"word"`
	Model       string `json:"model,omitempty"`
	Strict      bool   `json:"strict,omitempty"`
	ForkPrefix  int    `json:"fork_prefix,omitempty"`
	RefreshHost string `json:"-"` // internal hint to evict a stale loopback host after daemon restart
}

type pickRecord struct {
	Pick
	Len int `json:"len,omitempty"`
}

func marshalPick(prompt string, p Pick) []byte {
	if p.Strict || p.ForkPrefix > 0 {
		b, _ := json.Marshal(pickRecord{
			Pick: p,
			Len:  len(strings.TrimSpace(prompt)),
		})
		return b
	}
	b, _ := json.Marshal(map[string]string{"word": p.Word, "model": p.Model})
	return b
}

// PromptKey names a pending pick: sha256 of the stripped prompt.
func PromptKey(prompt string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(prompt)))
	return hex.EncodeToString(sum[:])
}

// pendingDir is where session's unanswered picks wait; false when session cannot
// be one file-name part.
func pendingDir(dir, session string) (string, bool) {
	if !sessionID.MatchString(session) {
		return "", false
	}
	return filepath.Join(dir, "pending", session), true
}

// LeavePick leaves pick in dir for the agent whose prompt this is, in its
// session's folder: two sessions sending one prompt leave two picks, and no pick
// can overwrite another session's.
func LeavePick(dir, session, prompt string, p Pick) error {
	folder, ok := pendingDir(dir, session)
	if !ok {
		return errors.New("no session id for the pick")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	b := marshalPick(prompt, p)
	return paths.AtomicWrite(paths.WriteIn{Path: filepath.Join(folder, PromptKey(prompt)+".json"), Temp: ".pick.*.tmp", Data: b, NoChmod: true})
}

func readPickRecord(path string) (pickRecord, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return pickRecord{}, false
	}
	var rec pickRecord
	if json.Unmarshal(b, &rec) != nil || !switchWord.MatchString(rec.Word) {
		return pickRecord{}, false
	}
	return rec, true
}

func readPick(path string) (Pick, bool) {
	rec, ok := readPickRecord(path)
	if !ok {
		return Pick{}, false
	}
	return rec.Pick, true
}

// Bound is the pick bound to agent.
func Bound(dir, agent string) (Pick, bool) {
	if dir == "" || !agentID.MatchString(agent) {
		return Pick{}, false
	}
	return readPick(filepath.Join(dir, agent+".json"))
}

// settleForkPrefix permanently zeros ForkPrefix (in memory and on disk) once a
// non-empty compacted message list shrinks below the recorded fork boundary, so
// subsequent turns that grow back past the old length keep the fork's own
// thinking signatures.
func settleForkPrefix(dir, agent string, pick *Pick, msgCount int) {
	if pick.ForkPrefix <= 0 || msgCount <= 0 || msgCount >= pick.ForkPrefix {
		return
	}
	clearForkPrefix(dir, agent)
	pick.ForkPrefix = 0
}

// clearForkPrefix permanently zeros ForkPrefix on agent's bound pick.
func clearForkPrefix(dir, agent string) {
	if dir == "" || !agentID.MatchString(agent) {
		return
	}
	unlock := lockAgent(dir, agent)
	defer unlock()
	dst := filepath.Join(dir, agent+".json")
	rec, ok := readPickRecord(dst)
	if !ok || rec.ForkPrefix == 0 {
		return
	}
	rec.ForkPrefix = 0
	if b, err := json.Marshal(rec); err == nil {
		_ = paths.AtomicWrite(paths.WriteIn{Path: dst, Temp: ".bound.*.tmp", Data: b, NoChmod: true})
	}
}

// HasPending is whether a pick waits for this session's agent: only then is a
// new agent's body read. Another session's pick never parks this session's request.
func HasPending(dir, session string) bool {
	folder, ok := pendingDir(dir, session)
	if !ok {
		return false
	}
	names, _ := filepath.Glob(filepath.Join(paths.GlobQuote(folder), "*.json"))
	return len(names) > 0
}

func messageTexts(raw json.RawMessage) []string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}
	}
	var blocks []struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var texts []string
		for _, b := range blocks {
			if b.Text != nil {
				texts = append(texts, *b.Text)
			}
		}
		return texts
	}
	return nil
}

type wrappedCandidate struct {
	text       string
	boundaries []int // candidate prompt start offsets: 0, after '\n', after ": "
}

func newWrappedCandidate(raw string) wrappedCandidate {
	s := strings.TrimSpace(raw)
	if s == "" {
		return wrappedCandidate{}
	}
	b := []int{0}
	add := func(pos int) {
		if pos > b[len(b)-1] && pos < len(s) {
			b = append(b, pos)
		}
	}
	for i := 1; i < len(s); i++ {
		if s[i-1] == '\n' || (i >= 2 && s[i-2] == ':' && s[i-1] == ' ') {
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			add(j)
		}
	}
	return wrappedCandidate{text: s, boundaries: b}
}

// matches reports whether c contains a prompt of byte length pickLen whose
// SHA-256 equals stem at either the suffix or a precomputed prompt boundary.
func (c wrappedCandidate) matches(pickLen int, stem string) bool {
	if pickLen <= 0 || len(c.text) <= pickLen {
		return false
	}
	limit := len(c.text) - pickLen
	if PromptKey(c.text[limit:]) == stem {
		return true
	}
	for _, i := range c.boundaries {
		if i >= limit {
			break
		}
		if PromptKey(c.text[i:i+pickLen]) == stem {
			if strings.HasPrefix(c.text[i+pickLen:], "\n\n[ccmorph-pin:") {
				continue
			}
			return true
		}
	}
	return false
}

func claimWrapped(folder string, lastTexts []string, claim func(string) (Pick, bool)) (Pick, bool) {
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) == 0 {
		return Pick{}, false
	}
	var cands []wrappedCandidate
	for _, t := range lastTexts {
		if c := newWrappedCandidate(t); c.text != "" {
			cands = append(cands, c)
		}
	}
	type pendingItem struct {
		path string
		stem string
		rec  pickRecord
	}
	var items []pendingItem
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, "pin-") {
			continue
		}
		path := filepath.Join(folder, name)
		rec, ok := readPickRecord(path)
		if !ok || !rec.Strict || rec.Len <= 0 {
			continue
		}
		items = append(items, pendingItem{path: path, stem: strings.TrimSuffix(name, ".json"), rec: rec})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rec.Len > items[j].rec.Len })
	for _, item := range items {
		for _, c := range cands {
			if c.matches(item.rec.Len, item.stem) {
				if pick, ok := claim(item.path); ok {
					return pick, true
				}
				break
			}
		}
	}
	return Pick{}, false
}

// Claim binds agent to the pick its prompt names in ITS session's folder, read
// from the first message of a fresh subagent or the last message of a forked
// subagent (whose earlier messages carry the parent's history). Marker-keyed
// strict picks (`[ccmorph-pin:<16-hex>]`) are matched exclusively by marker ID
// and never fall through to prompt-hash or wrapped matching.
func Claim(dir, session, agent string, body []byte, now time.Time) (Pick, bool) {
	folder, ok := pendingDir(dir, session)
	if !ok || !agentID.MatchString(agent) {
		return Pick{}, false
	}
	sweepPending(filepath.Join(dir, "pending"), now)
	sweep(dir, now.Add(-boundTTL))
	_, texts, msgCount, ok := bodyPromptTexts(body)
	if !ok {
		return Pick{}, false
	}
	forkPrefix := 0
	if msgCount > 1 {
		forkPrefix = msgCount
	}
	bound := filepath.Join(dir, agent+".json")
	claimPath := func(src string) (Pick, bool) {
		if forkPrefix == 0 {
			if os.Rename(src, bound) != nil {
				return Pick{}, false
			}
			return readPick(bound)
		}
		// Atomically claim src into a private temp path before publishing bound
		// with ForkPrefix already populated so Bound() never observes ForkPrefix=0.
		tmp := filepath.Join(dir, ".claim-"+agent+"-"+NewPinMarker()+".tmp")
		if os.Rename(src, tmp) != nil {
			return Pick{}, false
		}
		defer os.Remove(tmp)
		rec, ok := readPickRecord(tmp)
		if !ok {
			return Pick{}, false
		}
		rec.Pick.ForkPrefix = forkPrefix
		b, err := json.Marshal(rec)
		if err != nil {
			return Pick{}, false
		}
		if err := paths.AtomicWrite(paths.WriteIn{Path: bound, Temp: ".bound.*.tmp", Data: b, NoChmod: true}); err != nil {
			return Pick{}, false
		}
		return rec.Pick, true
	}

	// Marker-keyed strict picks are matched exclusively by their unique marker ID.
	if markerID, hasMarker := findMarkerInTexts(texts); hasMarker {
		return claimPath(filepath.Join(folder, "pin-"+markerID+".json"))
	}

	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			continue
		}
		if pick, ok := claimPath(filepath.Join(folder, PromptKey(t)+".json")); ok {
			return pick, true
		}
	}
	// A fork subagent may wrap the caller's prompt in boilerplate inside a
	// single text block of the last message. Scan legacy strict prompt-hash picks
	// longest-first so a shorter prefix cannot shadow a longer prompt.
	if forkPrefix > 0 {
		return claimWrapped(folder, texts, claimPath)
	}
	return Pick{}, false
}

func pendingTTLFor(name string) time.Duration {
	if strings.HasPrefix(name, "pin-") {
		return markedPendingTTL
	}
	return pendingTTL
}

func isSweepablePickFile(name string) bool {
	return strings.HasSuffix(name, ".json") ||
		(strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp"))
}

// sweepPending sweeps unanswered picks and orphaned dot-temp artifacts in every
// session's folder, and a folder left empty; a flat pick from before the session
// folders existed goes too.
func sweepPending(pending string, now time.Time) {
	entries, err := os.ReadDir(pending)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(pending, entry.Name())
		if entry.IsDir() {
			sweepWithTTL(path, now, pendingTTLFor)
			os.Remove(path) // only when the sweep left it empty
		} else if isSweepablePickFile(entry.Name()) {
			if fi, err := entry.Info(); err == nil && fi.ModTime().Before(now.Add(-pendingTTLFor(entry.Name()))) {
				os.Remove(path)
			}
		}
	}
}

func sweepWithTTL(dir string, now time.Time, ttl func(string) time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !isSweepablePickFile(entry.Name()) {
			continue
		}
		if fi, err := entry.Info(); err == nil && fi.ModTime().Before(now.Add(-ttl(entry.Name()))) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func sweep(dir string, before time.Time) {
	sweepWithTTL(dir, before, func(string) time.Duration { return 0 })
}
