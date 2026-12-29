package ctxwindow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelsdev"
	"github.com/akleizor/ccmorph/util/paths"
)

type (
	obj = map[string]any
	val = any
)

const (
	canonicalCatalogueURL = "https://models.dev/models.json"
	catalogueTimeout      = listTimeout
	sourceRetrySeconds    = 600
	// Launch waits on this, so each catalogue fetch gets less than a background run does.
	launchCatalogueTimeout = 3
)

// Unresolved is the reason for a completed metadata-only lookup with no size.
const Unresolved = "no size published by the gateway, and no catalogue entry for this model id"

// probeShareDir follows CCMORPH_LIB_DIR, unlike the resolver's executable-relative shareDir.
var probeShareDir = func() string { return filepath.Join(paths.LibDir(), "..", "share") }

func asObj(v val) obj { o, _ := v.(map[string]any); return o }

// parseJSON decodes one document; numbers stay json.Number so an integer
// literal is told from a float and a big one is not rounded.
func parseJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: extra data after the document")
	}
	return v, nil
}

func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

func asStr(v val) (string, bool) { s, ok := v.(string); return s, ok }

func asPosInt(v val) (int64, bool) {
	i, ok := anyInt(v)
	return i, ok && i > 0 // shortcut: a window past int64 is dropped, none is real
}

// anyInt is `type(v) is int`.
func anyInt(v val) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// parseDict decodes JSON that must be an object; ok is false for anything else.
func parseDict(b []byte) obj {
	v, err := parseJSON(b)
	if err != nil {
		return nil
	}
	return asObj(v)
}

// ListingVerdict distinguishes the endpoint's list (even empty) from other replies.
type ListingVerdict int

const (
	// ListingNotAListing: the reply is not a JSON object, or its data is
	// absent, null or not a JSON list. It cannot tell a reader what the
	// route serves — a proxy's 200 error object, a wrapped reply, a 3xx body
	// curl -f passes through.
	ListingNotAListing ListingVerdict = iota
	// ListingConfidentlyEmpty: {"data":[]} — the endpoint's own "serves
	// nothing".
	ListingConfidentlyEmpty
	// ListingServed: a non-empty data list arrived.
	ListingServed
)

// ListingShape reads the shared reply shape from a decoded /v1/models reply.
// top is an *ordjson.Obj (that decoder) or a map[string]any (encoding/json's);
// every other top level, and any data value that is not a JSON list, is
// ListingNotAListing. rows is the data list on the two listing verdicts.
func ListingShape(top val) (rows []any, verdict ListingVerdict) {
	var data val
	switch t := top.(type) {
	case *ordjson.Obj:
		data, _ = t.Get("data")
	case map[string]any:
		data = t["data"]
	default:
		return nil, ListingNotAListing
	}
	rows, ok := data.([]any)
	if !ok {
		return nil, ListingNotAListing
	}
	if len(rows) == 0 {
		return rows, ListingConfidentlyEmpty
	}
	return rows, ListingServed
}

// ErrNotAListing is the refusal every reader returns for a reply that is not a
// listing, so the message that reaches a person has one spelling (#767).
var ErrNotAListing = errors.New("the /v1/models reply is not a listing")

// ListingShapeBody is ListingShape over a reply body, parsed the picker's way:
// a body that does not parse is no listing.
func ListingShapeBody(body string) (rows []any, verdict ListingVerdict) {
	v, err := ordjson.Parse([]byte(body))
	if err != nil {
		return nil, ListingNotAListing
	}
	return ListingShape(v)
}

// ListingRows are the chat-capable /v1/models rows under their true ids.
func ListingRows(data val) []obj {
	var rows []obj
	list, _ := data.([]any)
	for _, r := range list {
		row := asObj(r)
		if row == nil {
			continue
		}
		id, ok := asStr(row["id"])
		if !ok || id == "" {
			continue
		}
		if chat, ok := asObj(row["capabilities"])["chat_completion"].(bool); ok && !chat {
			continue
		}
		c := maps.Clone(row)
		c["id"] = RealID(id)
		rows = append(rows, c)
	}
	return rows
}

