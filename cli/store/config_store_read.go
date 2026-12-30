package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
)

// storeState is one profile's store as one read of its files leaves it: the
// bytes its conf and settings layer held, the conf's own lines, the settings
// object parsed from the layer, and the model defaults and launch projection
// parsed from them. Every store op — read or write — starts from this same
// read, so a command parses the files once (#478).
type storeState struct {
	originals                        [2][]byte
	lines                            []string
	fields, doc, defaults, projected *ordjson.Obj
}

// readStoreState is the store's one read of a profile: its conf and settings
// layer, and the shared canonical settings when the conf has not taken the
// shared defaults yet. Its errors are the store's own, worded for the sentence
// ConfigStore prints.
func readStoreState(a StoreArgs) (*storeState, error) {
	originals, err := readStoreOriginals(a.Conf, a.Settings)
	if err != nil {
		return nil, err
	}
	doc, err := parseStoreLayer(originals[1])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", a.Settings, err)
	}
	lines, fields, err := parseStoreConf(strings.TrimSuffix(filepath.Base(a.Conf), ".conf"), originals[0])
	if err != nil {
		return nil, err
	}
	defaults := storeConfDefaults(fields, a.Mapping)
	if md, _ := fields.Get("model_defaults"); md != "1" {
		if err := inheritStoreDefaults(defaults, doc, a.Shared, a.Mapping); err != nil {
			return nil, err
		}
	}
	projected, err := projectStoreDefaults(defaults)
	if err != nil {
		return nil, err
	}
	return &storeState{originals: originals, lines: lines, fields: fields, doc: doc, defaults: defaults, projected: projected}, nil
}

func readStoreOriginals(conf, settings string) ([2][]byte, error) {
	confBytes, err := content(conf)
	if err != nil {
		return [2][]byte{}, err
	}
	settingsBytes, err := content(settings)
	if err != nil {
		return [2][]byte{}, err
	}
	originals := [2][]byte{confBytes, settingsBytes}
	if originals[0] == nil {
		return [2][]byte{}, fmt.Errorf("profile no longer exists")
	}
	return originals, nil
}

func parseStoreLayer(data []byte) (*ordjson.Obj, error) {
	doc := ordjson.New()
	if data != nil {
		v, err := ordjson.Parse(ordjson.StripBOM(data))
		if err != nil {
			return nil, err
		}
		d, ok := v.(*ordjson.Obj)
		if !ok {
			return nil, fmt.Errorf("settings.json and its env must be objects")
		}
		doc = d
	}
	if _, err := objField(doc, "env", "settings.json and its env must be objects"); err != nil {
		return nil, err
	}
	return doc, nil
}

