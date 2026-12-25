package util

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// Test seams: the two calls whose failures the migration tests must provoke.
var (
	rename  = os.Rename
	symlink = os.Symlink
)

// MigrateProfileHome moves a legacy ~/.claude-profiles into the state root under a
// lock. moved reports a move, which the caller announces; the error is the
// message to show.
func MigrateProfileHome(legacy, target string) (moved bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("ccmorph: profile directory migration incomplete: %v", err)
		}
	}()
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return false, err
	}
	if paths.IsSymlink(parent) {
		return false, errors.New("refusing symlinked state root")
	}
	lock := filepath.Join(parent, ".profile-home-migration.lock")
	fd, err := syscall.Open(lock, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: lock, Err: err}
	}
	defer syscall.Close(fd)
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK {
			return false, err
		}
		if !time.Now().Before(deadline) {
			return false, errors.New("another profile migration is still running; retry shortly")
		}
		time.Sleep(50 * time.Millisecond)
	}
	switch {
	case paths.IsSymlink(legacy):
		if paths.Resolve(legacy) != paths.Resolve(target) || !paths.IsDir(target) || paths.IsSymlink(target) {
			return false, errors.New("legacy profile link points elsewhere; nothing moved")
		}
	case paths.Exists(legacy):
		if !paths.IsDir(legacy) || paths.Exists(target) || paths.IsSymlink(target) {
			return false, errors.New("both profile locations exist or are not directories; nothing moved")
		}
		// Rename on the same filesystem: never copy credentials or merge homes.
		if err := rename(legacy, target); err != nil {
			return false, err
		}
		if err := symlink(target, legacy); err != nil {
			if !paths.Exists(legacy) && !paths.IsSymlink(legacy) {
				rename(target, legacy)
			}
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// NormalizePluginIndex repairs plugin index paths made stale by the shared-plugins
// topology; false when a rewrite failed. homeDir is the caller's own home when it
// names one: a value that does not — empty, as install.sh's uninstall spells
// "$HOME" with HOME unset, or relative — resolves through paths.Home, because
// joined it would name the cwd and rewrite the index found there (#1065).
func NormalizePluginIndex(homeDir, profileDir string) bool {
	home, profileRoot := filepath.Clean(homeDir), filepath.Clean(profileDir)
	if !filepath.IsAbs(home) {
		home = filepath.Clean(paths.Home())
	}
	plugins := filepath.Join(home, ".claude", "plugins")
	legacyRoot := filepath.Join(home, ".claude-profiles")
	canonical := func(v any, kind string) (string, bool) {
		s, ok := v.(string)
		if !ok || !filepath.IsAbs(s) {
			return "", false
		}
		p := filepath.Clean(s)
		for _, root := range []string{legacyRoot, profileRoot} {
			rest, ok := strings.CutPrefix(p, strings.TrimRight(root, "/")+"/")
			if !ok {
				continue
			}
			parts := strings.Split(rest, "/")
			if len(parts) < 3 || parts[1] != "plugins" || parts[2] != kind {
				return "", false
			}
			target := filepath.Join(append([]string{plugins}, parts[2:]...)...)
			return target, paths.Exists(target)
		}
		return "", false
	}
	write := func(path string, data any) error {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: "." + filepath.Base(path) + ".*",
			Data: []byte(string(ordjson.Marshal(data, true)) + "\n"), Mode: fi.Mode().Perm(), Sync: true})
	}
	known := filepath.Join(plugins, "known_marketplaces.json")
	if v, err := loadJSON(known); err == nil {
		if o := asObj(v); o != nil {
			changed := false
			for _, k := range o.Keys() {
				rv, _ := o.Get(k)
				rec := asObj(rv)
				if rec == nil {
					continue
				}
				loc, _ := rec.Get("installLocation")
				if t, ok := canonical(loc, "marketplaces"); ok && loc != t {
					rec.Set("installLocation", t)
					changed = true
				}
			}
			if changed {
				if err := write(known, o); err != nil {
					return false
				}
			}
		}
	}
	installed := filepath.Join(plugins, "installed_plugins.json")
	if v, err := loadJSON(installed); err == nil {
		if root := asObj(v); root != nil {
			if recs := asObj(getKey(root, "plugins")); recs != nil {
				changed := false
				for _, k := range recs.Keys() {
					vv, _ := recs.Get(k)
					versions, _ := vv.([]any)
					for _, rv := range versions {
						rec := asObj(rv)
						if rec == nil {
							continue
						}
						loc, _ := rec.Get("installPath")
						if t, ok := canonical(loc, "cache"); ok && loc != t {
							rec.Set("installPath", t)
							changed = true
						}
					}
				}
				if changed {
					if err := write(installed, root); err != nil {
						return false
					}
				}
			}
		}
	}
	return true
}

