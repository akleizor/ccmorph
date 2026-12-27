package ctxwindow

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// Limit is a context window derived from a models.dev `limit` object.
type Limit struct {
	Value          int64
	Input, Context *int64
}

func posIntPtr(v any) *int64 {
	if n, ok := asPosInt(v); ok {
		return &n
	}
	return nil
}

// limitWindow uses the tighter of a model's input limit and total context.
func limitWindow(limit any) *Limit {
	o := asObj(limit)
	input, context := posIntPtr(o["input"]), posIntPtr(o["context"])
	switch {
	case input != nil && context != nil:
		return &Limit{min(*input, *context), input, context}
	case input != nil:
		return &Limit{*input, input, nil}
	case context != nil:
		return &Limit{*context, nil, context}
	}
	return nil
}

func windowOf(entry obj) *Limit {
	return limitWindow(entry["limit"])
}

// CanonicalCatalogueWindow is an exact canonical-leaf match in the flat
// models.dev models.json catalogue, with an unambiguous family fallback.
func CanonicalCatalogueWindow(catalogue obj, modelID, ownedBy string) *Limit {
	var entry obj
	if ownedBy != "" {
		entry = asObj(catalogue[ownedBy+"/"+modelID])
	}
	if entry == nil {
		suffix := "/" + modelID
		for k, v := range catalogue {
			if o := asObj(v); o != nil && strings.HasSuffix(k, suffix) {
				if entry != nil {
					return nil // An alias must not override conflicting exact identities.
				}
				entry = o
			}
		}
	}
	if entry != nil {
		if w := windowOf(entry); w != nil {
			return w
		}
		// An exact match with no usable window falls through to the family tier.
	}
	var bestKey string
	var best *Limit
	for k, v := range catalogue {
		o := asObj(v)
		if o == nil || o["family"] != modelID || (ownedBy != "" && !strings.HasPrefix(k, ownedBy+"/")) {
			continue
		}
		w := windowOf(o)
		if w == nil {
			continue
		}
		if best == nil {
			bestKey, best = k, w
			continue
		}
		if w.Value != best.Value {
			return nil
		}
		if k < bestKey {
			bestKey, best = k, w
		}
	}
	return best
}

// ExecDir is the directory of the running binary, symlinks resolved.
func ExecDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Dir(exe)
}

// ShareDir holds the bundled catalogue; a var so tests can point it elsewhere.
var ShareDir = func() string { return filepath.Join(ExecDir(), "..", "share") }

// Inputs caches the profile and endpoint metadata for a walk over many models.
type Inputs struct {
	fields                  map[string]string
	endpoints               memo[[]any]
	catalogue, mapping, doc memo[obj]
	manual, values          memo[map[string]int64]
	sources                 memo[map[string]obj]
}

// memo also caches absent or malformed inputs, represented by nil.
type memo[T any] struct {
	ready bool
	value T
}

func (m *memo[T]) get(load func() T) T {
	if !m.ready {
		m.ready = true
		m.value = load()
	}
	return m.value
}

// NewInputs is a resolver over conf fields its caller has already read.
func NewInputs(fields map[string]string) *Inputs { return &Inputs{fields: fields} }

// LoadInputs reads the conf at path once and returns its resolver inputs.
func LoadInputs(path string) *Inputs {
	_, fields, _ := ReadConf(path)
	return NewInputs(fields)
}

// Preload parses the local inputs before a walk and opens the routed catalogue.
func (in *Inputs) Preload() {
	in.endpointRows()
	in.modelMap()
	in.manualValues()
	in.discoveredDoc()
	if routed(in.fields) {
		in.catalogueModels()
	}
}

func (in *Inputs) modelMap() obj {
	return in.mapping.get(func() obj { return parseModelMap(in.fields) })
}

func (in *Inputs) discoveredDoc() obj {
	return in.doc.get(func() obj { return discoveredDoc(in.fields) })
}

func (in *Inputs) discoveredValues() map[string]int64 {
	return in.values.get(func() map[string]int64 { return valuesOf(in.discoveredDoc()) })
}

func (in *Inputs) manualValues() map[string]int64 {
	return in.manual.get(func() map[string]int64 { return ManualValues(in.fields) })
}

// Windows returns a copy of the merged windows, with manual entries winning.
func (in *Inputs) Windows() map[string]int64 {
	out := maps.Clone(in.discoveredValues())
	maps.Copy(out, in.manualValues())
	return out
}

func (in *Inputs) endpointRows() []any {
	return in.endpoints.get(func() []any {
		v, _ := parseJSON([]byte(os.Getenv("MODEL_WINDOW_ENDPOINT_JSON")))
		rows, _ := v.([]any)
		return rows
	})
}

func (in *Inputs) endpointWindow(model string) (int64, bool) {
	for _, r := range in.endpointRows() {
		if row := asObj(r); row != nil {
			if id := row["id"]; id == model {
				return stated(row)
			}
		}
	}
	return 0, false
}

