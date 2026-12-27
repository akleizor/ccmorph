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

// discoveredDoc is the route-bound discovered record of a conf's fields: the
// sidecar JSON parsed, its route checked. A var so tests can count the parses
// a walk makes over one conf (#539).
var discoveredDoc = func(fields map[string]string) obj {
	text, ok := fields["context_discovered"]
	if !ok {
		text = "{}"
	}
	v, err := parseJSON([]byte(text))
	if err != nil {
		return nil
	}
	doc, ok := v.(obj)
	if !ok {
		return nil
	}
	if route := doc["route"]; route != RouteFingerprint(fields) {
		return nil
	}
	return doc
}

func subObj(doc obj, key string) obj {
	if doc == nil {
		return nil
	}
	v := doc[key]
	o, _ := v.(obj)
	return o
}

// DiscoveredValues is the route-bound window table, in stored order.
func DiscoveredValues(fields map[string]string) map[string]int64 {
	return valuesOf(discoveredDoc(fields))
}

// valuesOf is the route-bound window table from an already-parsed doc.
func valuesOf(doc obj) map[string]int64 {
	out := map[string]int64{}
	models := subObj(doc, "models")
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
	sources := subObj(doc, "sources")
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
	misses := subObj(doc, "misses")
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
	target := mappedTargetFromFields(fields, model)
	if _, ok := d.Values[target]; ok {
		return true
	}
	for p := range d.Values {
		if glob(target, p) {
			return true
		}
	}
	return false
}

// RouteKnown is whether the route's discovered table carries model, as itself
// or through a glob pattern, mapped to its target first. It is the judgement
// `ccmorph context`'s save form makes for a provider, whose catalogue is not
// readable with the profile's own credentials.
func RouteKnown(fields map[string]string, model string) bool {
	return Discovered{Values: DiscoveredValues(fields)}.RouteKnown(fields, model)
}

// SaveDiscovered merges values (and their provenance and misses) into the
// profile's context_discovered record. sources tags entries that came from
// something other than a declared listing or validation refusal; a value
// written without a tag retires any catalogue tag the model carried. It returns
// false when the conf changed since expected was read.
func SaveDiscovered(profile string, values map[string]int64, expected *Identity, overwrite bool,
	sources map[string]obj, misses map[string]string) (bool, error) {
	return SaveDiscoveredCtx(context.Background(), profile, values, expected, overwrite, sources, misses)
}

// SaveDiscoveredCtx is SaveDiscovered under a caller's deadline: a context
// already done writes nothing, and a deadline that lands while the profile lock
// is taken or the record is merged skips the callback's write. A lock still held
// elsewhere at ctx.Done writes nothing either. A pass cut short by its deadline
// therefore leaves the profile as it was, to retry next time (#757, #775).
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
		// All three tables share the
		// already-parsed doc, where the Discovered* wrappers would each re-run
		// discoveredDoc — three parses of the one read the save holds (#539, GH-561).
		doc := discoveredDoc(fields)
		merged := valuesOf(doc)
		mergedSources := sourcesOf(doc)
		valid := map[string]int64{}
		for m, v := range values {
			if ValidModel(m) && v > 0 {
				valid[m] = v
			}
		}
		tags := map[string]obj{}
		for m, t := range sources {
			if _, ok := valid[m]; ok {
				tags[m] = t
			}
		}
		if overwrite {
			maps.Copy(merged, valid)
			maps.Copy(mergedSources, tags)
			for m := range valid {
				if _, ok := tags[m]; !ok {
					delete(mergedSources, m) // a fresh unsourced write is a real value
				}
			}
		} else {
			maps.Copy(valid, merged) // a stored value outranks a new one
			merged = valid
			maps.Copy(tags, mergedSources)
			mergedSources = tags
		}
		record := obj{"route": RouteFingerprint(fields), "models": merged}
		kept := obj{}
		for m, t := range mergedSources {
			if _, ok := merged[m]; ok {
				kept[m] = t
			}
		}
		if len(kept) > 0 {
			record["sources"] = kept
		}
		keptMisses := obj{}
		allMisses := missesOf(doc)
		maps.Copy(allMisses, misses)
		for m, d := range allMisses {
			if _, ok := merged[m]; !ok { // any value for the model retires its miss
				keptMisses[m] = d
			}
		}
		if len(keptMisses) > 0 {
			record["misses"] = keptMisses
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

// writeDiscovered stores record as indented JSON in DiscoveredPath and drops any
// inline context_discovered line the conf still carries. The caller holds the
// profile lock, has checked expected, and passes the conf text it read.
func writeDiscovered(conf, text string, record obj, expected *Identity) (bool, error) {
	inline := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "context_discovered=") {
			inline = true
		}
	}
	target := DiscoveredPath(conf)
	b, _ := json.MarshalIndent(record, "", "  ")
	// NoChmod: the record keeps the temp's own mode, as this write always did.
	if err := paths.AtomicWrite(paths.WriteIn{Path: target, Temp: ".models-", Data: append(b, '\n'), NoChmod: true, Mkdir: 0o700}); err != nil {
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
	b, _ := json.MarshalIndent(doc, "", "  ")
	// NoChmod: the record keeps the temp's own mode, as this write always did.
	_ = paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".models-", Data: append(b, '\n'), NoChmod: true})
}