// normalizePluginIndexVerb is `util normalize-plugin-index <home> <profiles dir>`,
// a verb install.sh runs.
func normalizePluginIndexVerb(args []string, _ io.Reader, _, _ io.Writer) int {
	if len(args) != 2 {
		return 2
	}
	if !NormalizePluginIndex(args[0], args[1]) {
		return 1
	}
	return 0
}

// SettingsValid reports whether every existing file named is a JSON object.
func SettingsValid(paths ...string) bool {
	for _, p := range paths {
		v, err := loadJSON(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if asObj(v) == nil {
			return false
		}
	}
	return true
}

// modelsCountDoc is the length of data in a decoded model listing; false when
// the reply is not a listing — a 200 error envelope, data absent or not a list
// — which is no endpoint's empty one (#767).
func modelsCountDoc(payload any) (int, bool) {
	rows, verdict := ctxwindow.ListingShape(payload)
	return len(rows), verdict != ctxwindow.ListingNotAListing
}

var pythonName = regexp.MustCompile(`(?i)^python(?:\d+(?:\.\d+)*)?$`)

func execIndex(args []string) int {
	if len(args) == 0 {
		return -1
	}
	if pythonName.MatchString(filepath.Base(args[0])) {
		if len(args) > 1 {
			return 1
		}
		return -1
	}
	return 0
}

// runningAdapter is "<pid>\t<holder>:<name>,..." for the profile's running adapter,
// "" when there is none, and __UNKNOWN__ when the process table cannot be read.
// The holders are the spawned children worth checking (`ccmorph-core translator`;
// a CCMORPH_SHIM_HOOKS build, any other child) and, when no hooks child exists,
// the adapter process itself as "shim": the stock shim is served in-process, so
// its listener is the adapter's own.
func runningAdapter(profile string) string {
	// Bounded at a second (GH-467): the sysctl read is the kernel's own cost,
	// but the ps it falls back to makes three passes — an answer past the bound
	// is SKIP, never a hang and never a half report. The goroutine cannot be
	// joined, so the same deadline bounds the work itself (GH-515): the ps it is
	// in is killed with the context, not left running behind the answer.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan map[int]psRow, 1)
	go func() { done <- processTableWithin(ctx) }()
	select {
	case t := <-done:
		if t == nil {
			return "__UNKNOWN__"
		}
		return adapterSession(t, profile)
	case <-ctx.Done():
		return "__UNKNOWN__"
	}
}

// adapterSession is runningAdapter's answer from a table already read: the
// adapter's pid and the children worth a listener check, in the pid order the
// table itself prints.
func adapterSession(t map[int]psRow, profile string) string {
	pid := findAdapter(t, profile)
	if pid == 0 {
		return ""
	}
	return adapterChildren(t, pid, argvOf)
}

func adapterChildren(t map[int]psRow, pid int, readArgv func(int) ([]string, bool)) string {
	var children []string
	shimChild := false
	for _, cpid := range sortedPids(t) {
		if t[cpid].ppid != pid {
			continue
		}
		argv, ok := readArgv(cpid)
		if !ok {
			continue
		}
		if ci := execIndex(argv); ci >= 0 {
			base := filepath.Base(argv[ci])
			if isLauncherComm(base) {
				if ci+1 < len(argv) && argv[ci+1] == "translator" {
					children = append(children, fmt.Sprintf("%d:translator", cpid))
				}
				continue
			}
			children = append(children, fmt.Sprintf("%d:%s", cpid, base))
			shimChild = true
		}
	}
	// The stock shim is served inside the adapter process, not spawned (only
	// a CCMORPH_SHIM_HOOKS build runs as a child): with no such
	// child, the adapter's own pid is the listener doctor must be told to
	// check — the port a live session's base_url points at.
	if !shimChild {
		children = append(children, fmt.Sprintf("%d:shim", pid))
	}
	return fmt.Sprintf("%d\t%s", pid, strings.Join(children, ","))
}

// listenerOf is the first TCP listen address of a pid, __UNKNOWN__ when lsof cannot say.
func listenerOf(pid string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", pid, "-iTCP", "-sTCP:LISTEN").Output()
	if err != nil {
		return "__UNKNOWN__"
	}
	rows := strings.Split(string(raw), "\n")
	for _, row := range rows[min(1, len(rows)):] {
		if f := strings.Fields(row); len(f) > 0 {
			return f[max(len(f)-2, 0)]
		}
	}
	return ""
}

// listing returns the data list of a /v1/models payload, ok=false when the
// reply is not a listing — a 200 error envelope, data absent or not a list —
// which says nothing rather than serving an empty listing (#767).
func listing(payload any) ([]any, bool) {
	rows, verdict := ctxwindow.ListingShape(payload)
	if verdict == ctxwindow.ListingNotAListing {
		return nil, false
	}
	return rows, true
}

// DeniedForChat is whether a listing row's own capabilities deny it for chat —
// the chat_completion: false a catalogue writes on an embed-only model (#562).
// The models verb, the not-served refusal and the picker read this one rule;
// the adapter's listing walk spells it for its own JSON decoder and
// TestTheListingWalkAndDeniedForChatDenyTheSameRowsIssue617 pins the two
// spellings to the same verdict on every capabilities shape.
func DeniedForChat(row *ordjson.Obj) bool {
	if caps := asObj(getKey(row, "capabilities")); caps != nil {
		if v, ok := caps.Get("chat_completion"); ok && v == false {
			return true
		}
	}
	return false
}

// chatModel reports the id of a listing row that the endpoint does not deny for chat.
func chatModel(m any) (string, bool) {
	row := asObj(m)
	if row == nil {
		return "", false
	}
	if DeniedForChat(row) {
		return "", false
	}
	id, ok := getKey(row, "id").(string)
	return id, ok && id != ""
}

// ModelsFilteredJSON is the listing with only the chat-capable, non-excluded rows
// left, as JSON; false when the conf or listing cannot be read.
func ModelsFilteredJSON(conf, body string) (string, bool) {
	fields, err := readConf(conf)
	if err != nil {
		return "", false
	}
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return "", false
	}
	entries, ok := listing(payload)
	if !ok {
		return "", false
	}
	allowed := map[string]bool{}
	for _, m := range entries {
		if id, ok := chatModel(m); ok && !ctxwindow.IsExcluded(fields, id) {
			allowed[id] = true
		}
	}
	kept := []any{}
	for _, row := range entries {
		o := asObj(row)
		if o == nil {
			continue
		}
		switch id := getKey(o, "id").(type) {
		case []any, *ordjson.Obj:
			return "", false // unhashable: Python's `in` raises
		case string:
			if allowed[id] {
				kept = append(kept, row)
			}
		}
	}
	asObj(payload).Set("data", kept)
	return jsonOut(payload), true
}

