package ctxwindow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/akleizor/ccmorph/util/paths"
)

var routeFields = []string{"type", "base_url", "provider", "adapter", "api_key", "token"}

// Env keys that choose which model answers, not where requests go.
var modelChoiceEnv = regexp.MustCompile(`^(?:env\.ANTHROPIC_(?:DEFAULT_[A-Z]+_MODEL(?:_NAME|_DESCRIPTION)?|SMALL_FAST_MODEL|MODEL))$`)

// DiscoveredPath is where a conf's discovered windows are kept:
// profiles/<name>/models.json beside it, so rm and mv carry it with the profile.
func DiscoveredPath(conf string) string {
	dir, name := filepath.Split(conf)
	return filepath.Join(dir, "profiles", strings.TrimSuffix(name, ".conf"), "models.json")
}

// RouteFingerprint hashes the fields that decide where requests go.
func RouteFingerprint(fields map[string]string) string {
	route := map[string]string{}
	for _, k := range routeFields {
		route[k] = fields[k]
	}
	for k, v := range fields {
		if strings.HasPrefix(k, "env.ANTHROPIC_") && !modelChoiceEnv.MatchString(k) {
			route[k] = v
		}
	}
	// The digest is stored beside every discovered window; these exact bytes keep
	// already-stored routes valid.
	var doc strings.Builder
	doc.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(route)) {
		if i > 0 {
			doc.WriteString(", ")
		}
		doc.WriteString(asciiJSON(k) + ": " + asciiJSON(route[k]))
	}
	doc.WriteByte('}')
	sum := sha256.Sum256([]byte(doc.String()))
	return hex.EncodeToString(sum[:])
}

// asciiJSON is a JSON string with every non-ASCII character escaped.
func asciiJSON(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	var out strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		if r < 0x80 {
			out.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&out, "\\u%04x", u)
		}
	}
	return out.String()
}

// discoveredDoc verifies the sidecar route. Tests count parses through this seam.
var discoveredDoc = func(fields map[string]string) obj {
	doc := parseDict([]byte(fields["context_discovered"]))
	if doc != nil && doc["route"] == RouteFingerprint(fields) {
		return doc
	}
	return nil
}

// DiscoveredValues is the route-bound window table, in stored order.
func DiscoveredValues(fields map[string]string) map[string]int64 {
	return valuesOf(discoveredDoc(fields))
}

// valuesOf is the route-bound window table from an already-parsed doc.
func valuesOf(doc obj) map[string]int64 {
	out := map[string]int64{}
	models := asObj(doc["models"])
	for k, v := range models {
		if n, ok := asPosInt(v); ok && ValidModel(k) {
			out[k] = n
		}
	}
	return out
}

// sourcesOf is the provenance table from an already-parsed doc.
func sourcesOf(doc obj) map[string]obj {
	out := map[string]obj{}
	sources := asObj(doc["sources"])
	for k, v := range sources {
		entry, ok := v.(obj)
		if !ok || !ValidModel(k) {
			continue
		}
		if _, ok := entry["source"].(string); ok {
			out[k] = entry
		}
	}
	return out
}

// missesOf is the miss table from an already-parsed doc.
func missesOf(doc obj) map[string]string {
	out := map[string]string{}
	misses := asObj(doc["misses"])
	for k, v := range misses {
		if day, ok := v.(string); ok && ValidModel(k) {
			out[k] = day
		}
	}
	return out
}

// Discovered is a conf's discovered record as one parse reads it (GH-561).
type Discovered struct {
	Values  map[string]int64
	Sources map[string]obj
	Misses  map[string]string
}

// ParseDiscovered is the three tables of one parse of fields' discovered record.
func ParseDiscovered(fields map[string]string) Discovered {
	doc := discoveredDoc(fields)
	return Discovered{Values: valuesOf(doc), Sources: sourcesOf(doc), Misses: missesOf(doc)}
}

// RouteKnown reports whether d.Values carries model directly or through a glob
// pattern after mapping through fields' model_map.
func (d Discovered) RouteKnown(fields map[string]string, model string) bool {
	_, found := windowKey(d.Values, mappedTargetFromFields(fields, model))
	return found
}

