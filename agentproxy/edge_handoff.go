package agentproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// lease is the subset of daemonclient.DaemonLease the edge needs; a nil lease means
// no daemon is in use.
type lease interface {
	Lost() <-chan struct{}
	Close()
}

// A lease entry's identity guards recovery against a newer handoff, even if
// the newer handoff has the same ID. Its context is canceled on replacement.
type watchedLease struct {
	lease
	cancel context.CancelFunc
}

type edgeHandoff struct {
	mu     sync.Mutex // switched and held
	takeMu sync.Mutex // one take at a time, so held.<pid>.json never loses one
	// heldMu makes each publication of held.<pid>.json one step, its snapshot
	// and its write together, so an older snapshot never lands over a newer.
	// stopped (set under takeMu and heldMu both) ends takes and publications
	// for good: what Stop leaves is final.
	heldMu  sync.Mutex
	stopped bool
	pollers sync.WaitGroup
	ownTag  string
	handoff map[string]endpoint
	held    map[string]any
	// leaseFn is the lease capability fixed at construction: NewEdge wires it
	// from Daemon when present, and a nil value means this edge cannot lease.
	leaseFn func(ctx context.Context, profile, model string) (string, lease, error)
	// The route is leased at startup; switched profiles also watch for lease EOF.
	leases     map[string]*watchedLease
	watchers   sync.WaitGroup
	routeLease lease
	ctx        context.Context
	cancel     context.CancelFunc
}

// endpoint is a profile `ccmorph-rc <profile> --switch` brought up beside the edge.
type endpoint struct {
	upstream, key string
	tiers         map[string]string
	modelMap      map[string]string
	daemon        bool
	model         string
}

func (h *edgeHandoff) init(e *Edge) {
	h.handoff = map[string]endpoint{}
	h.held = map[string]any{}
	h.leases = map[string]*watchedLease{}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	if h.leaseFn == nil && e.Daemon != nil {
		h.leaseFn = func(ctx context.Context, profile, model string) (string, lease, error) {
			return daemonLease(ctx, e.Daemon, e.Parent, e.Log, profile, model)
		}
	}
	if started, ok := ProcStarted(os.Getpid()); ok {
		h.ownTag = StartTag(started)
	} else {
		h.ownTag = StartTag("")
	}
}

// ContextOrBackground reads the context guarded by mu, defaulting to Background.
func ContextOrBackground(mu *sync.Mutex, ctx *context.Context) context.Context {
	mu.Lock()
	current := *ctx
	mu.Unlock()
	if current != nil {
		return current
	}
	return context.Background()
}

func (h *edgeHandoff) cancelLeases() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
}

// AcquireRouteLease acquires the daemon lease for the route's own upstream
// when the edge is daemon-backed. It is called once by EdgeMain before the
// proxy starts; nil when the route uses a direct upstream.
func (e *Edge) AcquireRouteLease() (string, error) {
	return e.handoffs.acquireRouteLease(e)
}

func (h *edgeHandoff) acquireRouteLease(e *Edge) (string, error) {
	if h.leaseFn == nil {
		return "", nil
	}
	model := ""
	if e.Daemon != nil {
		model = e.Daemon.Model
	}
	upstream, l, err := h.acquireLease(ContextOrBackground(&h.mu, &h.ctx), "", model)
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	if h.routeLease != nil {
		h.routeLease.Close()
	}
	h.routeLease = l
	h.mu.Unlock()
	return upstream, nil
}

// acquireLease asks this edge's construction-time lease capability for a lease
// on profile (empty means the route profile). Without one it returns a normal
// error so a handoff never panics or publishes held evidence.
func (h *edgeHandoff) acquireLease(ctx context.Context, profile, model string) (string, lease, error) {
	if h.leaseFn == nil {
		return "", nil, errors.New("no daemon lease capability")
	}
	return h.leaseFn(ctx, profile, model)
}