// pyStr is str() of a decoded scalar.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return string(t)
	}
	return jsonOut(v)
}

// WindowLabel reads a model-window resolver record (JSON): the window, whether it
// is unprobed, and how it was learned.
func WindowLabel(record string) (window string, unprobed bool, label string, ok bool) {
	v, err := ordjson.Parse([]byte(record))
	d := asObj(v)
	if err != nil || d == nil {
		return "", false, "", false
	}
	if w := getKey(d, "window"); ordjson.Truthy(w) {
		window = pyStr(w)
	}
	label = "probed"
	switch src, _ := getKey(d, "source").(string); src {
	case "conf-discovered-catalogue", "catalogue-bundled":
		label = "catalogue-estimate"
	case "conf-manual":
		label = "manual"
	}
	return window, ordjson.Truthy(getKey(d, "unprobed")), label, true
}

// EffortRow is one model's effort override.
type EffortRow struct{ Model, Effort string }

// EffortRows are the per-model effort overrides of a projected model-settings
// document (JSON), by model name.
func EffortRows(doc string) []EffortRow {
	v, err := ordjson.Parse([]byte(doc))
	d := asObj(v)
	if err != nil || d == nil {
		return nil
	}
	rows := asObj(getKey(d, "modelSettings"))
	if rows == nil {
		return nil
	}
	keys := rows.Keys()
	sort.Strings(keys)
	var out []EffortRow
	for _, k := range keys {
		rv, _ := rows.Get(k)
		out = append(out, EffortRow{k, pyStr(getKey(asObj(rv), "effortLevel"))})
	}
	return out
}

