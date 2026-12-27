// Package settingscompose projects native settings and folds live edits back into the profile layer.
package settingscompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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

// Files read or written by the composer.
const (
	GeneratedFile = "settings.json"
	LayerFile     = "settings.profile.json"
	BaseFile      = "cache/settings.base.json"
	PolicyFile    = "settings.policy.json"
)

const (
	pendingFile = "cache/settings.base.pending.json"
	lockFile    = "cache/.settings.lock"
	backupsDir  = "backups"
	keepBackups = 10
	unsetKey    = "$ccmorphUnset"
	// A static hook: it prints this launch's advisory when the launch left one.
	adviseCommand = `[ -n "$CCMORPH_ADVISE" ] && printf "%s" "$CCMORPH_ADVISE" || true`
	// The first release read the advisory from a file; its entry may still sit in a profile's settings.
	adviseCommandV1 = `f="$CCMORPH_ADVISE_FILE"; [ -n "$f" ] && [ -f "$f" ] && cat "$f" || true`
	// Legacy profile-notice SessionStart hook; kept only so isAdvise strips it
	// from existing profiles without folding it into settings.profile.json.
	noticeCommand = `[ -n "$CCMORPH_PROFILE" ] && printf '{"systemMessage":"ccmorph profile: %s"}' "$CCMORPH_PROFILE" || true`
)

const statusLineKey = "statusLine"

type pathRule uint8

const (
	noFold pathRule = 1 << iota
	noTombstone
	appendList
	unionList
	stripBeforeSaved
	stripAfterSaved
	restoreCanonical
	projectedStatus
)

var topRules = map[string]pathRule{
	"model":             noFold | stripBeforeSaved,
	"effortLevel":       noFold | stripBeforeSaved,
	"availableModels":   noFold,
	"modelPicker":       noFold,
	"cleanupPeriodDays": restoreCanonical,
	statusLineKey:       projectedStatus,
}

// ruleFor keeps fold ownership separate from what each projection pass strips.
func ruleFor(path []string, mapping, strip map[string]bool) pathRule {
	if len(path) == 0 {
		return 0
	}
	switch path[0] {
	case "hooks":
		return noFold | noTombstone | appendList
	case "permissions":
		if len(path) == 1 {
			return noTombstone
		}
		switch path[1] {
		case "deny", "allow", "ask":
			if len(path) == 2 && path[1] == "deny" {
				return noTombstone | unionList
			}
			return noTombstone
		}
	case "env":
		if len(path) != 2 {
			return 0
		}
		key := path[1]
		mapped, present := mapping[key]
		_, stripped := strip[key]
		proxy := slices.Contains(profile.SessionProxyEnv, key)
		model := key == "ANTHROPIC_MODEL" || key == "CLAUDE_CODE_EFFORT_LEVEL"
		var rule pathRule
		if mapped || proxy || model {
			rule |= noFold
		}
		if present || model {
			rule |= stripBeforeSaved
		}
		if stripped || proxy || slices.Contains(profile.TicketBudgetEnv, key) {
			rule |= stripAfterSaved
		}
		return rule
	case "modelSettings":
		if len(path) == 3 && path[2] == "effortLevel" {
			return noFold | stripBeforeSaved
		}
	}
	if len(path) == 1 {
		return topRules[path[0]]
	}
	return 0
}

// failure is recovered at the CLI boundary; policy failures forbid fallback.
type failure struct {
	policy bool
	msg    string
}

func (f *failure) Error() string { return f.msg }

func require(err error) {
	if err != nil {
		valueFail("%s", err)
	}
}

func valueFail(format string, a ...any)  { fail(false, format, a...) }
func policyFail(format string, a ...any) { fail(true, format, a...) }
func fail(policy bool, format string, a ...any) {
	panic(&failure{policy: policy, msg: fmt.Sprintf(format, a...)})
}

// catch converts even unexpected panics into a launch failure.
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

