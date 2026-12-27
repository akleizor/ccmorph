package rc

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestTierParseOverridesAndPinnedTiers(t *testing.T) {
	got := ParseTierOverrides([]string{
		" FABLE = gpt-6-astra[1m] ",
		"opus=claude-opus-5-5[1M]",
		"sonnet=claude-sonnet-5-5[1m][1m]",
		"haiku=deepseek-v4.1-flash",
		"custom=model=with=equals[1m]",
		"=orphan",
		"empty=",
		"no-separator",
		"FABLE=last-wins",
	})
	assertEqualMap(t, "ParseTierOverrides", got, map[string]string{
		"fable":  "last-wins",
		"opus":   "claude-opus-5-5[1M]",
		"sonnet": "claude-sonnet-5-5[1m]",
		"haiku":  "deepseek-v4.1-flash",
		"custom": "model=with=equals",
	})
	if empty := ParseTierOverrides(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("ParseTierOverrides(nil) = %#v, want empty non-nil map", empty)
	}

	base := map[string]string{
		"ANTHROPIC_DEFAULT_FABLE_MODEL":            "gpt-6-astra[1m]",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":             "claude-opus-5-5[1M]",
		"ANTHROPIC_DEFAULT_SONNET_MODEL":           "",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":            "deepseek-v4.1-flash[1m]",
		"ANTHROPIC_DEFAULT_CUSTOM_MODEL":           "not-in-model-env",
		"ANTHROPIC_DEFAULT_OPUS_MODEL_NAME":        "Opus Display",
		"ANTHROPIC_DEFAULT_OPUS_MODEL_DESCRIPTION": "description",
		"ANTHROPIC_SMALL_FAST_MODEL":               "fast-model",
		"CLAUDE_CODE_SUBAGENT_MODEL":               "subagent-model",
		"CCMORPH_MODEL_MAP":                        `{"opus":"ghost"}`,
		"PATH":                                     "/usr/bin",
	}
	want := map[string]string{
		"fable": "gpt-6-astra",
		"opus":  "claude-opus-5-5[1M]",
		"haiku": "deepseek-v4.1-flash",
	}
	assertEqualMap(t, "PinnedTiers", PinnedTiers(base), want)
	if empty := PinnedTiers(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("PinnedTiers(nil) = %#v, want empty non-nil map", empty)
	}
}

