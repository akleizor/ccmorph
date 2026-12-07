// Package settingscompose is the Go port of libexec/settings-compose: it writes a
// profile's native settings.json as canonical settings plus the profile's own
// layer, and folds Claude Code's own edits back into that layer. See the Python
// helper for the long-form contract; this port keeps its argv, files and exit
// codes (0 ok, 1 failed with a safe fallback, 2 usage, 3 refused: the settings
// generated last time do not carry the linked policy, 4 refused: the settings
// generated last time no longer carry the env this machine sets, so falling
// back to them would run a session without it (#1249)).
package settingscompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/argparse"
	"github.com/akleizor/ccmorph/util/paths"
)

type (
	value = any
	obj   = ordjson.Obj
)

// The profile's settings files. GeneratedFile is the settings.json Claude Code
// reads, written by compose; LayerFile is the profile's own layer once the
// profile is composed; BaseFile is the last generated file, the fold's base.
const (
	GeneratedFile = "settings.json"
	LayerFile     = "settings.profile.json"
	BaseFile      = "cache/settings.base.json"
)

const (
	policyFile  = "settings.policy.json"
	pendingFile = "cache/settings.base.pending.json"
	lockFile    = "cache/.settings.lock"
	backupsDir  = "backups"
	keepBackups = 10
	unsetKey    = "$ccmorphUnset"
	// A static hook: it prints this launch's advisory when the launch left one.
	adviseCommand = `[ -n "$CCMORPH_ADVISE" ] && printf "%s" "$CCMORPH_ADVISE" || true`
	// The first release read the advisory from a file; its entry may still sit in a profile's settings.
	adviseCommandV1 = `f="$CCMORPH_ADVISE_FILE"; [ -n "$f" ] && [ -f "$f" ] && cat "$f" || true`
	// A static hook for a profile whose status line is the user's own (#275): it
	// shows the user, once per start and again on every resume (so after a hop),
	// the profile the session runs on. The name is the launch's CCMORPH_PROFILE,
	// a valid profile name, so it cannot break the JSON it is printed into.
	noticeCommand = `[ -n "$CCMORPH_PROFILE" ] && printf '{"systemMessage":"ccmorph profile: %s"}' "$CCMORPH_PROFILE" || true`
)

var (
	ownedTop = []string{"model", "effortLevel", "availableModels", "modelPicker"}
	ownedEnv = []string{"ANTHROPIC_MODEL", "CLAUDE_CODE_EFFORT_LEVEL"}
	// Deny rules only ever accumulate.
	permissionLists = [][]string{{"permissions", "deny"}}
	// Every canonical rule list survives a tombstone: the person's guard rails
	// are not the profile's, so deleting a materialized block may not delete
	// them (#750).
	permissionRuleLists = [][]string{{"permissions", "deny"}, {"permissions", "allow"}, {"permissions", "ask"}}
)

// failure is a panic carrying why a projection failed; Main recovers it. A policy
// failure refuses the fallback (exit 3), any other one keeps the old settings (exit 1).
type failure struct {
	policy bool
	msg    string
}

func (f *failure) Error() string { return f.msg }

func osFail(err error) { panic(&failure{msg: err.Error()}) }
func valueFail(format string, a ...any) {
	panic(&failure{msg: fmt.Sprintf(format, a...)})
}
func policyFail(format string, a ...any) {
	panic(&failure{policy: true, msg: fmt.Sprintf(format, a...)})
}

// catch runs fn and returns the failure it raised, if any. A foreign panic (a
// settings file of an unexpected shape) is a failure too, never a crash of the launch.
func catch(fn func()) (out *failure) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case *failure:
			out = r
		default:
			out = &failure{msg: fmt.Sprint(r)}
		}
	}()
	fn()
	return nil
}

type missingT struct{}

var missing value = missingT{}

// Test hooks: the two reads whose failures the policy tests must provoke.
var (
	readFile     = os.ReadFile
	readPolicyFn = readPolicy
)

func parse(b []byte) value {
	v, err := ordjson.Parse(b)
	if err != nil {
		valueFail("%s", err)
	}
	return v
}

// pyPath normalises a path the way pathlib prints it: no empty or "." parts.
func pyPath(p string) string {
	abs := strings.HasPrefix(p, "/")
	var parts []string
	for _, s := range strings.Split(p, "/") {
		if s != "" && s != "." {
			parts = append(parts, s)
		}
	}
	out := strings.Join(parts, "/")
	switch {
	case abs:
		return "/" + out
	case out == "":
		return "."
	}
	return out
}

// join is pathlib's `dir / name`: no cleaning, so ".." stays where the user put it.
func join(dir string, names ...string) string {
	for _, n := range names {
		switch {
		case dir == ".":
			dir = n
		case strings.HasSuffix(dir, "/"):
			dir += n
		default:
			dir += "/" + n
		}
	}
	return dir
}

func asObj(v value, attr string) *obj {
	o, ok := v.(*obj)
	if !ok {
		valueFail("expected a JSON object (for %s), got %s", attr, typeName(v))
	}
	return o
}

func asList(v value) []any {
	l, ok := v.([]any)
	if !ok {
		valueFail("expected a JSON array, got %s", typeName(v))
	}
	return l
}

func load(path string) *obj {
	b, err := readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ordjson.New()
		}
		osFail(err)
	}
	// Every settings file here is one a user's editor may have prefixed with a
	// BOM: read them all the way settings.json itself is read.
	o, ok := parse(ordjson.StripBOM(b)).(*obj)
	if !ok {
		valueFail("%s: root is not a JSON object", path)
	}
	return o
}

func readPolicy(profileDir string) *obj {
	policy := join(profileDir, policyFile)
	b, err := readFile(policy)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Only an absent entry is optional, not a replaced link.
			if _, lerr := os.Lstat(policy); lerr != nil {
				if errors.Is(lerr, fs.ErrNotExist) {
					return ordjson.New()
				}
				policyFail("%s: %s", policy, lerr.Error())
			}
			policyFail("%s: missing file during policy read", policy)
		}
		policyFail("%s: %s", policy, err.Error())
	}
	v, perr := ordjson.Parse(ordjson.StripBOM(b))
	if perr != nil {
		policyFail("%s: %s", policy, perr)
	}
	doc, ok := v.(*obj)
	if !ok {
		policyFail("%s: root is not a JSON object", policy)
	}
	doc.Delete(unsetKey) // tombstones belong to profile layers, not to a shared policy
	return doc
}

func canonicalFor(profileDir, canonicalPath string) *obj {
	doc := readPolicyFn(profileDir)
	base := load(canonicalPath)
	// The shared policy may choose env values, not drop the user's (#1249).
	return mergeLayered(base, doc, false)
}

func readBytes(path string) []byte {
	b, err := readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		osFail(err)
	}
	if b == nil {
		b = []byte{}
	}
	return b
}

func encode(doc *obj) []byte {
	return append(ordjson.Marshal(doc, true), '\n')
}

func writeBytes(path string, data []byte) {
	if err := paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".settings.", Data: data, Mode: 0o600, Mkdir: 0o777}); err != nil {
		osFail(err)
	}
}

// settle finishes or discards a projection that was interrupted between its writes.
func settle(profileDir string) {
	pending := join(profileDir, pendingFile)
	data := readBytes(pending)
	if data == nil {
		return
	}
	if bytes.Equal(readBytes(join(profileDir, GeneratedFile)), data) {
		if err := os.Rename(pending, join(profileDir, BaseFile)); err != nil {
			osFail(err)
		}
	} else if err := os.Remove(pending); err != nil {
		osFail(err)
	}
}