func decode(data []byte, context, rootError string, policy bool) *obj {
	v, err := ordjson.Parse(data)
	if err != nil {
		fail(policy, "%s%s", context, err)
	}
	o, ok := v.(*obj)
	if !ok {
		fail(policy, "%s", rootError)
	}
	return o
}

func load(path string) *obj {
	_, doc := readCurrent(path)
	if doc == nil {
		return ordjson.New()
	}
	return doc
}

func readPolicy(profileDir string) *obj {
	policy := join(profileDir, PolicyFile)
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
	doc := decode(ordjson.StripBOM(b), policy+": ", policy+": root is not a JSON object", true)

	doc.Delete(unsetKey) // tombstones belong to profile layers, not to a shared policy
	return doc
}

func canonicalFor(profileDir, canonicalPath string) *obj {
	doc := readPolicyFn(profileDir)
	base := load(canonicalPath)
	mergeInto(base, doc, nil)
	return base
}

func readBytes(path string) []byte {
	b, err := readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		require(err)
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
	require(paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".settings.", Data: data, Mode: 0o600, Mkdir: 0o777}))
}

func promote(profileDir string) {
	require(os.Rename(join(profileDir, pendingFile), join(profileDir, BaseFile)))
}

// settle only promotes a pending base if the live file reached disk too.
func settle(profileDir string) {
	pending := join(profileDir, pendingFile)
	if data := readBytes(pending); data != nil {
		if bytes.Equal(readBytes(join(profileDir, GeneratedFile)), data) {
			promote(profileDir)
		} else {
			require(os.Remove(pending))
		}
	}
}

func saveBase(profileDir string, data, cur []byte) {
	data = ordjson.StripBOM(data)
	if cur == nil {
		cur = readBytes(join(profileDir, BaseFile))
	}
	if cur == nil || !bytes.Equal(cur, data) {
		writeBytes(join(profileDir, BaseFile), data)
	}
}

func getObj(o *obj, k string) value {
	v, _ := o.Get(k)
	return v
}

func withoutInheritedHooks(layerIn, canonical *obj) *obj {
	layer := clone(layerIn)
	if h := getObj(layer, "hooks"); ordjson.Truthy(h) {
		hooks := asObj(h, "items")
		var canon *obj
		if h := getObj(canonical, "hooks"); ordjson.Truthy(h) {
			canon = asObj(h, "get")
		}
		for _, event := range hooks.Keys() {
			entries := asList(getObj(hooks, event))
			var inherited []hookIdentity
			if canon != nil && canon.Has(event) {
				for _, entry := range asList(getObj(canon, event)) {
					group := asObj(entry, "get")
					for _, hook := range groupItems(group) {
						inherited = append(inherited, identity(group, asObj(hook, "get")))
					}
				}
			}
			var kept []any
			for _, entry := range entries {
				group := asObj(entry, "get")
				var keep []any
				for _, item := range groupItems(group) {
					hook := asObj(item, "get")
					id := identity(group, hook)
					if !slices.ContainsFunc(inherited, func(other hookIdentity) bool {
						return ordjson.Equal(other.matcher, id.matcher) && ordjson.Equal(other.command, id.command)
					}) {
						keep = append(keep, hook)
					}
				}
				if len(keep) != 0 {
					group.Set("hooks", keep) // layer is already a deep clone
					kept = append(kept, group)
				}
			}
			setHookEntries(hooks, event, kept)
		}
	}
	if !ordjson.Truthy(getObj(layer, "hooks")) {
		layer.Delete("hooks")
	}
	return layer
}

type hookIdentity struct{ matcher, command value }

func identity(group, hook *obj) hookIdentity {
	return hookIdentity{orDefault(group, "matcher", ""), getObj(hook, "command")}
}

func groupItems(group *obj) []any { return asList(orDefault(group, "hooks", []any{})) }

func orDefault(o *obj, k string, d value) value {
	if v, ok := o.Get(k); ok {
		return v
	}
	return d
}

func hasPrefix(p, prefix []string) bool {
	return len(p) >= len(prefix) && slices.Equal(p[:len(prefix)], prefix)
}

