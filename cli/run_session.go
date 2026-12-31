package cli

// Session transcripts: reading what Claude Code's SessionEnd hook left behind,
// finding the transcript a session id names, carrying a session between
// profiles, and stripping foreign placeholder thinking from a carried
// transcript. Moved verbatim from run.go (GH-1691); behavior unchanged.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// endedRecordMax bounds a session-end record read; a real one is a session id
// or Claude Code's small JSON input, so anything larger is not a record.
const endedRecordMax = 64 << 10

// recordOwner is whose private file a session-end record must be: the account
// the hook wrote it as. The names sit in a shared TMPDIR, where another account
// can write first, and a planted record can name any transcript it likes, so
// the bytes are trusted only from a file this account owns (#410). A variable
// so a test can pose as the other account.
var recordOwner = os.Geteuid

// readEndedSession reads the session id Claude Code's SessionEnd hook recorded
// for the claude that ran as pid, and consumes the record: the hint prints
// once, and a launcher that died leaves reaping to gc-stale, never a re-read.
// The hook writes only for a session a user attended on a profile; a private
// session's claude is a grandchild with another pid, and its transcripts die
// with its view, so nothing of it is ever read here. The file sits in a shared
// TMPDIR anyone can write, so a record that is not a session id reads as no
// session rather than reaching the terminal (#285); a planted link, FIFO or
// device at its name is refused without being followed or waited on, and so is
// a file another account wrote or group and others can write (#410).
func readEndedSession(pid int) string {
	f := filepath.Join(tmpDir(), paths.SessionEndPrefix+strconv.Itoa(pid))
	b, ok := paths.ReadPrivateRegular(f, endedRecordMax, recordOwner())
	if !ok {
		return ""
	}
	os.Remove(f)
	sid := strings.TrimSpace(string(b))
	if !sessionID.MatchString(sid) {
		return ""
	}
	return sid
}

// readEndedTranscript reads the transcript path Claude Code gave the SessionEnd
// hook of the claude that ran as pid — the hook keeps Claude Code's JSON input
// beside the id record — and consumes the file, as readEndedSession does. It
// names where that session's conversation is, or would be had a message been
// sent. "" when there is no input, it is not Claude Code's JSON (#359), it is
// not this account's own private file at the name the hook is expected to write
// (#410), or it names a path outside the stores Claude Code writes this
// account's sessions to (#410): the input is untrusted, so the one file it may
// steer a read to is a transcript inside those stores, whatever its size.
// profileDirs is where the profiles keep their config dirs, whose own projects
// stores count with Claude Code's; configDirs are the session's effective
// CLAUDE_CONFIG_DIR entries, when the caller knows them (a profile's env may
// override the store Claude Code writes to).
func readEndedTranscript(pid int, profileDirs string, configDirs ...string) string {
	f := filepath.Join(tmpDir(), paths.SessionEndPrefix+strconv.Itoa(pid)+".json")
	b, ok := paths.ReadPrivateRegular(f, endedRecordMax, recordOwner())
	if !ok {
		return ""
	}
	os.Remove(f)
	var in struct {
		TranscriptPath string `json:"transcript_path"`
	}
	if json.Unmarshal(b, &in) != nil {
		return ""
	}
	p, ok := transcriptStore(in.TranscriptPath, profileDirs, configDirs...)
	if !ok {
		return ""
	}
	return p
}

