package rc

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
)

// PinnedTiers extracts {alias: model} for the tier env vars present and
// non-empty in base, stripping any trailing window marker.
func PinnedTiers(base map[string]string) map[string]string {
	out := make(map[string]string)
	for _, tier := range modelid.TierWords() {
		if v := base[modelid.TierEnvKey(tier)]; v != "" {
			out[tier] = modelid.TrimWindowMarker(v)
		}
	}
	return out
}

// CleanModelMap extracts non-empty string->string pairs from a decoded JSON
// value, stripping any trailing window marker from each target value. Non-map
// inputs return an empty map.
func CleanModelMap(parsed any) map[string]string {
	out := make(map[string]string)
	switch m := parsed.(type) {
	case map[string]any:
		for k, raw := range m {
			v, ok := raw.(string)
			if ok && k != "" && v != "" {
				out[k] = modelid.TrimWindowMarker(v)
			}
		}
	case map[string]string:
		for k, v := range m {
			if k != "" && v != "" {
				out[k] = modelid.TrimWindowMarker(v)
			}
		}
	}
	return out
}

func parseJSONObject(raw string) (map[string]any, bool) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

// PinnedModelMap parses exact-ID {model: model} overrides from
// base["CCMORPH_MODEL_MAP"], stripping any trailing window marker.
func PinnedModelMap(base map[string]string) map[string]string {
	raw := base["CCMORPH_MODEL_MAP"]
	if raw == "" {
		return map[string]string{}
	}
	doc, ok := parseJSONObject(raw)
	if !ok {
		return map[string]string{}
	}
	return CleanModelMap(doc)
}

// EdgeTiers returns the {alias: model} pins for the edge proxy: for a provider
// route (or --route-models), routeEnv's pins; otherwise base's pins. Explicit
// --tier overrides win for any recognized modelid tier alias.
func EdgeTiers(base, routeEnv map[string]string, routeModels bool, overrides map[string]string) map[string]string {
	src := base
	if routeModels {
		src = routeEnv
	}
	tiers := PinnedTiers(src)
	for alias, model := range overrides {
		if alias != "" && model != "" && isModelEnvKey(modelid.TierEnvKey(alias)) {
			tiers[alias] = modelid.TrimWindowMarker(model)
		}
	}
	return tiers
}

// GetProfileJSON reads `ccmorph-core cli get <profile> --json` and caches the
// result for the lifetime of this EnvSession (never in a process global).
func (s *EnvSession) GetProfileJSON(ctx context.Context, profileName string) (map[string]any, bool) {
	if s.profileJSON != nil {
		if entry, cached := s.profileJSON[profileName]; cached {
			return entry.doc, entry.ok
		}
	}
	doc, ok := s.fetchProfileJSON(ctx, profileName)
	if s.profileJSON == nil {
		s.profileJSON = make(map[string]profileJSONEntry)
	}
	s.profileJSON[profileName] = profileJSONEntry{doc: doc, ok: ok}
	return doc, ok
}

func (s *EnvSession) fetchProfileJSON(ctx context.Context, profileName string) (map[string]any, bool) {
	res, err := s.runCore(ctx, 30*time.Second, s.CorePath, []string{"cli", "get", profileName, "--json"}, nil)
	if err != nil || res.ExitCode != 0 {
		return nil, false
	}
	return parseJSONObject(res.Stdout)
}

// GetTiers returns the profile's tier map from `ccmorph-core cli get <profile> --json`,
// stripping trailing window markers. Returns (nil, false) if unread or invalid.
func (s *EnvSession) GetTiers(ctx context.Context, profileName string) (map[string]string, bool) {
	doc, ok := s.GetProfileJSON(ctx, profileName)
	if !ok {
		return nil, false
	}
	rawTiers, ok := doc["tiers"].(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]string, len(rawTiers))
	for alias, raw := range rawTiers {
		if m, ok := raw.(string); ok && m != "" {
			out[alias] = modelid.TrimWindowMarker(m)
		}
	}
	return out, true
}

// GetModelMap returns the profile's exact-ID model_map from
// `ccmorph-core cli get <profile> --json`, stripping trailing window markers.
// Returns (nil, false) if the profile JSON could not be read, or (empty map, true)
// when model_map is unset.
func (s *EnvSession) GetModelMap(ctx context.Context, profileName string) (map[string]string, bool) {
	doc, ok := s.GetProfileJSON(ctx, profileName)
	if !ok {
		return nil, false
	}
	return CleanModelMap(doc["model_map"]), true
}

// tierSettingValues extracts `tier.<alias>=<model>` values from rc-hosts config
// text through the single SettingsRegistry reader.
func tierSettingValues(text string) []string {
	return SettingValues(text, SettingTier)
}

// HostTierMap returns the {alias: model} pins a host applies: out-of-family tiers
// from profileTiers (skipping aliases whose model begins with "claude-"+alias)
// overlaid by explicit `tier.<alias>=<model>` lines in configText.
func HostTierMap(configText string, profileTiers map[string]string) map[string]string {
	out := make(map[string]string)
	for alias, model := range profileTiers {
		if model != "" && !strings.HasPrefix(strings.ToLower(model), "claude-"+alias) {
			out[alias] = model
		}
	}
	for _, pin := range tierSettingValues(configText) {
		rawAlias, rawModel, _ := strings.Cut(pin, "=")
		alias := strings.TrimSpace(rawAlias)
		model := strings.TrimSpace(rawModel)
		if alias != "" && model != "" {
			out[alias] = model
		}
	}
	return out
}

