package ctxwindow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

// Note records a result; Failed distinguishes a broken lookup from a missing size.
type Note struct {
	Reason  string
	Subject string
	Profile string
	Failed  bool
}

// RouteUnavailable means ccmorph could not produce a reachable endpoint for a profile.
type RouteUnavailable struct{ Msg string }

func (e *RouteUnavailable) Error() string { return e.Msg }

// runDeadline unwinds nested discovery steps without treating a timeout as a size.
type runDeadline struct{}

func check(ctx context.Context) {
	if ctx.Err() != nil {
		panic(runDeadline{})
	}
}

// runWithDeadline runs fn under a deadline and reports whether it was cut short.
func runWithDeadline(parent context.Context, seconds float64, fn func(ctx context.Context)) (expired bool) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds*float64(time.Second)))
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(runDeadline); !ok {
				panic(r)
			}
			expired = true
		}
	}()
	fn(ctx)
	return false
}

// runCcmorph runs the `ccmorph` command; the whole process group dies with
// the context, so a route that hangs cannot outlive its deadline.
func runCcmorph(ctx context.Context, args ...string) (stdout, stderr string, code int, err error) {
	cmd := paths.Ccmorph(ctx, args...)
	proc.IsolateCmd(cmd)
	cmd.WaitDelay = time.Second
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	if cmd.Process != nil {
		proc.DrainGroup(cmd.Process.Pid, 0)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errb.String(), ee.ExitCode(), nil
	}
	return out.String(), errb.String(), 0, err
}

// ccmorphEnv uses _route_env to start the bridge if needed and returns its handle.
var ccmorphEnv = func(ctx context.Context, profile string) (map[string]string, error) {
	// Starting a provider bridge is not a local read.
	cctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	out, errOut, code, err := runCcmorph(cctx, "_route_env", profile)
	check(ctx)
	if err != nil || cctx.Err() != nil {
		if cctx.Err() != nil {
			return nil, &RouteUnavailable{"route setup timed out after 180 seconds"}
		}
		return nil, &RouteUnavailable{err.Error()}
	}
	if code != 0 {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = "ccmorph could not resolve a route for " + profile
		}
		return nil, &RouteUnavailable{msg}
	}
	env := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env, nil
}

// routeStop gets its own budget even on cancellation: a bridge and its key-bearing
// config must be retired. A bridge left up is reused on the next run.
var routeStop = func(ctx context.Context, handle string) {
	if handle == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	runCcmorph(cctx, "_route_stop", handle)
	check(ctx)
}

var listModelsFn = ListModels

// confScan lists dir's *.conf files as paths; ReadDir returns them sorted by name.
func confScan(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".conf") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func stem(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	return strings.TrimSuffix(name, ".conf")
}

// routedProfiles returns the routed profiles and the snapshots the sweep reuses.
func routedProfiles() ([]string, map[string]*Snapshot) {
	var names []string
	snaps := map[string]*Snapshot{}
	dir := paths.ProfileRoot()
	for _, path := range confScan(dir) {
		snap, err := snapshotOf(path)
		if err != nil {
			continue
		}
		if routed(snap.Fields) {
			s := stem(path)
			names = append(names, s)
			snaps[s] = snap
		}
	}
	return names, snaps
}

// Run is the outcome of one discovery pass.
type Run struct {
	Values     map[string]int64
	Notes      []Note
	Sources    map[string]obj
	Baseline   map[string]int64
	Identities map[string]*Identity
	Profiles   []string
	started    time.Time
	deadline   float64
}

// Options configures ProbeAll.
type Options struct {
	Only         map[string]bool
	ProbeTimeout float64
	Deadline     float64
}

// DefaultOptions are the CLI defaults.
func DefaultOptions() Options {
	return Options{ProbeTimeout: probeTimeout, Deadline: DefaultDeadline.Seconds()}
}

func pinnedValue(s string) bool { return ordjson.IsDigits(s) && strings.Trim(s, "0") != "" }

type probeState struct {
	values     map[string]int64
	sources    map[string]obj
	notes      []Note
	baseline   map[string]int64
	identities map[string]*Identity
	cache      *Cache
	handle     string
	opts       Options
}