// transcriptStore returns the path to read for a transcript path the
// session-end input named, and whether it lies inside a projects store Claude
// Code writes this account's sessions to: its own history, the session's
// effective config dir (a profile's env may override it), or any profile's
// under profileDirs. The input arrives at a name in a shared TMPDIR, so the one
// path it may name is one of these. The path must be spelled inside a store and
// must also lead into one once its links are resolved: carrySession's link
// resolves into another store, but a link to anywhere else must not steer the
// read, however large the file (#410). The resolved path is returned, so the
// later read has no link left to follow. A relative CLAUDE_CONFIG_DIR, or a
// transcript path Claude Code built from one, is resolved against this
// process's working directory, which is the child's: runClaude leaves cmd.Dir
// unset.
func transcriptStore(p, profileDirs string, configDirs ...string) (string, bool) {
	if p == "" {
		return "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	roots := []string{filepath.Join(paths.ClaudeHome(), "projects")}
	for _, dir := range configDirs {
		if dir != "" {
			roots = append(roots, filepath.Join(dir, "projects"))
		}
	}
	if profileDirs != "" {
		more, _ := filepath.Glob(filepath.Join(paths.GlobQuote(profileDirs), "*", "projects"))
		roots = append(roots, more...)
	}
	var spelled, resolved []string
	for _, root := range roots {
		r, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		spelled = append(spelled, r)
		if real, ok := resolveExisting(r); ok {
			resolved = append(resolved, real)
		}
	}
	if !underAny(abs, spelled) {
		return "", false
	}
	real, ok := resolveExisting(abs)
	if !ok || !underAny(real, resolved) {
		return "", false
	}
	return real, true
}

// resolveExisting resolves every link along p's longest existing prefix and
// keeps the rest as spelled: nothing below that prefix exists yet, so no link
// there can lead a later read elsewhere. A name that exists but does not
// resolve — a dangling or looping link — is refused, since what it leads to
// could appear after the check (#410).
func resolveExisting(p string) (string, bool) {
	tail := ""
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(real, tail), true
		}
		if _, lerr := os.Lstat(p); !os.IsNotExist(lerr) {
			return "", false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		tail = filepath.Join(filepath.Base(p), tail)
		p = parent
	}
}

// underAny reports whether p lies strictly inside one of roots; every path is
// absolute and clean.
func underAny(p string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, p)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// resumeHint prints the command that resumes the session Claude Code just
// ended on the profile it ran under (#285): Claude Code's own exit line names
// a bare `claude --resume <id>`, which reopens the default config folder --
// first-run screens, another account — instead of this profile. After a hop
// the final pass prints its own profile, so the line names where the session
// now runs. A session that recorded nothing — a print run, a background run --
// prints nothing, keeping captured output clean; so does one whose transcript,
// the path Claude Code gave its SessionEnd hook, holds no conversation Claude
// Code can resume — a session ended before its first message, or the id of a
// resume that found none — whose command would only fail with Claude Code's
// own "No conversation found" and be offered again by the failed run (#359).
// A record that names no transcript says nothing against the session, so it
// keeps its line. The relay applies the same check before it hands an id to
// --resume (#288).
func (flow *sessionState) resumeHint(name string) {
	sid, transcript, flags := flow.run.ended, flow.run.endedTranscript, flow.run.endedFlags
	flow.run.ended, flow.run.endedTranscript, flow.run.endedFlags = "", "", nil
	if sid == "" || name == "" {
		return
	}
	if transcript != "" && !ops.HasConversation(transcript) {
		return
	}
	cmd := resumeHintCommand(name, sid, transcript, flags)
	fmt.Printf("\n%sccmorph:%s resume: %s%s%s\n",
		flow.env.colors.accent, flow.env.colors.reset, flow.env.colors.bold, cmd, flow.env.colors.reset)
}

func resumeHintCommand(name, sid, transcript string, launchRelay []string) string {
	parts := []string{"ccmorph", "run", paths.ShellQuoteZshWord(name)}
	hasMode := false
	if transcript != "" {
		if m, ok := safeTranscriptModel(transcript); ok {
			parts = append(parts, "--model", paths.ShellQuoteZshWord(m))
		}
		if mode, ok := ops.ResumePermissionMode(transcript); ok {
			hasMode = true
			switch mode {
			case "bypassPermissions":
				parts = append(parts, "--dangerously-skip-permissions")
			case "default":
			default:
				parts = append(parts, "--permission-mode", mode)
			}
		}
	}
	if !hasMode {
		parts = append(parts, permissionHintFlags(launchRelay)...)
	}
	if transcript != "" {
		if eff, ok := ops.ResumeEffort(transcript); ok {
			parts = append(parts, "--effort", paths.ShellQuoteZshWord(eff))
		}
	}
	parts = append(parts, "--resume", sid)
	return strings.Join(parts, " ")
}

