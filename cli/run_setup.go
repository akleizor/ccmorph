package cli

// Listing cache, project picker, and profile-directory/settings setup
// helpers: the launch's memoized /v1/models answers per route, the picker pass
// and the wait its silence earns, the profile launch env, the live-lock-gated
// config-dir provisioning, the host prelaunch step, and the settings fold.
// Moved verbatim from run.go (GH-1709); behavior unchanged.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

func authKey(env []string) string {
	if v, ok := wire.EnvGet(env, "ANTHROPIC_API_KEY"); ok {
		return v
	}
	v, _ := wire.EnvGet(env, "ANTHROPIC_AUTH_TOKEN")
	return v
}

// listingKey is the memo's one key for a route's listing.
func listingKey(base, key string) string { return base + "\x1f" + key }

// listed is the listing this pass already holds for (base, key); "" when none. It sends no request.
func (flow *adapterSession) listed(base, key string) string {
	return flow.adapter.listings[listingKey(base, key)]
}

// launchListing is the launch's /v1/models fetch, a package var so tests that
// exercise other probes against unrouted addresses do not wait 8 s on it.
var launchListing = ops.LaunchListing

// listing fetches /v1/models and caches the response by endpoint and key for
// the run.
func (flow *adapterSession) listing(base, key string) (string, bool) {
	if base == "" || key == "" {
		return "", false
	}
	mk := listingKey(base, key)
	if v, ok := flow.adapter.listings[mk]; ok && v != "" {
		return v, true
	}
	v, ok := launchListing(base, key, 8)
	v = strings.TrimRight(v, "\n")
	if !ok {
		return "", false
	}
	flow.rememberListing(base, key, v)
	return v, true
}

func (flow *adapterSession) rememberListing(base, key, body string) {
	if flow.adapter.listings == nil {
		flow.adapter.listings = make(map[string]string)
	}
	flow.adapter.listings[listingKey(base, key)] = body
}

// forgetListing drops the memoized listing for (base, key). A 200 that is not a
// listing is no answer, so a retry must reach the gateway again instead of
// re-reading the malformed body the first ask stored (#747).
func (flow *adapterSession) forgetListing(base, key string) {
	delete(flow.adapter.listings, listingKey(base, key))
}

// pickerOutcome is one project-picker pass as the launch reads it: done, refused
// (the picker said why), or unreached — the listing the pruning needs never
// arrived and the cache judged nothing, which is the gateway's state and not the
// profile's config error (#723).
type pickerOutcome int

const (
	pickerDone pickerOutcome = iota
	pickerRefused
	pickerUnreached
)

// gatewayListingRetries and gatewayListingPause bound the wait in front of the
// outage class: a gateway that has not answered yet may answer in a moment, and
// the launch waits that long — no longer, because a hang is exactly what a
// session may never be (INTENT promise 8).
const gatewayListingRetries = 2

var gatewayListingPause = time.Second

// awaitListing is the wait the picker's silence earns: the model listing is
// asked again a few seconds apart, and the first answer that is a listing ends
// it — the memo then carries it to the picker and every later reader. A 200
// whose body is not a listing (a proxy's error object) is no more an answer
// than silence is, so each attempt drops the memoized body and asks the
// gateway again: a route that answered wrongly once and then serves a listing
// recovers in the window, and one that never serves walks the same path as
// silence to the gateway class (#747).
func (flow *adapterSession) awaitListing(name, base, key string) bool {
	tty := isTTY(2)
	shown := false
	defer func() {
		if shown && tty {
			fmt.Fprint(os.Stderr, "\r\033[2K")
		}
	}()
	for i := 1; i <= gatewayListingRetries; i++ {
		// What the picker's ask memoized is the body that made the pass
		// unreached; a retry's own malformed answer would be just as useless.
		flow.forgetListing(base, key)
		shown = true
		secs := int(time.Duration(i) * gatewayListingPause / time.Second)
		if tty {
			fmt.Fprintf(os.Stderr, "\rccmorph: waiting for '%s' (%ds)…", name, secs)
		} else {
			fmt.Fprintf(os.Stderr, "ccmorph: waiting for '%s' (%ds)\n", name, secs)
		}
		time.Sleep(gatewayListingPause)
		if body, ok := flow.listing(base, key); ok {
			if _, verdict := ctxwindow.ListingShapeBody(body); verdict != ctxwindow.ListingNotAListing {
				return true
			}
		}
	}
	return false
}