func daemonLease(ctx context.Context, daemon *DaemonConfig, parent int, log io.Writer, profile, model string) (string, lease, error) {
	if daemon == nil {
		return "", nil, errors.New("no daemon lease capability")
	}
	name := profile
	if name == "" {
		name = daemon.RouteProfile
	}
	if name == "" {
		return "", nil, errors.New("daemon route profile is empty")
	}
	l, ok := daemonclient.AcquireDaemonLeaseContext(ctx, daemon.Core, daemon.CoreVersion, daemon.StateDir, daemon.Profiles, name, model, daemonclient.RoleSubagent, parent, log)
	if !ok {
		return "", nil, fmt.Errorf("daemon lease for %q failed (see %s)", name, daemonclient.DaemonLogPath(daemon.StateDir))
	}
	return "http://127.0.0.1:" + l.Port, l, nil
}

// stopLeases closes every daemon lease this edge holds.
func (h *edgeHandoff) stopLeases() {
	h.mu.Lock()
	ls := make([]lease, 0, len(h.leases)+1)
	for _, l := range h.leases {
		ls = append(ls, l.lease)
	}
	if h.routeLease != nil {
		ls = append(ls, h.routeLease)
	}
	h.leases = map[string]*watchedLease{}
	h.routeLease = nil
	h.mu.Unlock()
	for _, l := range ls {
		l.Close()
	}
	h.watchers.Wait()
}

// HeldPath returns the path to the edge PID's held record.
func HeldPath(bridgeDir string, parent int) string {
	return filepath.Join(bridgeDir, heldArtifact+"."+strconv.Itoa(parent)+".json")
}

// PublishHeld says which handoffs this proxy holds (no key): held.<parent
// pid>.json, replaced whole. --switch waits for its handoff's id here, and
// rc-hosts reads it to see a proxy that restarted and holds nothing. The
// proxy publishes once before it listens (EdgeMain), and after every take.
func (e *Edge) PublishHeld() error {
	return e.handoffs.publishHeld(e)
}

func (h *edgeHandoff) publishHeld(e *Edge) error {
	if e.Inference == "" || e.Parent == 0 {
		return nil
	}
	h.heldMu.Lock()
	defer h.heldMu.Unlock()
	if h.stopped {
		return nil
	}
	h.mu.Lock()
	profiles := make(map[string]any, len(h.held))
	for k, v := range h.held {
		profiles[k] = v
	}
	h.mu.Unlock()
	var started any
	if e.ParentStarted != "" {
		started = e.ParentStarted
	}
	b, _ := json.Marshal(map[string]any{"edge": e.Parent, "edge_started": started, "profiles": profiles})
	path := HeldPath(e.bridge(), e.Parent)
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: filepath.Base(path) + ".*.tmp", Data: b, Mode: 0o600})
}

// handoffMatches reports whether a handoff is for this proxy's own edge: that pid and that start.
func handoffMatches(parent int, parentStarted string, h map[string]any) bool {
	if parent == 0 {
		return true
	}
	if v, ok := h["edge"]; ok {
		if f, isNum := v.(float64); !isNum || int(f) != parent {
			return false
		}
	}
	if v, ok := h["edge_started"]; ok {
		s, isStr := v.(string)
		if (!isStr && v != nil) || s != parentStarted {
			return false
		}
	}
	return true
}

// handoffEndpoint is the endpoint a parsed handoff carries. Without upstream
// and key there is nothing to route to: such a file holds a credential for
// nothing, and the take removes it without recording.
func handoffEndpoint(h map[string]any) (endpoint, bool) {
	up, ok1 := h["upstream"].(string)
	key, ok2 := h["key"].(string)
	if !ok1 || !ok2 {
		return endpoint{}, false
	}
	tiers := map[string]string{}
	if raw, ok := h["tiers"].(map[string]any); ok {
		for k, v := range raw {
			if s, ok := v.(string); ok {
				tiers[k] = s
			}
		}
	}
	var modelMap map[string]string
	if raw, ok := h["model_map"].(map[string]any); ok && len(raw) > 0 {
		modelMap = map[string]string{}
		for k, v := range raw {
			if s, ok := v.(string); ok {
				modelMap[k] = s
			}
		}
	}
	daemon, _ := h["daemon"].(bool)
	model, _ := h["model"].(string)
	return endpoint{upstream: up, key: key, tiers: tiers, modelMap: modelMap, daemon: daemon, model: model}, true
}

