package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// ListingHasUnsized reports whether the /v1/models listing names a chat model the
// profile (its conf file) has no size, pin or recent miss for, so the sizer is
// worth starting. A conf or listing that cannot be read says yes: the sizer
// decides.
func ListingHasUnsized(conf, listing string) bool {
	_, fields, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return true
	}
	var top map[string]any
	if json.Unmarshal([]byte(listing), &top) != nil || top == nil {
		return true
	}
	data, verdict := ctxwindow.ListingShape(top)
	if verdict == ctxwindow.ListingNotAListing {
		// A 200 that is not a listing is a listing that cannot be read, not an
		// endpoint's empty one: the sizer decides (#767).
		return true
	}
	d := ctxwindow.ParseDiscovered(fields)
	known, misses := d.Values, d.Misses
	pins := ctxwindow.ManualValues(fields)
	for _, row := range ctxwindow.ListingRows(data) {
		s, _ := row["id"].(string)
		_, pinned := pins[s]
		_, isKnown := known[s]
		_, missed := misses[s]
		if ctxwindow.IsExcluded(fields, s) || isKnown || missed || pinned {
			continue
		}
		return true
	}
	return false
}

// EffortRow is one model's effort override.
type EffortRow struct{ Model, Effort string }

// EffortRows are the per-model effort overrides of a projected model-settings
// document (JSON), by model name.
func EffortRows(doc string) []EffortRow {
	v, err := ordjson.Parse([]byte(doc))
	d := ordjson.AsObj(v)
	if err != nil || d == nil {
		return nil
	}
	rows := ordjson.AsObj(ordjson.GetKey(d, "modelSettings"))
	if rows == nil {
		return nil
	}
	keys := rows.Keys()
	sort.Strings(keys)
	var out []EffortRow
	for _, k := range keys {
		rv, _ := rows.Get(k)
		out = append(out, EffortRow{k, ordjson.PyStr(ordjson.GetKey(ordjson.AsObj(rv), "effortLevel"))})
	}
	return out
}

// SavedProviderModels are the picker values saved in a provider's .claude.json.
func SavedProviderModels(claudeJSON string) (values []string) {
	var rows []any
	if v, err := ordjson.ReadFile(claudeJSON); err == nil {
		rows, _ = ordjson.GetKey(ordjson.AsObj(v), "additionalModelOptionsCache").([]any)
	}
	for _, r := range rows {
		if value, ok := ordjson.GetKey(ordjson.AsObj(r), "value").(string); ok && value != "" && !hasSpace(value) {
			values = append(values, value)
		}
	}
	return values
}

// ValidateSettingsFile checks that path holds a JSON object and reports why it does not.
func ValidateSettingsFile(path string) error {
	data, err := paths.ReadRegularFile(path)
	if err != nil {
		var fileErr *os.PathError
		if errors.As(err, &fileErr) {
			err = fileErr.Err
		}
		return &os.PathError{Op: "cannot read", Path: path, Err: err}
	}
	v, err := ordjson.Parse(ordjson.StripBOM(data))
	if err != nil {
		return fmt.Errorf("invalid JSON or not an object (%s); fix that file: %w", path, err)
	}
	if ordjson.AsObj(v) == nil {
		return fmt.Errorf("invalid JSON or not an object (%s); fix that file", path)
	}
	return nil
}

// UnwireStatusline drops the statusLine of the settings file at path when its
// command is one ccmorph itself once wired (one of owned).
func UnwireStatusline(path string, owned ...string) error {
	v, err := ordjson.ReadFile(path)
	if err != nil {
		return nil
	}
	doc := ordjson.AsObj(v)
	if doc == nil {
		return nil
	}
	cmd, _ := ordjson.GetKey(ordjson.AsObj(ordjson.GetKey(doc, "statusLine")), "command").(string)
	if cmd == "" || !slices.Contains(owned, cmd) {
		return nil
	}
	doc.Delete("statusLine")
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".sl.*", Data: []byte(string(ordjson.Marshal(doc, true)) + "\n"), Mode: 0o600})
}