func (flow *sessionState) projectPicker(name, base, key, own, tag, launch string) pickerOutcome {
	home := filepath.Join(flow.env.profileDirs, name)
	if !paths.IsRegular(filepath.Join(home, ".claude.json")) {
		return pickerDone
	}
	if base == "" || key == "" {
		return pickerDone
	}
	body, _ := flow.routes.listing(base, key)
	if tag == "" {
		tag = "Gateway"
	}
	out, ok := try(flow.env, "project-picker", func() pickerOutcome {
		switch ops.ProjectPicker(ops.PickerIn{Home: home, Conf: flow.env.conf(name), Own: own, Tag: tag, Profile: name,
			Layer: flow.env.profileLayer(name), Launch: launch, ModelsJSON: body}, os.Stderr) {
		case ops.PickerDone:
			return pickerDone
		case ops.PickerUnreached:
			return pickerUnreached
		}
		return pickerRefused
	})
	if !ok {
		return pickerRefused
	}
	return out
}

// profileEnvironment is `ccmorph _env`: the profile's launch env, after
// provisioning its config dir and running the host's prelaunch step. notice
// receives the removed-key lines the read raises: the launch prints them
// where a person sees them, _env drops them — its output is the answer a
// script reads.
func (flow *sessionState) profileEnvironment(name string, notice func(string)) ([]string, bool) {
	typ, env, err := util.ProfileEnv(flow.env.dir, flow.env.profileDirs, name, notice)
	if err != nil {
		msg := err.Error()
		if msg == "" {
			msg = "could not read profile '" + name + "'"
		}
		flow.env.err(msg)
		return nil, false
	}
	if !flow.setupDir(name, typ, liveRefuse) {
		return nil, false
	}
	if flow.routes.adapter.ticket == nil {
		prelaunch(flow.routes.prepCtx(), flow.env, name)
	}
	if flow.routes.prepCtx().Err() != nil {
		return nil, false
	}
	return env, true
}

// livePolicy is what setupDir does when the profile's live lock cannot be
// taken or made (#217). The refusal #205 added belongs to the paths that start
// claude; the verbs that only set state or provision a profile proceed the way
// they did before 2026-11-06.
type livePolicy uint8

const (
	// liveRefuse: a session follows (a run, _env, a hop's relay), and claude
	// must not start through the window the lock covers — refuse (#205).
	liveRefuse livePolicy = iota
	// liveSilent: the verb only sets state (`use`); the lock gates nothing it
	// does, so it proceeds without a word about locks or sessions.
	liveSilent
	// liveNote: the verb provisions a profile (`add`); it proceeds — the
	// profile it just wrote is never rolled back over a lock — and names the
	// real cause, a stuck holder or a lock file that could not be made.
	liveNote
)

// profileSetup provisions a profile directory, its live lock, settings fold,
// and first-run approvals before Claude Code starts.
type profileSetup struct{ env *runtimeEnv }

func (flow *sessionState) setupDir(name, typ string, policy livePolicy) bool {
	// #205: a hop runs the next profile in this same process. The hopped-away
	// profile's live lock is released here, or another launch of it reads a
	// live session — and defers its merges — for the rest of this one's life.
	if flow.run.liveProfile != "" && flow.run.liveProfile != name {
		store.ReleaseLive(flow.env.profileDirs, flow.run.liveProfile)
	}
	flow.run.liveProfile = name
	return (profileSetup{env: flow.env}).setupProfileDir(name, typ, policy)
}

