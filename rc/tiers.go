package rc

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

// trimWindowMarker removes the exact lowercase [1m] 1M-context window marker
// Python's _trim_window_marker strips. It is deliberately case-sensitive,
// unlike modelid.TrimWindowMarker.
func trimWindowMarker(value string) string {
	return strings.TrimSuffix(value, modelid.WindowMarker)
}

func tierOverrideKey(alias string) string {
	return modelid.TierEnvKey(alias)
}

// PinnedTiers extracts the tier aliases and model values pinned in base's
// tier model variables (modelid.TierEnvKey), keyed by lowercase alias with
// the exact [1m] marker trimmed. Non-model-environment keys and empty values
// are ignored, matching Python's pinned_tiers.
func PinnedTiers(base map[string]string) map[string]string {
	out := map[string]string{}
	for _, alias := range modelid.TierWords {
		key := modelid.TierEnvKey(alias)
		if value := base[key]; value != "" {
			out[alias] = trimWindowMarker(value)
		}
	}
	return out
}

// CleanModelMap projects the parsed CCMORPH_MODEL_MAP document into the
// exact-match model map: only non-empty string keys with non-empty string
// values survive, with the exact lowercase [1m] marker trimmed. A non-map
// input yields an empty map.
func CleanModelMap(raw any) map[string]string {
	out := map[string]string{}
	switch parsed := raw.(type) {
	case map[string]any:
		for key, value := range parsed {
			s, ok := value.(string)
			if ok && key != "" && s != "" {
				out[key] = trimWindowMarker(s)
			}
		}
	case map[string]string:
		for key, value := range parsed {
			if key != "" && value != "" {
				out[key] = trimWindowMarker(value)
			}
		}
	}
	return out
}

// PinnedModelMap reads base's CCMORPH_MODEL_MAP variable. It is empty when
// the variable is missing, empty or not valid JSON, and otherwise the
// cleaned map; invalid entries are dropped rather than failing the launch.
func PinnedModelMap(base map[string]string) map[string]string {
	raw := ""
	if base != nil {
		raw = base["CCMORPH_MODEL_MAP"]
	}
	if raw == "" {
		return map[string]string{}
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return map[string]string{}
	}
	return CleanModelMap(parsed)
}

// EdgeTiers resolves the tier pins for an edge session. Route pins come from
// routeEnv when routeModels is true and from the inherited base environment
// otherwise, matching whether the session's model pins came from the route.
// Explicit caller overrides win for aliases whose model-environment key
// exists, with the exact [1m] marker trimmed; the map is keyed by the
// override's alias spelling.
func EdgeTiers(base, routeEnv map[string]string, routeModels bool, overrides map[string]string) map[string]string {
	source := base
	if routeModels {
		source = routeEnv
	}
	tiers := PinnedTiers(source)
	modelKeys := modelEnvSet()
	for alias, model := range overrides {
		if alias != "" && model != "" && modelKeys[tierOverrideKey(alias)] {
			tiers[alias] = trimWindowMarker(model)
		}
	}
	return tiers
}

// settingTierValues returns the trimmed settings values of every tier.* line
// in a profile conf text, after cutting each line at its first '#' comment,
// exactly as ccmorph-rc-hosts's config_lines/setting_text do.
func settingTierValues(text string) []string {
	var values []string
	for _, raw := range splitlines(text) {
		line := strings.TrimSpace(strings.SplitN(raw, "#", 2)[0])
		if !strings.HasPrefix(line, "tier.") {
			continue
		}
		if value := strings.TrimSpace(line[len("tier."):]); value != "" {
			values = append(values, value)
		}
	}
	return values
}

// TierMapFromText overlays the tier.* pins from a conf text onto profile's tiers,
// mimicking tier_map: profile entries whose model is a same-family
// claude-<alias> name are skipped, and each later tier.alias=model line wins
// over the profile and over earlier lines. Blank aliases or models are
// ignored. It is the Go port of ccmorph-rc-hosts's tier_map.
func TierMapFromText(text string, profileTiers map[string]string) map[string]string {
	out := map[string]string{}
	for alias, model := range profileTiers {
		if model != "" && !strings.HasPrefix(strings.ToLower(model), "claude-"+alias) {
			out[alias] = model
		}
	}
	for _, pin := range settingTierValues(text) {
		alias, model, _ := strings.Cut(pin, "=")
		alias = strings.TrimSpace(alias)
		model = strings.TrimSpace(model)
		if alias != "" && model != "" {
			out[alias] = model
		}
	}
	return out
}

// ProfileStamp is one route conf's relayed file stamp: Present reports
// whether stateRoot/<route>.conf exists, and ModTime is its modification
// time when present.
type ProfileStamp struct {
	Present bool
	ModTime time.Time
}

// ProfileStamps returns the stamps for routes in sorted route order, matching
// ccmorph-rc-hosts's profile_stamps. A missing or unstattable conf yields a
// zero stamp (Present false).
func ProfileStamps(stateRoot string, routes []string) []ProfileStamp {
	sorted := append([]string(nil), routes...)
	sort.Strings(sorted)
	root := newLogicalPath(stateRoot)
	out := make([]ProfileStamp, 0, len(sorted))
	for _, route := range sorted {
		info, err := os.Stat(root.join(route + ".conf").String())
		if err != nil {
			out = append(out, ProfileStamp{})
			continue
		}
		out = append(out, ProfileStamp{Present: true, ModTime: info.ModTime()})
	}
	return out
}