// SavedProviderModels are the picker values saved in a provider's .claude.json.
func SavedProviderModels(claudeJSON string) (values []string) {
	var rows []any
	if v, err := loadJSON(claudeJSON); err == nil {
		rows, _ = getKey(asObj(v), "additionalModelOptionsCache").([]any)
	}
	for _, r := range rows {
		if value, ok := getKey(asObj(r), "value").(string); ok && value != "" && !hasSpace(value) {
			values = append(values, value)
		}
	}
	return values
}

// UnwireStatusline drops the statusLine of the settings file at path when its
// command is one ccmorph itself once wired (one of owned).
func UnwireStatusline(path string, owned ...string) error {
	v, err := loadJSON(path)
	if err != nil {
		return nil
	}
	doc := asObj(v)
	if doc == nil {
		return nil
	}
	cmd, _ := getKey(asObj(getKey(doc, "statusLine")), "command").(string)
	if cmd == "" || !slices.Contains(owned, cmd) {
		return nil
	}
	doc.Delete("statusLine")
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".sl.*", Data: []byte(string(ordjson.Marshal(doc, true)) + "\n"), Mode: 0o600})
}

var commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)

// ReadPrivateRegular reads path only when it names a regular file this
// account wrote, and never waits on what it finds: a FIFO in a directory
// another account can write, or a device that never ends, is refused rather
// than read, and so is a symlink at the final name (nothing ccmorph writes
// there is one), so a planted one cannot send the read somewhere else; a file
// owned by another account, or group and others can write, is not this
// account's record at all (#410). A positive limit also bounds the read, for a
// file whose whole body is one small message at a name anyone can plant.
func ReadPrivateRegular(path string, limit int64, owner int) ([]byte, bool) {
	return readRegular(path, limit, owner, true)
}

// readOwnedRegular reads path only when it names a regular file this account
// owns. The transcript reader follows ccmorph's own carried-session link to
// the file first, and requires the bytes to be this account's; it does not
// apply a shared-TMPDIR record's group/other policy, because a transcript's
// bits are the writer's umask and Claude Code may leave them group-writable —
// such a transcript is still a valid conversation for a hop or a model
// recovery (#410). The read is whole: a conversation's length is the user's.
func readOwnedRegular(path string, limit int64, owner int) ([]byte, bool) {
	return readRegular(path, limit, owner, false)
}

func openOwnedRegular(path string, owner int, private bool) (*os.File, int64, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != owner || (private && fi.Mode().Perm()&0o022 != 0) {
		f.Close()
		return nil, 0, false
	}
	return f, fi.Size(), true
}