func containsValue(list []any, v value) bool {
	return slices.ContainsFunc(list, func(item any) bool { return ordjson.Equal(v, item) })
}

func clone(doc *obj) *obj { return ordjson.Clone(doc).(*obj) }

func merge(base, override *obj) *obj {
	result := clone(base)
	mergeInto(result, override, nil)
	return result
}

func mergeInto(result, override *obj, path []string) {
	for _, key := range override.Keys() {
		v, existing := getObj(override, key), getObj(result, key)
		here := append(path, key)
		if vo, ok := v.(*obj); ok {
			if eo, ok := existing.(*obj); ok {
				mergeInto(eo, vo, here)
				continue
			}
		}
		if vl, ok := v.([]any); ok {
			if el, ok := existing.([]any); ok {
				rule := ruleFor(here, nil, nil)
				switch {
				case rule&appendList != 0 && len(here) > 1:
					result.Set(key, append(slices.Clone(el), ordjson.Clone(vl).([]any)...))
					continue
				case rule&unionList != 0:
					out := slices.Clone(el)
					for _, item := range vl {
						if !containsValue(el, item) {
							out = append(out, ordjson.Clone(item))
						}
					}
					result.Set(key, out)
					continue
				}
			}
		}
		result.Set(key, ordjson.Clone(v))
	}
}

const (
	shSafeChars  = `A-Za-z0-9_./`
	shSafeWord   = `[` + shSafeChars + `-]+`
	shQuotedWord = `'(?:[^']|'\\'')*'`
	// Recognize legacy bare $HOME and ~ as well as what shQuote writes (#638).
	usageWord     = `(?:[` + shSafeChars + `~$-]+|` + shQuotedWord + `)`
	usageHookMark = "usage-row"
)

var (
	shSafe         = regexp.MustCompile(`^` + shSafeWord + `$`)
	usageCommandRE = regexp.MustCompile(`^(` + usageWord + `) ` + usageHookMark + ` --profile ` + usageWord + ` --pricing ` + usageWord + `$`)
)

func shQuote(s string) string {
	if shSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// UsageHookCommand builds the exact command the composer recognizes as its usage writer.
func UsageHookCommand(corePath, profile, pricing string) string {
	return shQuote(corePath) + " " + usageHookMark + " --profile " + shQuote(profile) + " --pricing " + shQuote(pricing)
}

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

func hookCommand(entry value, match func(string) bool) string {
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
			if c, ok := getObj(ho, "command").(string); ok && match(c) {
				return c
			}
		}
	}
	return ""
}

func isUsageHook(entry value) bool { return hookCommand(entry, isUsageCommand) != "" }

func isAdvise(entry value) bool {
	return hookCommand(entry, func(c string) bool {
		return c == adviseCommand || c == adviseCommandV1 || c == noticeCommand
	}) != ""
}

// LiveUsageHook returns a profile's existing usage writer for a launch with no installed core (#987).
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
			if c := hookCommand(e, isUsageCommand); c != "" {
				return c
			}
		}
	}
	return ""
}

// SessionStart sets the cursor, Stop reads flushed rows, SessionEnd drains the last row.
var usageEvents = []string{"SessionStart", "Stop", "SessionEnd"}

func stripHooks(doc *obj, events []string, drop func(value) bool) {
	hooks, ok := getObj(doc, "hooks").(*obj)
	if !ok {
		return
	}
	for _, event := range events {
		entries, ok := getObj(hooks, event).([]any)
		if !ok {
			continue
		}
		var kept []any
		for _, e := range entries {
			if !drop(e) {
				kept = append(kept, e)
			}
		}
		setHookEntries(hooks, event, kept)
	}

	if hooks.Len() == 0 {
		doc.Delete("hooks")
	}
}

func setHookEntries(hooks *obj, event string, entries []any) {
	if len(entries) == 0 {
		hooks.Delete(event)
	} else {
		hooks.Set(event, entries)
	}
}