// HostTiers is the per-process state ccmorph-rc-hosts keeps while serving
// routes: each route's last read tier map, exact model map and profile type,
// plus which routes are in an unread episode for one-line logging. Like the
// Python host, the state is scoped to this value and the caller decides when
// a new server generation starts.
type HostTiers struct {
	Run      CoreExecutor
	CorePath string
	Log      func(string)

	profileTiers     map[string]map[string]string
	profileModelMaps map[string]map[string]string
	profileTypes     map[string]string
	unreadRoutes     map[string]bool
}

// NewHostTiers returns the host-side route tiers state for a serving
// generation. A nil run selects RunCore and a nil log drops warning lines.
func NewHostTiers(run CoreExecutor, corePath string, log func(string)) *HostTiers {
	return &HostTiers{
		Run:              run,
		CorePath:         corePath,
		Log:              log,
		profileTiers:     map[string]map[string]string{},
		profileModelMaps: map[string]map[string]string{},
		profileTypes:     map[string]string{},
		unreadRoutes:     map[string]bool{},
	}
}

func (h *HostTiers) ensure() {
	if h.profileTiers == nil {
		h.profileTiers = map[string]map[string]string{}
	}
	if h.profileModelMaps == nil {
		h.profileModelMaps = map[string]map[string]string{}
	}
	if h.profileTypes == nil {
		h.profileTypes = map[string]string{}
	}
	if h.unreadRoutes == nil {
		h.unreadRoutes = map[string]bool{}
	}
}

// ReadProfileTiers runs `cli get <route> --json` and returns the route's tier
// map, or nil when the profile cannot be read or carries no usable tiers
// object. It mirrors ccmorph-rc-hosts's read_profile_tiers: a readable
// document always updates the route's remembered type (when a string) and
// model map before the tiers lookup; a provider prefers its tiers_route
// object and otherwise falls back to tiers. Values that are not strings are
// dropped.
func (h *HostTiers) ReadProfileTiers(route string) map[string]string {
	h.ensure()
	run := h.Run
	if run == nil {
		run = RunCore
	}
	result, err := run(CoreCall{
		Path:    h.CorePath,
		Args:    []string{"cli", "get", route, "--json"},
		Timeout: profileJSONTimeout,
	})
	var doc map[string]any
	if err == nil && result.ExitCode == 0 {
		doc = decodeProfileJSON(result.Stdout)
	}
	if doc == nil {
		return nil
	}
	profileType, hasType := doc["type"].(string)
	if hasType {
		h.profileTypes[route] = profileType
	}
	h.profileModelMaps[route] = CleanModelMap(doc["model_map"])

	var rawTiers any
	if profileType == "provider" {
		if routeTiers, ok := doc["tiers_route"].(map[string]any); ok {
			rawTiers = routeTiers
		} else {
			tiers, ok := doc["tiers"]
			if !ok {
				return nil
			}
			rawTiers = tiers
		}
	} else {
		tiers, ok := doc["tiers"]
		if !ok {
			return nil
		}
		rawTiers = tiers
	}
	tiers, ok := rawTiers.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(tiers))
	for alias, value := range tiers {
		if model, ok := value.(string); ok {
			out[alias] = model
		}
	}
	return out
}

// RouteModelMap returns a copy of the route's last read exact model map, or
// an empty map when the route has not been read.
func (h *HostTiers) RouteModelMap(route string) map[string]string {
	h.ensure()
	out := map[string]string{}
	for key, value := range h.profileModelMaps[route] {
		out[key] = value
	}
	return out
}

// RouteTiers computes the effective tiers for one route from its conf text
// and its last readable profile tiers. It mirrors ccmorph-rc-hosts's
// route_tiers: a failed read pins the last good map (or none) and logs once
// per unread episode; a provider uses its tiers_route pins, filters to the
// four known aliases, and overlays non-empty tier.* lines for known aliases;
// other profile types use TierMapFromText filtered to the known aliases.
func (h *HostTiers) RouteTiers(route, text string) map[string]string {
	h.ensure()
	read := h.ReadProfileTiers(route)
	if read == nil {
		if !h.unreadRoutes[route] {
			h.unreadRoutes[route] = true
			if h.Log != nil {
				h.Log(fmt.Sprintf("%s: cannot read the profile's tiers (ccmorph get %s --json); pinning the last read map and the tier. lines", route, route))
			}
		}
		read = h.profileTiers[route]
		if read == nil {
			read = map[string]string{}
		}
	} else {
		delete(h.unreadRoutes, route)
		h.profileTiers[route] = read
	}

	if h.profileTypes[route] == "provider" {
		out := map[string]string{}
		for alias, model := range read {
			if model != "" && modelid.IsTier(alias) {
				out[alias] = model
			}
		}
		for _, pin := range settingTierValues(text) {
			alias, model, _ := strings.Cut(pin, "=")
			alias = strings.TrimSpace(alias)
			model = strings.TrimSpace(model)
			if modelid.IsTier(alias) && model != "" {
				out[alias] = model
			}
		}
		return out
	}

	out := map[string]string{}
	for alias, model := range TierMapFromText(text, read) {
		if modelid.IsTier(alias) {
			out[alias] = model
		}
	}
	return out
}