type catalogueMemoEntry struct {
	stamp  paths.FileStamp
	models obj
}

const maxCatalogueMemoEntries = 8

var catalogueMemo struct {
	mu      sync.Mutex
	entries map[string]catalogueMemoEntry
}

func readCatalogueModels(path string) obj {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	stamp, ok := paths.UsageFileStamp(info)
	if ok {
		catalogueMemo.mu.Lock()
		if e, hit := catalogueMemo.entries[path]; hit && e.stamp == stamp {
			catalogueMemo.mu.Unlock()
			return e.models
		}
		catalogueMemo.mu.Unlock()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	models := asObj(parseDict(b)["models"])
	if models != nil && ok {
		catalogueMemo.mu.Lock()
		if catalogueMemo.entries == nil || len(catalogueMemo.entries) >= maxCatalogueMemoEntries {
			catalogueMemo.entries = make(map[string]catalogueMemoEntry, 2)
		}
		catalogueMemo.entries[path] = catalogueMemoEntry{stamp: stamp, models: models}
		catalogueMemo.mu.Unlock()
	}
	return models
}

func (in *Inputs) catalogueModels() obj {
	return in.catalogue.get(func() obj {
		return readCatalogueModels(filepath.Join(ShareDir(), "model-catalogue.json"))
	})
}

func stated(row obj) (int64, bool) {
	for _, f := range DeclaredFields {
		v := row[f]
		if n, ok := asPosInt(v); ok {
			return n, true
		}
	}
	return 0, false
}

// Record is what resolve answers: the window, the id to send, and where it came from.
type Record struct {
	Window   int64
	SendID   string
	Source   string
	Unprobed bool
	Budget   int64
}

// JSON is the record as json.dumps prints it.
func (r Record) JSON() string {
	return jsonString(struct {
		Window   int64  `json:"window"`
		SendID   string `json:"send_id"`
		Source   string `json:"source"`
		Unprobed bool   `json:"unprobed,omitempty"`
		Budget   int64  `json:"budget,omitempty"`
	}{r.Window, r.SendID, r.Source, r.Unprobed, r.Budget})
}

// Fields is the record as "<window>\t<source>\t<budget>\t<send_id>" for the shell.
// The window is blank for an unprobed model: the fallback budget is the fact.
func (r Record) Fields() []string {
	window, budget := strconv.FormatInt(r.Window, 10), ""
	if r.Unprobed {
		window, budget = "", strconv.FormatInt(r.Budget, 10)
	}
	return []string{window, r.Source, budget, r.SendID}
}

func routed(fields map[string]string) bool {
	switch fields["type"] {
	case "apikey", "proxy", "provider":
		return true
	}
	return false
}

// Resolve sizes a profile model, honoring the launch environment pin first.
func Resolve(profile, model string) Record {
	if pin, ok := Positive(os.Getenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS")); ok {
		return Record{Window: pin, SendID: model, Source: "conf"}
	}
	if path, err := ProfilePath(profile); err == nil {
		return LoadInputs(path).Resolve(model)
	}
	return NewInputs(nil).Resolve(model)
}

// Resolve applies manual, discovered, endpoint and bundled limits in order.
// It does not consult the launch environment pin; the package Resolve does.
func (in *Inputs) Resolve(model string) Record {
	bare := modelid.TrimWindowMarker(model)
	target := mappedTarget(in.fields, in.modelMap(), bare)
	manual := in.manualValues()
	for _, id := range [...]string{model, bare, target} {
		if window, ok := manual[id]; ok {
			return resolvedRecord(bare, window, "conf-manual")
		}
	}
	values := in.discoveredValues()
	if matched, ok := windowKey(values, target); ok {
		source := "conf-discovered"
		tags := in.sources.get(func() map[string]obj { return sourcesOf(in.discoveredDoc()) })
		if tag := tags[matched]; tag != nil {
			source += "-" + tag["source"].(string)
		}
		return resolvedRecord(bare, values[matched], source)
	}
	if window, ok := in.endpointWindow(target); ok {
		return resolvedRecord(bare, window, "endpoint")
	}
	if routed(in.fields) {
		if found := CanonicalCatalogueWindow(in.catalogueModels(), target, ""); found != nil {
			return resolvedRecord(bare, found.Value, "catalogue-bundled")
		}
	}
	return Record{Window: CCDefaultWindow, SendID: bare, Source: "default", Unprobed: true, Budget: UnknownBudget}
}

func resolvedRecord(id string, window int64, source string) Record {
	if strings.HasPrefix(id, "claude-") && window >= oneM {
		id += modelid.WindowMarker
	}
	return Record{Window: window, SendID: id, Source: source}
}

// windowKey prefers an exact key, then the lexically first matching pattern.
func windowKey(windows map[string]int64, model string) (key string, found bool) {
	if _, ok := windows[model]; ok {
		return model, true
	}
	for pattern := range windows {
		if (!found || pattern < key) && glob(model, pattern) {
			key, found = pattern, true
		}
	}
	return key, found
}