func TestTierSessionRouteModelsAndCallerTier(t *testing.T) {
	routeEnv := map[string]string{
		"ANTHROPIC_BASE_URL":               "http://127.0.0.1:9",
		"ANTHROPIC_API_KEY":                "route-secret",
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
		"ANTHROPIC_DEFAULT_FABLE_MODEL":    "gpt-6-astra",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":     "claude-opus-5-5[1m]",
		"ANTHROPIC_DEFAULT_SONNET_MODEL":   "deepseek-v4.1-flash",
	}
	inherited := map[string]string{
		"PATH":                          "/bin",
		"ANTHROPIC_API_KEY":             "inherited-secret",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL": "gpt-5.6-luna",
		"CLAUDE_CODE_SUBAGENT_MODEL":    "inherited-subagent",
	}

	native := SessionEnv(inherited, routeEnv, false, nil)
	if native["ANTHROPIC_DEFAULT_FABLE_MODEL"] != "" {
		t.Fatalf("native session leaked route fable: %q", native["ANTHROPIC_DEFAULT_FABLE_MODEL"])
	}
	if _, ok := native["ANTHROPIC_DEFAULT_FABLE_MODEL"]; ok {
		t.Fatal("native session has route fable model key")
	}
	if _, ok := native["ANTHROPIC_DEFAULT_OPUS_MODEL"]; ok {
		t.Fatal("native session has route opus model key")
	}
	if _, ok := native["ANTHROPIC_DEFAULT_SONNET_MODEL"]; ok {
		t.Fatal("native session has route sonnet model key")
	}
	if native["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "gpt-5.6-luna" {
		t.Fatalf("native session lost caller haiku pin: %q", native["ANTHROPIC_DEFAULT_HAIKU_MODEL"])
	}
	if native["CLAUDE_CODE_SUBAGENT_MODEL"] != "inherited-subagent" {
		t.Fatalf("native session lost caller subagent pin: %q", native["CLAUDE_CODE_SUBAGENT_MODEL"])
	}
	if native["PATH"] != "/bin" || native["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" {
		t.Fatalf("native session lost path/route flag: %#v", native)
	}
	if _, ok := native["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("native session leaked API key")
	}
	if _, ok := native["ANTHROPIC_BASE_URL"]; ok {
		t.Fatal("native session leaked base URL")
	}

	provider := SessionEnv(inherited, routeEnv, true, nil)
	for key, want := range map[string]string{
		"ANTHROPIC_DEFAULT_FABLE_MODEL":  "gpt-6-astra",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   "claude-opus-5-5[1m]",
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "deepseek-v4.1-flash",
	} {
		if provider[key] != want {
			t.Fatalf("routeModels=true %s = %q, want %q", key, provider[key], want)
		}
	}
	for _, gone := range []string{"ANTHROPIC_DEFAULT_HAIKU_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"} {
		if value, ok := provider[gone]; ok {
			t.Fatalf("routeModels=true kept %s = %q", gone, value)
		}
	}

	routeWithSpecials := map[string]string{
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
		"ANTHROPIC_SMALL_FAST_MODEL":   "fast-route",
		"CLAUDE_CODE_SUBAGENT_MODEL":   "sub-route",
	}
	specials := SessionEnv(inherited, routeWithSpecials, true, nil)
	for key, want := range map[string]string{
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
		"ANTHROPIC_SMALL_FAST_MODEL":   "fast-route",
		"CLAUDE_CODE_SUBAGENT_MODEL":   "sub-route",
	} {
		if specials[key] != want {
			t.Fatalf("provider route model %s = %q, want %q", key, specials[key], want)
		}
	}
	for _, gone := range []string{"ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL"} {
		if _, ok := specials[gone]; ok {
			t.Fatalf("provider route kept unrelated model %s", gone)
		}
	}

	parsed := ParseTierOverrides([]string{"haiku=gemini-gamma-xhigh[1m]", "opus=caller-opus[1m]"})
	explicit := SessionEnv(inherited, routeEnv, true, parsed)
	if explicit["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "gemini-gamma-xhigh" {
		t.Fatalf("explicit haiku = %q, want parsed override without marker", explicit["ANTHROPIC_DEFAULT_HAIKU_MODEL"])
	}
	if explicit["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "caller-opus" {
		t.Fatalf("explicit opus = %q, want explicit override over route", explicit["ANTHROPIC_DEFAULT_OPUS_MODEL"])
	}
	if explicit["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "deepseek-v4.1-flash" {
		t.Fatalf("explicit sonnet = %q, want untouched route model", explicit["ANTHROPIC_DEFAULT_SONNET_MODEL"])
	}

	// A direct override map is applied verbatim (marker preserved); empty
	// models and non-MODEL_ENV aliases are ignored.
	direct := SessionEnv(inherited, routeEnv, true, map[string]string{
		"sonnet": "claude-sonnet-5-5[1m]",
		"opus":   "",
		"custom": "must-not-appear",
	})
	if direct["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "claude-sonnet-5-5[1m]" {
		t.Fatalf("direct override sonnet = %q, want marker preserved", direct["ANTHROPIC_DEFAULT_SONNET_MODEL"])
	}
	if direct["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "claude-opus-5-5[1m]" {
		t.Fatalf("empty direct opus override changed route opus: %q", direct["ANTHROPIC_DEFAULT_OPUS_MODEL"])
	}
	if _, ok := direct["ANTHROPIC_DEFAULT_CUSTOM_MODEL"]; ok {
		t.Fatal("direct override for non-MODEL_ENV alias was applied")
	}

	nativeOverride := SessionEnv(inherited, routeEnv, false, map[string]string{"opus": "caller-opus"})
	if nativeOverride["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "caller-opus" {
		t.Fatalf("native explicit opus = %q, want caller-opus over inherited", nativeOverride["ANTHROPIC_DEFAULT_OPUS_MODEL"])
	}
	if nativeOverride["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "gpt-5.6-luna" {
		t.Fatalf("native explicit lost caller haiku: %q", nativeOverride["ANTHROPIC_DEFAULT_HAIKU_MODEL"])
	}
	if _, ok := nativeOverride["ANTHROPIC_DEFAULT_FABLE_MODEL"]; ok {
		t.Fatal("native explicit leaked route fable")
	}
}

func TestTierEdgeTiersProviderAmbientAndExplicit(t *testing.T) {
	inherited := map[string]string{
		"PATH":                          "/bin",
		"ANTHROPIC_DEFAULT_FABLE_MODEL": "gpt-6.2-astra",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":  "gemini-4-neon",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL": "deepseek-v4.1-flash",
	}
	routeEnv := map[string]string{
		"ANTHROPIC_BASE_URL":             "http://127.0.0.1:51010",
		"ANTHROPIC_API_KEY":              "bridge-key",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   "claude-opus-5-5-high",
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-sonnet-5-5-high[1m]",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "gemini-4-hydrogen-xhigh",
	}
	assertEqualMap(t, "ambient edge tiers", EdgeTiers(inherited, routeEnv, false, nil), map[string]string{
		"fable": "gpt-6.2-astra",
		"opus":  "gemini-4-neon",
		"haiku": "deepseek-v4.1-flash",
	})
	assertEqualMap(t, "provider edge tiers", EdgeTiers(inherited, routeEnv, true, nil), map[string]string{
		"opus":   "claude-opus-5-5-high",
		"sonnet": "claude-sonnet-5-5-high",
		"haiku":  "gemini-4-hydrogen-xhigh",
	})

	parsed := ParseTierOverrides([]string{"haiku=gemini-gamma-xhigh[1m]", "custom=ignored"})
	assertEqualMap(t, "provider edge tiers with overrides", EdgeTiers(inherited, routeEnv, true, parsed), map[string]string{
		"opus":   "claude-opus-5-5-high",
		"sonnet": "claude-sonnet-5-5-high",
		"haiku":  "gemini-gamma-xhigh",
	})
	assertEqualMap(t, "ambient edge tiers with overrides", EdgeTiers(inherited, routeEnv, false, parsed), map[string]string{
		"fable": "gpt-6.2-astra",
		"opus":  "gemini-4-neon",
		"haiku": "gemini-gamma-xhigh",
	})

	// edge_tiers trims only the exact lowercase marker from overrides and
	// ignores blank alias/model and unknown aliases.
	direct := map[string]string{
		"haiku": "caller-haiku[1m]",
		"opus":  "case-marker[1M]",
		"fable": "",
		"":      "blank-alias",
		"weird": "unknown-alias",
	}
	assertEqualMap(t, "edge tiers exact overrides", EdgeTiers(inherited, routeEnv, true, direct), map[string]string{
		"opus":   "case-marker[1M]",
		"sonnet": "claude-sonnet-5-5-high",
		"haiku":  "caller-haiku",
	})

	// Python parity: an override keyed by an uppercase alias whose env key is
	// in MODEL_ENV is stored under the original alias spelling.
	upper := EdgeTiers(inherited, routeEnv, true, map[string]string{"FABLE": "gpt-x[1m]"})
	if upper["FABLE"] != "gpt-x" {
		t.Fatalf("edge_tiers uppercase alias key = %#v, want FABLE=gpt-x", upper)
	}
	if _, ok := upper["fable"]; ok {
		t.Fatalf("edge_tiers folded uppercase alias key: %#v", upper)
	}

	if empty := EdgeTiers(nil, nil, true, nil); empty == nil || len(empty) != 0 {
		t.Fatalf("EdgeTiers(nil) = %#v, want non-nil empty map", empty)
	}

	// A route serving the advisor keeps advisor=0 through tier resolution and
	// into the session's nested-launch seam.
	routeEnv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] = "0"
	routeEnv["CLAUDE_CODE_MODEL_CAPABILITIES"] = "route-mask=-x"
	routeEnv["CLAUDE_CODE_ALWAYS_ENABLE_EFFORT"] = "0"
	senv := SessionEnv(inherited, routeEnv, true, nil)
	if senv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" {
		t.Fatalf("route advisor 0 lost in session env: %q", senv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"])
	}
	if senv["CCMORPH_EDGE_ROUTE_ENV"] != "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0\nCLAUDE_CODE_MODEL_CAPABILITIES=route-mask=-x\nCLAUDE_CODE_ALWAYS_ENABLE_EFFORT=0" {
		t.Fatalf("route advisor 0 lost in edge route env: %q", senv["CCMORPH_EDGE_ROUTE_ENV"])
	}
	// For a provider route the edge tiers keep the same-family route pins.
	assertEqualMap(t, "provider tiers after advisor route", EdgeTiers(inherited, routeEnv, true, nil), map[string]string{
		"opus":   "claude-opus-5-5-high",
		"sonnet": "claude-sonnet-5-5-high",
		"haiku":  "gemini-4-hydrogen-xhigh",
	})
}