// saveBase writes the copy load() re-reads on every later launch, so it carries
// settings.json's content, never the BOM an editor prefixed the file with.
func saveBase(profileDir string, data []byte) {
	data = ordjson.StripBOM(data)
	if cur := readBytes(join(profileDir, BaseFile)); cur == nil || !bytes.Equal(cur, data) {
		writeBytes(join(profileDir, BaseFile), data)
	}
}

func getObj(o *obj, k string) value {
	v, _ := o.Get(k)
	return v
}

func withoutInheritedHooks(layerIn, canonical *obj) *obj {
	layer := ordjson.Clone(layerIn).(*obj)
	hooksV := getObj(layer, "hooks")
	var hooks *obj
	if ordjson.Truthy(hooksV) {
		hooks = asObj(hooksV, "items")
	}
	if hooks != nil {
		canonHooks := ordjson.New()
		if h := getObj(canonical, "hooks"); ordjson.Truthy(h) {
			canonHooks = asObj(h, "get")
		}
		for _, event := range hooks.Keys() {
			entries := asList(getObj(hooks, event))
			type ident struct{ matcher, command value }
			var inherited []ident
			if raw, ok := canonHooks.Get(event); ok {
				for _, g := range asList(raw) {
					group := asObj(g, "get")
					for _, h := range asList(orEmptyList(group, "hooks")) {
						inherited = append(inherited, ident{orDefault(group, "matcher", ""), getObj(asObj(h, "get"), "command")})
					}
				}
			}
			has := func(i ident) bool {
				for _, x := range inherited {
					if ordjson.Equal(x.matcher, i.matcher) && ordjson.Equal(x.command, i.command) {
						return true
					}
				}
				return false
			}
			var kept []any
			for _, g := range entries {
				group := asObj(g, "get")
				var keep []any
				for _, h := range asList(orEmptyList(group, "hooks")) {
					hook := asObj(h, "get")
					if !has(ident{orDefault(group, "matcher", ""), getObj(hook, "command")}) {
						keep = append(keep, hook)
					}
				}
				if len(keep) > 0 {
					c := ordjson.Clone(group).(*obj)
					c.Set("hooks", keep)
					kept = append(kept, c)
				}
			}
			if len(kept) > 0 {
				hooks.Set(event, kept)
			} else {
				hooks.Delete(event)
			}
		}
	}
	if v, ok := layer.Get("hooks"); ok && !ordjson.Truthy(v) {
		layer.Delete("hooks")
	}
	return layer
}

func orEmptyList(o *obj, k string) value {
	if v, ok := o.Get(k); ok {
		return v
	}
	return []any{}
}

func orDefault(o *obj, k string, d value) value {
	if v, ok := o.Get(k); ok {
		return v
	}
	return d
}

func hasPath(paths [][]string, p []string) bool {
	for _, q := range paths {
		if pathEq(p, q) {
			return true
		}
	}
	return false
}

func pathEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasPrefix(p, prefix []string) bool {
	return len(p) >= len(prefix) && pathEq(p[:len(prefix)], prefix)
}

// merge is a deep merge with special handling for hook and permission lists:
// lists under .hooks.* append, permissions.deny combines without duplicates,
// other lists replace. base and override are left untouched.
func merge(base, override *obj, path []string) *obj {
	result := ordjson.Clone(base).(*obj)
	mergeInto(result, override, path)
	return result
}

func mergeInto(result, override *obj, path []string) {
	for _, key := range override.Keys() {
		v, _ := override.Get(key)
		cur := append(append([]string(nil), path...), key)
		existing, _ := result.Get(key)
		vo, vIsObj := v.(*obj)
		eo, eIsObj := existing.(*obj)
		vl, vIsList := v.([]any)
		el, eIsList := existing.([]any)
		switch {
		case vIsObj && eIsObj:
			mergeInto(eo, vo, cur)
		case vIsList && eIsList:
			switch {
			case len(cur) >= 2 && cur[0] == "hooks":
				result.Set(key, append(append([]any(nil), el...), ordjson.Clone(vl).([]any)...))
			case hasPath(permissionLists, cur):
				out := append([]any(nil), el...)
				for _, item := range vl {
					found := false
					for _, e := range el {
						if ordjson.Equal(item, e) {
							found = true
							break
						}
					}
					if !found {
						out = append(out, ordjson.Clone(item))
					}
				}
				result.Set(key, out)
			default:
				result.Set(key, ordjson.Clone(v))
			}
		default:
			result.Set(key, ordjson.Clone(v))
		}
	}
}

// usageHookMark is the verb in the one command ccmorph owns in a profile's hook
// lists: the launch's own usage-row writer.
const usageHookMark = "usage-row"

// shSafeChars is the character class a word keeps bare in a hook command,
// without the dash: each class that adds it places it last, where it stays a
// literal instead of starting a range. Any other word is written
// single-quoted, with an embedded quote as the shQuotedWord escape.
const shSafeChars = `A-Za-z0-9_./`

// shSafeWord is shSafeChars as a whole word, dash included.
const shSafeWord = `[` + shSafeChars + `-]+`

// shQuotedWord is the shape shQuote writes for a word shSafeWord does not
// cover: single-quoted, with an embedded quote written as shQuote's one escape.
const shQuotedWord = `'(?:[^']|'\\'')*'`

var (
	shSafe = regexp.MustCompile(`^` + shSafeWord + `$`)
	// usageWord matches one shell word of that command. It accepts the words
	// shQuote writes, bare or single-quoted, and the wider bare spelling a
	// user's hook may already carry: $HOME or ~ left unquoted for the shell to
	// expand. The builder quotes those now, but the matcher must still read the
	// hook it wrote before as ccmorph's own (#638), so its bare word is
	// shSafeChars plus the two expansion characters.
	usageWord = `(?:[` + shSafeChars + `~$-]+|` + shQuotedWord + `)`
	// usageCommandRE is the whole command UsageHookCommand builds: the core
	// path, the verb and the two flags it passes. A user's own hook that wraps
	// the verb, redirects from it, or runs something after it is not this
	// command and stays the user's.
	usageCommandRE = regexp.MustCompile(`^(` + usageWord + `) ` + usageHookMark + ` --profile ` + usageWord + ` --pricing ` + usageWord + `$`)
)