func withoutManagedHooks(docIn *obj) *obj {
	doc := clone(docIn)
	stripHooks(doc, []string{"SessionStart"}, isAdvise)
	stripHooks(doc, usageEvents, isUsageHook)
	return doc
}

// addUsage replaces any prior usage hook on doc in place, adding command after
// any user-defined hooks when non-empty.
func addUsage(doc *obj, command string) {
	stripHooks(doc, usageEvents, isUsageHook)
	if command == "" {
		return
	}
	hooks := ensureObject(doc, "hooks")
	for _, event := range usageEvents {
		entries, _ := getObj(hooks, event).([]any)
		appendHook(hooks, event, entries, command)
	}
}

func appendHook(hooks *obj, event string, entries []any, command string) {
	hook := ordjson.New()
	hook.Set("type", "command")
	hook.Set("command", command)
	entry := ordjson.New()
	entry.Set("hooks", []any{hook})
	hooks.Set(event, append(entries, entry))
}

func getPath(node value, path []string) value {
	for _, key := range path {
		o, ok := node.(*obj)
		if !ok {
			return missing
		}
		node = orDefault(o, key, missing)
	}
	return node
}

func ensureObject(doc *obj, key string) *obj {
	if o, ok := getObj(doc, key).(*obj); ok {
		return o
	}
	o := ordjson.New()
	doc.Set(key, o)
	return o
}

// editPath takes missing as deletion and creates parents only for writes.
func editPath(doc *obj, path []string, v value) {
	parents, key := path[:len(path)-1], path[len(path)-1]
	if v == missing {
		if node, ok := getPath(doc, parents).(*obj); ok {
			node.Delete(key)
		}
		return
	}
	for _, k := range parents {
		doc = ensureObject(doc, k)
	}
	doc.Set(key, ordjson.Clone(v))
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
			out.Set(k, getObj(layer, k))
		}
	}
	return out
}

func applyTombstones(doc *obj, tombs [][]string) {
	for _, p := range tombs {
		if ruleFor(p, nil, nil)&noTombstone == 0 {
			editPath(doc, p, missing)
		}
	}
}

func setTombstones(layer *obj, paths [][]string) {
	slices.SortFunc(paths, slices.Compare[[]string])
	paths = slices.CompactFunc(paths, slices.Equal[[]string])
	if len(paths) == 0 {
		layer.Delete(unsetKey)
		return
	}
	out := make([]any, len(paths))
	for i, p := range paths {
		keys := make([]any, len(p))
		for j, k := range p {
			keys[j] = k
		}
		out[i] = keys
	}
	layer.Set(unsetKey, out)
}

// fold walks the old keys first, then new keys in their on-disk order.
func fold(base, current, layerIn, canonical *obj, mapping map[string]bool) *obj {
	layer := clone(layerIn)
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
			here := append(path, key)
			rule := ruleFor(here, mapping, nil)
			if rule&noFold != 0 {
				continue
			}
			before, after := orDefault(b, key, missing), orDefault(c, key, missing)
			if ordjson.Equal(before, after) {
				continue
			}
			bo, bok := before.(*obj)
			ao, aok := after.(*obj)
			switch {
			// A generated status line has no inherited type; save the whole edit.
			case bok && aok && !(rule&projectedStatus != 0 && isProjectedLine(before)):
				walk(bo, ao, here)
			case after == missing:
				editPath(layer, here, missing)
				if getPath(canonical, here) != missing || rule&projectedStatus != 0 {
					unset = append(unset, slices.Clone(here))
				}
			default:
				if rules, ok := after.([]any); ok && rule&unionList != 0 {
					canon, _ := getPath(canonical, here).([]any)
					own := []any{}
					for _, r := range rules {
						if !containsValue(canon, r) {
							own = append(own, r)
						}
					}
					after = own
				}
				editPath(layer, here, after)
				unset = slices.DeleteFunc(unset, func(p []string) bool { return hasPrefix(p, here) })
			}
		}
	}
	walk(base, current, nil) // the entire hooks subtree is excluded by ruleFor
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

