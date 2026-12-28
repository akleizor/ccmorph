package settingscompose

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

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