// DeclaredSizes reads explicit limits; equal values are not evidence of fabrication.
func DeclaredSizes(rows []obj) map[string]int64 {
	out := map[string]int64{}
	for _, row := range rows {
		id, ok := asStr(row["id"])
		if !ok || id == "" {
			continue
		}
		if n, ok := stated(row); ok {
			out[id] = n
		}
	}
	return out
}

var numCtx = regexp.MustCompile(`(?m)^\s*num_ctx\s+([0-9]+)\s*$`)

// ListModels asks base's /v1/models for ids, declared sizes and rows.
func ListModels(ctx context.Context, base, key string, timeout time.Duration, op Opener) ([]string, map[string]int64, []obj, error) {
	op = pick(op)
	body, err := op.Open(ctx, Request{Method: "GET", URL: APIURL(base, "/v1/models"), Header: [][2]string{
		bearerHeader(key), apiKeyHeader(key), anthropicVersion}}, timeout)
	if err != nil {
		return nil, nil, nil, err
	}
	doc, perr := parseJSON(body)
	if perr != nil {
		return nil, nil, nil, perr
	}
	top := asObj(doc)
	if top == nil {
		return nil, nil, nil, fmt.Errorf("AttributeError: '%s' object has no attribute 'get'", pyType(doc))
	}
	data, verdict := ListingShape(top)
	if verdict == ListingNotAListing {
		// A 200 that parses is not a listing when data is absent or not a JSON
		// list — a proxy's error object, a wrapped reply. Reading it as an
		// empty one made discovery blame the route for the endpoint's answer
		// (#767); the verdict sends it down the unreachable path instead.
		return nil, nil, nil, ErrNotAListing
	}
	rows := ListingRows(data)
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i], _ = asStr(r["id"])
	}
	sizes := DeclaredSizes(rows)
	for _, row := range rows {
		model, _ := asStr(row["id"])
		if _, has := sizes[model]; has || row["owned_by"] != "ollama" {
			continue
		}
		// Ollama's listing identifies the protocol but omits the served num_ctx.
		// /api/show is metadata, not generation; architectural context_length can
		// exceed the configured window and must not substitute for num_ctx.
		show := dictOrEmpty(op.Open(ctx, jsonPOST(strings.TrimRight(base, "/")+"/api/show", obj{"model": model},
			[][2]string{bearerHeader(key), apiKeyHeader(key)}), timeout))
		params, _ := show["parameters"].(string)
		if m := numCtx.FindStringSubmatch(params); m != nil {
			if n, ok := Positive(m[1]); ok {
				sizes[model] = n
			}
		}
	}
	sort.Strings(ids)
	return ids, sizes, rows, nil
}

func pyType(v val) string {
	switch t := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case json.Number:
		if strings.ContainsAny(string(t), ".eE") {
			return "float"
		}
		return "int"
	case []any:
		return "list"
	}
	return "dict"
}

// openURL gives catalogue downloads an idle timeout, not a whole-transfer cap.
func openURL(ctx context.Context, url string, header [][2]string, timeout time.Duration) ([]byte, error) {
	return pick(nil).Open(ctx, Request{Method: "GET", URL: url, Header: header}, timeout)
}

// dictOrEmpty parses a fetched document; unreachable, slow or malformed all
// mean "no catalogue fallback available".
func dictOrEmpty(body []byte, err error) obj {
	if err != nil {
		return obj{}
	}
	if o := parseDict(body); o != nil {
		return o
	}
	return obj{}
}

// fetchJSONDict uses the models.dev User-Agent; tests replace the transport seam.
var fetchJSONDict = func(ctx context.Context, url string, timeout time.Duration) obj {
	return dictOrEmpty(openURL(ctx, url, [][2]string{{"User-Agent", modelsdev.UserAgent}}, timeout))
}

// fetchCatalogue reads the live models.dev provider catalogue, or {} on failure.
var fetchCatalogue = func(ctx context.Context, timeout time.Duration) obj {
	return dictOrEmpty(modelsdev.Get(ctx, timeout, openURL))
}

