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
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// Note is what a run learned about a profile or model. Profile is the profile
// the note belongs to, or "" for a note about the whole run; Failed marks
// something that could not be looked up at all, which is not the same as a
// working profile whose models publish no size.
type Note struct {
	Reason  string
	Subject string
	Profile string
	Failed  bool
}

// RouteUnavailable means ccmorph could not produce a reachable endpoint for a profile.
type RouteUnavailable struct{ Msg string }

func (e *RouteUnavailable) Error() string { return e.Msg }

// runDeadline escapes nested request handlers without treating a clock as a
// model limit; it is raised by panic and recovered where the deadline is armed.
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errb.String(), ee.ExitCode(), nil
	}
	return out.String(), errb.String(), 0, err
}

// ccmorphEnv asks ccmorph, the only definition, for a profile's endpoint and
// credential. It uses _route_env rather than _env: a provider profile has no
// endpoint until its bridge runs, and only _route_env starts one. It hands back
// a handle to retire with routeStop.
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

// routeStop retires a route opened by ccmorphEnv. Best effort: a route left up
// is reused by the next caller, so failing to close one must never fail a run
// that already got its numbers. It keeps its own 30-second budget and ignores
// the caller's cancellation, because a Ctrl-C or a deadline arriving mid-stop
// must not abort the one step that retires the bridge process and its
// key-bearing /tmp config — and ProbeAll clears its handle before calling here,
// so nothing retries a stop that was skipped.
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

