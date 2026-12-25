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

// limitWindow derives {value, input, context} from a models.dev `limit` object.
// The operational budget is the tighter of input and context: an input
// sub-limit below the combined context still refuses a larger send.
func limitWindow(limit any) *Limit {
	o, ok := limit.(map[string]any)
	if !ok {
		return nil
	}
	cv := o["context"]
	iv := o["input"]
	context, input := posIntPtr(cv), posIntPtr(iv)
	var value int64
	switch {
	case input != nil && context != nil:
		value = *input
		if *context < value {
			value = *context
		}
	case input != nil:
		value = *input
	case context != nil:
		value = *context
	default:
		return nil
	}
	return &Limit{value, input, context}
}

func windowOf(entry obj) *Limit {
	v := entry["limit"]
	return limitWindow(v)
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

// Inputs is what Resolve reads outside the launched environment and that cannot
// change while one caller runs: a conf's fields, the endpoint's declared
// windows, and for a routed profile the bundled catalogue. Build it once and
// resolve every model, so a caller resolving many models reads and parses each
// input once instead of once per model (#424).
type Inputs struct {
	fields        map[string]string
	endpoints     []any
	haveEndpoints bool
	catalogue     obj
	haveCatalogue bool
	mapping       obj
	haveMapping   bool
	doc           obj
	haveDoc       bool
	manual        map[string]int64
	haveManual    bool
	values        map[string]int64
	haveValues    bool
	sources       map[string]obj
	haveSources   bool
}

// NewInputs is a resolver over conf fields its caller has already read.
func NewInputs(fields map[string]string) *Inputs { return &Inputs{fields: fields} }

// LoadInputs reads the conf at path once and returns its resolver inputs.
func LoadInputs(path string) *Inputs {
	var fields map[string]string
	if _, f, err := ReadConf(path); err == nil {
		fields = f
	}
	return NewInputs(fields)
}

// Preload reads and parses every input Resolve can consult: the endpoint env
// JSON, the model map and discovered record in the fields, and, for a routed
// profile, the bundled catalogue. Afterwards Resolve touches no file,
// environment variable or field text, so a caller resolving many models calls
// it once before its loop.
func (in *Inputs) Preload() {
	in.endpointRows()
	in.modelMap()
	in.manualValues()
	in.discoveredDoc()
	if routed(in.fields) {
		in.catalogueModels()
	}
}

// modelMap is the conf's model_map parsed once, nil when it holds no mapping.
func (in *Inputs) modelMap() obj {
	if !in.haveMapping {
		in.haveMapping = true
		in.mapping = parseModelMap(in.fields)
	}
	return in.mapping
}

// mappedTarget is the id the shim serves for bare, from the cached model map.
func (in *Inputs) mappedTarget(bare string) string {
	return mappedTarget(in.fields, in.modelMap(), bare)
}

// discoveredDoc is the route-bound discovered record parsed once; nil when its
// text is not a JSON object or the route changed.
func (in *Inputs) discoveredDoc() obj {
	if !in.haveDoc {
		in.haveDoc = true
		in.doc = discoveredDoc(in.fields)
	}
	return in.doc
}

// discoveredValues is the route-bound window table, built once from the cached
// doc: the doc was already one parse per Inputs (#424), but the table was still
// rebuilt and re-sorted on every Resolve — a picker walk over N models did N
// builds of the same table (GH-561).
func (in *Inputs) discoveredValues() map[string]int64 {
	if !in.haveValues {
		in.haveValues = true
		in.values = valuesOf(in.discoveredDoc())
	}
	return in.values
}

func (in *Inputs) manualValues() map[string]int64 {
	if !in.haveManual {
		in.haveManual = true
		in.manual = ManualValues(in.fields)
	}
	return in.manual
}

// Windows is the profile's discovered and manual windows, manual winning,
// built from the already-loaded conf fields without re-reading the file.
func (in *Inputs) Windows() map[string]int64 {
	out := maps.Clone(in.discoveredValues())
	maps.Copy(out, in.manualValues())
	return out
}

// discoveredSources is the provenance table, built once from the cached doc.
func (in *Inputs) discoveredSources() map[string]obj {
	if !in.haveSources {
		in.haveSources = true
		in.sources = sourcesOf(in.discoveredDoc())
	}
	return in.sources
}

func (in *Inputs) endpointRows() []any {
	if !in.haveEndpoints {
		in.haveEndpoints = true
		text, ok := os.LookupEnv("MODEL_WINDOW_ENDPOINT_JSON")
		if !ok {
			text = "[]"
		}
		if v, err := parseJSON([]byte(text)); err == nil {
			in.endpoints, _ = v.([]any)
		}
	}
	return in.endpoints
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
	v, err := parseJSON(b)
	if err != nil {
		return nil
	}
	top := asObj(v)
	if top == nil {
		return nil
	}
	models := asObj(top["models"])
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
	if !in.haveCatalogue {
		in.haveCatalogue = true
		in.catalogue = readCatalogueModels(filepath.Join(ShareDir(), "model-catalogue.json"))
	}
	return in.catalogue
}

func (in *Inputs) bundledWindow(model string) (int64, bool) {
	models := in.catalogueModels()
	if models == nil {
		return 0, false
	}
	if found := CanonicalCatalogueWindow(models, model, ""); found != nil {
		return found.Value, true
	}
	return 0, false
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

// Resolve sizes model on profile: env pin, manual pin, discovered window,
// endpoint metadata, bundled catalogue, then the unknown budget. A caller
// resolving many models builds Inputs once and calls its Resolve instead.
func Resolve(profile, model string) Record {
	if pin, ok := Positive(os.Getenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS")); ok {
		return Record{Window: pin, SendID: model, Source: "conf"}
	}
	if path, err := ProfilePath(profile); err == nil {
		return LoadInputs(path).Resolve(model)
	}
	return NewInputs(nil).Resolve(model)
}

// Resolve sizes model from the preloaded inputs. It ignores the
// CLAUDE_CODE_MAX_CONTEXT_TOKENS pin: that belongs to Resolve's environment.
func (in *Inputs) Resolve(model string) Record {
	fields := in.fields
	bare := modelid.TrimWindowMarker(model)
	// The served id sizes the session; the requested id stays what the client sees.
	target := in.mappedTarget(bare)
	manual := in.manualValues()
	// An explicit pin wins, on the requested id first (as written, then bare:
	// a pin may be saved under the marked spelling) and then on the served id.
	window, have := manual[model]
	if !have {
		window, have = manual[bare]
	}
	if !have {
		window, have = manual[target]
	}
	source := "conf-manual"
	if !have {
		discovered := in.discoveredValues()
		matched, found := "", false
		if _, ok := discovered[target]; ok {
			matched, found = target, true
		} else {
			for p := range discovered {
				if glob(target, p) && (!found || p < matched) {
					matched, found = p, true
				}
			}
		}
		if found {
			window, have = discovered[matched]
			if tagged, ok := in.discoveredSources()[matched]; ok {
				s := tagged["source"]
				source = "conf-discovered-" + s.(string)
			} else {
				source = "conf-discovered"
			}
		}
	}
	if !have {
		window, have = in.endpointWindow(target)
		source = "endpoint"
	}
	if !have && routed(fields) {
		window, have = in.bundledWindow(target)
		source = "catalogue-bundled"
	}
	rec := Record{Window: window, SendID: bare, Source: source}
	if !have {
		rec.Window, rec.Source = CCDefaultWindow, "default"
		rec.Unprobed, rec.Budget = true, UnknownBudget
	}
	if strings.HasPrefix(bare, "claude-") && rec.Window >= oneM {
		rec.SendID = bare + modelid.WindowMarker
	}
	return rec
}
