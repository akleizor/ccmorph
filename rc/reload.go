package rc

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/util/paths"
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
	data, err := paths.ReadRegularFile(path)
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

// ConfigSnapshot is the desired state from the last readable hosts config.
// UnreadableRoutes lists routes with no successful profile read in this session.
type ConfigSnapshot struct {
	Text             string
	Hosts            map[string]HostSpec
	Routes           []string
	Tiers            map[string]map[string]string
	ModelMaps        map[string]map[string]string
	UnreadableRoutes map[string]bool
	Permission       string
	Inference        string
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
	out.UnreadableRoutes = maps.Clone(s.UnreadableRoutes)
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

// ConfigReloader tracks hosts-config and profile mtimes. A hosts-config read
// failure keeps the prior snapshot and stamps. Failed profile reads retain any
// last good route data and retry independently, even without an mtime change.
type ConfigReloader struct {
	ConfigPath string
	StateRoot  string
	Env        *EnvSession
	Logf       func(string, ...any)
	Now        func() time.Time // retry clock; defaults to time.Now

	hasSeen          bool
	seen             FileStamp
	configReadFailed bool
	hasProfilesSeen  bool
	profilesSeen     []ProfileStamp
	routes           []string
	snapshot         ConfigSnapshot
	failed           map[string]routeRetry
}

type routeRetry struct {
	next    time.Time
	backoff time.Duration
}

const (
	routeRetryInitial = 2 * time.Second
	routeRetryMax     = 30 * time.Second
)

// NewConfigReloader builds a ConfigReloader watching configPath and profile
// confs under stateRoot.
func NewConfigReloader(configPath, stateRoot string, env *EnvSession, logf func(string, ...any)) *ConfigReloader {
	return &ConfigReloader{
		ConfigPath: configPath,
		StateRoot:  stateRoot,
		Env:        env,
		Logf:       logf,
		Now:        time.Now,
		failed:     make(map[string]routeRetry),
		snapshot: ConfigSnapshot{
			Hosts:            make(map[string]HostSpec),
			Tiers:            make(map[string]map[string]string),
			ModelMaps:        make(map[string]map[string]string),
			UnreadableRoutes: make(map[string]bool),
		},
	}
}

// Snapshot returns a defensive copy of the last committed snapshot.
func (r *ConfigReloader) Snapshot() ConfigSnapshot {
	return cloneSnapshot(r.snapshot)
}

// Check polls the hosts config and route profiles. changed reports whether this
// is the first commit or the desired state differs from the prior snapshot. ok
// reports whether the config is readable (or absent at startup) and no route
// reads are outstanding. A snapshot can change even when ok is false.
func (r *ConfigReloader) Check(ctx context.Context) (ConfigSnapshot, bool, bool) {
	stamp, ok := r.configStamp()
	if !ok {
		return r.Snapshot(), false, false
	}
	configChanged := !r.hasSeen || stamp != r.seen
	profiles := ProfileStamps(r.StateRoot, r.routes)
	now := r.Now()
	newSnap := r.snapshot
	// After a stat outage, the same file can return with its original mtime.
	if configChanged || r.configReadFailed && stamp.Exists {
		if !r.refreshConfig(stamp, &newSnap) {
			return r.Snapshot(), false, false
		}
	} else if r.hasProfilesSeen && slices.Equal(profiles, r.profilesSeen) && !r.retryDue(now) {
		return r.Snapshot(), false, len(r.failed) == 0
	}

	newSnap.Tiers = make(map[string]map[string]string)
	newSnap.ModelMaps = make(map[string]map[string]string)
	newSnap.UnreadableRoutes = make(map[string]bool)
	newSnap.Routes = r.loadRoutes(ctx, &newSnap, configChanged || newSnap.Text != r.snapshot.Text, now, profiles)
	changed := !r.hasSeen || !reflect.DeepEqual(newSnap, r.snapshot)
	r.seen, r.hasSeen = stamp, true
	if changed {
		r.snapshot = newSnap
	}
	return r.Snapshot(), changed, len(r.failed) == 0
}

func (r *ConfigReloader) configStamp() (FileStamp, bool) {
	stamp, err := MtimeOf(r.ConfigPath)
	if err != nil && (!errors.Is(err, fs.ErrNotExist) || r.hasSeen && r.seen.Exists) {
		r.logConfigFailure("config not statted, keeping the loaded folders: %v", err)
		return FileStamp{}, false
	}
	if !stamp.Exists {
		r.configReadFailed = false
	}
	return stamp, true
}

func (r *ConfigReloader) logConfigFailure(format string, args ...any) {
	if !r.configReadFailed {
		emitConfigLog(r.Logf, format, args...)
		r.configReadFailed = true
	}
}

func (r *ConfigReloader) refreshConfig(stamp FileStamp, snap *ConfigSnapshot) bool {
	var fresh string
	if stamp.Exists {
		text, ok := ReadConfig(r.ConfigPath, r.logConfigFailure)
		if !ok {
			return false
		}
		r.configReadFailed = false
		fresh = text
	}
	if !r.hasSeen || fresh != snap.Text {
		snap.Text = fresh
		snap.Hosts = ParseHostsConfig(fresh, r.Logf)
		snap.Permission = PermissionMode(fresh, r.Logf)
		snap.Inference = Inference(fresh)
	}
	return true
}

func (r *ConfigReloader) retryDue(now time.Time) bool {
	for _, retry := range r.failed {
		if !now.Before(retry.next) {
			return true
		}
	}
	return false
}

func (r *ConfigReloader) loadRoutes(ctx context.Context, snap *ConfigSnapshot, configChanged bool, now time.Time, profiles []ProfileStamp) []string {
	routeSet := make(map[string]struct{}, len(snap.Hosts))
	for _, spec := range snap.Hosts {
		routeSet[spec.Route] = struct{}{}
	}
	routes := slices.Sorted(maps.Keys(routeSet))
	maps.DeleteFunc(r.failed, func(route string, _ routeRetry) bool {
		_, keep := routeSet[route]
		return !keep
	})

	// Sample stamps before reads so a profile edit during a read is seen next tick.
	if !slices.Equal(routes, r.routes) {
		profiles = ProfileStamps(r.StateRoot, routes)
	}
	for i, route := range routes {
		if configChanged || r.routeNeedsRead(route, profiles[i], now) {
			r.readRoute(ctx, snap, route)
			continue
		}
		snap.Tiers[route] = r.snapshot.Tiers[route]
		snap.ModelMaps[route] = r.snapshot.ModelMaps[route]
		if r.snapshot.UnreadableRoutes[route] {
			snap.UnreadableRoutes[route] = true
		}
	}
	r.profilesSeen, r.hasProfilesSeen, r.routes = profiles, true, routes
	return routes
}

func (r *ConfigReloader) routeNeedsRead(route string, stamp ProfileStamp, now time.Time) bool {
	i, seen := slices.BinarySearch(r.routes, route)
	if !seen || !r.hasProfilesSeen || stamp != r.profilesSeen[i] {
		return true
	}
	retry, failed := r.failed[route]
	return failed && !now.Before(retry.next)
}

func (r *ConfigReloader) readRoute(ctx context.Context, snap *ConfigSnapshot, route string) {
	if r.Env == nil {
		snap.Tiers[route] = HostTierMap(snap.Text, nil)
		snap.ModelMaps[route] = make(map[string]string)
		return
	}
	pins, ok := r.Env.RouteTiers(ctx, route, snap.Text)
	snap.Tiers[route] = pins
	if ok {
		delete(r.failed, route)
	} else {
		backoff := min(routeRetryMax, max(routeRetryInitial, 2*r.failed[route].backoff))
		r.failed[route] = routeRetry{next: r.Now().Add(backoff), backoff: backoff}
		if !r.Env.HasRouteTiers(route) {
			snap.UnreadableRoutes[route] = true
		}
	}
	snap.ModelMaps[route] = r.Env.RouteModelMap(route)
}
