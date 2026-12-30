package ops

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// walls is the profile's probed windows, read from the conf at path without
// mutating process environment variables.
func walls(name, conf string) map[string]int64 {
	if !profile.ValidProfileName(name) {
		return nil
	}
	if conf != "" {
		return ctxwindow.LoadInputs(filepath.Clean(conf)).Windows()
	}
	return ctxwindow.LoadInputs(filepath.Join(paths.ProfileRoot(), name+".conf")).Windows()
}

// PolicyPct is the fleet context policy's autoCompactAtPercent, or ok=false when the
// file is missing, malformed or outside the schema this version understands.
func PolicyPct(path string) (int64, bool) {
	b, err := paths.ReadRegularFile(path)
	if err != nil {
		return 0, false
	}
	v, err := ordjson.Parse(b)
	if err != nil {
		return 0, false
	}
	doc := ordjson.AsObj(v)
	if doc == nil {
		return 0, false
	}
	val, has := doc.Get("autoCompactAtPercent")
	if !has {
		return 0, false
	}
	sv, _ := doc.Get("schemaVersion")
	n, isNum := val.(json.Number)
	if !ordjson.Equal(sv, json.Number("1")) || !isNum {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil || !(0 < i && i < 100) {
		return 0, false
	}
	return i, true
}

// EffectivePct is the compaction percentage in force: the profile conf's own
// value, else the one in the merged settings layers; false when none is honoured.
func EffectivePct(conf string, layers []string) (string, bool) {
	if conf != "" {
		if v, ok := enginePct(conf); ok {
			return wire.FormatG(v), true
		}
	}
	env := ordjson.AsObj(ordjson.GetKey(settingscompose.MergedView(layers), "env"))
	raw, isStr := ordjson.GetKey(env, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE").(string)
	if !isStr {
		return "", false
	}
	if v, ok := enginePct(raw); ok {
		return wire.FormatG(v), true
	}
	return "", false
}

// clampN bounds an auto-compact budget to what the engine honours, [1e5, 1e6].
func clampN(n int64) int64 { return min(max(n, 100000), 1000000) }

// EffectiveACW is the budget the engine uses, in its order. The env value is
// parsed and CLAMPED; a saved autoCompactWindow arrives already schema-checked
// (out of range was dropped); the derived value fills the gap. "" when none applies.
func EffectiveACW(env, saved, derived string) string {
	if n, ok := EngineInt(env); ok && env != "" {
		return strconv.FormatInt(clampN(n), 10)
	} else if ordjson.IsDigits(saved) {
		return saved
	}
	return derived
}

// ClampACW clamps a decimal budget to [100000, 1000000]; non-decimal values
// come back unchanged. ParseInt saturates oversized integers to MaxInt64,
// which clampN caps at 1000000.
func ClampACW(v string) string {
	if !ordjson.IsDigits(v) {
		return v
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return strconv.FormatInt(clampN(n), 10)
}

// LaunchWindow returns the one-run window facts a launch needs in a single pass
// over the profile conf and merged settings: six fields (the launched model's
// 4-field record, the route ceiling, the saved auto-compact budget) and, when
// withModelWindows is true, the per-model autoCompactWindow map (>= 100,000
// tokens) for every offered non-Claude, non-tier model plus the launched model.
// Reads the profile through the environment's state dir and MODEL_WINDOW_PROFILE_CONF.
func LaunchWindow(profile, model string, sources []string, withModelWindows bool) ([]string, map[string]int64) {
	fields := make([]string, 6)
	doc := settingscompose.MergedView(sources)
	path, pathErr := ctxwindow.ProfilePath(profile)
	var inputs *ctxwindow.Inputs
	if pathErr == nil {
		inputs = ctxwindow.LoadInputs(path)
	} else {
		inputs = ctxwindow.NewInputs(nil)
	}
	var launchedRec ctxwindow.Record
	if model != "" {
		launchedRec = inputs.Resolve(model)
		copy(fields[0:4], launchedRec.Fields())
	}
	var values map[string]int64
	if pathErr == nil {
		values = inputs.Windows()
	}
	models, _ := ordjson.GetKey(doc, "availableModels").([]any)
	best, modelWindows := offeredLaunchWindows(inputs, values, model, launchedRec, models, withModelWindows && pathErr == nil)
	if best > 0 {
		fields[4] = fmt.Sprint(best)
	}
	if v, has := doc.Get("autoCompactWindow"); has && settingscompose.ACWValid(v) {
		fields[5] = store.ACWString(v)
	}
	return fields, modelWindows
}

func offeredLaunchWindows(inputs *ctxwindow.Inputs, values map[string]int64, model string, launchedRec ctxwindow.Record, models []any, wantModelWindows bool) (int64, map[string]int64) {
	var modelWindows map[string]int64
	recordModelWindow := func(m string, rec ctxwindow.Record) {
		if !rec.Unprobed && rec.Window >= 100_000 {
			if modelWindows == nil {
				modelWindows = map[string]int64{}
			}
			modelWindows[m] = rec.Window
		}
	}
	if wantModelWindows && model != "" {
		if m := offeredWindowID(model); m != "" {
			rec := launchedRec
			if m != model {
				rec = inputs.Resolve(m)
			}
			recordModelWindow(m, rec)
		}
	}
	var best int64
	for _, mv := range models {
		raw, ok := mv.(string)
		if !ok {
			continue
		}
		m := offeredWindowID(raw)
		if m == "" {
			continue
		}
		if wantModelWindows {
			if _, done := modelWindows[m]; !done {
				recordModelWindow(m, inputs.Resolve(m))
			}
		}
		if w := values[m]; w > best {
			best = w
		}
	}
	return best, modelWindows
}

func offeredWindowID(raw string) string {
	id := modelid.CutWindowMarker(strings.TrimSpace(raw))
	if strings.HasPrefix(id, "claude-") || modelid.IsTier(id) {
		return ""
	}
	return id
}
