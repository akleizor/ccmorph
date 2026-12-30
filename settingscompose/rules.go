package settingscompose

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/budget"
)

type (
	value = any
	obj   = ordjson.Obj
)

// Files read or written by the composer and profile link layer.
const (
	GeneratedFile = "settings.json"
	LocalFile     = "settings.local.json"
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
		return permissionRule(path)
	case "env":
		return envRule(path, mapping, strip)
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

func permissionRule(path []string) pathRule {
	if len(path) == 1 {
		return noTombstone
	}
	switch path[1] {
	case "deny":
		if len(path) == 2 {
			return noTombstone | unionList
		}
		return noTombstone
	case "allow", "ask":
		return noTombstone
	}
	return 0
}

func envRule(path []string, mapping, strip map[string]bool) pathRule {
	if len(path) != 2 {
		return 0
	}
	key := path[1]
	mapped, present := mapping[key]
	_, stripped := strip[key]
	proxy := slices.Contains(profile.SessionProxyEnv(), key)
	model := key == "ANTHROPIC_MODEL" || key == "CLAUDE_CODE_EFFORT_LEVEL"
	var rule pathRule
	if mapped || proxy || model {
		rule |= noFold
	}
	if present || model {
		rule |= stripBeforeSaved
	}
	if stripped || proxy || slices.Contains(budget.TicketBudgetEnv(), key) {
		rule |= stripAfterSaved
	}
	return rule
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

func getObj(o *obj, k string) value {
	v, _ := o.Get(k)
	return v
}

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
