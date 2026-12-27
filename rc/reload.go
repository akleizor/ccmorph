package rc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/agentproxy"
)

// MtimeOf returns path's modification time, or (zero, false) when it cannot be
// statted (gone, or mid-replace), so no stat in a reload loop crashes it (#340).
func MtimeOf(path string) (time.Time, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

func readConfigBytes(path string, read func(string) ([]byte, error), log func(string)) (string, bool) {
	var data []byte
	var err error
	if read != nil {
		data, err = read(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err == nil && !utf8.Valid(data) {
		err = errors.New("invalid UTF-8: config bytes cannot be decoded")
	}
	if err != nil {
		logLine(log, "config not read, keeping the loaded folders: "+err.Error())
		return "", false
	}
	return string(data), true
}

// ReadConfig returns the config text, or ("", false) when it cannot be read or
// decoded, logging the failure. Callers keep the last loaded folders running
// and leave the observed mtime uncommitted so restoring readability retries.
func ReadConfig(path string, log func(string)) (string, bool) {
	return readConfigBytes(path, nil, log)
}

type configStamp struct {
	Valid   bool
	ModTime time.Time
}

func sameConfigStamp(a, b configStamp) bool {
	if a.Valid != b.Valid {
		return false
	}
	return !a.Valid || a.ModTime.Equal(b.ModTime)
}

func sameProfileStamps(a, b []ProfileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Valid != b[i].Valid {
			return false
		}
		if a[i].Valid && !a[i].ModTime.Equal(b[i].ModTime) {
			return false
		}
	}
	return true
}

// RunningHost describes one host the supervisor owns: a shared edge or a
// folder bridge. The reload comparison uses these fields to decide what stays
// up across a config or route-profile change.
type RunningHost struct {
	Folder     string
	Route      string
	Args       []string
	Edge       bool
	Tiers      map[string]string
	ModelMap   map[string]string
	Permission string
}

// ReloadResult reports one tick of Reloader.Reload.
type ReloadResult struct {
	Changed    bool // config mtime or loaded route profile stamps differed
	Reloaded   bool // a new snapshot was read and committed
	ReadFailed bool // changed, but config was unreadable; previous snapshot retained
	Started    []RunningHost
	Stopped    []RunningHost
}

// ReloadSnapshot is a copy of the last successfully loaded configuration and
// the hosts the supervisor currently owns.
type ReloadSnapshot struct {
	Loaded        bool
	Text          string
	Hosts         []HostEntry
	Routes        []string
	Permission    string
	Inference     string
	Tiers         map[string]map[string]string
	ModelMaps     map[string]map[string]string
	RefusedRoutes []string
	HostedRoutes  []string
	Running       map[string]RunningHost
}

// Reloader owns the loaded rc-hosts snapshot and reconciles RunningHosts
// against the config's folders, routes, permission and tier maps. It mirrors
// the Python supervisor's reload block: a changed config is read behind a
// read guard; a failed read leaves every running folder and the last loaded
// maps in place and retries; a successful read commits the observed mtime,
// re-stats route profiles, and restarts only hosts carrying a changed
// permission, tier map or argument list. Profile-only mtime changes reload too.
type Reloader struct {
	ConfigPath string
	StateRoot  string
	Session    *EnvSession
	Log        func(string)

	// Stat and Read are optional test seams. Nil uses MtimeOf and os.ReadFile.
	Stat func(string) (time.Time, bool)
	Read func(string) ([]byte, error)

	seen            configStamp
	profilesSeen    []ProfileStamp
	profilesSeenSet bool
	loaded          bool
	text            string
	hosts           []HostEntry
	routes          []string
	permission      string
	inference       string
	tiers           map[string]map[string]string
	modelMaps       map[string]map[string]string
	refused         []string
	hosted          []string
	running         map[string]RunningHost
}

// NewReloader builds a Reloader for configPath and stateRoot. A nil session
// gets an unconfigured EnvSession for direct tests.
func NewReloader(configPath, stateRoot string, session *EnvSession) *Reloader {
	if session == nil {
		session = &EnvSession{}
	}
	return &Reloader{ConfigPath: configPath, StateRoot: stateRoot, Session: session}
}

func (r *Reloader) logf(message string) {
	if r.Log != nil {
		r.Log(message)
	} else if r.Session != nil && r.Session.Log != nil {
		r.Session.Log(message)
	}
}

func (r *Reloader) stat(path string) (time.Time, bool) {
	if r.Stat != nil {
		return r.Stat(path)
	}
	return MtimeOf(path)
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func cloneStringMapMap(in map[string]map[string]string) map[string]map[string]string {
	out := make(map[string]map[string]string, len(in))
	for k, v := range in {
		out[k] = cloneStringMap(v)
	}
	return out
}

func cloneHostEntry(in HostEntry) HostEntry {
	return HostEntry{Folder: in.Folder, Route: in.Route, Args: slices.Clone(in.Args)}
}

func cloneRunningHost(in RunningHost) RunningHost {
	return RunningHost{
		Folder:     in.Folder,
		Route:      in.Route,
		Args:       slices.Clone(in.Args),
		Edge:       in.Edge,
		Tiers:      cloneStringMap(in.Tiers),
		ModelMap:   cloneStringMap(in.ModelMap),
		Permission: in.Permission,
	}
}

func (r *Reloader) runningSnapshot() map[string]RunningHost {
	out := make(map[string]RunningHost, len(r.running))
	for key, host := range r.running {
		out[key] = cloneRunningHost(host)
	}
	return out
}

// Snapshot returns a deep copy of the last committed snapshot and running
// host set. On a failed read it is unchanged from the previous load.
func (r *Reloader) Snapshot() ReloadSnapshot {
	hosts := make([]HostEntry, len(r.hosts))
	for i, entry := range r.hosts {
		hosts[i] = cloneHostEntry(entry)
	}
	return ReloadSnapshot{
		Loaded:        r.loaded,
		Text:          r.text,
		Hosts:         hosts,
		Routes:        slices.Clone(r.routes),
		Permission:    r.permission,
		Inference:     r.inference,
		Tiers:         cloneStringMapMap(r.tiers),
		ModelMaps:     cloneStringMapMap(r.modelMaps),
		RefusedRoutes: slices.Clone(r.refused),
		HostedRoutes:  slices.Clone(r.hosted),
		Running:       r.runningSnapshot(),
	}
}

// DestructivePurgeAllowed reports whether the config currently on disk is the
// exact snapshot whose text is loaded. The idle purge must not run under a
// config it never loaded: a failed reload leaves the loaded text stale while
// the file holds retention settings the operator already replaced.
func (r *Reloader) DestructivePurgeAllowed() bool {
	modTime, valid := r.stat(r.ConfigPath)
	return sameConfigStamp(configStamp{Valid: valid, ModTime: modTime}, r.seen)
}

func bridgeDirForState(stateRoot string) string {
	return newLogicalPath(stateRoot).join("profiles", ".rc-bridge").String()
}

func stopKeysSorted(keys []string, running map[string]RunningHost) []string {
	var folders, edges []string
	for _, key := range keys {
		if running[key].Edge {
			edges = append(edges, key)
		} else {
			folders = append(folders, key)
		}
	}
	slices.Sort(folders)
	slices.Sort(edges)
	return append(folders, edges...)
}

// Reload checks the config stat and the loaded routes' profile conf stats. If
// neither changed, it returns a zero result. Otherwise it reads the config; a
// read failure retains all running hosts and previous maps, leaving the mtime
// uncommitted so the next call retries. A successful load updates the snapshot
// and returns the hosts that must stop and start to reach the desired state.
func (r *Reloader) Reload(ctx context.Context) ReloadResult {
	if r.Session == nil {
		r.Session = &EnvSession{}
	}
	if r.Session.Log == nil && r.Log != nil {
		r.Session.Log = r.Log
	}
	if r.running == nil {
		r.running = make(map[string]RunningHost)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	modTime, valid := r.stat(r.ConfigPath)
	stamp := configStamp{Valid: valid, ModTime: modTime}
	profiles := ProfileStamps(r.StateRoot, r.routes)
	if sameConfigStamp(stamp, r.seen) && r.profilesSeenSet && sameProfileStamps(profiles, r.profilesSeen) {
		return ReloadResult{}
	}

	fresh, ok := "", true
	if stamp.Valid {
		fresh, ok = readConfigBytes(r.ConfigPath, r.Read, r.logf)
	}
	if !ok {
		return ReloadResult{Changed: true, ReadFailed: true}
	}

	settings := DefaultSettings()
	hosts := settings.Parse(fresh, r.logf)
	want := make(map[string]HostEntry, len(hosts))
	wantOrder := make([]string, 0, len(hosts))
	routeSet := make(map[string]bool)
	for _, entry := range hosts {
		if _, exists := want[entry.Folder]; !exists {
			wantOrder = append(wantOrder, entry.Folder)
		}
		want[entry.Folder] = entry
		routeSet[entry.Route] = true
	}
	routes := make([]string, 0, len(routeSet))
	for route := range routeSet {
		routes = append(routes, route)
	}
	slices.Sort(routes)

	// Stat'd after the config load, before the route profile reads: an edit
	// after this stat changes the next tick's stamp and reloads again.
	newProfilesSeen := ProfileStamps(r.StateRoot, routes)
	tiers := make(map[string]map[string]string, len(routes))
	modelMaps := make(map[string]map[string]string, len(routes))
	for _, route := range routes {
		tiers[route] = cloneStringMap(r.Session.RouteTiers(ctx, route, fresh))
		modelMaps[route] = cloneStringMap(r.Session.RouteModelMap(route))
	}
	permission, _ := settings.PermissionMode(fresh, r.logf)
	inference := settings.Inference(fresh)

	var toStopKeys []string
	for key, host := range r.running {
		if host.Edge && routeSet[host.Route] &&
			maps.Equal(host.Tiers, tiers[host.Route]) &&
			maps.Equal(host.ModelMap, modelMaps[host.Route]) {
			continue
		}
		if host.Edge {
			toStopKeys = append(toStopKeys, key)
			continue
		}
		spec, wanted := want[key]
		if !wanted || spec.Route != host.Route || !slices.Equal(spec.Args, host.Args) ||
			!maps.Equal(host.Tiers, tiers[host.Route]) || host.Permission != permission {
			toStopKeys = append(toStopKeys, key)
		}
	}
	toStopKeys = stopKeysSorted(toStopKeys, r.running)
	stopped := make([]RunningHost, 0, len(toStopKeys))
	for _, key := range toStopKeys {
		stopped = append(stopped, cloneRunningHost(r.running[key]))
		delete(r.running, key)
	}

	// A running edge owns its folded state-file name across reloads. Among new
	// routes sharing a name, the route more folders name wins, ties sorted.
	owners := make(map[string]string)
	for _, host := range r.running {
		if host.Edge {
			owners[strings.ToLower(agentproxy.EdgeName(host.Route))] = host.Route
		}
	}
	uses := make(map[string]int)
	for _, entry := range hosts {
		uses[entry.Route]++
	}
	ownershipOrder := slices.Clone(routes)
	sort.Slice(ownershipOrder, func(i, j int) bool {
		a, b := ownershipOrder[i], ownershipOrder[j]
		if uses[a] != uses[b] {
			return uses[a] > uses[b]
		}
		return a < b
	})
	refusedSet := make(map[string]bool)
	for _, route := range ownershipOrder {
		name := agentproxy.EdgeName(route)
		folded := strings.ToLower(name)
		owner, exists := owners[folded]
		if !exists {
			owners[folded] = route
			owner = route
		}
		if owner != route {
			why := ""
			if name != agentproxy.EdgeName(owner) {
				why = " (the same file on a case-insensitive volume)"
			}
			r.logf("edge: " + route + " refused, " + owner + " already owns the name " +
				agentproxy.EdgeName(owner) + why + "; its folders are not hosted")
			refusedSet[route] = true
		}
	}
	refused := make([]string, 0, len(refusedSet))
	for route := range refusedSet {
		refused = append(refused, route)
	}
	slices.Sort(refused)
	hosted := make([]string, 0, len(routes)-len(refused))
	for _, route := range routes {
		if !refusedSet[route] {
			hosted = append(hosted, route)
		}
	}

	started := make([]RunningHost, 0)
	edgeFolder := bridgeDirForState(r.StateRoot)
	for _, route := range routes {
		if refusedSet[route] {
			continue
		}
		key := "edge:" + route
		if _, exists := r.running[key]; exists {
			continue
		}
		host := RunningHost{
			Folder:   edgeFolder,
			Route:    route,
			Edge:     true,
			Tiers:    cloneStringMap(tiers[route]),
			ModelMap: cloneStringMap(modelMaps[route]),
		}
		r.running[key] = host
		started = append(started, cloneRunningHost(host))
	}
	for _, folder := range wantOrder {
		entry := want[folder]
		if refusedSet[entry.Route] {
			r.logf(folder + ": not hosted, its route " + entry.Route + " was refused")
			continue
		}
		if _, exists := r.running[folder]; exists {
			continue
		}
		host := RunningHost{
			Folder:     folder,
			Route:      entry.Route,
			Args:       slices.Clone(entry.Args),
			Tiers:      cloneStringMap(tiers[entry.Route]),
			Permission: permission,
		}
		r.running[folder] = host
		started = append(started, cloneRunningHost(host))
	}

	summary := make([]string, 0, len(hosts))
	for _, entry := range hosts {
		line := entry.Folder + " via " + entry.Route
		if len(entry.Args) > 0 {
			line += " " + strings.Join(entry.Args, " ")
		}
		summary = append(summary, line)
	}
	r.logf(fmt.Sprintf("config: %d folder(s): %s", len(hosts), strings.Join(summary, ", ")))

	r.seen = stamp
	r.profilesSeen = newProfilesSeen
	r.profilesSeenSet = true
	r.loaded = true
	r.text = fresh
	r.hosts = hosts
	r.routes = routes
	r.permission = permission
	r.inference = inference
	r.tiers = tiers
	r.modelMaps = modelMaps
	r.refused = refused
	r.hosted = hosted

	return ReloadResult{
		Changed:  true,
		Reloaded: true,
		Started:  started,
		Stopped:  stopped,
	}
}