func parseStoreConf(name string, data []byte) ([]string, *ordjson.Obj, error) {
	confText, err := decodeUTF8(data)
	if err != nil {
		return nil, nil, err
	}
	lines := strings.Split(confText, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	fields := ordjson.New()
	if err := profile.ParseConf(name, confText, func(k, v string) error {
		fields.Set(k, v)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return lines, fields, nil
}

func storeConfDefaults(fields *ordjson.Obj, mappingKeys []string) *ordjson.Obj {
	mapped := map[string]bool{}
	for _, k := range mappingKeys {
		mapped["env."+k] = true
	}
	defaults := ordjson.New()
	for _, name := range fields.Keys() {
		if name == "model" || name == "model_source" || name == "effort" || strings.HasPrefix(name, "effort.") || mapped[name] {
			v, _ := fields.Get(name)
			defaults.Set(name, v)
		}
	}
	return defaults
}

func inheritStoreDefaults(defaults, doc *ordjson.Obj, sharedName string, mappingKeys []string) error {
	shared, err := readSharedStoreSettings(sharedName)
	if err != nil {
		return fmt.Errorf("%s: %w", sharedName, err)
	}
	native := dictMerge(shared, doc)
	rows, err := objField(native, "modelSettings", "modelSettings must be an object")
	if err != nil {
		return err
	}
	env := ordjson.AsObj(ordjson.GetKey(native, "env"))
	if env == nil {
		env = ordjson.New()
	}
	inheritStoreModel(defaults, doc, native, env)
	setDefault := func(name string, v any) {
		if !defaults.Has(name) {
			defaults.Set(name, v)
		}
	}
	if lvl := ordjson.GetKey(env, "CLAUDE_CODE_EFFORT_LEVEL"); ordjson.Truthy(lvl) {
		setDefault("effort", lvl)
	} else if lvl := ordjson.GetKey(native, "effortLevel"); ordjson.Truthy(lvl) {
		setDefault("effort", lvl)
	}
	for _, model := range rows.Keys() {
		rv, _ := rows.Get(model)
		if row := ordjson.AsObj(rv); row != nil && ordjson.Truthy(ordjson.GetKey(row, "effortLevel")) {
			setDefault("effort."+model, ordjson.GetKey(row, "effortLevel"))
		}
	}
	for _, name := range mappingKeys {
		if v := ordjson.GetKey(env, name); ordjson.Truthy(v) {
			setDefault("env."+name, v)
		}
	}
	return nil
}

func readSharedStoreSettings(sharedName string) (*ordjson.Obj, error) {
	shared := ordjson.New()
	sb, err := content(sharedName)
	if err != nil {
		return nil, err
	}
	if len(sb) > 0 {
		v, err := ordjson.Parse(ordjson.StripBOM(sb))
		if err != nil {
			return nil, err
		}
		s, ok := v.(*ordjson.Obj)
		if !ok {
			return nil, fmt.Errorf("shared settings and its env must be objects")
		}
		shared = s
	}
	if _, err := objField(shared, "env", "shared settings and its env must be objects"); err != nil {
		return nil, err
	}
	return shared, nil
}

func inheritStoreModel(defaults, doc, native, env *ordjson.Obj) {
	// GH-862: a model taken from the shared ~/.claude/settings.json, and not
	// from this profile's own layer, is marked so every screen can name its source.
	docEnv := ordjson.AsObj(ordjson.GetKey(doc, "env"))
	chosen, fromShared := ordjson.GetKey(env, "ANTHROPIC_MODEL"), false
	if ordjson.Truthy(chosen) {
		fromShared = docEnv == nil || !ordjson.Truthy(ordjson.GetKey(docEnv, "ANTHROPIC_MODEL"))
	} else {
		chosen = ordjson.GetKey(native, "model")
		fromShared = !ordjson.Truthy(ordjson.GetKey(doc, "model"))
	}
	if ordjson.Truthy(chosen) && !defaults.Has("model") {
		defaults.Set("model", chosen)
		if fromShared {
			defaults.Set("model_source", profile.ModelSourceSettings)
		}
	}
}

func projectStoreDefaults(defaults *ordjson.Obj) (*ordjson.Obj, error) {
	modelSettings := ordjson.New()
	for _, name := range defaults.Keys() {
		v, _ := defaults.Get(name)
		value, isStr := v.(string)
		if !isStr || strings.Contains(name, "=") || strings.ContainsAny(name+value, "\r\n") || hasSpace(name) {
			return nil, fmt.Errorf("model defaults must be single-line strings with valid keys")
		}
		if strings.HasPrefix(name, "effort.") {
			row := ordjson.New()
			row.Set("effortLevel", value)
			modelSettings.Set(name[7:], row)
		}
	}
	projEnv := ordjson.New()
	for _, name := range defaults.Keys() {
		if strings.HasPrefix(name, "env.") {
			v, _ := defaults.Get(name)
			projEnv.Set(name[4:], v)
		}
	}
	projected := ordjson.New()
	projected.Set("env", projEnv)
	projected.Set("modelSettings", modelSettings)
	for _, f := range [][2]string{{"model", "model"}, {"effort", "effortLevel"}} {
		if v, _ := defaults.Get(f[0]); ordjson.Truthy(v) {
			projected.Set(f[1], v)
		}
	}
	return projected, nil
}

// checkSavedEfforts is the one effort rule over the defaults a store read or
// save produces: every level is a level profile.Efforts names, and the conf's
// own key is "effort", never the empty "effort." that names no model (#839).
// It runs after a save's change is applied, so a save that overwrites a value
// the files refuse is its own repair.
func checkSavedEfforts(conf string, defaults *ordjson.Obj) error {
	name := strings.TrimSuffix(filepath.Base(conf), ".conf")
	for _, k := range defaults.Keys() {
		if k != "effort" && !strings.HasPrefix(k, "effort.") {
			continue
		}
		v, _ := defaults.Get(k)
		s, _ := v.(string)
		if k == "effort." {
			return fmt.Errorf("invalid saved effort key 'effort.' in '%s': effort must be %s", name, profile.EffortList())
		}
		if !slices.Contains(profile.Efforts(), s) {
			return profile.EffortError(name, s)
		}
	}
	return nil
}

// StoreRead is every read answer the store gives over one parse of a profile's
// files (#478): each model default by key, the settings a launch projects from
// them, and the fingerprint of the files as this read saw them — the snapshot a
// save must still match.
type StoreRead struct {
	Values     map[string]string
	Projection string
	Snapshot   string
}

// ConfigStoreRead is the store's read half in one parse: what the get,
// model-settings and snapshot operations answer, held together for a caller
// that serves a command's reads from one read of the files. Its error is the
// store's own; ConfigStore's sentence wraps it for the person.
func ConfigStoreRead(a StoreArgs) (StoreRead, error) {
	s, err := readStoreState(a)
	if err != nil {
		return StoreRead{}, err
	}
	if err := checkSavedEfforts(a.Conf, s.defaults); err != nil {
		return StoreRead{}, err
	}
	r := StoreRead{Values: map[string]string{}, Projection: ordjson.CompactString(s.projected), Snapshot: fingerprint(s.originals[0], s.originals[1])}
	for _, k := range s.defaults.Keys() {
		v, _ := s.defaults.Get(k)
		r.Values[k] = fmt.Sprint(v)
	}
	if v, ok := s.fields.Get("monthly_budget_usd"); ok {
		r.Values["monthly_budget_usd"] = fmt.Sprint(v)
	}
	return r, nil
}