// ReadProfileTiers reads a route's tier map from `ccmorph-core cli get <route> --json`,
// recording the route's profile type and exact-ID model_map on s. For a
// provider route it prefers `tiers_route` (conf-only declarations) to match
// `_route_env` 1:1. Returns (nil, false) on read failure.
func (s *EnvSession) ReadProfileTiers(ctx context.Context, route string) (map[string]string, bool) {
	doc, ok := s.fetchProfileJSON(ctx, route)
	if !ok {
		return nil, false
	}
	ptype, _ := doc["type"].(string)
	rawTiers := profileTierObject(doc, ptype)
	if rawTiers == nil {
		return nil, false
	}
	if s.routeTypes == nil {
		s.routeTypes = make(map[string]string)
	}
	s.routeTypes[route] = ptype
	if s.routeModelMaps == nil {
		s.routeModelMaps = make(map[string]map[string]string)
	}
	s.routeModelMaps[route] = CleanModelMap(doc["model_map"])

	tiers := make(map[string]string, len(rawTiers))
	for alias, raw := range rawTiers {
		if m, ok := raw.(string); ok {
			tiers[alias] = m
		}
	}
	return tiers, true
}

func profileTierObject(doc map[string]any, profileType string) map[string]any {
	if profileType == "provider" {
		if tr, ok := doc["tiers_route"].(map[string]any); ok {
			return tr
		}
	}
	tr, _ := doc["tiers"].(map[string]any)
	return tr
}

// RouteModelMap returns a copy of the last successfully read exact-ID model map
// for route, or an empty map if there is none.
func (s *EnvSession) RouteModelMap(route string) map[string]string {
	out := make(map[string]string)
	if s != nil && s.routeModelMaps != nil {
		maps.Copy(out, s.routeModelMaps[route])
	}
	return out
}

// ProfileStamp captures the modification time of one `<route>.conf` file, or
// Valid=false when the file cannot be statted.
type ProfileStamp struct {
	Valid   bool
	ModTime time.Time
}

// ProfileStamps returns the stat mtimes for sorted routes under stateRoot
// (`<stateRoot>/<route>.conf`), preserving Python's logical path semantics and
// missing-file tolerance.
func ProfileStamps(stateRoot string, routes []string) []ProfileStamp {
	sorted := slices.Clone(routes)
	slices.Sort(sorted)
	root := newLogicalPath(stateRoot)
	stamps := make([]ProfileStamp, len(sorted))
	for i, r := range sorted {
		fi, err := os.Stat(root.join(r + ".conf").String())
		if err != nil {
			continue
		}
		stamps[i] = ProfileStamp{Valid: true, ModTime: fi.ModTime()}
	}
	return stamps
}

// HasRouteTiers reports whether RouteTiers has read this route successfully,
// including profiles that declare no pins.
func (s *EnvSession) HasRouteTiers(route string) bool {
	_, ok := s.routeTiers[route]
	return ok
}

// RouteTiers resolves the {alias: model} pins a supervisor host for route
// applies: for provider routes every declared modelid alias (including
// same-family IDs) overlaid by explicit `tier.<alias>=<model>` lines; for other
// routes HostTierMap filtered to modelid tier aliases. The boolean reports whether
// the profile read succeeded. A failed read overlays current config pins on the
// last successfully read tiers (if any) and logs once until a read succeeds.
func (s *EnvSession) RouteTiers(ctx context.Context, route, configText string) (map[string]string, bool) {
	read, ok := s.ReadProfileTiers(ctx, route)
	if !ok {
		if s.unreadRoutes == nil {
			s.unreadRoutes = make(map[string]bool)
		}
		if !s.unreadRoutes[route] {
			s.unreadRoutes[route] = true
			s.logf("%s: cannot read the profile's tiers (ccmorph get %s --json)", route, route)
		}
		read = s.routeTiers[route]
	} else {
		delete(s.unreadRoutes, route)
		if s.routeTiers == nil {
			s.routeTiers = make(map[string]map[string]string)
		}
		s.routeTiers[route] = read
	}

	if s.routeTypes[route] == "provider" {
		out := make(map[string]string)
		for alias, model := range read {
			if model != "" && modelid.IsTier(alias) {
				out[alias] = model
			}
		}
		for _, pin := range tierSettingValues(configText) {
			rawAlias, rawModel, _ := strings.Cut(pin, "=")
			alias := strings.TrimSpace(rawAlias)
			model := strings.TrimSpace(rawModel)
			if modelid.IsTier(alias) && model != "" {
				out[alias] = model
			}
		}
		return out, ok
	}

	out := make(map[string]string)
	for alias, model := range HostTierMap(configText, read) {
		if modelid.IsTier(alias) {
			out[alias] = model
		}
	}
	return out, ok
}