// RouteKnown checks whether the served model has a route-bound size.
func RouteKnown(fields map[string]string, model string) bool {
	return Discovered{Values: DiscoveredValues(fields)}.RouteKnown(fields, model)
}

// SaveDiscovered merges route-bound sizes, provenance and misses, or returns
// false if the profile no longer matches expected. An unsourced overwrite
// retires the saved catalogue tag.
func SaveDiscovered(profile string, values map[string]int64, expected *Identity, overwrite bool,
	sources map[string]obj, misses map[string]string) (bool, error) {
	return SaveDiscoveredCtx(context.Background(), profile, values, expected, overwrite, sources, misses)
}

// SaveDiscoveredCtx also bounds lock acquisition and skips writes on cancellation.
func SaveDiscoveredCtx(ctx context.Context, profile string, values map[string]int64, expected *Identity, overwrite bool,
	sources map[string]obj, misses map[string]string) (saved bool, err error) {
	if expected == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, nil
	}
	ran, err := ProfileLockCtx(ctx, profile, func() error {
		// The deadline can land between taking the lock and this callback, or
		// while the record is being merged: either way the pass asked for no
		// write past ctx.Done (#775).
		if ctx.Err() != nil {
			return nil
		}
		// One read of the profile carries the identity to check, the fields to
		// merge and the text to rewrite (GH-485).
		snap, serr := profileSnapshot(profile)
		if snap == nil || *snap.ID != *expected {
			return nil
		}
		if serr != nil {
			return serr
		}
		path, err := ProfilePath(profile)
		if err != nil {
			return err
		}
		fields := snap.Fields
		previous := ParseDiscovered(fields)
		for model, value := range values {
			if !ValidModel(model) || value <= 0 {
				continue
			}
			_, hadValue := previous.Values[model]
			if overwrite || !hadValue {
				previous.Values[model] = value
			}
			tag, supplied := sources[model]
			if _, hadTag := previous.Sources[model]; supplied && (overwrite || !hadTag) {
				previous.Sources[model] = tag
			} else if overwrite && !supplied {
				delete(previous.Sources, model)
			}
		}
		maps.Copy(previous.Misses, misses)
		maps.DeleteFunc(previous.Sources, func(model string, _ obj) bool {
			_, keep := previous.Values[model]
			return !keep
		})
		for model := range previous.Values {
			delete(previous.Misses, model)
		}
		record := obj{"route": RouteFingerprint(fields), "models": previous.Values}
		if len(previous.Sources) > 0 {
			record["sources"] = previous.Sources
		}
		if len(previous.Misses) > 0 {
			record["misses"] = previous.Misses
		}
		if ctx.Err() != nil {
			return nil // the deadline landed while merging; write nothing
		}
		saved, err = writeDiscovered(path, snap.Text, record, expected)
		return err
	})
	if err != nil || !ran {
		return false, err
	}
	return saved, nil
}

// writeDiscovered stores a sidecar and removes the legacy inline field under lock.
func writeDiscovered(conf, text string, record obj, expected *Identity) (bool, error) {
	inline := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "context_discovered=") {
			inline = true
		}
	}
	if err := writeSidecar(DiscoveredPath(conf), record, 0o700); err != nil {
		return false, err
	}
	if !inline {
		return true, nil
	}
	return replaceFields(conf, text, []Field{{Key: "context_discovered"}}, expected)
}

// Restamp rebinds conf's models.json from route old to route new, for a conf
// rewrite that changed only how the route is spelled.
func Restamp(conf, old, new string) {
	path := DiscoveredPath(conf)
	data, err := os.ReadFile(path)
	if err != nil || old == new {
		return
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil || doc["route"] != old {
		return
	}
	doc["route"] = new
	_ = writeSidecar(path, doc, 0)
}

func writeSidecar(path string, doc obj, mkdir os.FileMode) error {
	b, _ := json.MarshalIndent(doc, "", "  ")
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".models-", Data: append(b, '\n'), NoChmod: true, Mkdir: mkdir})
}