// shQuote is the one quoting a usage hook command uses.
func shQuote(s string) string {
	if shSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// UsageHookCommand is the one command ccmorph puts in a profile's hook lists:
// the core's usage-row writer, for this profile and pricing slice. The matcher
// below is built from the same word shapes, so what this writes is exactly what
// ccmorph recognizes as its own (#638).
func UsageHookCommand(corePath, profile, pricing string) string {
	return shQuote(corePath) + " " + usageHookMark + " --profile " + shQuote(profile) + " --pricing " + shQuote(pricing)
}

// isUsageCommand is true for that command and no other: its first word, once
// unquoted, names the ccmorph-core binary.
func isUsageCommand(command string) bool {
	m := usageCommandRE.FindStringSubmatch(command)
	if m == nil {
		return false
	}
	core := m[1]
	if strings.HasPrefix(core, "'") {
		core = strings.ReplaceAll(core[1:len(core)-1], `'\''`, "'")
	}
	return filepath.Base(core) == "ccmorph-core"
}

// usageHookCommandOf is an entry's usage-writer command, or "" when the entry
// carries none: the one reading of "this entry is ccmorph's usage hook".
func usageHookCommandOf(entry value) string {
	e, ok := entry.(*obj)
	if !ok {
		return ""
	}
	hooks, ok := getObj(e, "hooks").([]any)
	if !ok {
		return ""
	}
	for _, h := range hooks {
		if ho, ok := h.(*obj); ok {
			if c, ok := getObj(ho, "command").(string); ok && isUsageCommand(c) {
				return c
			}
		}
	}
	return ""
}

// isUsageHook is an entry whose command is this profile's usage writer.
func isUsageHook(entry value) bool { return usageHookCommandOf(entry) != "" }

// LiveUsageHook is the usage-writer command a profile's live settings already
// carry, verbatim, or "" when they carry none. A launch built outside the
// install, with no installed core to name, passes it back as its own hook so
// the fold leaves that line exactly where it found it (#987). Unreadable or
// unparseable bytes carry no hook to keep.
func LiveUsageHook(settings []byte) string {
	v, err := ordjson.Parse(settings)
	if err != nil {
		return ""
	}
	doc, ok := v.(*obj)
	if !ok {
		return ""
	}
	hooks, ok := getObj(doc, "hooks").(*obj)
	if !ok {
		return ""
	}
	for _, event := range usageEvents {
		entries, ok := getObj(hooks, event).([]any)
		if !ok {
			continue
		}
		for _, e := range entries {
			if c := usageHookCommandOf(e); c != "" {
				return c
			}
		}
	}
	return ""
}

// usageEvents are the hook events that carry the usage writer. SessionStart
// writes no row: it marks where this launch begins reading, so a resumed
// transcript's history stays the profile's that served it. Stop fires before
// Claude Code flushes the turn's last response to the transcript, so that response
// is read on the next Stop; SessionEnd reads the session's last one, which has no
// next Stop. The writer's cursor makes the second read of a line a no-op.
var usageEvents = []string{"SessionStart", "Stop", "SessionEnd"}

// withoutUsage drops ccmorph's usage hook, so a fold never writes it into the
// user's layer and a compose that no longer asks for one removes the old one.
func withoutUsage(docIn *obj) *obj {
	doc := ordjson.Clone(docIn).(*obj)
	hooks, ok := getObj(doc, "hooks").(*obj)
	if !ok {
		return doc
	}
	for _, event := range usageEvents {
		entries, ok := getObj(hooks, event).([]any)
		if !ok {
			continue
		}
		var kept []any
		for _, e := range entries {
			if !isUsageHook(e) {
				kept = append(kept, e)
			}
		}
		if len(kept) > 0 {
			hooks.Set(event, kept)
		} else {
			hooks.Delete(event)
		}
	}
	if hooks.Len() == 0 {
		doc.Delete("hooks")
	}
	return doc
}

// addUsage puts the launch's usage hook into each usage event, after any hook the
// user set. withoutUsage copies, so the caller keeps the returned document.
func addUsage(doc *obj, command string) *obj {
	doc = withoutUsage(doc)
	if command == "" {
		return doc
	}
	hooks, ok := getObj(doc, "hooks").(*obj)
	if !ok {
		hooks = ordjson.New()
		doc.Set("hooks", hooks)
	}
	for _, event := range usageEvents {
		entries, _ := getObj(hooks, event).([]any)
		hook := ordjson.New()
		hook.Set("type", "command")
		hook.Set("command", command)
		entry := ordjson.New()
		entry.Set("hooks", []any{hook})
		hooks.Set(event, append(entries, entry))
	}
	return doc
}

func withoutAdvise(docIn *obj) *obj {
	doc := ordjson.Clone(docIn).(*obj)
	hooks, ok := getObj(doc, "hooks").(*obj)
	if !ok {
		return doc
	}
	entries, ok := getObj(hooks, "SessionStart").([]any)
	if !ok {
		return doc
	}
	var kept []any
	for _, e := range entries {
		if !isAdvise(e) {
			kept = append(kept, e)
		}
	}
	if len(kept) > 0 {
		hooks.Set("SessionStart", kept)
	} else {
		hooks.Delete("SessionStart")
		if hooks.Len() == 0 {
			doc.Delete("hooks")
		}
	}
	return doc
}

func isAdvise(entry value) bool {
	e, ok := entry.(*obj)
	if !ok {
		return false
	}
	hooks, ok := getObj(e, "hooks").([]any)
	if !ok {
		return false
	}
	for _, h := range hooks {
		if ho, ok := h.(*obj); ok {
			if c, ok := getObj(ho, "command").(string); ok && (c == adviseCommand || c == adviseCommandV1) {
				return true
			}
		}
	}
	return false
}

func owned(path []string, mapping map[string]bool) bool {
	if len(path) > 0 && path[0] == "hooks" {
		// Hooks flow one way, canonical -> profile; folding them back out of
		// settings.json would re-capture canonical hooks into the layer.
		return true
	}
	if len(path) == 1 {
		return slices.Contains(ownedTop, path[0])
	}
	if len(path) == 2 && path[0] == "env" {
		return slices.Contains(ownedEnv, path[1]) || mapping[path[1]]
	}
	if len(path) == 3 && path[0] == "modelSettings" {
		return path[2] == "effortLevel"
	}
	return false
}

func getPath(doc value, path []string) value {
	node := doc
	for _, k := range path {
		o, ok := node.(*obj)
		if !ok {
			return missing
		}
		v, ok := o.Get(k)
		if !ok {
			return missing
		}
		node = v
	}
	return node
}

func setPath(doc *obj, path []string, v value) {
	node := doc
	for _, k := range path[:len(path)-1] {
		next, ok := getObj(node, k).(*obj)
		if !ok {
			next = ordjson.New()
			node.Set(k, next)
		}
		node = next
	}
	node.Set(path[len(path)-1], ordjson.Clone(v))
}

func deletePath(doc *obj, path []string) bool {
	node := doc
	for _, k := range path[:len(path)-1] {
		next, ok := getObj(node, k).(*obj)
		if !ok {
			return false
		}
		node = next
	}
	if node.Has(path[len(path)-1]) {
		node.Delete(path[len(path)-1])
		return true
	}
	return false
}

func typeName(v value) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case *obj:
		return "object"
	}
	return "value"
}

// tombstones lists the layer's deletions. A malformed list fails the projection:
// null, booleans and numbers are refused, a string or object yields nothing.
func tombstones(layer *obj) [][]string {
	raw, ok := layer.Get(unsetKey)
	if !ok {
		return nil
	}
	items, isList := raw.([]any)
	if !isList {
		switch raw.(type) {
		case string, *obj:
			return nil
		}
		valueFail("%s must be an array, got %s", unsetKey, typeName(raw))
	}
	var out [][]string
next:
	for _, p := range items {
		keys, ok := p.([]any)
		if !ok || len(keys) == 0 {
			continue
		}
		path := make([]string, len(keys))
		for i, k := range keys {
			s, ok := k.(string)
			if !ok {
				continue next
			}
			path[i] = s
		}
		out = append(out, path)
	}
	return out
}

func withoutTombstones(layer *obj) *obj {
	out := ordjson.New()
	for _, k := range layer.Keys() {
		if k != unsetKey {
			v, _ := layer.Get(k)
			out.Set(k, v)
		}
	}
	return out
}