func readRegular(path string, limit int64, owner int, private bool) ([]byte, bool) {
	f, size, ok := openOwnedRegular(path, owner, private)
	if !ok {
		return nil, false
	}
	defer f.Close()
	if limit > 0 && size > limit {
		return nil, false
	}
	var r io.Reader = f
	if limit > 0 {
		r = io.LimitReader(f, limit)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, false
	}
	return b, true
}

// transcript reads a session transcript: one JSON record per line, unreadable
// lines skipped. carrySession carries a session into another profile with a
// symlink, and Claude Code writes that session's transcript through it, so a
// valid SessionEnd input names the link (#410): resolve it to the real file
// first, then read only a regular file this account owns, refusing another
// account's link target or a FIFO without waiting. There is no size cap — a
// conversation's length is the user's.
func transcript(path string) (recs []*ordjson.Obj, ok bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	b, ok := readOwnedRegular(real, 0, os.Geteuid())
	if !ok || !utf8.Valid(b) {
		return nil, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		v, err := ordjson.Parse([]byte(line))
		if err != nil {
			continue
		}
		o := asObj(v)
		if o == nil {
			return nil, false // record.get on a non-object crashes the python program
		}
		recs = append(recs, o)
	}
	return recs, true
}

func notSidechain(r *ordjson.Obj) bool { return getKey(r, "isSidechain") != true }

// SyntheticModel is Claude Code's placeholder model ID for assistant events
// synthesized on an error or refusal before real model inference ran.
const SyntheticModel = "<synthetic>"

// transcriptModelOf is the one record-selection rule of a transcript's model:
// an assistant record and role, never a sidechain, and a model name that is
// real -- never "" and never Claude Code's "<synthetic>", which a turn ending
// in an error or refusal writes and which matches no route option. ResumeModel,
// SessionState and TranscriptModel all answer through it.
func transcriptModelOf(r *ordjson.Obj) (string, bool) {
	msg := asObj(getKey(r, "message"))
	if getKey(r, "type") != "assistant" || !notSidechain(r) || msg == nil || getKey(msg, "role") != "assistant" {
		return "", false
	}
	m, ok := getKey(msg, "model").(string)
	if !ok || m == "" || m == SyntheticModel {
		return "", false
	}
	return m, true
}

const transcriptTailBytes = 256 << 10

func openTranscript(path string) (f *os.File, real string, size int64, ok bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", 0, false
	}
	f, size, ok = openOwnedRegular(real, os.Geteuid(), false)
	if !ok {
		return nil, "", 0, false
	}
	return f, real, size, true
}

// OpenTranscript resolves symlinks and opens a same-owner regular transcript
// without blocking on FIFOs (#410).
func OpenTranscript(path string) (*os.File, bool) {
	f, _, _, ok := openTranscript(path)
	return f, ok
}