func permissionHintFlags(relay []string) []string {
	var out []string
	for i := 0; i < len(relay); i++ {
		switch {
		case relay[i] == "--dangerously-skip-permissions" || relay[i] == "--restricted":
			out = []string{relay[i]}
		case relay[i] == "--permission-mode" && i+1 < len(relay):
			if relay[i+1] == "bypassPermissions" {
				out = []string{"--dangerously-skip-permissions"}
			} else if relay[i+1] == "default" {
				out = nil
			} else {
				out = []string{"--permission-mode", paths.ShellQuoteZshWord(relay[i+1])}
			}
			i++
		case strings.HasPrefix(relay[i], "--permission-mode="):
			val := strings.TrimPrefix(relay[i], "--permission-mode=")
			if val == "bypassPermissions" {
				out = []string{"--dangerously-skip-permissions"}
			} else if val == "" || val == "default" {
				out = nil
			} else {
				out = []string{"--permission-mode", paths.ShellQuoteZshWord(val)}
			}
		}
	}
	return out
}

func safeTranscriptModel(transcript string) (string, bool) {
	m, ok := ops.ResumeModel(transcript)
	if !ok || m == "" || strings.ContainsAny(m, "\n\r") || strings.ContainsAny(m, " \t\f\v") ||
		strings.HasPrefix(m, "-") || strings.HasPrefix(m, "@") || m == "?" {
		return "", false
	}
	return m, true
}

// sessionHistory locates and carries transcripts without a running session.
type sessionHistory struct{ profileDirs string }

func (l *runtimeEnv) history() sessionHistory { return sessionHistory{profileDirs: l.profileDirs} }

// sessionStores keeps the first spelling of each physical projects store in
// search order, so profiles linked to the native store don't repeat its scan.
func (flow sessionHistory) sessionStores() []string {
	stores := []string{filepath.Join(paths.ClaudeHome(), "projects")}
	more, _ := filepath.Glob(filepath.Join(paths.GlobQuote(flow.profileDirs), "*", "projects"))
	stores = append(stores, more...)
	seen := make(map[string]bool, len(stores))
	unique := stores[:0]
	for _, store := range stores {
		key := filepath.Clean(store)
		if real, err := filepath.EvalSymlinks(store); err == nil {
			if abs, err := filepath.Abs(real); err == nil {
				key = abs
			}
		}
		if !seen[key] {
			seen[key] = true
			unique = append(unique, store)
		}
	}
	return unique
}

// sessionFile finds a session's transcript in native Claude Code history or in
// a profile's history.
func (flow sessionHistory) sessionFile(id string) (string, bool) {
	if !sessionID.MatchString(id) {
		return "", false
	}
	for _, store := range flow.sessionStores() {
		hits, _ := filepath.Glob(filepath.Join(paths.GlobQuote(store), "*", id+".jsonl"))
		for _, h := range hits {
			if paths.IsFile(h) {
				if real, err := filepath.EvalSymlinks(h); err == nil {
					abs, _ := filepath.Abs(real)
					return abs, true
				}
			}
		}
	}
	return "", false
}

func (flow sessionHistory) resumeModel(id string) (string, bool) {
	if strings.ContainsAny(id, "\n\r") {
		return "", false
	}
	transcript, ok := flow.sessionFile(id)
	if !ok {
		return "", false
	}
	return safeTranscriptModel(transcript)
}

func (flow sessionHistory) resumePermissionMode(id string) (string, bool) {
	if strings.ContainsAny(id, "\n\r") {
		return "", false
	}
	transcript, ok := flow.sessionFile(id)
	if !ok {
		return "", false
	}
	return ops.ResumePermissionMode(transcript)
}