// ModelACWValid reports whether v is a per-model modelSettings.<m>.autoCompactWindow
// value Claude Code honours: "auto" or an integer of at least 100,000 tokens.
func ModelACWValid(v value) bool {
	if s, ok := v.(string); ok {
		return s == "auto"
	}
	_, ok := ModelACWTokens(v)
	return ok
}

// ModelACWTokens returns the integer token count of a valid numeric per-model
// autoCompactWindow (>= 100,000).
func ModelACWTokens(v value) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || f != math.Trunc(f) || f < 100_000 || f > 1e10 {
		return 0, false
	}
	return int64(f), true
}

// statusLineFor names the profile in the default line; only a valid name can be quoted here.
func statusLineFor(name string) *obj {
	if !profile.ValidName(name) {
		return nil
	}
	line := ordjson.New()
	line.Set("type", "command")
	line.Set("command", "printf 'profile: "+name+"'")
	return line
}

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

func stripKeys(doc *obj, prefix []string, pass pathRule, mapping, strip map[string]bool) {
	for _, key := range doc.Keys() {
		if ruleFor(append(prefix, key), mapping, strip)&pass != 0 {
			doc.Delete(key)
		}
	}
}

func build(profileName string, canonical, layerIn, saved *obj, strip, mapping map[string]bool, acw *int64, modelACW map[string]int64, usageHook string) *obj {
	layer := withoutInheritedHooks(layerIn, canonical)
	data := merge(canonical, withoutTombstones(layer))
	tombs := tombstones(layer)
	applyTombstones(data, tombs)
	stripKeys(data, nil, stripBeforeSaved, mapping, strip)
	if ms := getObj(data, "modelSettings"); ordjson.Truthy(ms) {
		models := asObj(ms, "values")
		for _, model := range models.Keys() {
			if row, ok := getObj(models, model).(*obj); ok {
				stripKeys(row, []string{"modelSettings", model}, stripBeforeSaved, mapping, strip)
			}
		}
	}
	if env, ok := getObj(data, "env").(*obj); ok {
		stripKeys(env, []string{"env"}, stripBeforeSaved, mapping, strip)
	}
	mergeInto(data, saved, nil)
	// Shared history has one retention policy, from canonical alone (#185).
	for _, k := range slices.Sorted(maps.Keys(topRules)) {
		if topRules[k]&restoreCanonical != 0 {
			editPath(data, []string{k}, getPath(canonical, []string{k}))
		}
	}
	if env, ok := getObj(data, "env").(*obj); ok {
		stripKeys(env, []string{"env"}, stripAfterSaved, mapping, strip)
		if env.Len() == 0 {
			data.Delete("env")
		}
	}
	applyACW(data, acw, modelACW)
	if line := statusLineFor(profileName); line != nil && !data.Has(statusLineKey) &&
		!slices.ContainsFunc(tombs, func(p []string) bool { return ruleFor(p, nil, nil)&projectedStatus != 0 }) {
		data.Set(statusLineKey, line)
	}
	if !data.Has("hooks") {
		data.Set("hooks", ordjson.New())
	}
	if hooks, ok := getObj(data, "hooks").(*obj); ok {
		if entries, ok := orDefault(hooks, "SessionStart", []any{}).([]any); ok {
			appendHook(hooks, "SessionStart", entries, adviseCommand)
		}
	}
	addUsage(data, usageHook)
	return data
}

func applyACW(data *obj, acw *int64, modelACW map[string]int64) {
	var userTopACW int64
	if raw := getObj(data, "autoCompactWindow"); ACWValid(raw) {
		f, _ := raw.(json.Number).Float64()
		userTopACW = int64(f)
	} else if acw != nil {
		data.Set("autoCompactWindow", json.Number(strconv.FormatInt(*acw, 10)))
	}
	for _, model := range slices.Sorted(maps.Keys(modelACW)) {
		win := modelACW[model]
		// Only smaller models need a cap below an explicit top-level cap.
		if userTopACW > 0 && win >= userTopACW {
			continue
		}
		row := ensureObject(ensureObject(data, "modelSettings"), model)
		if !ModelACWValid(getObj(row, "autoCompactWindow")) {
			row.Set("autoCompactWindow", json.Number(strconv.FormatInt(win, 10)))
		}
	}
}