// readTranscriptTail resolves symlinks and reads the last 256 KiB of a
// same-owner regular transcript without blocking on FIFOs (#410). full is true
// when the read covered the whole file from offset 0.
func readTranscriptTail(path string) (b []byte, real string, full, ok bool) {
	f, real, size, ok := openTranscript(path)
	if !ok {
		return nil, "", false, false
	}
	defer f.Close()
	off := int64(0)
	if size > transcriptTailBytes {
		off = size - transcriptTailBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, "", false, false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, "", false, false
	}
	if off > 0 { // the seek may land mid-line: drop the fragment
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, real, off == 0, true
}

// ReadTranscriptTail returns the last 256 KiB of a same-owner regular
// transcript without blocking on FIFOs (#410), dropping any truncated leading
// line when the file is larger than the tail window.
func ReadTranscriptTail(path string) ([]byte, bool) {
	b, _, _, ok := readTranscriptTail(path)
	return b, ok
}

func scanTranscriptTail(b []byte, match func(*ordjson.Obj) (string, bool)) (string, bool) {
	for _, line := range slices.Backward(bytes.Split(b, []byte{'\n'})) {
		v, err := ordjson.Parse(line)
		r := asObj(v)
		if err != nil || r == nil {
			continue
		}
		if got, ok := match(r); ok {
			return got, true
		}
	}
	return "", false
}

// TranscriptModel is the model the session's last real assistant turn ran, read
// from the last 256 KiB of its transcript. It answers through the record rule
// ResumeModel and SessionState share (transcriptModelOf), so a synthetic,
// non-assistant, wrong-role or sidechain record never names it. The tail bound
// keeps a PreToolUse hook off a conversation's whole length; "" when the tail
// cannot be read or holds no such turn, and the caller then falls back to the
// profile's aliases.
func TranscriptModel(path string) string {
	b, _, _, ok := readTranscriptTail(path)
	if !ok {
		return ""
	}
	m, _ := scanTranscriptTail(b, transcriptModelOf)
	return m
}

// ResumeModel is the model a transcript's session last used: its last /model
// command, else its last assistant turn. ok is false for an unreadable transcript.
func ResumeModel(path string) (model string, ok bool) {
	recs, ok := transcript(path)
	if !ok {
		return "", false
	}
	var commandModel, assistantModel string
	sawCommand := false
	for _, r := range recs {
		if m, ok := transcriptModelOf(r); ok {
			assistantModel = m
		}
		msg := asObj(getKey(r, "message"))
		if getKey(r, "type") != "user" || !notSidechain(r) || msg == nil || getKey(msg, "role") != "user" {
			continue
		}
		content, ok := getKey(msg, "content").(string)
		if !ok || !strings.Contains(content, "<command-name>/model</command-name>") {
			continue
		}
		sawCommand = true
		value := ""
		if m := commandArgs.FindStringSubmatch(content); m != nil {
			value = m[1]
		}
		if value != "" && !strings.ContainsAny(value, "\r\n") {
			commandModel = value
		} else {
			commandModel = ""
		}
	}
	if sawCommand {
		return commandModel, true
	}
	return assistantModel, true
}

// transcriptPermissionModeOf extracts a valid Claude Code permissionMode from a
// main-session transcript record: either a standalone "permission-mode" record
// (written on launch and on interactive Shift+Tab mode switches) or a
// non-sidechain "user" record (written on every turn, including -p sessions).
// Only known Claude Code permission mode spellings are accepted.
func transcriptPermissionModeOf(r *ordjson.Obj) (string, bool) {
	typ, _ := getKey(r, "type").(string)
	if (typ != "permission-mode" && typ != "user") || !notSidechain(r) {
		return "", false
	}
	m, ok := getKey(r, "permissionMode").(string)
	if !ok {
		return "", false
	}
	switch m {
	case "default", "manual", "acceptEdits", "auto", "dontAsk", "plan", "bypassPermissions":
		return m, true
	default:
		return "", false
	}
}

// ResumePermissionMode is the permission mode a transcript's session last ran
// in, read from the last 256 KiB first (matching TranscriptModel's bound) and
// falling back to the whole transcript only when the tail holds no mode record.
// Same-owner regular-file rules match transcript() (#410).
func ResumePermissionMode(path string) (mode string, ok bool) {
	b, real, full, ok := readTranscriptTail(path)
	if !ok {
		return "", false
	}
	if m, found := scanTranscriptTail(b, transcriptPermissionModeOf); found {
		return m, true
	}
	if full {
		return "", false
	}
	b, ok = readOwnedRegular(real, 0, os.Geteuid())
	if !ok {
		return "", false
	}
	return scanTranscriptTail(b, transcriptPermissionModeOf)
}

// SessionState is the model and effort of the last assistant turn that recorded both.
func SessionState(path string) (model, effort string, ok bool) {
	recs, ok := transcript(path)
	if !ok {
		return "", "", false
	}
	for _, r := range recs {
		m, ok := transcriptModelOf(r)
		if !ok {
			continue
		}
		e := getKey(r, "effort")
		if e == nil || e == "" {
			continue
		}
		model, effort = m, pyStr(e)
	}
	if model == "" || effort == "" || strings.ContainsAny(model+effort, "\t\r\n") {
		return "", "", false
	}
	return model, effort, true
}

// HasConversation reports whether a transcript holds a conversation Claude Code
// can resume. Claude Code refuses an id whose transcript carries no record with
// the identity it resumes by -- which is every session that has yet to see its
// first message, the file still empty or not written (#288).
//
// Streams line-by-line under the same #410 owner/regular/no-FIFO guards as
// transcript() so large transcripts return on the first matching record instead
// of reading and parsing the entire file on every resume launch.
func HasConversation(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	f, _, ok := openOwnedRegular(real, os.Geteuid(), false)
	if !ok {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte{'\n'})
			if !utf8.Valid(line) {
				return false
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if trimmed[0] != '{' {
					if _, perr := ordjson.Parse(line); perr == nil {
						return false
					}
				} else if bytes.Contains(trimmed, []byte(`\u`)) ||
					(bytes.Contains(trimmed, []byte(`"sessionId"`)) &&
						bytes.Contains(trimmed, []byte(`"uuid"`)) &&
						bytes.Contains(trimmed, []byte(`"timestamp"`))) {
					if v, perr := ordjson.Parse(line); perr == nil {
						o := asObj(v)
						if o == nil {
							return false
						}
						if s, ok := getKey(o, "sessionId").(string); ok && s != "" {
							if u, ok := getKey(o, "uuid").(string); ok && u != "" {
								if ts, ok := getKey(o, "timestamp").(string); ok && ts != "" {
									return true
								}
							}
						}
					}
				}
			}
		}
		if rerr != nil {
			return false
		}
	}
}

