package ops

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

var disguised = regexp.MustCompile(`^claude-.*-dd(?:-|\n?\z)`)

type record struct{ kind, text string }

// reverse reverses a string by character.
func reverse(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

// invariantRecords is the two warning blocks, each keeping its own failure rules.
// The settings are loaded once, at the top: the model record and the walk read
// the same file and must agree (#520).
func invariantRecords(settings, profile, maxOut, budgetRaw string, no1m bool, pct string, getWalls func() map[string]int64) (records []record) {
	v, err := ordjson.ReadFile(settings)
	var m any
	if err == nil {
		if o := ordjson.AsObj(v); o != nil {
			m = ordjson.GetKey(o, "model")
		}
	}
	if s, ok := m.(string); ok && disguised.MatchString(s) {
		dm := s
		if _, tail, found := strings.Cut(s, "-dd-"); found && tail != "" {
			dm = reverse(tail)
		}
		records = append(records, record{"disguised", strings.TrimRight(dm, "\n")})
	}

	if err != nil {
		return records
	}
	root := ordjson.AsObj(v)
	if root == nil {
		return records
	}
	entries := invariantModelEntries(root)
	if len(entries) > 0 {
		sz := modelSizing{profile: profile, walls: getWalls(),
			budget: digitsInt(strings.TrimSpace(budgetRaw)), pct: pctPtr(pct),
			pinned: digitsInt(maxOut), no1m: no1m}
		if lines := invariantUnsafeModels(sz, entries); len(lines) > 0 {
			records = append(records, record{"unsafe", strings.TrimRight(strings.Join(lines, "\n"), "\n")})
		}
	}
	return records
}

func invariantModelEntries(root *ordjson.Obj) []any {
	allowed := ordjson.GetKey(root, "availableModels")
	var entries []any
	if ordjson.Truthy(allowed) {
		switch t := allowed.(type) {
		case []any:
			entries = t
		case *ordjson.Obj:
			for _, k := range t.Keys() {
				entries = append(entries, k)
			}
		case string:
		default:
			return nil
		}
	}
	return entries
}

func invariantUnsafeModels(sz modelSizing, entries []any) []string {
	var lines []string
	for _, ev := range entries {
		entry, ok := ev.(string)
		if !ok {
			continue
		}
		bare, ceiling, trigger, considered := engineModel(sz, entry)
		// Only the family-sized ids: the rest take the session window, which
		// the launch's own derivation bounds and this warning has no reading
		// of; the hazard set, which knows the window, sizes them at it.
		if !considered || ceiling == 0 {
			continue
		}
		if ceiling < trigger {
			lines = append(lines, fmt.Sprintf("%s limit %s is below its %s compaction threshold", bare, kTokens(ceiling), kTokens(trigger)))
		}
	}
	return lines
}

// Record is one answer of LaunchDiagnostics: a kind and its text.
type Record struct{ Kind, Text string }

// DiagSource identifies the settings layers and profile to read for diagnostics.
type DiagSource struct {
	Paths                          []string
	Settings, ProfileConf, Profile string
}

// DiagIn holds the launch inputs; Keys lists the environment keys to report as chosen.
type DiagIn struct {
	Source                                            DiagSource
	Keys                                              []string
	EnvPct, MaxOut, Budget, Policy, PolicyPct, HdrKey string
	Ceiling                                           string
	PctInEnv, No1m, Hazard, Withheld                  bool
}

// LaunchDiagnostics answers every read-only question a launch asks of the merged
// settings layers and the profile's own files.
func LaunchDiagnostics(in DiagIn) (recs []Record) {
	layerPaths := in.Source.Paths
	emit := func(fields ...string) {
		for _, f := range fields {
			if strings.ContainsRune(f, 0) {
				return
			}
		}
		r := Record{Kind: fields[0]}
		if len(fields) > 1 {
			r.Text = fields[1]
		}
		recs = append(recs, r)
	}

	// A layer the merge cannot apply answers none of the env questions; the warnings
	// below read settings.json themselves and still run.
	view := settingscompose.MergedView(layerPaths)
	merged := ordjson.AsObj(ordjson.GetKey(view, "env"))
	if merged == nil {
		merged = ordjson.New()
	}
	const pctKey = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
	pctRaw, isStr := ordjson.GetKey(merged, pctKey).(string)
	pctSet := false
	if isStr {
		_, pctSet = enginePct(pctRaw)
	}
	if pctSet {
		emit("pct-set")
	}

	pct := in.EnvPct
	runInvariant := in.Source.Settings != ""
	if !in.PctInEnv {
		if pctSet {
			pct = pctRaw
		} else if p := in.PolicyPct; p != "" {
			pct = p
		} else if v, ok := PolicyPct(in.Policy); !ok {
			runInvariant = false
		} else {
			emit("policy", fmt.Sprint(v))
			pct = fmt.Sprint(v)
		}
	}

	emitLaunchEnv(in, merged, emit)

	var cachedWalls map[string]int64
	haveWalls := false
	getWalls := func() map[string]int64 {
		if !haveWalls {
			haveWalls = true
			cachedWalls = walls(in.Source.Profile, in.Source.ProfileConf)
		}
		return cachedWalls
	}

	if runInvariant {
		for _, r := range invariantRecords(in.Source.Settings, in.Source.Profile,
			strings.TrimSpace(in.MaxOut), in.Budget, in.No1m, pct, getWalls) {
			emit(r.kind, r.text)
		}
	}

	if in.Hazard {
		emitLaunchHazard(in, view, pct, pctSet, getWalls, emit)
	}
	return recs
}

func emitLaunchEnv(in DiagIn, merged *ordjson.Obj, emit func(...string)) {
	for _, k := range in.Keys {
		if s, ok := ordjson.GetKey(merged, k).(string); ok && s != "" {
			emit("chosen", k)
		}
	}

	if hk := in.HdrKey; hk != "" {
		if s, ok := ordjson.GetKey(merged, hk).(string); ok {
			if s = strings.TrimRight(s, "\n"); s != "" {
				emit("userset", s)
			}
		}
	}
}

func emitLaunchHazard(in DiagIn, view *ordjson.Obj, pct string, pctSet bool, getWalls func() map[string]int64, emit func(...string)) {
	conf := in.Source.ProfileConf
	anyFile := false
	for _, p := range in.Source.Paths {
		if strings.TrimSpace(p) != "" {
			anyFile = anyFile || paths.IsFile(p)
		}
	}
	if !anyFile || !paths.IsFile(conf) {
		return
	}
	rows, err := hazardRowsWith(HazardIn{
		Profile: in.Source.Profile, Budget: in.Budget, Ceiling: in.Ceiling,
		PctRaw: pct, RawOut: strings.TrimSpace(in.MaxOut),
		No1m: in.No1m, Conf: conf,
		PctInEnv: in.PctInEnv || (!pctSet && pct != ""),
	}, view, getWalls)
	if err == nil {
		emit("hazard", HazardMessage(rows, in.Withheld))
	}
}

type HazardIn struct {
	Profile, Budget, Ceiling string
	Sources                  []string
	PctRaw, RawOut           string
	No1m                     bool
	Conf                     string
	PctInEnv                 bool
}

// hazardRows is the whole calculation behind the switch advisory: the trigger,
// then one "<wall>\t<name>" row per model that dies before it compacts, largest
// wall first. Nothing to say is nil.
func hazardRows(in HazardIn) ([]string, error) {
	return hazardRowsWith(in, nil, nil)
}

func hazardRowsWith(in HazardIn, doc *ordjson.Obj, getWalls func() map[string]int64) ([]string, error) {
	budget, ceiling := digitsInt(in.Budget), digitsInt(in.Ceiling)
	if doc == nil {
		doc = settingscompose.MergedView(in.Sources)
	}
	pctRaw := in.PctRaw
	if !in.PctInEnv {
		if env := ordjson.AsObj(ordjson.GetKey(doc, "env")); env != nil {
			if s, ok := ordjson.GetKey(env, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE").(string); ok {
				pctRaw = s
			}
		}
	}
	pct := pctPtr(pctRaw)
	var window int64
	switch {
	case budget != 0 && ceiling != 0:
		window = min(budget, ceiling)
	case budget != 0:
		window = budget
	case ceiling != 0:
		window = ceiling
	}
	if window == 0 {
		return nil, nil
	}
	var rawOut int64
	if in.RawOut != "" {
		n, err := strconv.ParseInt(in.RawOut, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid literal for int() with base 10: '%s'", in.RawOut)
		}
		rawOut = n
	}
	reserve := engineReserve("", rawOut)
	usable := window - min(window, reserve)
	trigger := engineTrigger(usable, pct)
	if trigger <= 0 {
		return nil, nil
	}
	offered, _ := ordjson.GetKey(doc, "availableModels").([]any)
	if len(offered) == 0 {
		return nil, nil
	}
	var w map[string]int64
	if getWalls != nil {
		w = getWalls()
	} else {
		w = walls(in.Profile, in.Conf)
	}
	sz := modelSizing{profile: in.Profile, walls: w, budget: budget, window: window, pct: pct, pinned: rawOut, no1m: in.No1m}
	return formatHazardRows(sz, offered, trigger), nil
}

func formatHazardRows(sz modelSizing, offered []any, trigger int64) []string {
	// Deduped on (bare, trigger) rather than the ceiling it came from: the wall
	// is a function of the bare id and the verdict of (wall, trigger), so two
	// offered variants that agree on both — a bare/[1m] pair whose floors
	// collide — share one verdict and one row, which is named once below
	// regardless.
	type seenKey struct {
		bare    string
		trigger int64
	}
	seen := map[seenKey]bool{}
	named := map[string]bool{}
	type row struct {
		wall int64
		name string
	}
	var rows []row
	for _, mv := range offered {
		m, ok := mv.(string)
		if !ok {
			continue
		}
		bare, wall, triggerM, _ := engineModel(sz, m)
		if modelid.IsTier(bare) {
			continue
		}
		if wall == 0 {
			continue
		}
		k := seenKey{bare, triggerM}
		if seen[k] {
			continue
		}
		seen[k] = true
		if wall < triggerM && !named[bare] {
			named[bare] = true
			rows = append(rows, row{wall, bare})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].wall != rows[j].wall {
			return rows[i].wall > rows[j].wall
		}
		return rows[i].name > rows[j].name
	})
	out := []string{strconv.FormatInt(trigger, 10)}
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%d\t%s", r.wall, r.name))
	}
	return out
}