// routedProfiles are the profiles with a routed endpoint, each with the one
// snapshot of it the probe reuses instead of reading again: every routed
// profile has a listing to size. The type never comes from the sidecar, whose
// merge only sets context_discovered.
func routedProfiles() ([]string, map[string]*Snapshot) {
	var names []string
	snaps := map[string]*Snapshot{}
	dir := StateDir()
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

// ProbeAll discovers windows for profiles (all routed ones when nil).
func ProbeAll(parent context.Context, profiles []string, o Options) Run {
	values := map[string]int64{}
	sources := map[string]obj{}
	var notes []Note
	baseline := map[string]int64{}
	started := time.Now()
	identities := make(map[string]*Identity)
	cache := NewCache(false)
	handle := ""
	cleanupBudget := o.Deadline / 10
	if cleanupBudget > 1 {
		cleanupBudget = 1
	}

	stopRoute := func(ctx context.Context) {
		closing := handle
		handle = ""
		routeStop(ctx, closing)
	}

	expired := runWithDeadline(parent, o.Deadline-cleanupBudget, func(ctx context.Context) {
		var snaps map[string]*Snapshot
		if profiles == nil {
			profiles, snaps = routedProfiles()
		}
		for _, profile := range profiles {
			// Reuse the selection snapshot for sweeps. An explicit profile also
			// contributes its identity, values and source tags from just one read.
			snap := snaps[profile]
			if snap == nil {
				snap, _ = profileSnapshot(profile)
			}
			var fields map[string]string
			var tags map[string]obj
			if snap != nil {
				identities[profile] = snap.ID
				fields = snap.Fields
				doc := discoveredDoc(fields)
				tags = sourcesOf(doc)
				for m, v := range valuesOf(doc) {
					baseline[profile+":"+m] = v
				}
			}
			env, err := ccmorphEnv(ctx, profile)
			check(ctx)
			if err != nil {
				var ru *RouteUnavailable
				if errors.As(err, &ru) {
					notes = append(notes, Note{Reason: strings.TrimSpace(strings.ReplaceAll(ru.Msg, "ccmorph:", "")), Subject: profile, Profile: profile, Failed: true})
					continue
				}
				panic(err)
			}
			handle = env["CCMORPH_ROUTE_HANDLE"]
			key := env["ANTHROPIC_API_KEY"]
			if key == "" {
				notes = append(notes, Note{Reason: "profile has no api key, skipped", Subject: profile, Profile: profile, Failed: true})
				stopRoute(ctx)
				continue
			}
			base, ok := env["ANTHROPIC_BASE_URL"]
			if !ok {
				base = "https://api.anthropic.com"
			}
			op := BuildOpener()
			lt := o.ProbeTimeout
			if handle == "" && lt > listTimeout {
				lt = listTimeout
			}
			listTO := time.Duration(lt * float64(time.Second))
			models, declared, listingRows, err := listModelsFn(ctx, base, key, listTO, op)
			check(ctx)
			if err != nil {
				notes = append(notes, Note{Reason: WhyUnreachable(err, base), Subject: profile, Profile: profile, Failed: true})
				if len(o.Only) > 0 {
					// Explicit model selection is enough for a catalogue lookup; an
					// unavailable gateway is not evidence of model absence.
					models = slices.Sorted(maps.Keys(o.Only))
					declared, listingRows = map[string]int64{}, nil
					fmt.Fprintf(stderr, "[%s] gateway metadata unavailable; trying catalogue for requested models\n", profile)
				} else {
					stopRoute(ctx)
					continue
				}
			}
			if len(o.Only) > 0 {
				have := map[string]bool{}
				for _, m := range models {
					have[m] = true
				}
				var wantedMissing []string
				for w := range o.Only {
					if !have[w] {
						wantedMissing = append(wantedMissing, w)
					}
				}
				sort.Strings(wantedMissing)
				for _, wanted := range wantedMissing {
					var near string
					for _, m := range models {
						if strings.Contains(strings.ToLower(m), strings.ToLower(wanted)) {
							near = m
							break
						}
					}
					if near == "" {
						near = ClosestMatch(wanted, models)
					}
					hint := ""
					if near != "" {
						hint = "; did you mean " + near + "?"
					}
					notes = append(notes, Note{Reason: fmt.Sprintf("'%s' is not on this route%s", wanted, hint), Subject: profile, Profile: profile, Failed: true})
				}
				var kept []string
				for _, m := range models {
					if o.Only[m] {
						kept = append(kept, m)
					}
				}
				models = kept
			} else {
				// The operator already hid these from the picker; a model nobody can
				// select needs no window, and listing it as unresolved is noise.
				excluded := map[string]bool{}
				for _, m := range strings.Split(fields["excluded_models"], ",") {
					excluded[m] = true
				}
				var kept []string
				for _, m := range models {
					if !excluded[m] {
						kept = append(kept, m)
					}
				}
				models = kept
			}
			sized := make(map[string]int64)
			for _, model := range models {
				if v, ok := declared[model]; ok && !pinnedValue(fields["context_window."+model]) {
					sized[model] = v
				}
			}
			raised, pending := ProviderWindows(ctx, sized, listingRows, fields, listTO, cache)
			check(ctx)
			maps.Copy(declared, raised)
			ownedBy := map[string]string{}
			for _, row := range listingRows {
				if ob, ok := asStr(getv(row, "owned_by")); ok {
					id, _ := asStr(getv(row, "id"))
					ownedBy[id] = ob
				}
			}
			for _, model := range models {
				check(ctx)
				if pending[model] {
					notes = append(notes, Note{Reason: "provider catalogue unreachable; size left for the next run", Subject: model, Profile: profile, Failed: true})
					continue
				}
				pin := fields["context_window."+model]
				if pinnedValue(pin) {
					notes = append(notes, Note{Reason: "manual context override configured; not probed", Subject: model, Profile: profile})
					continue
				}
				scoped := profile + ":" + model
				known, haveKnown := baseline[scoped]
				priorTag := tags[model]
				// A prior catalogue guess is not verified: a fresh declared value this
				// run always supersedes it, unlike a saved declared value, which
				// stays pinned.
				if haveKnown && known != 0 && !(priorTag != nil && declared[model] != 0) {
					values[scoped] = known
					if priorTag != nil {
						// Repeating the same value must not look like a fresh unsourced
						// (therefore "verified") write: carry the tag forward exactly.
						sources[scoped] = priorTag
					}
					if d, ok := declared[model]; ok && d != known {
						reason := fmt.Sprintf("kept saved limit %s; gateway now declares %s", Commas(known), Commas(d))
						notes = append(notes, Note{Reason: reason, Subject: model, Profile: profile})
					}
					continue
				}
				if d, ok := declared[model]; ok {
					values[scoped] = d
					continue
				}
				found := CatalogueLookup(ctx, model, ownedBy[model], cache, catalogueTimeout*time.Second)
				check(ctx)
				if found != nil {
					values[scoped] = found.Value
					sources[scoped] = catalogueTag(found)
				} else {
					notes = append(notes, Note{Reason: Unresolved, Subject: model, Profile: profile})
				}
			}
			stopRoute(ctx)
		}
	})
	if expired {
		reason := fmt.Sprintf("%s discovery deadline reached; existing values are preserved", gFormat(o.Deadline))
		if parent.Err() != nil {
			reason = "interrupted; existing values are preserved"
		}
		notes = append(notes, Note{Reason: reason, Subject: "discovery", Failed: true})
		fmt.Fprintln(stderr, notes[len(notes)-1].Reason)
	}
	if handle != "" {
		if runWithDeadline(context.Background(), cleanupBudget, func(ctx context.Context) { stopRoute(ctx) }) {
			fmt.Fprintln(stderr, "route cleanup timed out; a provider bridge may still be running")
		}
	}
	return Run{Values: values, Notes: notes, Sources: sources, Baseline: baseline, Identities: identities, Profiles: profiles, started: started, deadline: o.Deadline}
}