// Advise wraps msg as the SessionStart hook's systemMessage.
func Advise(msg string) string {
	o := ordjson.New()
	o.Set("systemMessage", msg)
	return jsonOut(o)
}

// ModelRow is one model of a gateway listing and its label: the owner when the
// listing names one, else the display name.
type ModelRow struct{ ID, Label string }

// GwModels are the chat models of the listing, sorted; with picker the profile
// conf's excluded models are left out. False for an unreadable listing or one with
// no usable model.
func GwModels(conf string, picker bool, body string) ([]ModelRow, bool) {
	fields := map[string]string{}
	if picker {
		var err error
		if fields, err = readConf(conf); err != nil {
			return nil, false
		}
	}
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return nil, false
	}
	return gwModelsDoc(payload, fields)
}

// gwModelsDoc is GwModels over a decoded listing and the conf fields it already read.
func gwModelsDoc(payload any, fields map[string]string) ([]ModelRow, bool) {
	entries, ok := listing(payload)
	if !ok {
		return nil, false
	}
	var rows []ModelRow
	for _, m := range entries {
		id, ok := chatModel(m)
		if !ok || ctxwindow.IsExcluded(fields, id) {
			continue
		}
		label := ""
		if v := getKey(asObj(m), "owned_by"); ordjson.Truthy(v) {
			label = pyStr(v)
		} else if v := getKey(asObj(m), "display_name"); ordjson.Truthy(v) {
			label = pyStr(v)
		}
		rows = append(rows, ModelRow{id, label})
	}
	if len(rows) == 0 {
		return nil, false
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ID != rows[j].ID {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].Label < rows[j].Label
	})
	return rows, true
}

// modelInListing is model-known over a listing body: 0 served, 1 not, 2 cannot tell.
func modelInListing(listing, want, mapJSON string) int {
	payload, err := ordjson.Parse([]byte(listing))
	if err != nil {
		return 2
	}
	return modelInListingDoc(payload, want, mapJSON)
}