// accumulates reports whether path names a list a tombstone must never delete:
// hooks, or a canonical permission rule list (permissions.deny, .allow or .ask).
// merge() appends to hooks and deny, so a tombstone on those — or on a path
// above or below them — would delete what it combined; allow and ask replace
// layer by layer, but their canonical entries are the person's guard rails and
// must survive a tombstone too (#750).
func accumulates(path []string) bool {
	if path[0] == "hooks" {
		return true
	}
	for _, list := range permissionRuleLists {
		if hasPrefix(path, list) || hasPrefix(list, path) {
			return true
		}
	}
	return false
}

// applyTombstones deletes what the layer tombstones. Two guards are exempt:
// hooks and permissionRuleLists paths, whose canonical entries merge() adds
// back and a tombstone would delete.
func applyTombstones(doc, layer *obj) {
	for _, p := range tombstones(layer) {
		if !accumulates(p) {
			deletePath(doc, p)
		}
	}
}

// isEnvPath is the whole env block or one key under it.
func isEnvPath(path []string) bool {
	return len(path) > 0 && path[0] == "env"
}

// mergeLayered merges one settings layer over the document built so far and
// keeps every env key inherited from under it (#1249): one source of truth for
// a base setting means a layer may choose a value for an env key, and may
// delete keys of its own, but it may not silently unset what a lower layer
// supplies — the machine's Bash timeouts must reach the session a profile
// runs. For an inherited key the layer's explicit string is the layer's choice,
// even where an older tombstone conflicts; a scalar/null env or a non-string
// per-key entry is not an explicit overwrite, so the value from under the layer
// stands. Tombstones apply except for a shared policy, whose deletions never
// reached settings before and do not now.
func mergeLayered(data, layer *obj, withTombstones bool) *obj {
	out := merge(data, withoutTombstones(layer), nil)
	if withTombstones {
		applyTombstones(out, layer)
	}
	inheritEnv(out, data, layer)
	return out
}

// inheritEnv puts back every env key the pre-layer document carried. For each
// one the layer's explicit string wins; anything else the layer spells for
// that key is not a choice, and the pre-layer value stands.
func inheritEnv(out, pre, layer *obj) {
	baseEnv, isObj := getPath(pre, []string{"env"}).(*obj)
	if !isObj || baseEnv.Len() == 0 {
		return
	}
	outEnv, isObj := getObj(out, "env").(*obj)
	if !isObj {
		// The layer replaced env with a scalar or null: no key of it is chosen,
		// and the inherited keys have nowhere to sit until env is an object again.
		outEnv = ordjson.New()
		out.Set("env", outEnv)
	}
	layerEnv, _ := getPath(layer, []string{"env"}).(*obj)
	for _, k := range baseEnv.Keys() {
		base, _ := baseEnv.Get(k)
		if layerEnv != nil {
			if v, ok := layerEnv.Get(k); ok {
				if _, isString := v.(string); isString {
					outEnv.Set(k, v)
					continue
				}
			}
		}
		outEnv.Set(k, ordjson.Clone(base))
	}
}

func setTombstones(layer *obj, paths [][]string) {
	sort.Slice(paths, func(i, j int) bool { return pathLess(paths[i], paths[j]) })
	var unique [][]string
	for _, p := range paths {
		if len(unique) == 0 || !pathEq(unique[len(unique)-1], p) {
			unique = append(unique, p)
		}
	}
	if len(unique) == 0 {
		layer.Delete(unsetKey)
		return
	}
	out := make([]any, len(unique))
	for i, p := range unique {
		l := make([]any, len(p))
		for j, k := range p {
			l[j] = k
		}
		out[i] = l
	}
	layer.Set(unsetKey, out)
}

func pathLess(a, b []string) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// fold carries edits made to settings.json since base into the profile layer.
func fold(base, current, layerIn, canonical *obj, mapping map[string]bool) *obj {
	layer := ordjson.Clone(layerIn).(*obj)
	unset := tombstones(layer)

	var walk func(b, c *obj, path []string)
	walk = func(b, c *obj, path []string) {
		keys := b.Keys()
		for _, k := range c.Keys() {
			if !b.Has(k) {
				keys = append(keys, k)
			}
		}
		for _, key := range keys {
			here := append(append([]string(nil), path...), key)
			if owned(here, mapping) {
				continue
			}
			before, after := value(missing), value(missing)
			if v, ok := b.Get(key); ok {
				before = v
			}
			if v, ok := c.Get(key); ok {
				after = v
			}
			if ordjson.Equal(before, after) {
				continue
			}
			bo, bok := before.(*obj)
			ao, aok := after.(*obj)
			switch {
			// An edit to the projection's own status line is saved whole, not
			// as a diff: nothing beneath the layer supplies its required type.
			// Any other status line, inherited from canonical or the layer,
			// is folded as a diff, so a removed field is tombstoned and sticks.
			case bok && aok && !(len(here) == 1 && here[0] == "statusLine" && isProjectedLine(before)):
				walk(bo, ao, here)
			case after == missing:
				deletePath(layer, here)
				// Deleting an inherited env key — or the whole generated env
				// block — deletes the local override and returns the key to
				// inheritance: the layer may not silently unset a base env
				// key, so the deletion records no tombstone (#1249).
				if isEnvPath(here) {
					break
				}
				// A deleted top-level statusLine must stay deleted: it was the
				// profile's own or the projection's (#275), and either way the
				// next projection would bring one back.
				if getPath(canonical, here) != missing ||
					(len(here) == 1 && here[0] == "statusLine") {
					unset = append(unset, here)
				}
			default:
				if al, ok := after.([]any); ok && hasPath(permissionLists, here) {
					// merge() adds canonical rules back; keep only the profile's own.
					canon, canonIsList := getPath(canonical, here).([]any)
					var own []any
					for _, r := range al {
						inCanon := false
						if canonIsList {
							for _, e := range canon {
								if ordjson.Equal(r, e) {
									inCanon = true
									break
								}
							}
						}
						if !inCanon {
							own = append(own, r)
						}
					}
					after = own
					if own == nil {
						after = []any{}
					}
				}
				setPath(layer, here, after)
				kept := unset[:0:0]
				for _, p := range unset {
					if !hasPrefix(p, here) {
						kept = append(kept, p)
					}
				}
				unset = kept
			}
		}
	}
	walk(withoutUsage(withoutAdvise(base)), withoutUsage(withoutAdvise(current)), nil)
	setTombstones(layer, unset)
	return layer
}

// ACWValid reports whether v is an autoCompactWindow the engine's schema keeps.
func ACWValid(v value) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	f, err := n.Float64()
	return err == nil && f == math.Trunc(f) && f >= 100_000 && f <= 1_000_000
}

// machineKeys are settings the shared store makes machine-wide: a profile
// layer never overrides them (#185).
var machineKeys = []string{"cleanupPeriodDays"}

// statusLineFor is the status line a projection gives a profile that has none
// of its own: Claude Code renders the command's first output line at the bottom
// of every session, so the profile a session runs on is visible without running
// a command (#275). The name is baked into a single-quoted shell word, and a
// directory whose name is not a profile name — the only way that word could
// break — gets no line at all.
func statusLineFor(name string) *obj {
	if !profile.ValidName(name) {
		return nil
	}
	line := ordjson.New()
	line.Set("type", "command")
	line.Set("command", "printf 'profile: "+name+"'")
	return line
}

// isProjectedLine reports whether v is exactly the status line a projection
// made (statusLineFor), not one a profile set: nothing beneath the layer
// supplies its fields, so an edit to it is saved whole.
func isProjectedLine(v value) bool {
	o, ok := v.(*obj)
	if !ok {
		return false
	}
	c, _ := getObj(o, "command").(string)
	name, found := strings.CutPrefix(c, "printf 'profile: ")
	name, closed := strings.CutSuffix(name, "'")
	line := statusLineFor(name)
	return found && closed && line != nil && ordjson.Equal(o, line)
}

