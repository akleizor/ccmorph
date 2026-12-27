package util

import (
	"sort"

	"github.com/akleizor/ccmorph/ordjson"
)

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