// setupProfileDir provisions the profile unless both layers are ready.
// ProfileOK checks the shared layer and ProvisionOK checks the auth files.
// If provisioning is skipped because the profile is busy, the next launch
// checks the files again instead of trusting a marker (#938).
func (s profileSetup) setupProfileDir(name, typ string, policy livePolicy) bool {
	env := s.env
	// #185: the live lock covers the session from here until claude exits, so
	// a concurrent setup never merges shared history under this launch. #205: a
	// launch that cannot take it must not start claude through the window the
	// lock covers. #217: a verb that starts no session takes it best effort
	// instead — the merge defers to the next launch, as it did before.
	held, why := s.takeLive(name, policy)
	if !held {
		return false
	}
	if store.ProfileOK(env.profileDirs, name) && store.ProvisionOK(env.profileDirs, name, typ) {
		return true
	}
	setup := store.SetupProfile
	if why != nil && !errors.Is(why, paths.ErrLiveHeld) {
		// #217: `add` and `use` go on when the live lock cannot be made. The
		// auth files' rewrite needs that lock (GH-938), so their setup skips it
		// and logs why; a launch refuses until the lock can be made, and then
		// ProvisionOK sends it through SetupProfile before claude starts.
		setup = store.SetupProfileWithoutLive
	}
	if !setup(env.profileDirs, name, typ, env.log, env.err) {
		return false
	}
	// The merge releases the lock it could not take back when its upgrade
	// failed (#205); the session must still be covered before claude starts.
	// No session follows the other policies, so there is nothing to re-cover —
	// and no second note either (#217).
	if policy == liveRefuse && !s.holdLive(name, policy) {
		return false
	}
	if file := env.profileLayer(name); paths.IsFile(file) {
		if paths.IsRegular(file) {
			// The unwire rewrites the layer whole, so it holds the profile's
			// live lock exclusively across its read and rename; a live session
			// of the profile leaves the old status line in place (#939).
			if ok, why := store.LiveExclusive(env.profileDirs, name, func() {
				store.UnwireStatusline(file, filepath.Join(env.dir, "statusline"), filepath.Join(env.libDir, "statusline"))
			}); !ok {
				env.log("settings status line for '" + name + "' left in place: " + why.Error())
			}
		}
	}
	return true
}

// holdLive takes the profile's live lock shared and keeps it for this process's
// session, applying policy when it cannot be taken or made. A launch refuses to
// start: claude would run through the window where another launch's merge may
// swap shared history under it, and the nil HoldLive returns for a stuck holder
// used to be discarded (#205) — and a lock file that could not be made is named
// as what it is, where every failure used to be told a holder (#217). `use`
// proceeds silently; `add` proceeds and names the real cause, so the profile it
// just wrote is not rolled back over a lock that gates only its shared history.
func (s profileSetup) holdLive(name string, policy livePolicy) bool {
	ok, _ := s.takeLive(name, policy)
	return ok
}

// takeLive is holdLive that also returns why this process holds no live lock:
// nil when it holds it, paths.ErrLiveHeld for another holder, any other error
// for a lock file that could not be made (#217). setupDir reads it (GH-938).
func (s profileSetup) takeLive(name string, policy livePolicy) (bool, error) {
	flow := s.env
	f, why := store.HoldLive(flow.profileDirs, name, flow.log)
	if f != nil {
		return true, nil
	}
	if policy == liveSilent {
		return true, why
	}
	path := paths.LiveLockPath(flow.profileDirs, name)
	if policy == liveNote {
		if errors.Is(why, paths.ErrLiveHeld) {
			flow.err("another launch of '" + name + "' is holding its live lock while it links shared history; the shared history links on a later launch")
		} else {
			flow.err("the live lock for '" + name + "' could not be created at " + path + " (" + why.Error() + "); remove what blocks the path — the shared history links on a later launch that can make it")
		}
		return true, why
	}
	if errors.Is(why, paths.ErrLiveHeld) {
		flow.err("another launch of '" + name + "' is holding its live lock (" + path + ") while it links shared history and has not let go; nothing started. Try again in a moment; if it stays stuck, `lsof " + path + "` names the holder.")
	} else {
		msg := "the live lock for '" + name + "' could not be created at " + path + " (" + why.Error() + "); nothing started. Remove what blocks the path and try again."
		if errors.Is(why, os.ErrPermission) && paths.CcmorphHome() == "" {
			msg += " If your home directory is not writable, set CCMORPH_HOME=<dir> or pass --home <dir>."
		}
		flow.err(msg)
	}
	return false, why
}