// fetchCanonicalCatalogue is the flat canonical-id catalogue; offline it falls
// back to the bundled snapshot and says so.
var fetchCanonicalCatalogue = func(ctx context.Context, timeout time.Duration, log io.Writer) obj {
	if !modelsdev.Offline() {
		if live := fetchJSONDict(ctx, canonicalCatalogueURL, timeout); len(live) > 0 {
			return live
		}
	}
	b, err := os.ReadFile(filepath.Join(probeShareDir(), "model-catalogue.json"))
	if err != nil {
		return obj{}
	}
	snapshot := parseDict(b)
	if snapshot == nil {
		return obj{}
	}
	m, present := snapshot["models"]
	if !present {
		m = obj{}
	}
	models := asObj(m)
	if models == nil {
		return obj{}
	}
	retrieved := "unknown date"
	if r, ok := snapshot["retrieved"]; ok {
		retrieved = pyStr(r)
	}
	fmt.Fprintf(log, "Catalogue unavailable; using bundled snapshot from %s (models.dev).\n", retrieved)
	return models
}

// pyStr is asStr(v) for a JSON value.
func pyStr(v val) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return t
	case json.Number:
		return string(t)
	}
	return jsonString(v)
}

// stderr is where progress goes; tests swap it.
var stderr io.Writer = os.Stderr

// CatalogueWindow matches provider and model exactly or requires a unique bare ID.
func CatalogueWindow(catalogue obj, modelID, ownedBy string) *Limit {
	entryFor := func(provider any) obj {
		return asObj(asObj(asObj(provider)["models"])[modelID])
	}
	if ownedBy != "" {
		if exact := entryFor(catalogue[ownedBy]); exact != nil {
			return windowOf(exact)
		}
	}
	var entry obj
	for _, provider := range catalogue {
		if match := entryFor(provider); match != nil {
			if entry != nil {
				return nil // ambiguous across providers
			}
			entry = match
		}
	}
	return windowOf(entry)
}

// catalogueTag is the provenance record stored beside a catalogue-derived window.
func catalogueTag(found *Limit) obj {
	return obj{"source": "catalogue", "value": found.Value, "input": numOrNil(found.Input),
		"context": numOrNil(found.Context), "fetched": time.Now().UTC().Format("2006-01-02")}
}

func numOrNil(p *int64) val {
	if p == nil {
		return nil
	}
	return *p
}

// CatalogueLookup is the models.dev window for one id; cache memoizes each
// catalogue for the caller's run.
func CatalogueLookup(ctx context.Context, model, ownedBy string, cache *Cache, timeout time.Duration) *Limit {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.api == nil {
		cache.api = fetchCatalogue(ctx, timeout)
		cache.apiFetches++
	}
	found := CatalogueWindow(cache.api, model, ownedBy)
	if found == nil {
		// api.json's per-provider nesting was ambiguous or empty (a common shape
		// for reselling gateways); try the flat, provider-independent catalogue.
		if cache.flat == nil {
			cache.flat = fetchCanonicalCatalogue(ctx, timeout, cache.log)
			cache.flatFetches++
		}
		found = CanonicalCatalogueWindow(cache.flat, model, ownedBy)
	}
	return found
}

// Cache holds what one run fetched once: the catalogues and window sources.
type Cache struct {
	log                     io.Writer
	mu                      sync.Mutex // the launch sizes models concurrently (#603); one lazy fetch per run still
	api, flat               obj
	apiFetches, flatFetches int
	sources                 []val
	sourcesLoaded           bool
	tables                  map[string]map[string][2]int64 // url -> model -> {default (-1 = none), window}
	launch                  bool
}

// NewCache returns an empty run cache; launch marks the launch path, which
// remembers an unreachable window source for ten minutes.
func NewCache(launch bool) *Cache {
	return &Cache{launch: launch, log: stderr, tables: map[string]map[string][2]int64{}}
}

