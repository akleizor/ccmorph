package rc

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
	"time"
	"unicode/utf8"
)

// FileStamp captures whether a config file currently exists and its mtime.
type FileStamp struct {
	Exists  bool
	ModTime time.Time
}

// MtimeOf returns the stamp for path or the underlying stat error.
func MtimeOf(path string) (FileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return FileStamp{}, err
	}
	return FileStamp{Exists: true, ModTime: fi.ModTime()}, nil
}

// ReadConfig reads UTF-8 config text from path. Any I/O failure or invalid UTF-8
// byte sequence logs a single line and returns ("", false) so the caller keeps
// its last successfully loaded folders running and retries on the next tick (#340).
func ReadConfig(path string, logf func(string, ...any)) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		emitConfigLog(logf, "config not read, keeping the loaded folders: %v", err)
		return "", false
	}
	if !utf8.Valid(data) {
		emitConfigLog(logf, "config not read, keeping the loaded folders: invalid utf-8 bytes")
		return "", false
	}
	return string(data), true
}

// ConfigSnapshot is the complete desired-state snapshot produced by a successful
// config or profile reload.
type ConfigSnapshot struct {
	Text       string
	Hosts      map[string]HostSpec
	Routes     []string
	Tiers      map[string]map[string]string
	ModelMaps  map[string]map[string]string
	Permission string
	Inference  string
}

func cloneSnapshot(s ConfigSnapshot) ConfigSnapshot {
	out := s
	if s.Hosts != nil {
		out.Hosts = make(map[string]HostSpec, len(s.Hosts))
		for folder, spec := range s.Hosts {
			out.Hosts[folder] = HostSpec{Route: spec.Route, Args: slices.Clone(spec.Args)}
		}
	}
	out.Routes = slices.Clone(s.Routes)
	if s.Tiers != nil {
		out.Tiers = make(map[string]map[string]string, len(s.Tiers))
		for r, m := range s.Tiers {
			out.Tiers[r] = maps.Clone(m)
		}
	}
	if s.ModelMaps != nil {
		out.ModelMaps = make(map[string]map[string]string, len(s.ModelMaps))
		for r, m := range s.ModelMaps {
			out.ModelMaps[r] = maps.Clone(m)
		}
	}
	return out
}

// ConfigReloader tracks config file and route profile mtimes and implements
// ccmorph-rc-hosts's #340 successful-read snapshot semantics:
//   - Only a successful read of the config and all route tiers commits stamps.
//   - An unreadable config or route retains the previous snapshot (and running
//     folders) and retries on the next Check even if mtimes are unchanged.
//   - Profile-only mtime changes on any loaded route trigger a desired-state
//     snapshot refresh without editing the hosts config file.
type ConfigReloader struct {
	ConfigPath string
	StateRoot  string
	Env        *EnvSession
	Logf       func(string, ...any)

	hasSeen         bool
	seen            FileStamp
	hasProfilesSeen bool
	profilesSeen    []ProfileStamp
	routes          []string
	snapshot        ConfigSnapshot
}

// NewConfigReloader builds a ConfigReloader watching configPath and profile
// confs under stateRoot.
func NewConfigReloader(configPath, stateRoot string, env *EnvSession, logf func(string, ...any)) *ConfigReloader {
	return &ConfigReloader{
		ConfigPath: configPath,
		StateRoot:  stateRoot,
		Env:        env,
		Logf:       logf,
		snapshot: ConfigSnapshot{
			Hosts:     make(map[string]HostSpec),
			Tiers:     make(map[string]map[string]string),
			ModelMaps: make(map[string]map[string]string),
		},
	}
}

// Snapshot returns a defensive copy of the last successfully loaded snapshot.
func (r *ConfigReloader) Snapshot() ConfigSnapshot {
	return cloneSnapshot(r.snapshot)
}

// Check polls configPath and loaded route profile stamps.
//
// Return values:
//   - (snap, true, true): config or profile stamps changed and reloaded cleanly.
//   - (snap, false, true): nothing changed since the last committed snapshot.
//   - (snap, false, false): config or route-tier read failed; the prior snapshot
//     is retained and reload stamps are left uncommitted for retry (#340).
func (r *ConfigReloader) Check(ctx context.Context) (ConfigSnapshot, bool, bool) {
	stamp, err := MtimeOf(r.ConfigPath)
	if err != nil && (!errors.Is(err, fs.ErrNotExist) || r.hasSeen && r.seen.Exists) {
		emitConfigLog(r.Logf, "config not statted, keeping the loaded folders: %v", err)
		return r.Snapshot(), false, false
	}
	profiles := ProfileStamps(r.StateRoot, r.routes)
	if r.hasSeen && stamp == r.seen && r.hasProfilesSeen && slices.Equal(profiles, r.profilesSeen) {
		return r.Snapshot(), false, true
	}

	var fresh string
	if stamp.Exists {
		text, ok := ReadConfig(r.ConfigPath, r.Logf)
		if !ok {
			return r.Snapshot(), false, false
		}
		fresh = text
	}

	want := ParseHostsConfig(fresh, r.Logf)
	routeSet := make(map[string]struct{}, len(want))
	for _, spec := range want {
		routeSet[spec.Route] = struct{}{}
	}
	routes := make([]string, 0, len(routeSet))
	for route := range routeSet {
		routes = append(routes, route)
	}
	slices.Sort(routes)

	// Stat route profiles before reading tiers/model maps so an edit landing
	// mid-read reloads again on the next Check.
	profilesSeen := ProfileStamps(r.StateRoot, routes)

	tiers, modelMaps, ok := r.loadRouteMaps(ctx, routes, fresh)
	if !ok {
		return r.Snapshot(), false, false
	}

	r.seen = stamp
	r.hasSeen = true
	r.profilesSeen = profilesSeen
	r.hasProfilesSeen = true
	r.routes = routes
	r.snapshot = ConfigSnapshot{
		Text:       fresh,
		Hosts:      want,
		Routes:     routes,
		Tiers:      tiers,
		ModelMaps:  modelMaps,
		Permission: PermissionMode(fresh, r.Logf),
		Inference:  Inference(fresh),
	}
	return r.Snapshot(), true, true
}

func (r *ConfigReloader) loadRouteMaps(ctx context.Context, routes []string, fresh string) (map[string]map[string]string, map[string]map[string]string, bool) {
	tiers := make(map[string]map[string]string, len(routes))
	modelMaps := make(map[string]map[string]string, len(routes))
	for _, route := range routes {
		if r.Env != nil {
			pins, ok := r.Env.RouteTiers(ctx, route, fresh)
			if !ok {
				return nil, nil, false
			}
			tiers[route] = pins
			modelMaps[route] = r.Env.RouteModelMap(route)
		} else {
			tiers[route] = HostTierMap(fresh, nil)
			modelMaps[route] = make(map[string]string)
		}
	}
	return tiers, modelMaps, true
}