func kTokens(n int64) string { return fmt.Sprintf("%dk", int64(math.RoundToEven(float64(n)/1000))) }

// HazardMessage words hazard rows (trigger first, largest wall first) for the
// SessionStart advisory when CCMORPH_WITHHOLD_FATAL=1 actively hid models from
// /model. Normal launches stay silent: per-model autoCompactWindow handles
// mid-session switches without an intrusive startup banner.
func HazardMessage(rows []string, withheld bool) string {
	if !withheld || len(rows) < 2 {
		return ""
	}
	trigger, err := strconv.ParseInt(strings.TrimSpace(rows[0]), 10, 64)
	if err != nil {
		return ""
	}
	type nw struct {
		wall int64
		name string
	}
	var named []nw
	for _, line := range rows[1:] {
		wall, name, _ := strings.Cut(line, "\t")
		n, err := strconv.ParseInt(strings.TrimSpace(wall), 10, 64)
		if err != nil {
			return ""
		}
		named = append(named, nw{n, name})
	}
	var shown []string
	for i, n := range named {
		if i == 3 {
			break
		}
		shown = append(shown, fmt.Sprintf("%s (%s)", n.name, kTokens(n.wall)))
	}
	more := ""
	if len(named) > 3 {
		more = fmt.Sprintf(" +%d more", len(named)-3)
	}
	return fmt.Sprintf("hid %s%s from /model (limit < %s compact threshold)", strings.Join(shown, ", "), more, kTokens(trigger))
}