func (c *Cache) sourceTable(ctx context.Context, source obj, timeout time.Duration) map[string][2]int64 {
	u, hasURL := source["url"].(string)
	if table, ok := c.tables[u]; ok {
		return table
	}
	name := "unnamed"
	if raw, ok := source["name"]; ok {
		name = pyStr(raw)
	}
	down := filepath.Join(paths.ProfileRoot(), "cache", "window-source-"+name+".unreachable")
	table := map[string][2]int64{}
	c.tables[u] = table
	if c.launch {
		if fi, err := os.Stat(down); err == nil && time.Since(fi.ModTime()).Seconds() < sourceRetrySeconds {
			return table
		}
	}
	if hasURL {
		loadSourceRows(table, source, ctx, u, timeout)
	}
	if len(table) > 0 {
		os.Remove(down)
	} else if c.launch && os.MkdirAll(filepath.Dir(down), 0o777) == nil {
		if f, err := os.OpenFile(down, os.O_CREATE|os.O_WRONLY, 0o666); err == nil {
			f.Close()
			now := time.Now()
			os.Chtimes(down, now, now)
		}
	}
	return table
}

func loadSourceRows(table map[string][2]int64, source obj, ctx context.Context, u string, timeout time.Duration) {
	rowsKey, _ := source["rows"].(string)
	idKey, _ := source["id"].(string)
	windowKey, _ := source["window"].(string)
	defaultKey, _ := source["default"].(string)
	rows, _ := fetchJSONDict(ctx, u, timeout)[rowsKey].([]any)
	for _, raw := range rows {
		row := asObj(raw)
		model, hasModel := row[idKey].(string)
		window, hasWindow := asPosInt(row[windowKey])
		if !hasModel || !hasWindow {
			continue
		}
		def := int64(-1)
		if n, ok := anyInt(row[defaultKey]); defaultKey != "" && ok {
			def = n
		}
		table[model] = [2]int64{def, window}
	}
}

func sourceOwnedModels(rows []obj, out map[string]int64, ownedBy []any) map[string]bool {
	models := map[string]bool{}
	for _, row := range rows {
		owner := row["owned_by"]
		if id, _ := row["id"].(string); out[id] != 0 && slices.ContainsFunc(ownedBy, func(o any) bool {
			return reflect.DeepEqual(owner, o)
		}) {
			models[id] = true
		}
	}
	return models
}

func applyWindowSource(ctx context.Context, source obj, wanted map[string]bool, rows []obj, out map[string]int64, pending map[string]bool, timeout time.Duration, cache *Cache) {
	if source == nil {
		return
	}
	name, _ := asStr(source["name"])
	ownedBy, isList := source["owned_by"].([]any)
	if !wanted[name] || !isList {
		return
	}
	models := sourceOwnedModels(rows, out, ownedBy)
	if len(models) == 0 {
		return // nothing this source speaks for: no fetch
	}
	table := cache.sourceTable(ctx, source, timeout)
	for model := range models {
		switch entry, ok := table[model]; {
		case len(table) == 0:
			pending[model] = true
		case ok && entry[0] != -1 && out[model] == entry[0] && entry[1] > entry[0]:
			out[model] = entry[1]
		}
	}
}

// ProviderWindows raises declarations through configured window sources.
// Unreachable sources leave affected models pending so bare limits are not pinned.
func ProviderWindows(ctx context.Context, declared map[string]int64, rows []obj, fields map[string]string, timeout time.Duration, cache *Cache) (map[string]int64, map[string]bool) {
	wanted := map[string]bool{}
	for _, n := range strings.Split(fields["window_sources"], ",") {
		if n != "" {
			wanted[n] = true
		}
	}
	pending := map[string]bool{}
	if len(wanted) == 0 || len(declared) == 0 {
		return declared, pending
	}
	if !cache.sourcesLoaded {
		cache.sourcesLoaded = true
		if b, err := os.ReadFile(filepath.Join(probeShareDir(), "window-sources.json")); err == nil {
			cache.sources, _ = parseDict(b)["sources"].([]any)
		}
	}
	out := maps.Clone(declared)
	for _, s := range cache.sources {
		applyWindowSource(ctx, asObj(s), wanted, rows, out, pending, timeout, cache)
	}
	return out, pending
}