func build(profileName string, canonical, layerIn, saved *obj, strip, mapping map[string]bool, acw *int64, usageHook string) *obj {
	layer := withoutInheritedHooks(layerIn, canonical)
	data := mergeLayered(canonical, layer, true)
	data.Delete("model")
	data.Delete("effortLevel")
	if ms := getObj(data, "modelSettings"); ordjson.Truthy(ms) {
		for _, k := range asObj(ms, "values").Keys() {
			if row, ok := getObj(ms.(*obj), k).(*obj); ok {
				row.Delete("effortLevel")
			}
		}
	}
	if env, ok := getObj(data, "env").(*obj); ok {
		for _, k := range ownedEnv {
			env.Delete(k)
		}
		for k := range mapping {
			env.Delete(k)
		}
	}
	data = merge(data, saved, nil)
	// #185: session history is shared, so the value that decides how much of
	// it is pruned belongs to the machine alone; a profile layer holding the
	// old per-profile value would prune every profile's history.
	for _, k := range machineKeys {
		if v, ok := canonical.Get(k); ok {
			data.Set(k, ordjson.Clone(v))
		} else {
			data.Delete(k)
		}
	}
	if env, ok := getObj(data, "env").(*obj); ok {
		for k := range strip {
			env.Delete(k)
		}
		if env.Len() == 0 {
			data.Delete("env")
		}
	}
	if acw != nil && !ACWValid(getObj(data, "autoCompactWindow")) {
		data.Set("autoCompactWindow", json.Number(strconv.FormatInt(*acw, 10)))
	}
	// #275: name the profile in the one surface Claude Code renders on its own,
	// but only while the profile has no status line of its own — the user's,
	// wherever they set it, wins, and the layer's tombstone for a deleted one
	// keeps this projection from bringing it back. A profile that keeps its own
	// status line still gets the profile named, by the session-start notice below.
	ownLine := getPath(data, []string{"statusLine"}) != missing
	if line := statusLineFor(profileName); line != nil && !ownLine &&
		!hasPath(tombstones(layer), []string{"statusLine"}) {
		data.Set("statusLine", line)
	}
	hv, ok := data.Get("hooks")
	if !ok {
		hv = ordjson.New()
		data.Set("hooks", hv)
	}
	if hooks, ok := hv.(*obj); ok {
		ev, ok := hooks.Get("SessionStart")
		if !ok {
			ev = []any{}
		}
		if entries, ok := ev.([]any); ok {
			hook := ordjson.New()
			hook.Set("type", "command")
			hook.Set("command", adviseCommand)
			entry := ordjson.New()
			entry.Set("hooks", []any{hook})
			if ownLine && statusLineFor(profileName) != nil {
				// Same entry as the advisory: isAdvise drops both from a fold.
				notice := ordjson.New()
				notice.Set("type", "command")
				notice.Set("command", noticeCommand)
				entry.Set("hooks", []any{hook, notice})
			}
			hooks.Set("SessionStart", append(entries, entry))
		}
	}
	data = addUsage(data, usageHook)
	return data
}

func backup(profileDir string, content []byte) {
	folder := join(profileDir, backupsDir)
	if err := os.MkdirAll(folder, 0o777); err != nil {
		osFail(err)
	}
	now := time.Now()
	stamp := now.Format("20060102T150405") + fmt.Sprintf(".%06d", now.UnixNano()%1_000_000)
	target := join(folder, "settings."+stamp+".json")
	if err := os.WriteFile(target, content, 0o666); err != nil {
		osFail(err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		osFail(err)
	}
	old, _ := filepath.Glob(join(paths.GlobQuote(folder), "settings.*.json"))
	sort.Strings(old)
	if len(old) > keepBackups {
		for _, stale := range old[:len(old)-keepBackups] {
			os.Remove(stale)
		}
	}
}

func locked(profileDir string, fn func()) {
	path := join(profileDir, lockFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		osFail(err)
	}
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		osFail(&fs.PathError{Op: "open", Path: path, Err: err})
	}
	defer syscall.Close(fd)
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		osFail(err)
	}
	fn()
}

// errLiveBusy is why a fold or a projection did not run: another session,
// launch or whole-file writer holds the profile's live lock past the bounded
// wait (paths.LockWait), so renaming the layer now could lose that holder's
// edit (#939).
var errLiveBusy = errors.New("another session or launch of the profile holds its live lock")

// liveLockFor names a profile's live lock from its profile dir: the profiles
// dir is the profile dir's parent.
func liveLockFor(profileDir string) string {
	return paths.LiveLockPath(filepath.Dir(profileDir), filepath.Base(profileDir))
}

// takeLiveLock takes the profile's live lock exclusively and returns its
// release. held is the descriptor this process already holds for that lock — a
// launch's shared one — upgraded in place and handed back shared: flock locks
// the open file description, so a second descriptor in the same process would
// wait on its own lock (#939). nil opens the lock at the profile's path, as
// util's HoldLive does. A holder that outlasts the wait returns nil: the caller
// must leave the layer alone.
func takeLiveLock(profileDir string, held *os.File) (func(), error) {
	path := liveLockFor(profileDir)
	if held != nil {
		if !paths.FlockWithin(held, syscall.LOCK_EX) {
			// A failed conversion can leave the descriptor without its shared
			// lock (Linux drops SH before trying EX), so take the launch's
			// coverage back before saying the layer was left alone (#205).
			if !paths.FlockWithin(held, syscall.LOCK_SH) {
				return nil, fmt.Errorf("%s: %w, and this launch's shared lock was lost", path, errLiveBusy)
			}
			return nil, fmt.Errorf("%s: %w", path, errLiveBusy)
		}
		return func() { syscall.Flock(int(held.Fd()), syscall.LOCK_SH) }, nil
	}
	f, err := paths.TakeLive(path, syscall.LOCK_EX, nil, nil)
	if errors.Is(err, paths.ErrLiveHeld) {
		return nil, fmt.Errorf("%s: %w", path, errLiveBusy)
	}
	if errors.Is(err, paths.ErrLiveIsLink) || errors.Is(err, paths.ErrLiveReplaced) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err != nil {
		return nil, err // the open or mkdir error already names the path
	}
	return func() { f.Close() }, nil
}

// withLiveLock runs fn holding the profile's live lock exclusively. A holder
// that outlasts the wait leaves fn unrun and returns errLiveBusy, so the layer
// is untouched.
func withLiveLock(profileDir string, held *os.File, fn func()) error {
	release, err := takeLiveLock(profileDir, held)
	if release == nil {
		return err
	}
	defer release()
	fn()
	return nil
}

// capture is the profile layer with every edit made to settings.json since it was generated.
func capture(profileDir string, current, canonical *obj, mapping map[string]bool) *obj {
	layerPath, basePath := join(profileDir, LayerFile), join(profileDir, BaseFile)
	if paths.Exists(basePath) || paths.Exists(layerPath) {
		layer := load(layerPath)
		if paths.Exists(basePath) && current != nil {
			layer = fold(load(basePath), current, layer, canonical, mapping)
		}
		return layer
	}
	// First run: the old settings.json WAS the profile layer.
	if current == nil {
		current = ordjson.New()
	}
	return withoutInheritedHooks(withoutUsage(withoutAdvise(current)), canonical)
}