func parseHandoff(b []byte) map[string]any {
	var h map[string]any
	if json.Unmarshal(b, &h) != nil {
		return nil
	}
	return h
}

// endpoint is the endpoint a profile was brought up with, taking a handoff
// waiting for it first: a new handoff replaces the one held (the profile was
// brought up again).
func (h *edgeHandoff) endpoint(e *Edge, profile string) (endpoint, bool) {
	if e.Inference != "" && switchWord.MatchString(profile) {
		h.take(e, profile)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ep, ok := h.handoff[profile]
	return ep, ok
}

func takenName(pid int, tag, profile string) string {
	return fmt.Sprintf("%s.%d.%s.%s.json", takenArtifact, pid, tag, profile)
}

// take takes profile's handoff if one waits for this proxy: the file is
// renamed to taken.<pid>.<start tag>.<profile>.json, and what this proxy
// records, holds and removes is the one publication it moved (a publication
// replacing the handoff atomically between the look and the move is the one
// taken, and decides). The record lands before held.<pid>.json names the
// handoff, which is the "taken" --switch waits for, so a profile is never
// acknowledged before it is served. A handoff for another edge is never
// touched; one that routes nothing (does not parse, or lacks upstream or key)
// is removed with no record, whichever edge it claims, so its key is not
// re-polled every half second; one moved and found to be another edge's is
// put back unless a newer stands there.
func (h *edgeHandoff) take(e *Edge, profile string) {
	if e.Inference == "" {
		return
	}
	hand := SwitchPath(e.bridge(), profile)
	taken := filepath.Join(e.bridge(), takenName(os.Getpid(), h.ownTag, profile))
	h.takeMu.Lock()
	defer h.takeMu.Unlock()
	if h.stopped {
		return // the proxy is going: a handoff left waiting is --switch's to remove
	}
	b, err := paths.ReadRegularFile(hand)
	if err != nil {
		return
	}
	peeked := parseHandoff(b)
	if _, ok := handoffEndpoint(peeked); ok && !handoffMatches(e.Parent, e.ParentStarted, peeked) {
		return // another edge's proxy is the one --switch waits for
	}
	h.moveHandoff(e, profile, hand, taken)
}

// moveHandoff commits the file actually moved, never the peeked bytes.
func (h *edgeHandoff) moveHandoff(e *Edge, profile, hand, taken string) {
	if os.Rename(hand, taken) != nil {
		return // withdrawn, or taken by another proxy: nothing here changed
	}
	h.acceptMovedHandoff(e, profile, hand, taken)
}

func (h *edgeHandoff) acceptMovedHandoff(e *Edge, profile, hand, taken string) {
	defer os.Remove(taken) // the key lives in memory only from here
	mb, err := paths.ReadRegularFile(taken)
	if err != nil {
		return
	}
	moved := parseHandoff(mb)
	ep, ok := handoffEndpoint(moved)
	if !ok {
		return // routes nothing: removed, unrecorded
	}
	if !handoffMatches(e.Parent, e.ParentStarted, moved) {
		os.Link(taken, hand) // another edge's, moved by a race: back, unless a newer stands
		return
	}
	ep, l, err := h.resolveHandoff(ContextOrBackground(&h.mu, &h.ctx), profile, ep)
	if err != nil {
		e.logf("handoff %s: %v", profile, err)
		return
	}
	h.replaceHandoff(e, profile, ep, l, moved["id"], nil)
}

func (h *edgeHandoff) resolveHandoff(ctx context.Context, profile string, ep endpoint) (endpoint, lease, error) {
	if !ep.daemon {
		return ep, nil, nil
	}
	// The prewarmed lease from --switch only made this fast. The edge acquires
	// its own lease, both on the initial handoff and after a lost stream.
	upstream, l, err := h.acquireLease(ctx, profile, ep.model)
	if err != nil {
		return endpoint{}, nil, err
	}
	if l != nil {
		select {
		case <-l.Lost():
			l.Close()
			return endpoint{}, nil, errors.New("daemon lease closed before handoff")
		default:
		}
	}
	ep.upstream, ep.daemon = upstream, l != nil
	return ep, l, nil
}

// replaceHandoff commits the endpoint, held ID and lease together. Only the
// current lease's watcher may commit a recovery; a new handoff has no guard.
func (h *edgeHandoff) replaceHandoff(e *Edge, profile string, ep endpoint, l lease, id any, expected *watchedLease) {
	h.mu.Lock()
	replaced := h.leases[profile]
	if h.ctx.Err() != nil || (expected != nil && replaced != expected) {
		h.mu.Unlock()
		if l != nil {
			l.Close()
		}
		return
	}
	if replaced != nil {
		replaced.cancel()
	}
	delete(h.leases, profile)
	if l != nil {
		h.installWatcher(e, profile, ep, l)
	}
	if expected == nil {
		h.held[profile] = id
	}
	e.backoff.clear(profile)
	h.handoff[profile] = ep
	h.mu.Unlock()
	if replaced != nil {
		replaced.Close()
	}
	h.publishHeld(e)
}

// installWatcher runs under mu, which serializes registration with shutdown.
func (h *edgeHandoff) installWatcher(e *Edge, profile string, ep endpoint, l lease) {
	ctx, cancel := context.WithCancel(h.ctx)
	entry := &watchedLease{lease: l, cancel: cancel}
	h.leases[profile] = entry
	if lost := l.Lost(); lost != nil {
		h.watchers.Go(func() {
			select {
			case <-ctx.Done():
			case <-lost:
				h.recoverHandoff(ctx, e, profile, ep, entry)
			}
		})
	}
}

func (h *edgeHandoff) recoverHandoff(ctx context.Context, e *Edge, profile string, ep endpoint, entry *watchedLease) {
	// The daemon client already retries transport failures within each attempt.
	// Bound the outer retries too: its bool result can hide a permanent failure.
	const maxAttempts = 5
	backoff := 100 * time.Millisecond
	for attempt := range maxAttempts {
		if ctx.Err() != nil {
			return
		}
		next, l, err := h.resolveHandoff(ctx, profile, ep)
		if err == nil {
			h.replaceHandoff(e, profile, next, l, nil, entry)
			return
		}
		if errors.Is(err, os.ErrNotExist) || attempt == maxAttempts-1 {
			h.dropHandoff(e, profile, entry, err)
			return
		}
		if !waitForLeaseRetry(ctx, backoff) {
			return
		}
		backoff *= 2
	}
}

func waitForLeaseRetry(ctx context.Context, backoff time.Duration) bool {
	t := time.NewTimer(backoff)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (h *edgeHandoff) dropHandoff(e *Edge, profile string, entry *watchedLease, err error) {
	h.mu.Lock()
	if h.ctx.Err() != nil || h.leases[profile] != entry {
		h.mu.Unlock()
		return
	}
	entry.cancel()
	delete(h.leases, profile)
	delete(h.handoff, profile)
	delete(h.held, profile)
	h.mu.Unlock()
	entry.Close()
	e.logf("handoff %s: lease recovery failed: %v", profile, err)
	h.publishHeld(e)
}

// takeAll takes every handoff waiting, within a second of its writing, so the
// key never waits on disk for a request (one session's profile may be idle for
// days); --switch waits for this and removes a handoff no proxy took.
func (h *edgeHandoff) takeAll(e *Edge) {
	files, _ := filepath.Glob(SwitchPath(paths.GlobQuote(e.bridge()), "*"))
	for _, f := range files {
		profile, _ := SwitchProfile(filepath.Base(f)) // the glob matched both affixes
		h.take(e, profile)
	}
}

// ownedHeld is whether the held record at path is this proxy's: it names this edge's start.
func ownedHeld(path, parentStarted string) bool {
	b, err := paths.ReadRegularFile(path) // nonblocking: a FIFO under the name is not ours, and never waited on
	if err != nil {
		return false
	}
	var h map[string]any
	if json.Unmarshal(b, &h) != nil {
		return false
	}
	v := h["edge_started"]
	s, isStr := v.(string)
	if v != nil && !isStr {
		return false
	}
	return s == parentStarted
}

// ForgetHeld removes what this proxy holds when it goes, but only its own
// record, and with it the outcome it kept (served.<pid>.json, the same rule).
// held.<pid>.json is named by the edge's pid, which the OS may have
// given to a replacement edge whose proxy writes its own record there at any
// moment. So the record is moved aside first and checked where it lies: what
// is checked is what is removed, and a record that is not ours goes back,
// unless a newer one stands there already.
func (e *Edge) ForgetHeld() {
	if e.Inference == "" || e.Parent == 0 {
		return
	}
	forgetOwned(HeldPath(e.bridge(), e.Parent), e.ParentStarted)
	forgetOwned(ServedPath(e.bridge(), e.Parent), e.ParentStarted)
}

func forgetOwned(path, parentStarted string) {
	if !ownedHeld(path, parentStarted) {
		return
	}
	forgetMovedRecord(path, parentStarted)
}

// forgetMovedRecord checks ownership again after the move; a replacement may
// have published since the first check.
func forgetMovedRecord(path, parentStarted string) {
	aside := fmt.Sprintf("%s.%d.gone", path, os.Getpid())
	if os.Rename(path, aside) != nil {
		return
	}
	if !ownedHeld(aside, parentStarted) {
		os.Link(aside, path)
	}
	os.Remove(aside)
}

// Stop ends this proxy's handoff work for good, before its last cleanup: it
// cancels and joins lease watchers, waits for a take in progress to finish
// (including removal of its taken.* key file) and joins the pollers started by
// Run (close Run's done first). Nothing then takes a handoff or writes held records,
// so ForgetHeld after it is the last word.
func (e *Edge) Stop() {
	e.handoffs.stop()
}

func (h *edgeHandoff) stop() {
	h.cancelLeases()
	h.takeMu.Lock()
	h.heldMu.Lock()
	h.stopped = true
	h.heldMu.Unlock()
	h.takeMu.Unlock()
	h.pollers.Wait()
	h.stopLeases()
}

// Run takes handoffs every half second and follows its edge: when Parent no
// longer runs it calls stop. Its pollers end when done is closed (Stop waits
// for them). What the proxy holds is published before it listens (EdgeMain).
func (e *Edge) Run(done <-chan struct{}, stop func()) {
	e.handoffs.run(e, done, stop)
}

func (h *edgeHandoff) run(e *Edge, done <-chan struct{}, stop func()) {
	if e.Inference != "" {
		h.pollers.Add(1)
		go func() {
			defer h.pollers.Done()
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					h.takeAll(e)
				}
			}
		}()
	}
	if e.Parent > 0 {
		started := e.ParentStarted
		if started == "" {
			started, _ = ProcStarted(e.Parent)
		}
		h.pollers.Add(1)
		go func() {
			defer h.pollers.Done()
			proc.WatchParent(e.Parent, started, ProcStarted, 2*time.Second, done, stop)
		}()
	}
}