func TestModelMapPinnedAndClean(t *testing.T) {
	raw := map[string]any{
		"claude-opus-5-5":       "opus-served[1m]",
		"claude-sonnet-5-5[1m]": "sonnet-served[1M]",
		"empty-model":           "",
		"":                      "no-key",
		"num":                   42,
		"nil":                   nil,
		"bool":                  true,
		"list":                  []any{"x"},
		"nested":                map[string]any{"a": "b"},
	}
	assertEqualMap(t, "CleanModelMap", CleanModelMap(raw), map[string]string{
		"claude-opus-5-5":       "opus-served",
		"claude-sonnet-5-5[1m]": "sonnet-served[1M]",
	})
	for name, nonMap := range map[string]any{
		"nil":    nil,
		"string": "not a map",
		"number": 7,
		"list":   []any{"a", "b"},
	} {
		if got := CleanModelMap(nonMap); got == nil || len(got) != 0 {
			t.Fatalf("CleanModelMap(%s) = %#v, want non-nil empty map", name, got)
		}
	}
	assertEqualMap(t, "CleanModelMap string map", CleanModelMap(map[string]string{
		"a": "b[1m]",
		"":  "x",
		"c": "",
	}), map[string]string{"a": "b"})

	pm := func(base map[string]string) map[string]string { return PinnedModelMap(base) }
	for name, base := range map[string]map[string]string{
		"nil":     nil,
		"missing": {"PATH": "/bin"},
		"empty":   {"CCMORPH_MODEL_MAP": ""},
		"invalid": {"CCMORPH_MODEL_MAP": "{"},
		"array":   {"CCMORPH_MODEL_MAP": `["a"]`},
		"null":    {"CCMORPH_MODEL_MAP": `null`},
		"scalar":  {"CCMORPH_MODEL_MAP": `"x"`},
	} {
		if got := pm(base); got == nil || len(got) != 0 {
			t.Fatalf("PinnedModelMap(%s) = %#v, want non-nil empty map", name, got)
		}
	}
	assertEqualMap(t, "PinnedModelMap valid", pm(map[string]string{
		"CCMORPH_MODEL_MAP": `{"claude-opus-5-5":"served[1m]","claude-sonnet-5-5":"served-twin[1M]","skip":12,"empty":"","nested":{"a":"b"}}`,
	}), map[string]string{
		"claude-opus-5-5":   "served",
		"claude-sonnet-5-5": "served-twin[1M]",
	})
	assertEqualMap(t, "PinnedModelMap last duplicate wins", pm(map[string]string{
		"CCMORPH_MODEL_MAP": `{"a":"first","a":"second[1m]"}`,
	}), map[string]string{"a": "second"})
}