func readCurrent(target string) ([]byte, *obj) {
	raw := readBytes(target)
	if raw == nil {
		return nil, nil
	}
	doc, ok := parse(ordjson.StripBOM(raw)).(*obj)
	if !ok {
		valueFail("%s: root is not a JSON object", target)
	}
	return raw, doc
}

func carriesPolicy(profileDir string, policy *obj) (carried bool) {
	if policy.Len() == 0 {
		return true
	}
	// Everything that stops the comparison is "not carried": a launch must not start on a guess.
	if catch(func() { carried = carriesPolicyUnsafe(profileDir, policy) }) != nil {
		return false
	}
	return carried
}

func carriesPolicyUnsafe(profileDir string, policy *obj) bool {
	_, current := readCurrent(join(profileDir, GeneratedFile))
	if current == nil {
		return false
	}
	layer := load(join(profileDir, LayerFile))
	expected := mergeLayered(policy, layer, true)

	var held func(v value, here []string) bool
	held = func(v value, here []string) bool {
		if o, ok := v.(*obj); ok && o.Len() > 0 {
			for _, k := range o.Keys() {
				item, _ := o.Get(k)
				if !held(item, append(append([]string(nil), here...), k)) {
					return false
				}
			}
			return true
		}
		if vl, ok := v.([]any); ok && ((len(here) > 0 && here[0] == "hooks") || hasPath(permissionLists, here)) {
			// Hooks only ever accumulate: a policy's entry is carried when it is still somewhere in the list.
			generated, ok := getPath(current, here).([]any)
			if !ok {
				return false
			}
			for _, entry := range vl {
				found := false
				for _, g := range generated {
					if ordjson.Equal(entry, g) {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
			return true
		}
		a, b := getPath(current, here), getPath(expected, here)
		if a == missing || b == missing {
			return a == b
		}
		return ordjson.Equal(a, b)
	}
	return held(policy, nil)
}

// inheritedEnv reads the expectation's sources raw — the canonical file as it
// stands on disk and the linked policy's explicit env choices — and joins
// them here by precedence (the policy may choose a value, never drop a base
// key). It deliberately does not call canonicalFor: the expectation the probe
// and the failure path hold must be derived independently of the production
// merge, so a bug inside that merge cannot certify itself (#1249).
func inheritedEnv(profileDir, canonicalPath string) *obj {
	env := ordjson.New()
	if base, isObj := getObj(load(canonicalPath), "env").(*obj); isObj {
		for _, k := range base.Keys() {
			v, _ := base.Get(k)
			env.Set(k, ordjson.Clone(v))
		}
	}
	if policy, isObj := getObj(readPolicyFn(profileDir), "env").(*obj); isObj {
		for _, k := range policy.Keys() {
			if v, ok := policy.Get(k); ok {
				if s, isString := v.(string); isString {
					env.Set(k, s)
				}
			}
		}
	}
	return env
}

// expectedEnv derives, independently of any projection being checked, the env
// a profile's settings must carry: every env key the raw base and policy
// supply (inheritedEnv), at the layer's explicit string choice where it
// spells one and at the inherited value elsewhere; then the launch's own
// rules — a key the launch owns, maps or strips leaves the expectation, and
// a mapped key comes back only when the saved projection supplies its value.
// A base with no env block still owes the launch its mapped saved values.
func expectedEnv(baseEnv, layer, saved *obj, strip, mapping map[string]bool) *obj {
	want := ordjson.New()
	if baseEnv == nil {
		baseEnv = ordjson.New()
	}
	if layer == nil {
		layer = ordjson.New()
	}
	if saved == nil {
		saved = ordjson.New()
	}
	layerEnv, _ := getPath(layer, []string{"env"}).(*obj)
	for _, k := range baseEnv.Keys() {
		if slices.Contains(ownedEnv, k) || strip[k] || mapping[k] {
			continue
		}
		if layerEnv != nil {
			if v, ok := layerEnv.Get(k); ok {
				if s, isString := v.(string); isString {
					want.Set(k, s)
					continue
				}
			}
		}
		v, _ := baseEnv.Get(k)
		want.Set(k, ordjson.Clone(v))
	}
	if savedEnv, isObj := getPath(saved, []string{"env"}).(*obj); isObj {
		for _, k := range savedEnv.Keys() {
			if !mapping[k] || strip[k] {
				continue
			}
			if v, ok := savedEnv.Get(k); ok {
				if s, isString := v.(string); isString {
					want.Set(k, s)
				}
			}
		}
	}
	return want
}

// envStrays lists the keys a launch declared stripped that an env block still
// carries: the strip rule is two-sided, so a produced env that re-supplies a
// stripped key breaks it as surely as one that drops an inherited key.
func envStrays(got *obj, strip map[string]bool) []string {
	if got == nil || len(strip) == 0 {
		return nil
	}
	var stray []string
	for _, k := range got.Keys() {
		if strip[k] {
			stray = append(stray, k)
		}
	}
	return stray
}

// envGaps lists the keys an expected env requires that a produced one leaves
// unset or carries at a different value. Extra keys — the profile's own
// choices, an edit the person made — are not gaps: the invariant is that a
// base env key is neither silently unset nor silently changed.
func envGaps(want, got *obj) (missing, changed []string) {
	for _, k := range want.Keys() {
		w, _ := want.Get(k)
		if got == nil {
			missing = append(missing, k)
			continue
		}
		g, ok := got.Get(k)
		switch {
		case !ok:
			missing = append(missing, k)
		case !ordjson.Equal(w, g):
			changed = append(changed, k)
		}
	}
	return missing, changed
}

// gapList names gap keys in a sentence; the diagnostics of #1249 name keys and
// files, never values.
func gapList(missing, changed, stray []string) string {
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "unset: "+strings.Join(missing, ", "))
	}
	if len(changed) > 0 {
		parts = append(parts, "changed: "+strings.Join(changed, ", "))
	}
	if len(stray) > 0 {
		parts = append(parts, "present despite the launch's strip: "+strings.Join(stray, ", "))
	}
	return strings.Join(parts, "; ")
}

// checkEnv is the read-only probe `settings-compose check-env PROFILE_DIR
// [--canonical FILE] [--generated FILE] [--mapping KEY] [--strip KEY]
// [--saved JSON]`: it derives the env the projection must carry by key,
// independently of the projection being checked, and fails when the
// production dry build — or, when named, the settings on disk — leaves a base
// env key unset or changed without an explicit override. It reads: no capture
// or settle, no lock, no write. A missing optional source layer reads as
// empty; malformed input fails, and a generated file named with --generated
// must exist. The diagnostics name keys and files, never values (#1249).
func checkEnv(profileDir, canonicalPath, generatedPath string, saved *obj, strip, mapping map[string]bool, stderr io.Writer) int {
	var msg string
	fail := catch(func() {
		// The expectation reads the source files raw (canonical file, linked
		// policy, profile layer); only the production dry build runs through
		// the merge being checked, so that merge cannot certify itself.
		layer := load(join(profileDir, LayerFile))
		want := expectedEnv(inheritedEnv(profileDir, canonicalPath), layer, saved, strip, mapping)
		doc := build(filepath.Base(profileDir), canonicalFor(profileDir, canonicalPath), layer, saved, strip, mapping, nil, "")
		buildEnv, isObj := getObj(doc, "env").(*obj)
		if !isObj {
			buildEnv = nil
		}
		if missing, changed := envGaps(want, buildEnv); len(missing)+len(changed)+len(envStrays(buildEnv, strip)) > 0 {
			msg = fmt.Sprintf("the projection of %s does not carry this machine's env (%s) — a settingscompose bug; report it",
				profileDir, gapList(missing, changed, envStrays(buildEnv, strip)))
			return
		}
		if generatedPath == "" {
			return
		}
		b, err := readFile(generatedPath)
		if err != nil {
			msg = fmt.Sprintf("%s: %s", generatedPath, err.Error())
			return
		}
		v := parse(ordjson.StripBOM(b))
		doc, ok := v.(*obj)
		if !ok {
			msg = fmt.Sprintf("%s: root is not a JSON object", generatedPath)
			return
		}
		genEnv, isObj := getObj(doc, "env").(*obj)
		if !isObj {
			genEnv = nil
		}
		if missing, changed := envGaps(want, genEnv); len(missing)+len(changed)+len(envStrays(genEnv, strip)) > 0 {
			msg = fmt.Sprintf("%s does not carry this machine's env (%s) — rerun the projection: settings-compose materialize %s --canonical %s",
				generatedPath, gapList(missing, changed, envStrays(genEnv, strip)), profileDir, canonicalPath)
		}
	})
	if fail != nil {
		msg = fail.msg
	}
	if msg != "" {
		fmt.Fprintf(stderr, "settings-compose: check-env: %s\n", msg)
		return 1
	}
	return 0
}

func refuseSymlinks(profileDir string) {
	for _, name := range []string{GeneratedFile, LayerFile} {
		if fi, err := os.Lstat(join(profileDir, name)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			valueFail("profile settings must be regular files")
		}
	}
}

func saveLayer(profileDir string, layer *obj) {
	path := join(profileDir, LayerFile)
	if !paths.Exists(path) || !ordjson.Equal(load(path), layer) {
		writeBytes(path, encode(layer))
	}
}

func foldOnly(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, afterRead func()) {
	refuseSymlinks(profileDir)
	err := withLiveLock(profileDir, live, func() {
		locked(profileDir, func() {
			settle(profileDir)
			raw, current := readCurrent(join(profileDir, GeneratedFile))
			layer := capture(profileDir, current, canonicalFor(profileDir, canonicalPath), mapping)
			if afterRead != nil {
				afterRead()
			}
			saveLayer(profileDir, layer)
			// The saved copy now matches the layer, so the same edits are never folded twice.
			if raw != nil && paths.Exists(join(profileDir, BaseFile)) {
				saveBase(profileDir, raw)
			}
		})
	})
	if err != nil {
		valueFail("%s: %v; the settings layer was left as it was", join(profileDir, LayerFile), err)
	}
}

// Fold is foldOnly without Main's exit path: it folds the profile layer under
// the profile's live lock, exclusively, from the layer's read to its rename.
// live is the descriptor this process already holds for that lock (a launch's
// shared one), nil when it holds none; afterRead, nil in production, runs
// inside the locked window before the save, so a test can land the picker's
// rewrite there (#939). The error says why nothing was written.
func Fold(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, afterRead func()) error {
	if fail := catch(func() { foldOnly(profileDir, canonicalPath, mapping, live, afterRead) }); fail != nil {
		return errors.New(fail.msg)
	}
	return nil
}

func materialize(profileDir, canonicalPath string, saved *obj, strip, mapping map[string]bool, acwArg *string, usageHook string, live *os.File) {
	target := join(profileDir, GeneratedFile)
	basePath, pending := join(profileDir, BaseFile), join(profileDir, pendingFile)
	refuseSymlinks(profileDir)
	done := false
	// The generated settings.json is written whether or not the profile's live
	// lock can be taken: a launch must get the settings its policy requires.
	// Only the layer is the guarded whole-file write — a live session of the
	// profile leaves settings.profile.json exactly as it was (#939).
	release, _ := takeLiveLock(profileDir, live)
	layerWrite := release != nil
	if layerWrite {
		defer release()
	}
	locked(profileDir, func() {
		settle(profileDir)
		for i := 0; i < 3; i++ {
			currentBytes, current := readCurrent(target)
			canonical := canonicalFor(profileDir, canonicalPath)
			layer := capture(profileDir, current, canonical, mapping)
			var acw *int64
			if acwArg == nil {
				// Keep the budget derived last time; a set one in a layer wins anyway.
				if prev := getObj(load(basePath), "autoCompactWindow"); ACWValid(prev) {
					f, _ := prev.(json.Number).Float64()
					v := int64(f)
					acw = &v
				}
			} else if *acwArg != "none" {
				n, _ := strconv.ParseInt(*acwArg, 10, 64)
				acw = &n
			}
			doc := build(filepath.Base(profileDir), canonical, layer, saved, strip, mapping, acw, usageHook)
			// Claude Code may be writing the same file; start over rather than
			// replace an edit that landed while this pass was reading.
			onDisk := readBytes(target)
			if !bytes.Equal(onDisk, currentBytes) || (onDisk == nil) != (currentBytes == nil) {
				continue
			}
			if layerWrite {
				saveLayer(profileDir, layer)
			}
			cur := current
			if cur == nil {
				cur = ordjson.New()
			}
			if ordjson.Equal(doc, cur) && currentBytes != nil {
				saveBase(profileDir, currentBytes)
				done = true
				return
			}
			if currentBytes != nil {
				backup(profileDir, currentBytes)
			}
			data := encode(doc)
			writeBytes(pending, data)
			writeBytes(target, data)
			if err := os.Rename(pending, basePath); err != nil {
				osFail(err)
			}
			done = true
			return
		}
	})
	if !done {
		valueFail("%s kept changing while it was being regenerated", target)
	}
}

// fallbackOrRefuse is the exit code for a projection that failed after saying
// why. fold just fails; a launch may fall back to the settings generated last
// time, but only if they already enforce the linked policy (#940) and still
// carry this machine's env: an inherited env key the old settings no longer
// hold is not a stand-in for the projection that would restore it, and
// starting without it is the silent-drop failure #1249 refuses. The expected
// env is derived from the readable base and the profile's own env choices —
// including a valid pending profile override — independently of the old
// settings, so a projection stale against it cannot certify itself — and once
// the expectation is established, neither can a comparison that fails to run.
// When the base cannot be read to establish the expectation at all, the
// fallback keeps its old behavior; a stale or unprovable expectation refuses
// with 4.
func fallbackOrRefuse(o *options, stderr io.Writer) int {
	if o.command != "materialize" {
		return 1
	}
	profileDir := o.profileDir
	kept := false
	_ = catch(func() { kept = carriesPolicy(profileDir, readPolicyFn(profileDir)) })
	if !kept {
		fmt.Fprintf(stderr, "settings-compose: %s: the settings generated last time do not carry this policy\n",
			join(profileDir, policyFile))
		return 3
	}
	var msg string
	established := false
	var inherited []string
	fail := catch(func() {
		// The expectation is what this machine sets, never what the launch
		// renders for itself, and it reads the base and policy raw — not the
		// production merge the failed projection just came out of. A readable
		// base that establishes an inherited key binds the fallback from here
		// on: a comparison that cannot run proves nothing, and proving
		// nothing is refusing.
		envIn := inheritedEnv(profileDir, o.canonical)
		baseWant := expectedEnv(envIn, nil, nil, profile.SetOf(o.strip), profile.SetOf(o.mapping))
		established = baseWant.Len() > 0
		inherited = baseWant.Keys()
		_, current := readCurrent(join(profileDir, GeneratedFile))
		// Read-only capture: an edit pending in the generated file carries the
		// same meaning as it would on a successful projection, which folds it
		// into the layer before building. The failure path settles and saves
		// nothing.
		layer := capture(profileDir, current, canonicalFor(profileDir, o.canonical), profile.SetOf(o.mapping))
		want := expectedEnv(envIn, layer, nil, profile.SetOf(o.strip), profile.SetOf(o.mapping))
		if want.Len() == 0 {
			return
		}
		var genEnv *obj
		if current != nil {
			genEnv, _ = getPath(current, []string{"env"}).(*obj)
		}
		if missing, changed := envGaps(want, genEnv); len(missing)+len(changed) > 0 {
			msg = fmt.Sprintf("%s: the settings generated last time no longer carry this machine's env (%s); rerun the projection: settings-compose materialize %s --canonical %s",
				join(profileDir, GeneratedFile), gapList(missing, changed, nil), profileDir, o.canonical)
		}
	})
	if msg == "" && fail != nil && established {
		msg = fmt.Sprintf("%s: cannot prove the settings generated last time carry this machine's env (inherited: %s; %s); rerun the projection: settings-compose materialize %s --canonical %s",
			join(profileDir, GeneratedFile), strings.Join(inherited, ", "), fail.msg, profileDir, o.canonical)
	}
	if msg != "" {
		fmt.Fprintf(stderr, "settings-compose: %s\n", msg)
		return 4
	}
	return 1
}

type options struct {
	command    string
	profileDir string
	canonical  string
	generated  string
	saved      string
	strip      []string
	mapping    []string
	acw        *string
	usageHook  string
}

func usage(stderr io.Writer, msg string) int {
	fmt.Fprintln(stderr, "usage: settings-compose [-h] {materialize,fold,check-env} ...")
	fmt.Fprintf(stderr, "settings-compose: error: %s\n", msg)
	return 2
}

// parseArgs is a small argparse: --opt value, --opt=value, unique prefixes.
func parseArgs(args []string) (*options, string) {
	if len(args) == 0 {
		return nil, "the following arguments are required: command"
	}
	o := &options{command: args[0], saved: "{}"}
	o.canonical = pyPath(join(paths.ClaudeHome(), GeneratedFile))
	flags := []string{"--canonical", "--mapping", "--usage-hook"}
	switch o.command {
	case "materialize":
		flags = append(flags, "--saved", "--strip", "--acw")
	case "fold":
	case "check-env":
		flags = append(flags, "--saved", "--strip", "--generated")
	default:
		return nil, fmt.Sprintf("argument command: invalid choice: '%s' (choose from 'materialize', 'fold', 'check-env')", o.command)
	}
	var positionals []string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if a == "--" {
			positionals = append(positionals, rest[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") || len(a) == 2 {
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				if a == "-h" {
					return nil, "help"
				}
				if _, err := strconv.ParseFloat(a, 64); err != nil {
					return nil, fmt.Sprintf("unrecognized arguments: %s", a)
				}
			}
			positionals = append(positionals, a)
			continue
		}
		name, val, hasVal := strings.Cut(a, "=")
		match := argparse.Matches(name, flags)
		if len(match) != 1 {
			if name == "--help" {
				return nil, "help"
			}
			return nil, fmt.Sprintf("unrecognized arguments: %s", a)
		}
		name = match[0]
		if !hasVal {
			if i+1 >= len(rest) || argparse.OptionLike(rest[i+1]) {
				return nil, fmt.Sprintf("argument %s: expected one argument", name)
			}
			i++
			val = rest[i]
		}
		switch name {
		case "--canonical":
			o.canonical = pyPath(val)
		case "--generated":
			o.generated = pyPath(val)
		case "--saved":
			o.saved = val
		case "--strip":
			o.strip = append(o.strip, val)
		case "--mapping":
			o.mapping = append(o.mapping, val)
		case "--acw":
			v := val
			o.acw = &v
		case "--usage-hook":
			o.usageHook = val
		}
	}
	if len(positionals) < 1 {
		return nil, "the following arguments are required: profile_dir"
	}
	if len(positionals) > 1 {
		return nil, fmt.Sprintf("unrecognized arguments: %s", strings.Join(positionals[1:], " "))
	}
	o.profileDir = pyPath(positionals[0])
	return o, ""
}

// Main runs `settings-compose <materialize|fold|check-env> ...` and returns its
// exit code.
func Main(args []string, stderr io.Writer) int {
	return MainWithLive(args, stderr, nil)
}

// MainWithLive is Main with the descriptor this process already holds for the
// profile's live lock (nil when it holds none), so a projection or fold run
// inside a launch upgrades the launch's own lock instead of waiting on it
// (#939).
func MainWithLive(args []string, stderr io.Writer, live *os.File) int {
	o, bad := parseArgs(args)
	if bad == "help" {
		fmt.Fprintln(stderr, "usage: settings-compose [-h] {materialize,fold,check-env} ...")
		return 0
	}
	if bad != "" {
		return usage(stderr, bad)
	}
	code := 0
	fail := catch(func() {
		if o.command == "fold" {
			foldOnly(o.profileDir, o.canonical, profile.SetOf(o.mapping), live, nil)
			return
		}
		savedV, err := ordjson.Parse([]byte(o.saved))
		if err != nil {
			valueFail("--saved: %s", err)
		}
		saved, ok := savedV.(*obj)
		if !ok {
			valueFail("--saved must be a JSON object")
		}
		if o.command == "check-env" {
			code = checkEnv(o.profileDir, o.canonical, o.generated, saved, profile.SetOf(o.strip), profile.SetOf(o.mapping), stderr)
			return
		}
		if o.acw != nil && *o.acw != "none" && !ordjson.IsDigits(*o.acw) {
			valueFail("--acw must be a token count or none")
		}
		materialize(o.profileDir, o.canonical, saved, profile.SetOf(o.strip), profile.SetOf(o.mapping), o.acw, o.usageHook, live)
	})
	if fail == nil {
		return code
	}
	fmt.Fprintf(stderr, "settings-compose: %s\n", fail.msg)
	if fail.policy {
		return 3
	}
	return fallbackOrRefuse(o, stderr)
}

// MergedView is what settings.json would hold for these layers, canon first: the
// merge plus every layer's tombstones, except a shared policy's, with every
// inherited env key kept whatever a layer's older tombstone asked for (#1249).
// An unreadable or non-object layer is skipped; every file is read the way the
// projection reads it, a BOM and all. It is the one reading of the layers other
// readers share.
func MergedView(paths []string) *ordjson.Obj {
	data := ordjson.New()
	if catch(func() {
		for _, path := range paths {
			var layer *obj
			if catch(func() { layer = load(path) }) != nil || layer == nil {
				continue
			}
			data = mergeLayered(data, layer, filepath.Base(path) != policyFile)
		}
	}) != nil {
		return ordjson.New() // a layer too malformed to merge reads as no settings at all
	}
	return data
}

// ProfileLayer is the file a profile's own settings are edited in: LayerFile
// once the profile is composed (its layer or its base exists, even as a
// dangling link, which compose refuses rather than skips), else the
// GeneratedFile a first run has not split yet.
func ProfileLayer(profileDir string) string {
	for _, name := range []string{LayerFile, BaseFile} {
		if paths.Lexists(join(profileDir, name)) {
			return join(profileDir, LayerFile)
		}
	}
	return join(profileDir, GeneratedFile)
}