// HazardSet is the switch advisory's rows, or the error that ended the calculation.
func HazardSet(in HazardIn) ([]string, error) {
	return hazardRows(in)
}

// WithholdFatal removes the fatal models in rows from the generated settings.json
// at path, never the one the session is launched on.
func WithholdFatal(path string, rows []string, launched string) {
	v, err := ordjson.ReadFile(path)
	if err != nil {
		return
	}
	doc := ordjson.AsObj(v)
	if doc == nil {
		return
	}
	offered, ok := ordjson.GetKey(doc, "availableModels").([]any)
	if !ok || len(offered) == 0 {
		return
	}
	fatal := map[string]bool{}
	for _, line := range rows {
		if strings.TrimSpace(line) == "" {
			continue
		}
		_, name, _ := strings.Cut(line, "\t")
		fatal[name] = true
	}
	if len(fatal) == 0 {
		return
	}
	// The rows name a model by its real, bare id, so the withhold derives the same
	// base: a disguised offered entry is removed by the real id its row carries,
	// and the launched model is kept however it is spelled.
	launched = bareID(launched)
	kept := []any{}
	for _, m := range offered {
		s, isStr := m.(string)
		if !isStr {
			kept = append(kept, m)
			continue
		}
		base := bareID(s)
		if base == launched || !fatal[base] {
			kept = append(kept, m)
		}
	}
	if len(kept) == len(offered) {
		return
	}
	doc.Set("availableModels", kept)
	data := string(ordjson.Marshal(doc, true)) + "\n"
	paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".ovl.*", Data: []byte(data), Mode: 0o600})
}