func TestModelMapGetTiersAndGetModelMap(t *testing.T) {
	const corePath = "/opt/ccmorph/libexec/ccmorph-core"
	docs := map[string]string{
		"gw": `{
			"profile":"gw",
			"type":"apikey",
			"tiers":{"fable":"gpt-6-astra[1m]","opus":"claude-opus-5-5[1M]","sonnet":"","haiku":7,"extra":true},
			"model_map":{"claude-opus-5-5":"served[1m]","":"x","num":3}
		}`,
		"empty":   `{"tiers":{}}`,
		"notiers": `{"model_map":{"a":"b[1m]"}}`,
		"badjson": `not json`,
		"array":   `[]`,
	}
	var calls []CoreCall
	run := func(call CoreCall) (CoreResult, error) {
		calls = append(calls, call)
		name := call.Args[2]
		if name == "fail" {
			return CoreResult{}, errors.New("boom")
		}
		out, ok := docs[name]
		if !ok {
			return CoreResult{ExitCode: 1, Stderr: "missing profile\n"}, nil
		}
		return CoreResult{Stdout: out}, nil
	}

	snap := NewProfileSnapshot(run, corePath)
	assertEqualMap(t, "GetTiers gw", snap.GetTiers("gw"), map[string]string{
		"fable": "gpt-6-astra",
		"opus":  "claude-opus-5-5[1M]",
	})
	assertEqualMap(t, "GetModelMap gw", snap.GetModelMap("gw"), map[string]string{
		"claude-opus-5-5": "served",
	})
	if len(calls) != 1 {
		t.Fatalf("snapshot fetched gw %d times, want 1 shared cli get call", len(calls))
	}
	call := calls[0]
	if call.Path != corePath {
		t.Fatalf("snapshot core path = %q, want %q", call.Path, corePath)
	}
	assertEqualSlice(t, "snapshot argv", call.Args, []string{"cli", "get", "gw", "--json"})
	if call.Timeout != profileJSONTimeout {
		t.Fatalf("snapshot timeout = %v, want %v", call.Timeout, profileJSONTimeout)
	}
	// Re-asking either projection reuses the cached document.
	_ = snap.GetTiers("gw")
	_ = snap.GetModelMap("gw")
	if len(calls) != 1 {
		t.Fatalf("snapshot refetched gw, calls = %d", len(calls))
	}

	emptyTiers := snap.GetTiers("empty")
	if emptyTiers == nil || len(emptyTiers) != 0 {
		t.Fatalf("GetTiers(empty tiers object) = %#v, want non-nil empty map", emptyTiers)
	}
	emptyMap := snap.GetModelMap("empty")
	if emptyMap == nil || len(emptyMap) != 0 {
		t.Fatalf("GetModelMap(no model_map) = %#v, want non-nil empty map", emptyMap)
	}
	if len(calls) != 2 {
		t.Fatalf("empty document fetched %d times, want once", len(calls)-1)
	}

	if got := snap.GetTiers("notiers"); got != nil {
		t.Fatalf("GetTiers(no tiers) = %#v, want nil", got)
	}
	assertEqualMap(t, "GetModelMap(notiers)", snap.GetModelMap("notiers"), map[string]string{"a": "b"})
	if len(calls) != 3 {
		t.Fatalf("notiers document fetched more than once: calls = %d", len(calls))
	}

	for _, name := range []string{"missing", "badjson", "array", "fail"} {
		before := len(calls)
		if got := snap.GetTiers(name); got != nil {
			t.Fatalf("GetTiers(%s) = %#v, want nil", name, got)
		}
		if got := snap.GetModelMap(name); got != nil {
			t.Fatalf("GetModelMap(%s) = %#v, want nil", name, got)
		}
		if len(calls) != before+1 {
			t.Fatalf("failed profile %s fetched %d times, want 1 cached failure", name, len(calls)-before)
		}
	}

	// A fresh snapshot does not share another's cache.
	before := len(calls)
	snap2 := NewProfileSnapshot(run, corePath)
	assertEqualMap(t, "fresh snapshot GetTiers gw", snap2.GetTiers("gw"), map[string]string{
		"fable": "gpt-6-astra",
		"opus":  "claude-opus-5-5[1M]",
	})
	if len(calls) != before+1 {
		t.Fatalf("fresh snapshot did not refetch gw: calls delta %d", len(calls)-before)
	}

	// One-shot helpers each create their own snapshot, so they refetch.
	before = len(calls)
	assertEqualMap(t, "one-shot GetTiers", GetTiers(run, corePath, "gw"), map[string]string{
		"fable": "gpt-6-astra",
		"opus":  "claude-opus-5-5[1M]",
	})
	assertEqualMap(t, "one-shot GetModelMap", GetModelMap(run, corePath, "gw"), map[string]string{
		"claude-opus-5-5": "served",
	})
	if len(calls) != before+2 {
		t.Fatalf("one-shot helpers made %d calls, want 2", len(calls)-before)
	}
	assertEqualMap(t, "one-shot GetModelMap notiers", GetModelMap(run, corePath, "notiers"), map[string]string{"a": "b"})
	if got := GetTiers(run, corePath, "missing"); got != nil {
		t.Fatalf("one-shot GetTiers(missing) = %#v, want nil", got)
	}
}