const (
	prelaunchTimeout = 10 * time.Second
	prelaunchGrace   = 2 * time.Second
)

// prelaunch runs CCMORPH_PRELAUNCH as `<exe> prelaunch <cwd>`: silent, 10s, best effort.
func prelaunch(parent context.Context, flow *runtimeEnv, name string) {
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return
	}
	exe := os.Getenv("CCMORPH_PRELAUNCH")
	if exe == "" {
		return
	}
	if !strings.Contains(exe, "/") {
		p, err := exec.LookPath(exe)
		if err != nil {
			return
		}
		exe = p
	}
	exe, err := filepath.Abs(exe)
	if err != nil {
		return
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	cwd, _ := os.Getwd()
	ctx, cancel := context.WithTimeout(parent, prelaunchTimeout)
	defer cancel()
	cmd := prelaunchCommand(ctx, parent, exe, cwd, filepath.Join(flow.profileDirs, name), prelaunchGrace)
	_ = cmd.Run()
	if cmd.Process != nil {
		proc.DrainGroup(cmd.Process.Pid, 0)
	}
}

func prelaunchCommand(ctx, parent context.Context, exe, cwd, configDir string, grace time.Duration) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, "prelaunch", cwd)
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+configDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		sig := syscall.SIGALRM
		if parent.Err() != nil {
			sig = syscall.SIGKILL
		}
		if err := syscall.Kill(-cmd.Process.Pid, sig); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = grace
	return cmd
}

// foldSettings saves Claude Code's changes to the generated settings back into
// the profile layer.
// It reports whether a fold ran: only when settings.json differs from the bytes
// the last projection saved (content, not timestamps; a missing copy folds).
func (s profileSetup) foldSettings(name string) bool {
	flow := s.env
	dir := filepath.Join(flow.profileDirs, name)
	sBytes, err := paths.ReadRegularFile(filepath.Join(dir, settingscompose.GeneratedFile))
	if err != nil {
		return false
	}
	if base, err := paths.ReadRegularFile(filepath.Join(dir, settingscompose.BaseFile)); err == nil &&
		strings.TrimRight(string(sBytes), "\n") == strings.TrimRight(string(base), "\n") {
		return false
	}
	// The fold writes the profile layer the store reads, so the memoized reads
	// read it again (#478).
	flow.profiles.cache.storeReads = nil
	err = settingscompose.Fold(dir, flow.canonical(), profile.SetOf(flow.env.mapping), store.LiveFile(flow.profileDirs, name), nil)
	if err != nil {
		// A fold that cannot take the profile's live lock is skipped, never a
		// failed launch: another session of the profile keeps the settings it
		// has and the next launch folds again (#939, promise 8).
		flow.log("settings fold for '" + name + "' skipped: " + err.Error())
		return false
	}
	return true
}

func (s profileSetup) settingsArgv(usageHook, verb, name string, rest ...string) []string {
	env := s.env
	argv := []string{verb, filepath.Join(env.profileDirs, name), "--canonical", env.canonical()}
	for _, k := range env.env.mapping {
		argv = append(argv, "--mapping="+k)
	}
	if usageHook != "" {
		argv = append(argv, "--usage-hook="+usageHook)
	}
	return append(argv, rest...)
}