func backup(profileDir string, content []byte) {
	folder := join(profileDir, backupsDir)
	require(os.MkdirAll(folder, 0o777))
	now := time.Now()
	stamp := now.Format("20060102T150405") + fmt.Sprintf(".%06d", now.UnixNano()%1_000_000)
	target := join(folder, "settings."+stamp+".json")
	require(os.WriteFile(target, content, 0o666))
	require(os.Chmod(target, 0o600))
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
	require(os.MkdirAll(filepath.Dir(path), 0o777))
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		require(&fs.PathError{Op: "open", Path: path, Err: err})
	}
	defer syscall.Close(fd)
	require(syscall.Flock(fd, syscall.LOCK_EX))
	fn()
}

var errLiveBusy = errors.New("another session or launch of the profile holds its live lock")

func liveLockFor(profileDir string) string {
	return paths.LiveLockPath(filepath.Dir(profileDir), filepath.Base(profileDir))
}

// Upgrade an already-held description without waiting on our own flock (#939).
// Otherwise open the lock and wait up to paths.LockWait.
func takeLiveLock(profileDir string, held *os.File) (func(), error) {
	path := liveLockFor(profileDir)
	if held != nil {
		if upgraded, restored := paths.TryUpgradeLive(held); !upgraded {
			if !restored {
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

// capture is the profile layer with every edit made to settings.json since it was generated.
func capture(profileDir string, current, canonical *obj, mapping map[string]bool, loadBase func() *obj) *obj {
	layerPath, basePath := join(profileDir, LayerFile), join(profileDir, BaseFile)
	baseExists := paths.Exists(basePath)
	if baseExists || paths.Exists(layerPath) {
		layer := load(layerPath)
		if baseExists && current != nil {
			layer = fold(loadBase(), current, layer, canonical, mapping)
		}
		return layer
	}
	// First run: the old settings.json WAS the profile layer.
	if current == nil {
		current = ordjson.New()
	}
	return withoutInheritedHooks(withoutManagedHooks(current), canonical)
}

func readCurrent(target string) ([]byte, *obj) {
	raw := readBytes(target)
	if raw == nil {
		return nil, nil
	}
	return raw, decode(ordjson.StripBOM(raw), "", target+": root is not a JSON object", false)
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
	expected := merge(policy, withoutTombstones(layer))
	applyTombstones(expected, tombstones(layer))

	var held func(v value, here []string) bool
	held = func(v value, here []string) bool {
		if o, ok := v.(*obj); ok && o.Len() > 0 {
			for _, k := range o.Keys() {
				if !held(getObj(o, k), append(here, k)) {
					return false
				}
			}
			return true
		}
		if list, ok := v.([]any); ok && ruleFor(here, nil, nil)&(appendList|unionList) != 0 {
			generated, ok := getPath(current, here).([]any)
			if !ok {
				return false
			}
			for _, entry := range list {
				if !containsValue(generated, entry) {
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

func refuseSymlinks(profileDir string) {
	for _, name := range []string{GeneratedFile, LayerFile} {
		if paths.IsSymlink(join(profileDir, name)) {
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

// project is nil for fold-only: capture the layer and advance an existing base,
// without writing or backing up settings.json.
type project func(canonical, layer, current *obj, loadBase func() *obj) *obj

func compose(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, afterRead func(), project project) {
	refuseSymlinks(profileDir)
	release, err := takeLiveLock(profileDir, live)
	if release != nil {
		defer release()
	} else if project == nil {
		valueFail("%s: %v; the settings layer was left as it was", join(profileDir, LayerFile), err)
	}
	// A busy live lock forbids the layer write, not a policy-required projection.
	locked(profileDir, func() {
		settle(profileDir)
		target, basePath := join(profileDir, GeneratedFile), join(profileDir, BaseFile)
		for range 3 {
			raw, current := readCurrent(target)
			canonical := canonicalFor(profileDir, canonicalPath)
			var base *obj
			var baseBytes []byte
			loadBase := func() *obj {
				if base == nil {
					baseBytes, base = readCurrent(basePath)
					if base == nil {
						base = ordjson.New()
					}
				}
				return base
			}
			layer := capture(profileDir, current, canonical, mapping, loadBase)
			var next *obj
			if project != nil {
				next = project(canonical, layer, current, loadBase)
				// Do not replace a live edit that arrived while we read the inputs.
				if disk := readBytes(target); !bytes.Equal(disk, raw) || (disk == nil) != (raw == nil) {
					continue
				}
			}
			if afterRead != nil {
				afterRead()
			}
			if release != nil {
				saveLayer(profileDir, layer)
			}
			if project == nil {
				if raw != nil && paths.Exists(basePath) {
					saveBase(profileDir, raw, nil)
				}
			} else if raw != nil && ordjson.Equal(next, current) {
				saveBase(profileDir, raw, baseBytes)
			} else {
				if raw != nil {
					backup(profileDir, raw)
				}
				data := encode(next)
				writeBytes(join(profileDir, pendingFile), data)
				writeBytes(target, data)
				promote(profileDir)
			}
			return
		}
		valueFail("%s kept changing while it was being regenerated", target)
	})
}

// Fold captures live edits under the exclusive live lock. afterRead runs before
// any save, within the locked window; live is the caller's existing shared lock.
func Fold(profileDir, canonicalPath string, mapping map[string]bool, live *os.File, afterRead func()) error {
	if fail := catch(func() { compose(profileDir, canonicalPath, mapping, live, afterRead, nil) }); fail != nil {
		return errors.New(fail.msg)
	}
	return nil
}

func prevModelACW(base, current *obj) map[string]int64 {
	bms, ok := getObj(base, "modelSettings").(*obj)
	if !ok {
		return nil
	}
	cms, _ := getObj(current, "modelSettings").(*obj)
	out := map[string]int64{}
	for _, m := range bms.Keys() {
		brow, ok := getObj(bms, m).(*obj)
		if !ok {
			continue
		}
		v, ok := ModelACWTokens(getObj(brow, "autoCompactWindow"))
		if !ok {
			continue
		}
		// Do not resurrect an entry the user removed from settings.json.
		if current != nil {
			crow, ok := getObj(cms, m).(*obj)
			if !ok || !crow.Has("autoCompactWindow") {
				continue
			}
		}
		out[m] = v
	}
	return out
}

func parseModelACW(raw string) map[string]int64 {
	o := decode([]byte(raw), "--model-acw: ", "--model-acw must be a JSON object or none", false)
	out := map[string]int64{}
	for _, k := range o.Keys() {
		n, ok := ModelACWTokens(getObj(o, k))
		if !ok {
			valueFail("--model-acw: %s must be an integer >= 100000", k)
		}
		out[k] = n
	}
	return out
}

func fallbackOrRefuse(command, profileDir string, stderr io.Writer) int {
	if command != "materialize" {
		return 1
	}
	kept := false
	_ = catch(func() { kept = carriesPolicy(profileDir, readPolicyFn(profileDir)) })
	if kept {
		return 1
	}
	fmt.Fprintf(stderr, "settings-compose: %s: the settings generated last time do not carry this policy\n",
		join(profileDir, PolicyFile))
	return 3
}

type options struct {
	command    string
	profileDir string
	canonical  string
	saved      string
	strip      []string
	mapping    []string
	acw        *string
	modelACW   *string
	usageHook  string
}

const usageLine = "usage: settings-compose [-h] {materialize,fold} ..."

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
		flags = append(flags, "--saved", "--strip", "--acw", "--model-acw")
	case "fold":
	default:
		return nil, fmt.Sprintf("argument command: invalid choice: '%s' (choose from 'materialize', 'fold')", o.command)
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
			o.canonical = val
		case "--saved":
			o.saved = val
		case "--strip":
			o.strip = append(o.strip, val)
		case "--mapping":
			o.mapping = append(o.mapping, val)
		case "--acw":
			o.acw = &val
		case "--model-acw":
			o.modelACW = &val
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
	o.profileDir, o.canonical = pyPath(positionals[0]), pyPath(o.canonical)
	return o, ""
}

// Main runs `settings-compose <materialize|fold> ...` and returns its exit code.
func Main(args []string, stderr io.Writer) int {
	return MainWithLive(args, stderr, nil)
}

// MainWithLive upgrades the launch's existing lock rather than opening a second one.
func MainWithLive(args []string, stderr io.Writer, live *os.File) int {
	o, bad := parseArgs(args)
	if bad != "" {
		fmt.Fprintln(stderr, usageLine)
		if bad == "help" {
			return 0
		}
		fmt.Fprintf(stderr, "settings-compose: error: %s\n", bad)
		return 2
	}
	fail := catch(func() {
		mapping := profile.SetOf(o.mapping)
		if o.command == "fold" {
			compose(o.profileDir, o.canonical, mapping, live, nil, nil)
			return
		}
		saved := decode([]byte(o.saved), "--saved: ", "--saved must be a JSON object", false)
		var acw *int64
		if o.acw != nil && *o.acw != "none" {
			if !ordjson.IsDigits(*o.acw) {
				valueFail("--acw must be a token count or none")
			}
			n, _ := strconv.ParseInt(*o.acw, 10, 64)
			acw = &n
		}
		var modelACW map[string]int64
		if o.modelACW != nil && *o.modelACW != "none" {
			modelACW = parseModelACW(*o.modelACW)
		}
		strip := profile.SetOf(o.strip)
		compose(o.profileDir, o.canonical, mapping, live, nil, func(canonical, layer, current *obj, loadBase func() *obj) *obj {
			top, models := acw, modelACW
			if o.acw == nil {
				if prev := getObj(loadBase(), "autoCompactWindow"); ACWValid(prev) {
					f, _ := prev.(json.Number).Float64()
					n := int64(f)
					top = &n
				}
			}
			if o.modelACW == nil {
				models = prevModelACW(loadBase(), current)
			}
			return build(filepath.Base(o.profileDir), canonical, layer, saved, strip, mapping, top, models, o.usageHook)
		})
	})
	if fail == nil {
		return 0
	}
	fmt.Fprintf(stderr, "settings-compose: %s\n", fail.msg)
	if fail.policy {
		return 3
	}
	return fallbackOrRefuse(o.command, o.profileDir, stderr)
}

// MergedView merges layers in order, skipping unreadable files and policy tombstones.
func MergedView(paths []string) *ordjson.Obj {
	data := ordjson.New()
	if catch(func() {
		for _, path := range paths {
			var layer *obj
			if catch(func() {
				b, err := readFile(path)
				if err != nil {
					require(err)
				}
				v, err := ordjson.Parse(b)
				require(err)
				layer, _ = v.(*obj)
			}) != nil || layer == nil {
				continue
			}
			mergeInto(data, withoutTombstones(layer), nil)
			if filepath.Base(path) == PolicyFile {
				continue
			}
			applyTombstones(data, tombstones(layer))
		}
	}) != nil {
		return ordjson.New() // a layer too malformed to merge reads as no settings at all
	}
	return data
}

// ProfileLayer selects the layer for a composed profile, or settings.json before the first split.
func ProfileLayer(profileDir string) string {
	for _, name := range []string{LayerFile, BaseFile} {
		if paths.Lexists(join(profileDir, name)) {
			return join(profileDir, LayerFile)
		}
	}
	return join(profileDir, GeneratedFile)
}