type scriptedAnswer struct {
	result CoreResult
	err    error
}

type scriptedHostCore struct {
	calls   []CoreCall
	answers map[string][]scriptedAnswer
}

func (s *scriptedHostCore) run(call CoreCall) (CoreResult, error) {
	s.calls = append(s.calls, call)
	route := call.Args[2]
	queue := s.answers[route]
	if len(queue) == 0 {
		return CoreResult{ExitCode: 1}, nil
	}
	next := queue[0]
	s.answers[route] = queue[1:]
	return next.result, next.err
}

func jsonAnswer(v any) scriptedAnswer {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return scriptedAnswer{result: CoreResult{Stdout: string(data)}}
}

func TestTierProfileStampsAndHostTiers(t *testing.T) {
	t.Run("ProfileStamps", func(t *testing.T) {
		stateRoot := t.TempDir()
		for _, item := range []struct {
			route string
			when  time.Time
		}{
			{"b", time.Unix(1700000200, 0)},
			{"a", time.Unix(1700000100, 0)},
		} {
			path := filepath.Join(stateRoot, item.route+".conf")
			if err := os.WriteFile(path, []byte("tier.opus=x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, item.when, item.when); err != nil {
				t.Fatal(err)
			}
		}
		infoA, err := os.Stat(filepath.Join(stateRoot, "a.conf"))
		if err != nil {
			t.Fatal(err)
		}
		infoB, err := os.Stat(filepath.Join(stateRoot, "b.conf"))
		if err != nil {
			t.Fatal(err)
		}
		stamps := ProfileStamps(stateRoot, []string{"missing", "b", "a"})
		if len(stamps) != 3 {
			t.Fatalf("ProfileStamps len = %d, want 3", len(stamps))
		}
		if !stamps[0].Present || !stamps[0].ModTime.Equal(infoA.ModTime()) {
			t.Fatalf("stamp a = %#v, want present mtime %v", stamps[0], infoA.ModTime())
		}
		if !stamps[1].Present || !stamps[1].ModTime.Equal(infoB.ModTime()) {
			t.Fatalf("stamp b = %#v, want present mtime %v", stamps[1], infoB.ModTime())
		}
		if stamps[2].Present || !stamps[2].ModTime.IsZero() {
			t.Fatalf("stamp missing = %#v, want absent zero", stamps[2])
		}
		if got := ProfileStamps(stateRoot, nil); got == nil || len(got) != 0 {
			t.Fatalf("ProfileStamps(nil routes) = %#v, want non-nil empty", got)
		}
	})

	t.Run("ProviderTiersRouteAndModelMap", func(t *testing.T) {
		confTiers := map[string]any{
			"opus":   "claude-alpha-high",
			"sonnet": "claude-beta-high",
			"weird":  "route-weird",
			"fable":  "",
			"haiku":  5,
		}
		mergedTiers := map[string]any{
			"opus":   "claude-alpha-high",
			"sonnet": "claude-beta-high",
			"haiku":  "settings-fallback-haiku",
		}
		core := &scriptedHostCore{answers: map[string][]scriptedAnswer{
			"agy": {jsonAnswer(map[string]any{
				"profile":     "agy",
				"type":        "provider",
				"tiers":       mergedTiers,
				"tiers_route": confTiers,
				"model_map": map[string]any{
					"claude-opus-5-5": "served[1m]",
					"skip":            1,
					"empty":           "",
				},
			})},
			"agy-fallback": {jsonAnswer(map[string]any{
				"type":        "provider",
				"tiers":       map[string]any{"opus": "claude-opus-5-5", "sonnet": "fallback-sonnet", "weird": "x"},
				"tiers_route": nil,
			})},
			"agy-empty-route": {jsonAnswer(map[string]any{
				"type":        "provider",
				"tiers":       mergedTiers,
				"tiers_route": map[string]any{},
			})},
		}}
		var logs []string
		host := NewHostTiers(core.run, "/core/ccmorph-core", func(line string) { logs = append(logs, line) })

		if got := host.RouteModelMap("unread"); got == nil || len(got) != 0 {
			t.Fatalf("RouteModelMap(unread) = %#v, want non-nil empty map", got)
		}

		text := "route=agy\n" +
			"tier.haiku=gemini-gamma-xhigh\n" +
			"# tier.opus=commented\n" +
			"tier.opus=line-opus # trailing note\n" +
			"tier.custom=unknown\n" +
			"tier.sonnet=\n"
		got := host.RouteTiers("agy", text)
		assertEqualMap(t, "provider RouteTiers", got, map[string]string{
			"opus":   "line-opus",
			"sonnet": "claude-beta-high",
			"haiku":  "gemini-gamma-xhigh",
		})
		if len(core.calls) != 1 {
			t.Fatalf("provider RouteTiers core calls = %d, want 1", len(core.calls))
		}
		call := core.calls[0]
		if call.Path != "/core/ccmorph-core" || call.Timeout != profileJSONTimeout {
			t.Fatalf("host core call path/timeout = %q/%v", call.Path, call.Timeout)
		}
		assertEqualSlice(t, "host core argv", call.Args, []string{"cli", "get", "agy", "--json"})
		assertEqualMap(t, "RouteModelMap agy", host.RouteModelMap("agy"), map[string]string{
			"claude-opus-5-5": "served",
		})
		if len(logs) != 0 {
			t.Fatalf("successful read logged %#v", logs)
		}

		// Provider without a dict tiers_route falls back to tiers and still
		// filters only by known alias and non-empty model (no family filter).
		assertEqualMap(t, "provider fallback tiers", host.RouteTiers("agy-fallback", ""), map[string]string{
			"opus":   "claude-opus-5-5",
			"sonnet": "fallback-sonnet",
		})
		// A present empty tiers_route object is preferred over merged tiers.
		assertEqualMap(t, "provider empty tiers_route", host.RouteTiers("agy-empty-route", "tier.haiku=h"), map[string]string{
			"haiku": "h",
		})
	})

	t.Run("NonProviderTierMapAndLines", func(t *testing.T) {
		core := &scriptedHostCore{answers: map[string][]scriptedAnswer{
			"gw": {jsonAnswer(map[string]any{
				"type": "apikey",
				"tiers": map[string]any{
					"fable":  "gpt-6-astra",
					"opus":   "claude-opus-5-5",
					"sonnet": "claude-sonnet-5-5[1m]",
					"haiku":  "deepseek-v4.1-flash",
					"custom": "weird-model",
				},
				"tiers_route": map[string]any{"opus": "must-not-be-used"},
			})},
			"gateway": {
				jsonAnswer(map[string]any{
					"type":  "apikey",
					"tiers": map[string]any{"opus": "claude-opus-5-5[1m]"},
				}),
				jsonAnswer(map[string]any{
					"type":  "apikey",
					"tiers": map[string]any{"opus": "claude-opus-5-5[1m]"},
				}),
			},
		}}
		host := NewHostTiers(core.run, "/core", nil)
		text := "route=gw\n" +
			"tier.opus=override-opus\n" +
			"tier.sonnet=line-sonnet\n" +
			"tier.haiku=gemini-gamma-xhigh\n" +
			"tier.other=x\n" +
			"# tier.fable=commented\n" +
			"tier.fable=line-fable # note\n"
		assertEqualMap(t, "non-provider RouteTiers", host.RouteTiers("gw", text), map[string]string{
			"fable":  "line-fable",
			"opus":   "override-opus",
			"sonnet": "line-sonnet",
			"haiku":  "gemini-gamma-xhigh",
		})
		// Same-family Claude models are skipped by tier_map even with markers;
		// a tier. line can still pin that alias.
		assertEqualMap(t, "same-family tier_map", host.RouteTiers("gateway", "route=gateway\n"), map[string]string{})
		assertEqualMap(t, "line overrides same-family", host.RouteTiers("gateway", "route=gateway\ntier.opus=my-opus\n"), map[string]string{
			"opus": "my-opus",
		})
		// Model maps are cached even when no tiers object exists.
		core.answers["notiers"] = []scriptedAnswer{jsonAnswer(map[string]any{
			"type":      "apikey",
			"model_map": map[string]any{"claude-opus-5-5": "served[1m]"},
		})}
		if got := host.ReadProfileTiers("notiers"); got != nil {
			t.Fatalf("ReadProfileTiers(no tiers) = %#v, want nil", got)
		}
		assertEqualMap(t, "model map cached on a no-tiers read", host.RouteModelMap("notiers"), map[string]string{
			"claude-opus-5-5": "served",
		})
		// A config line with spaces and an inline comment trims to its value.
		assertEqualMap(t, "TierMapFromText spacing", TierMapFromText("route=gw\ntier.opus = m  # note\n", nil), map[string]string{
			"opus": "m",
		})
	})

	t.Run("FailedReadPinsLastMapAndLogsOnce", func(t *testing.T) {
		firstRead := map[string]any{
			"type": "apikey",
			"tiers": map[string]any{
				"opus":   "opus-model",
				"sonnet": "sonnet-model",
				"haiku":  "haiku-model",
			},
		}
		recovered := map[string]any{
			"type":  "apikey",
			"tiers": map[string]any{"opus": "recovered-opus", "haiku": "recovered-haiku"},
		}
		core := &scriptedHostCore{answers: map[string][]scriptedAnswer{
			"flaky": {
				jsonAnswer(firstRead),
				{result: CoreResult{ExitCode: 1, Stderr: "gone"}},
				{result: CoreResult{ExitCode: 1}},
				jsonAnswer(recovered),
				{err: errors.New("exec boom")},
			},
			"never-read": {
				{result: CoreResult{ExitCode: 1}},
				{result: CoreResult{ExitCode: 1}},
			},
			"exec-error": {
				{err: errors.New("exec boom")},
			},
		}}
		var logs []string
		host := NewHostTiers(core.run, "/core", func(line string) { logs = append(logs, line) })

		assertEqualMap(t, "first successful read", host.RouteTiers("flaky", "tier.opus=line-a\n"), map[string]string{
			"opus":   "line-a",
			"sonnet": "sonnet-model",
			"haiku":  "haiku-model",
		})
		if len(logs) != 0 {
			t.Fatalf("successful read logged %#v", logs)
		}
		assertEqualMap(t, "first failure keeps last map", host.RouteTiers("flaky", "tier.opus=line-b\n"), map[string]string{
			"opus":   "line-b",
			"sonnet": "sonnet-model",
			"haiku":  "haiku-model",
		})
		if len(logs) != 1 {
			t.Fatalf("first failure logged %d lines, want 1: %#v", len(logs), logs)
		}
		wantLog := "flaky: cannot read the profile's tiers (ccmorph get flaky --json); pinning the last read map and the tier. lines"
		if logs[0] != wantLog {
			t.Fatalf("failure log = %q, want %q", logs[0], wantLog)
		}
		assertEqualMap(t, "second failure stays quiet", host.RouteTiers("flaky", "tier.opus=line-c\n"), map[string]string{
			"opus":   "line-c",
			"sonnet": "sonnet-model",
			"haiku":  "haiku-model",
		})
		if len(logs) != 1 {
			t.Fatalf("second consecutive failure logged again: %#v", logs)
		}
		assertEqualMap(t, "recovery reads new map", host.RouteTiers("flaky", "tier.opus=line-d\n"), map[string]string{
			"opus":  "line-d",
			"haiku": "recovered-haiku",
		})
		if len(logs) != 1 {
			t.Fatalf("recovery logged: %#v", logs)
		}
		assertEqualMap(t, "failure after recovery", host.RouteTiers("flaky", "tier.opus=line-e\n"), map[string]string{
			"opus":  "line-e",
			"haiku": "recovered-haiku",
		})
		if len(logs) != 2 {
			t.Fatalf("new failure episode logged %d lines, want 2 total: %#v", len(logs), logs)
		}

		// Never read: only the tier. lines; one log per episode.
		assertEqualMap(t, "never read fresh", host.RouteTiers("never-read", "tier.fable=gpt-6-astra\n"), map[string]string{
			"fable": "gpt-6-astra",
		})
		assertEqualMap(t, "never read second failure", host.RouteTiers("never-read", "tier.fable=gpt-6-astra\n"), map[string]string{
			"fable": "gpt-6-astra",
		})
		if len(logs) != 3 {
			t.Fatalf("never-read failures logged %d lines total, want 3: %#v", len(logs), logs)
		}
		if logs[2] != "never-read: cannot read the profile's tiers (ccmorph get never-read --json); pinning the last read map and the tier. lines" {
			t.Fatalf("never-read log = %q", logs[2])
		}

		// An executor error behaves as an unreadable profile.
		assertEqualMap(t, "executor error read", host.RouteTiers("exec-error", ""), map[string]string{})
		if len(logs) != 4 {
			t.Fatalf("exec-error failure logged %d total, want 4: %#v", len(logs), logs)
		}
	})

	t.Run("ScriptedCoreCallShapeAndMissingTiers", func(t *testing.T) {
		core := &scriptedHostCore{answers: map[string][]scriptedAnswer{
			"badjson":                {{result: CoreResult{Stdout: "not json"}}},
			"array":                  {{result: CoreResult{Stdout: "[]"}}},
			"badtiers":               {{result: CoreResult{Stdout: `{"type":"apikey","tiers":[]}`}}},
			"provider-missing-tiers": {{result: CoreResult{Stdout: `{"type":"provider"}`}}},
		}}
		var logs []string
		host := NewHostTiers(core.run, "/core", func(string) {})
		host.Log = func(line string) { logs = append(logs, line) }
		for _, route := range []string{"badjson", "array", "badtiers", "provider-missing-tiers"} {
			if got := host.ReadProfileTiers(route); got != nil {
				t.Fatalf("ReadProfileTiers(%s) = %#v, want nil", route, got)
			}
		}
		if len(logs) != 0 {
			t.Fatalf("ReadProfileTiers itself logged: %#v", logs)
		}
		// Provider without tiers_route or tiers reads as nil and falls back to lines.
		if got := host.RouteTiers("provider-missing-tiers", "tier.haiku=h\n"); !reflect.DeepEqual(got, map[string]string{"haiku": "h"}) {
			t.Fatalf("provider-missing-tiers RouteTiers = %#v", got)
		}
		// Shape sanity: every call was cli get <route> --json.
		for _, call := range core.calls {
			if len(call.Args) != 4 || call.Args[0] != "cli" || call.Args[1] != "get" || call.Args[3] != "--json" {
				t.Fatalf("unexpected host argv: %#v", call.Args)
			}
		}
	})

	t.Run("RouteServingAdvisorSurvivesTiersLookup", func(t *testing.T) {
		core := &scriptedHostCore{answers: map[string][]scriptedAnswer{
			"advisor-route": {jsonAnswer(map[string]any{
				"type":  "provider",
				"tiers": map[string]any{"opus": "claude-opus-5-5-high", "haiku": "gemini-4-hydrogen-xhigh"},
			})},
		}}
		host := NewHostTiers(core.run, "/core", nil)
		got := host.RouteTiers("advisor-route", "")
		assertEqualMap(t, "advisor route tiers", got, map[string]string{
			"opus":  "claude-opus-5-5-high",
			"haiku": "gemini-4-hydrogen-xhigh",
		})
		routeEnv := map[string]string{
			"ANTHROPIC_BASE_URL":               "http://127.0.0.1:51010",
			"ANTHROPIC_API_KEY":                "bridge-key",
			"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0",
			"ANTHROPIC_DEFAULT_OPUS_MODEL":     "claude-opus-5-5-high",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL":    "gemini-4-hydrogen-xhigh",
		}
		senv := SessionEnv(map[string]string{"PATH": "/bin"}, routeEnv, true, nil)
		if senv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"] != "0" {
			t.Fatalf("advisor 0 lost after tiers lookup: %q", senv["CLAUDE_CODE_DISABLE_ADVISOR_TOOL"])
		}
		if senv["ANTHROPIC_DEFAULT_OPUS_MODEL"] != "claude-opus-5-5-high" ||
			senv["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "gemini-4-hydrogen-xhigh" {
			t.Fatalf("tiers lookup pins lost in session env: %#v", senv)
		}
		if _, ok := senv["ANTHROPIC_API_KEY"]; ok {
			t.Fatal("route credential leaked while advisor 0 was preserved")
		}
	})
}