// modelInListingDoc is modelInListing over a decoded listing.
func modelInListingDoc(payload any, want, mapJSON string) int {
	// A reply that is not the object a /v1/models listing is cannot be walked for
	// the model either: ignorance, not absence, so the carried model survives.
	if asObj(payload) == nil {
		return 2
	}
	if mapJSON == "" {
		mapJSON = "{}"
	}
	mv, err := ordjson.Parse([]byte(mapJSON))
	modelMap := asObj(mv)
	if err != nil || modelMap == nil {
		return 1
	}
	if mapped, has := modelMap.Get(want); has && mapped != nil {
		s, ok := mapped.(string)
		if !ok {
			return 1
		}
		want = modelid.TrimWindowMarker(s)
	}
	uncertain := false
	// A listing that does not list cannot prove a model absent: keep the carried
	// one. A reply with no usable data list — a proxy's error object, a wrapped
	// reply, a 3xx body curl -f passes through, since it fails only an HTTP
	// error — is the same ignorance (#558); only a data list, empty or not, is
	// a route's own answer. The picker and the adapter inventory read the same
	// verdict for the same body (#747).
	entries, verdict := ctxwindow.ListingShape(payload)
	if verdict == ctxwindow.ListingNotAListing {
		return 2
	}
	for _, m := range entries {
		row := asObj(m)
		if row == nil {
			uncertain = true
			continue
		}
		id, ok := getKey(row, "id").(string)
		if !ok || id == "" {
			uncertain = true
			continue
		}
		if id != want {
			continue
		}
		if DeniedForChat(row) {
			return 1
		}
		return 0
	}
	if uncertain || getKey(asObj(payload), "has_more") == true {
		return 2
	}
	return 1
}

// modelIDShape is whether v can be a model id at all: the store's own rule for a
// saved model, so a flag or picker token keeps its dedicated refusal instead of
// being misdescribed as "not served".
func modelIDShape(v string) bool {
	return v != "" && v != "?" && !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "@") && !hasSpace(v)
}

// ServedRefusal is the one message set, run and doctor print when a requested
// model id is not served by a reachable listing (#267): the id as the person
// spelled it, the closest listed ids, and every chat-capable id the listing
// serves. who names the route -- a profile name, or "this gateway". ok is false
// when the listing cannot adjudicate the id -- it is served or mapped to a
// served target, it is a tier alias, it is not shaped like a model id, or the
// listing is unreadable or paged -- so the caller proceeds as before.
func ServedRefusal(body, want, mapJSON, who string) (string, bool) {
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return "", false
	}
	return servedRefusalDoc(payload, want, mapJSON, who)
}

// servedRefusalDoc is ServedRefusal over a listing the caller already decoded.
func servedRefusalDoc(payload any, want, mapJSON, who string) (string, bool) {
	if !modelIDShape(want) {
		return "", false
	}
	orig := want
	// The word is modelid.TierWord's and the strip modelid.TrimWindowMarker's — the one answer
	// each gives everywhere a model is named — so a tier word in either case,
	// with or without its marker, declines here exactly as it resolves
	// elsewhere (#539).
	if word := modelid.TierWord(want); word == "" || modelid.IsTier(word) {
		return "", false
	}
	want = modelid.TrimWindowMarker(want)
	// A readable, complete listing proves absence even when it serves nothing; a
	// malformed or paged one cannot (modelInListing answers 2 for those).
	if _, ok := modelsCountDoc(payload); !ok {
		return "", false
	}
	if modelInListingDoc(payload, want, mapJSON) != 1 {
		return "", false
	}
	rows, _ := gwModelsDoc(payload, nil)
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		ids = append(ids, r.ID)
	}
	msg := "'" + orig + "' is not served by " + who
	if closest := ctxwindow.ClosestMatches(want, ids, 3); len(closest) > 0 {
		msg += " (closest: " + strings.Join(closest, ", ") + ")"
	}
	served := "(none)"
	if len(ids) > 0 {
		served = strings.Join(ids, ", ")
	}
	msg += "; served: " + served
	return msg, true
}
