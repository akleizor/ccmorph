package settingscompose

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

type hookIdentity struct{ matcher, command value }

func identity(group, hook *obj) hookIdentity {
	return hookIdentity{orDefault(group, "matcher", ""), getObj(hook, "command")}
}

func groupItems(group *obj) []any { return asList(orDefault(group, "hooks", []any{})) }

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

type foldWalker struct {
	layer     *obj
	canonical *obj
	mapping   map[string]bool
	unset     [][]string
}

func mergedKeys(b, c *obj) []string {
	keys := b.Keys()
	for _, k := range c.Keys() {
		if !b.Has(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func (fw *foldWalker) applyDiff(here []string, rule pathRule, before, after value) {
	bo, bok := before.(*obj)
	ao, aok := after.(*obj)
	switch {
	// A generated status line has no inherited type; save the whole edit.
	case bok && aok && !(rule&projectedStatus != 0 && isProjectedLine(before)):
		fw.walk(bo, ao, here)
	case after == missing:
		editPath(fw.layer, here, missing)
		if getPath(fw.canonical, here) != missing || rule&projectedStatus != 0 {
			fw.unset = append(fw.unset, slices.Clone(here))
		}
	default:
		if rules, ok := after.([]any); ok && rule&unionList != 0 {
			after = ownListItems(getPath(fw.canonical, here), rules)
		}
		editPath(fw.layer, here, after)
		fw.unset = slices.DeleteFunc(fw.unset, func(p []string) bool { return hasPrefix(p, here) })
	}
}

func ownListItems(canonVal value, rules []any) []any {
	canon, _ := canonVal.([]any)
	own := []any{}
	for _, r := range rules {
		if !containsValue(canon, r) {
			own = append(own, r)
		}
	}
	return own
}

func (fw *foldWalker) walk(b, c *obj, path []string) {
	for _, key := range mergedKeys(b, c) {
		here := append(path, key)
		rule := ruleFor(here, fw.mapping, nil)
		if rule&noFold != 0 {
			continue
		}
		before, after := orDefault(b, key, missing), orDefault(c, key, missing)
		if ordjson.Equal(before, after) {
			continue
		}
		fw.applyDiff(here, rule, before, after)
	}
}

// fold walks the old keys first, then new keys in their on-disk order.
func fold(base, current, layerIn, canonical *obj, mapping map[string]bool) *obj {
	layer := clone(layerIn)
	fw := foldWalker{layer: layer, canonical: canonical, mapping: mapping, unset: tombstones(layer)}
	fw.walk(base, current, nil) // the entire hooks subtree is excluded by ruleFor
	setTombstones(layer, fw.unset)
	return layer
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
