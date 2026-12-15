package agentproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/akleizor/ccmorph/util/paths"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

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
	agentID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	sessionID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	switchWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

const (
	pendingTTL = 600 * time.Second  // a pick waits this long for its agent's first request
	boundTTL   = 7 * 24 * time.Hour // a binding is swept this long after its agent was bound
)

// Pick is where one subagent's requests go: a switch word (a profile name for
// this proxy), the model to serve ("" to keep the request's own), whether the
// pick is an explicit caller pin that must never silently fall back to another
// profile or model, and (once bound on a multi-message fork request) the number
// of inherited parent messages at the front of the fork's history.
type Pick struct {
	Word       string `json:"word"`
	Model      string `json:"model,omitempty"`
	Strict     bool   `json:"strict,omitempty"`
	ForkPrefix int    `json:"fork_prefix,omitempty"`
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

// LeavePickExclusive is LeavePick that refuses to overwrite an active pending
// pick for the same prompt in the same session, returning os.ErrExist so the
// caller can disambiguate parallel calls with identical task bodies.
func LeavePickExclusive(dir, session, prompt string, p Pick) error {
	folder, ok := pendingDir(dir, session)
	if !ok {
		return errors.New("no session id for the pick")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	sweep(folder, time.Now().Add(-pendingTTL))
	b := marshalPick(prompt, p)
	f, err := os.CreateTemp(folder, ".pick.*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Link(tmp, filepath.Join(folder, PromptKey(prompt)+".json"))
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
			return true
		}
	}
	return false
}

// Claim binds agent to the pick its prompt names in ITS session's folder, read
// from the first message of a fresh subagent or the last message of a forked
// subagent (whose earlier messages carry the parent's history). A rename takes
// the pick, so one pick binds one agent. Same-session fan-out with one prompt:
// the first agent takes the pick and the others find none, running on the
// session's own route -- under-routing, never a foreign pick. Stale picks and
// bindings are swept here.
func Claim(dir, session, agent string, body []byte, now time.Time) (Pick, bool) {
	folder, ok := pendingDir(dir, session)
	if !ok || !agentID.MatchString(agent) {
		return Pick{}, false
	}
	sweepPending(filepath.Join(dir, "pending"), now.Add(-pendingTTL))
	sweep(dir, now.Add(-boundTTL))
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil || len(payload.Messages) == 0 {
		return Pick{}, false
	}
	var texts, lastTexts []string
	if len(payload.Messages) == 1 {
		texts = messageTexts(payload.Messages[0].Content)
	} else {
		lastTexts = messageTexts(payload.Messages[len(payload.Messages)-1].Content)
		texts = lastTexts
	}
	bound := filepath.Join(dir, agent+".json")
	finishBind := func(rec pickRecord) (Pick, bool) {
		if len(payload.Messages) > 1 {
			rec.Pick.ForkPrefix = len(payload.Messages)
			if b, err := json.Marshal(rec); err == nil {
				_ = paths.AtomicWrite(paths.WriteIn{Path: bound, Temp: ".bound.*.tmp", Data: b, NoChmod: true})
			}
		}
		return rec.Pick, true
	}
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			continue
		}
		if os.Rename(filepath.Join(folder, PromptKey(t)+".json"), bound) == nil {
			if rec, ok := readPickRecord(bound); ok {
				return finishBind(rec)
			}
			return Pick{}, false
		}
	}
	// A fork subagent may wrap the caller's prompt in boilerplate inside a
	// single text block of the last message. Only scan strict pending picks here.
	if len(lastTexts) > 0 {
		entries, err := os.ReadDir(folder)
		if err == nil && len(entries) > 0 {
			var cands []wrappedCandidate
			for _, t := range lastTexts {
				if c := newWrappedCandidate(t); c.text != "" {
					cands = append(cands, c)
				}
			}
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() || !strings.HasSuffix(name, ".json") {
					continue
				}
				path := filepath.Join(folder, name)
				rec, ok := readPickRecord(path)
				if !ok || !rec.Strict || rec.Len <= 0 {
					continue
				}
				stem := strings.TrimSuffix(name, ".json")
				for _, c := range cands {
					if c.matches(rec.Len, stem) {
						if os.Rename(path, bound) == nil {
							return finishBind(rec)
						}
						break
					}
				}
			}
		}
	}
	return Pick{}, false
}

// sweepPending sweeps unanswered picks in every session's folder, and a folder
// left empty; a flat pick from before the session folders existed goes too.
func sweepPending(pending string, before time.Time) {
	entries, err := os.ReadDir(pending)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(pending, entry.Name())
		if entry.IsDir() {
			sweep(path, before)
			os.Remove(path) // only when the sweep left it empty
		} else if strings.HasSuffix(entry.Name(), ".json") {
			if fi, err := entry.Info(); err == nil && fi.ModTime().Before(before) {
				os.Remove(path)
			}
		}
	}
}

func sweep(dir string, before time.Time) {
	names, _ := filepath.Glob(filepath.Join(paths.GlobQuote(dir), "*.json"))
	for _, n := range names {
		if fi, err := os.Stat(n); err == nil && fi.ModTime().Before(before) {
			os.Remove(n)
		}
	}
}