func (s *probeState) stopRoute(ctx context.Context) {
	closing := s.handle
	s.handle = ""
	routeStop(ctx, closing)
}

func (s *probeState) addNote(profile, subject, reason string, failed bool) {
	s.notes = append(s.notes, Note{Reason: reason, Subject: subject, Profile: profile, Failed: failed})
}

func (s *probeState) loadSnapshot(profile string, snaps map[string]*Snapshot) (map[string]string, map[string]obj) {
	// Reuse the selection snapshot for sweeps. An explicit profile also
	// contributes its identity, values and source tags from just one read.
	snap := snaps[profile]
	if snap == nil {
		snap, _ = profileSnapshot(profile)
	}
	if snap == nil {
		return nil, nil
	}
	s.identities[profile] = snap.ID
	stored := ParseDiscovered(snap.Fields)
	for m, v := range stored.Values {
		s.baseline[profile+":"+m] = v
	}
	return snap.Fields, stored.Sources
}

func (s *probeState) listProfileModels(ctx context.Context, profile, base, key string, listTO time.Duration) ([]string, map[string]int64, []obj, bool) {
	models, declared, listingRows, err := listModelsFn(ctx, base, key, listTO, BuildOpener())
	check(ctx)
	if err == nil {
		return models, declared, listingRows, true
	}
	s.addNote(profile, profile, WhyUnreachable(err, base), true)
	if len(s.opts.Only) == 0 {
		return nil, nil, nil, false
	}
	// Explicit model selection is enough for a catalogue lookup; an
	// unavailable gateway is not evidence of model absence.
	fmt.Fprintf(stderr, "[%s] gateway metadata unavailable; trying catalogue for requested models\n", profile)
	return slices.Sorted(maps.Keys(s.opts.Only)), map[string]int64{}, nil, true
}

func (s *probeState) selectModels(profile string, models []string, fields map[string]string) []string {
	if len(s.opts.Only) > 0 {
		for _, wanted := range slices.Sorted(maps.Keys(s.opts.Only)) {
			if !slices.Contains(models, wanted) {
				s.addNote(profile, profile, missingModel(wanted, models), true)
			}
		}
	}
	excluded := excludedIDs(fields)
	return slices.DeleteFunc(slices.Clone(models), func(model string) bool {
		if len(s.opts.Only) > 0 {
			return !s.opts.Only[model]
		}
		return excluded[model]
	})
}

func rowOwners(listingRows []obj) map[string]string {
	ownedBy := map[string]string{}
	for _, row := range listingRows {
		if ob, ok := asStr(row["owned_by"]); ok {
			id, _ := asStr(row["id"])
			ownedBy[id] = ob
		}
	}
	return ownedBy
}

func (s *probeState) probeModel(ctx context.Context, profile, model string, fields map[string]string, tags map[string]obj, declared map[string]int64, ownedBy map[string]string, pending map[string]bool) {
	check(ctx)
	if pending[model] {
		s.addNote(profile, model, "provider catalogue unreachable; size left for the next run", true)
		return
	}
	if pinnedValue(fields["context_window."+model]) {
		s.addNote(profile, model, "manual context override configured; not probed", false)
		return
	}
	scoped := profile + ":" + model
	known, haveKnown := s.baseline[scoped]
	priorTag := tags[model]
	// A prior catalogue guess is not verified: a fresh declared value this
	// run always supersedes it, unlike a saved declared value, which
	// stays pinned.
	if haveKnown && known != 0 && !(priorTag != nil && declared[model] != 0) {
		s.values[scoped] = known
		if priorTag != nil {
			// Repeating the same value must not look like a fresh unsourced
			// (therefore "verified") write: carry the tag forward exactly.
			s.sources[scoped] = priorTag
		}
		if d, ok := declared[model]; ok && d != known {
			reason := fmt.Sprintf("kept saved limit %s; gateway now declares %s", Commas(known), Commas(d))
			s.addNote(profile, model, reason, false)
		}
		return
	}
	fresh := metadataSize(ctx, model, ownedBy[model], declared, s.cache, catalogueTimeout*time.Second)
	if _, ok := declared[model]; !ok {
		check(ctx) // discard a catalogue lookup cut short by the deadline
	}
	if fresh.value > 0 {
		s.values[scoped] = fresh.value
		if fresh.source != nil {
			s.sources[scoped] = fresh.source
		}
		return
	}
	s.addNote(profile, model, Unresolved, false)
}