func (flow sessionHistory) resumeEffort(id string) (string, bool) {
	if strings.ContainsAny(id, "\n\r") {
		return "", false
	}
	transcript, ok := flow.sessionFile(id)
	if !ok {
		return "", false
	}
	return ops.ResumeEffort(transcript)
}

// sanitizeForeignThinkingFor reports whether resuming a transcript onto a
// profile should strip synthetic "agy-thought" thinking signatures: true for
// every target except provider=agy itself (including other type=provider
// profiles).
func sanitizeForeignThinkingFor(confPath string, isProvider bool) bool {
	return !isProvider || !bridge.BridgeDriverForConf(confPath).OwnsPlaceholderThinking
}

var errSessionTranscriptMissing = errors.New("no transcript found")

// carrySessionFor writes a sanitized copy when a target cannot accept foreign
// placeholder thinking signatures; clean transcripts keep a direct symlink.
func (flow sessionHistory) carrySessionFor(id, dst string, sanitizeForeignThinking bool) error {
	if !sessionID.MatchString(id) {
		return fmt.Errorf("invalid session ID %q", id)
	}
	hits, _ := filepath.Glob(filepath.Join(paths.GlobQuote(dst), "*", id+".jsonl"))
	for _, h := range hits {
		if paths.IsFile(h) {
			if sanitizeForeignThinking {
				// Replace the destination link, not the source it points to.
				_, err := writeSanitizedTranscript(h, h)
				return err
			}
			return nil
		}
	}
	f, ok := flow.sessionFile(id)
	if !ok {
		return errSessionTranscriptMissing
	}
	dir := filepath.Join(dst, filepath.Base(filepath.Dir(f)))
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	if err := carryTranscript(f, filepath.Join(dir, id+".jsonl"), sanitizeForeignThinking); err != nil {
		return err
	}
	return carrySessionSidecar(strings.TrimSuffix(f, ".jsonl"), filepath.Join(dir, id))
}

// sameLinkLocation reports whether src and dst refer to the same directory
// entry after resolving symlinked ancestors (such as ~/.claude ->
// /Volumes/.../.claude). Symlinking dst to src in that case creates an ELOOP
// self-link.
func sameLinkLocation(src, dst string) bool {
	if filepath.Base(src) != filepath.Base(dst) {
		return false
	}
	srcDir, err := filepath.EvalSymlinks(filepath.Dir(src))
	if err != nil {
		return false
	}
	dstDir, err := filepath.EvalSymlinks(filepath.Dir(dst))
	if err != nil {
		return false
	}
	return srcDir == dstDir
}

func carryTranscript(src, dst string, sanitize bool) error {
	if sanitize {
		if wrote, err := writeSanitizedTranscript(src, dst); wrote || err != nil {
			return err
		}
	}
	if sameLinkLocation(src, dst) {
		return nil
	}
	if paths.IsSymlink(dst) {
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	return os.Symlink(src, dst)
}

func carrySessionSidecar(src, dst string) error {
	if err := os.MkdirAll(src, 0o777); err != nil {
		return err
	}
	if sameLinkLocation(src, dst) {
		return nil
	}
	if _, err := os.Lstat(dst); err != nil {
		if os.IsNotExist(err) {
			return os.Symlink(src, dst)
		}
		return err
	}
	return nil
}

const agyPlaceholderSignature = wire.AgyThoughtSignature

var agyPlaceholderNeedle = []byte(`"` + agyPlaceholderSignature + `"`)

// fileContainsBytes reads 64 KiB at a time, retaining only enough bytes from
// the preceding reads to detect a match that crosses a chunk boundary.
func fileContainsBytes(path string, needle []byte) (bool, error) {
	f, _, err := paths.OpenRegular(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if len(needle) == 0 {
		return true, nil
	}

	const chunk = 64 << 10
	buf := make([]byte, chunk+len(needle)-1)
	overlap := 0
	for {
		n, err := f.Read(buf[overlap : overlap+chunk])
		end := overlap + n
		if bytes.Contains(buf[:end], needle) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		overlap = min(end, len(needle)-1)
		copy(buf[:overlap], buf[end-overlap:end])
	}
}

// writeSanitizedTranscript reads the whole source only when it may need a
// rewrite. Read and write failures are returned to the caller.
func writeSanitizedTranscript(src, dst string) (bool, error) {
	if has, err := fileContainsBytes(src, agyPlaceholderNeedle); err != nil || !has {
		return false, err
	}
	raw, err := paths.ReadRegularFile(src)
	if err != nil {
		return false, err
	}
	clean, changed := sanitizeForeignThinkingJSONL(raw)
	if !changed {
		return false, nil
	}
	if err := paths.AtomicWrite(paths.WriteIn{
		Path:  dst,
		Temp:  ".session-clean-*.tmp",
		Data:  clean,
		Mode:  0o600,
		Mkdir: 0o700,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// sanitizeForeignThinkingJSONL strips assistant thinking blocks carrying the
// foreign placeholder signature "agy-thought" from a Claude Code JSONL
// transcript, preserving all other lines byte-for-byte.
func sanitizeForeignThinkingJSONL(raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, agyPlaceholderNeedle) {
		return nil, false
	}
	var out bytes.Buffer
	out.Grow(len(raw))
	changed := false
	rem := raw
	for len(rem) > 0 {
		var line []byte
		hasNL := false
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
			hasNL = true
		} else {
			line = rem
			rem = nil
		}
		if bytes.Contains(line, agyPlaceholderNeedle) {
			if rewritten, ok := stripForeignThinkingLine(line); ok {
				line = rewritten
				changed = true
			}
		}
		out.Write(line)
		if hasNL {
			out.WriteByte('\n')
		}
	}
	if !changed {
		return nil, false
	}
	return out.Bytes(), true
}

func stripForeignThinkingLine(line []byte) ([]byte, bool) {
	v, err := ordjson.Parse(line)
	root, ok := v.(*ordjson.Obj)
	if err != nil || !ok {
		return nil, false
	}
	msgVal, ok := root.Get("message")
	if !ok {
		return nil, false
	}
	msg, ok := msgVal.(*ordjson.Obj)
	if !ok {
		return nil, false
	}
	if roleVal, ok := msg.Get("role"); ok {
		if role, _ := roleVal.(string); role != "" && role != "assistant" {
			return nil, false
		}
	}
	contentVal, ok := msg.Get("content")
	if !ok {
		return nil, false
	}
	content, ok := contentVal.([]any)
	if !ok {
		return nil, false
	}
	kept, changed := stripForeignThinkingBlocks(content)
	if !changed {
		return nil, false
	}
	msg.Set("content", kept)
	return ordjson.Marshal(root, false), true
}

func stripForeignThinkingBlocks(content []any) ([]any, bool) {
	var kept []any
	for i, item := range content {
		blk, ok := item.(*ordjson.Obj)
		if ok {
			typVal, _ := blk.Get("type")
			sigVal, _ := blk.Get("signature")
			if typVal == "thinking" && sigVal == agyPlaceholderSignature {
				if kept == nil {
					kept = make([]any, 0, len(content)-1)
					kept = append(kept, content[:i]...)
				}
				continue
			}
		}
		if kept != nil {
			kept = append(kept, item)
		}
	}
	if kept == nil {
		return nil, false
	}
	if len(kept) == 0 {
		ph := ordjson.New()
		ph.Set("type", "text")
		ph.Set("text", ".")
		kept = []any{ph}
	}
	return kept, true
}

// modelState reads the last recorded model and effort from a session's
// transcript.
func (flow sessionHistory) modelState(id string) (string, string, bool) {
	if id == "" || strings.ContainsAny(id, "\r\n") {
		return "", "", false
	}
	transcript, ok := flow.sessionFile(id)
	if !ok {
		return "", "", false
	}
	return ops.SessionState(transcript)
}