func (s *probeState) probeProfile(ctx context.Context, profile string, snaps map[string]*Snapshot) {
	fields, tags := s.loadSnapshot(profile, snaps)
	env, err := ccmorphEnv(ctx, profile)
	check(ctx)
	if err != nil {
		var ru *RouteUnavailable
		if errors.As(err, &ru) {
			s.addNote(profile, profile, strings.TrimSpace(strings.ReplaceAll(ru.Msg, "ccmorph:", "")), true)
			return
		}
		panic(err)
	}
	s.handle = env["CCMORPH_ROUTE_HANDLE"]
	key := env["ANTHROPIC_API_KEY"]
	if key == "" {
		s.addNote(profile, profile, "profile has no api key, skipped", true)
		s.stopRoute(ctx)
		return
	}
	base, ok := env["ANTHROPIC_BASE_URL"]
	if !ok {
		base = wire.AnthropicBaseURL
	}
	lt := s.opts.ProbeTimeout
	if s.handle == "" && lt > listTimeout {
		lt = listTimeout
	}
	listTO := time.Duration(lt * float64(time.Second))
	models, declared, listingRows, ok := s.listProfileModels(ctx, profile, base, key, listTO)
	if !ok {
		s.stopRoute(ctx)
		return
	}
	models = s.selectModels(profile, models, fields)
	sized := make(map[string]int64)
	for _, model := range models {
		if v, ok := declared[model]; ok && !pinnedValue(fields["context_window."+model]) {
			sized[model] = v
		}
	}
	raised, pending := ProviderWindows(ctx, sized, listingRows, fields, listTO, s.cache)
	check(ctx)
	maps.Copy(declared, raised)
	ownedBy := rowOwners(listingRows)
	for _, model := range models {
		s.probeModel(ctx, profile, model, fields, tags, declared, ownedBy, pending)
	}
	s.stopRoute(ctx)
}

// ProbeAll discovers windows for profiles (all routed ones when nil).
func ProbeAll(parent context.Context, profiles []string, o Options) Run {
	started := time.Now()
	s := &probeState{
		values:     map[string]int64{},
		sources:    map[string]obj{},
		baseline:   map[string]int64{},
		identities: make(map[string]*Identity),
		cache:      NewCache(false),
		opts:       o,
	}
	cleanupBudget := min(o.Deadline/10, 1)

	expired := runWithDeadline(parent, o.Deadline-cleanupBudget, func(ctx context.Context) {
		var snaps map[string]*Snapshot
		if profiles == nil {
			profiles, snaps = routedProfiles()
		}
		for _, profile := range profiles {
			s.probeProfile(ctx, profile, snaps)
		}
	})
	if expired {
		reason := fmt.Sprintf("%s discovery deadline reached; existing values are preserved", gFormat(o.Deadline))
		if parent.Err() != nil {
			reason = "interrupted; existing values are preserved"
		}
		s.notes = append(s.notes, Note{Reason: reason, Subject: "discovery", Failed: true})
		fmt.Fprintln(stderr, s.notes[len(s.notes)-1].Reason)
	}
	if s.handle != "" {
		if runWithDeadline(context.Background(), cleanupBudget, func(ctx context.Context) { s.stopRoute(ctx) }) {
			fmt.Fprintln(stderr, "route cleanup timed out; a provider bridge may still be running")
		}
	}
	return Run{Values: s.values, Notes: s.notes, Sources: s.sources, Baseline: s.baseline, Identities: s.identities, Profiles: profiles, started: started, deadline: o.Deadline}
}

func missingModel(wanted string, models []string) string {
	reason := fmt.Sprintf("'%s' is not on this route", wanted)
	lower := strings.ToLower(wanted)
	for _, model := range models {
		if strings.Contains(strings.ToLower(model), lower) {
			return reason + "; did you mean " + model + "?"
		}
	}
	if near := ClosestMatch(wanted, models); near != "" {
		return reason + "; did you mean " + near + "?"
	}
	return reason
}
