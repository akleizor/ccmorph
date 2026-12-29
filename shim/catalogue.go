package shim

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// --- model identity -----------------------------------------------------------
// Claude Code and the Claude apps speak Anthropic model ids; that is the only
// vocabulary this shim shows them. Two gateway habits break it: answering under
// an internal name (which the phone then displays), and a catalogue that moves
// (a new Opus appears, an old one is retired). Requests keep the asked id when
// the gateway serves it and otherwise take the newest served model of the SAME
// family whose version is not older than the asked one (never another family,
// never a downgrade); responses carry the Anthropic id that was sent.

const (
	catalogueTTL      = 600 * time.Second // a moving catalogue is re-read at most this often...
	catalogueMissTTL  = 60 * time.Second  // ...or this often while an asked id is missing
	catalogueMaxBytes = 1024 * 1024
)

// catalogueDeadline is the total wait for connect, headers and body together; a
// var so a test can shrink it instead of sleeping 20 s.
var catalogueDeadline = 20 * time.Second

var claudeID = regexp.MustCompile(`^claude-([a-z]+)-([0-9]+(?:-[0-9]{1,2})?)(?:-[0-9]{8})?$`)

// claudeVersion is (family, version tuple) for an Anthropic id.
func claudeVersion(model string) (string, []int, bool) {
	m := claudeID.FindStringSubmatch(model)
	if m == nil {
		return "", nil, false
	}
	var parts []int
	for _, p := range strings.Split(m[2], "-") {
		n, _ := strconv.Atoi(p)
		parts = append(parts, n)
	}
	// A trailing -0 is spelling (claude-opus-5-0 is claude-opus-5), not a newer version.
	for len(parts) > 1 && parts[len(parts)-1] == 0 {
		parts = parts[:len(parts)-1]
	}
	return m[1], parts, true
}

// resolveModel is the id to send for model, given the gateway's served ids.
func resolveModel(model string, served map[string]bool) string {
	if len(served) == 0 || served[model] {
		return model
	}
	family, wanted, ok := claudeVersion(model)
	if !ok {
		return model
	}
	// The asked version under another spelling (a dated id) beats a newer one;
	// an older version is never substituted: the gateway's own error is better.
	best, bestExact, bestVersion, found := "", false, []int(nil), false
	for candidate := range served {
		f, v, ok := claudeVersion(candidate)
		if !ok || f != family || slices.Compare(v, wanted) < 0 {
			continue
		}
		exact := slices.Equal(v, wanted)
		better := !found
		if found {
			switch {
			case exact != bestExact:
				better = exact
			case slices.Compare(v, bestVersion) != 0:
				better = slices.Compare(v, bestVersion) > 0
			default:
				better = candidate > best
			}
		}
		if better {
			best, bestExact, bestVersion, found = candidate, exact, v, true
		}
	}
	if !found {
		return model
	}
	return best
}

const (
	pathMessages = "/v1/messages"
	pathCount    = "/v1/messages/count_tokens"
	pathResp     = "/v1/responses"
	pathChat     = "/v1/chat/completions"
)

// Catalogue is the gateway's served model ids, read from its own /v1/models.
type Catalogue struct {
	upstream, modelsURL string
	client              *http.Client

	mu         sync.Mutex
	ids        map[string]bool
	endpoints  map[string][]string // nil value: the gateway declared none
	readAt     time.Time
	refreshing bool
}

func newCatalogue(upstream, modelsURL string, client *http.Client) *Catalogue {
	upstream = strings.TrimRight(upstream, "/")
	if modelsURL == "" {
		modelsURL = upstream + "/v1/models"
	}
	return &Catalogue{upstream: upstream, modelsURL: modelsURL, client: client, ids: map[string]bool{}, endpoints: map[string][]string{}}
}

func hasAny(list []string, paths ...string) bool {
	for _, p := range paths {
		if slices.Contains(list, p) {
			return true
		}
	}
	return false
}

// fetchListing gets the gateway's model rows within the deadline: a late,
// oversized, truncated or unparseable answer is no listing.
func (c *Catalogue) fetchListing(key string) ([]any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), catalogueDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", c.modelsURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, catalogueMaxBytes+1))
	if err != nil || len(body) > catalogueMaxBytes {
		return nil, false
	}
	var top any
	if err := jsonv2.Unmarshal(body, &top, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, false
	}
	obj, ok := top.(map[string]any)
	if !ok {
		return nil, false
	}
	rows, verdict := ctxwindow.ListingShape(obj)
	if verdict == ctxwindow.ListingNotAListing {
		// A 200 that is not a listing — a proxy's error object, a wrapped
		// reply — says nothing about what the gateway serves; reading it as an
		// empty catalogue tells the caller it serves nothing (#767).
		return nil, false
	}
	return rows, true
}

// read fetches the catalogue and turns it into per-id endpoint declarations;
// no answer at all means "send as asked".
func (c *Catalogue) read(key string) (map[string][]string, bool) {
	rows, ok := c.fetchListing(key)
	if !ok {
		return nil, false
	}
	return declarationsFor(rows), true
}

// declarationsFor maps each served id to its declared endpoints.
func declarationsFor(rows []any) map[string][]string {
	declarations := map[string][]string{}
	countTokens := map[string]bool{}
	for _, r := range rows {
		row, ok := r.(map[string]any)
		if !ok {
			continue
		}
		id, ok := row["id"].(string)
		if !ok {
			continue
		}
		var endpoints []string
		list, isList := row["supported_endpoints"].([]any)
		if isList {
			endpoints = []string{}
			for _, e := range list {
				if s, ok := e.(string); ok {
					endpoints = append(endpoints, s)
				}
			}
			if slices.Contains(endpoints, pathCount) {
				countTokens[id] = true
			}
		}
		// Match dialect_auto: malformed declarations stop the scan; lists
		// without a serving endpoint allow a later duplicate.
		if previous, seen := declarations[id]; seen {
			if previous == nil || hasAny(previous, pathMessages, pathResp, pathChat) {
				continue
			}
		}
		declarations[id] = endpoints
	}
	// Token counting is independent of the canonical message dialect.
	for model := range countTokens {
		if e := declarations[model]; e != nil && !slices.Contains(e, pathCount) {
			declarations[model] = append(e, pathCount)
		}
	}
	return declarations
}

// served is the set of ids the gateway serves, refreshed when stale.
// Only one caller refreshes at a time and c.mu is never held across the
// network read, so concurrent requests read the current snapshot immediately
// instead of stalling behind a slow or trickling /v1/models fetch.
func (c *Catalogue) served(key, model string) map[string]bool {
	if c.upstream == "" {
		return nil
	}
	c.mu.Lock()
	age := time.Duration(1<<62 - 1)
	if !c.readAt.IsZero() {
		age = time.Since(c.readAt)
	}
	stale := age > catalogueTTL || (!c.ids[model] && age > catalogueMissTTL)
	if !stale || c.refreshing {
		ids := c.ids
		c.mu.Unlock()
		return ids
	}
	c.refreshing = true
	started := time.Now()
	c.mu.Unlock()

	committed := false
	defer func() {
		if !committed {
			c.mu.Lock()
			c.refreshing = false
			c.mu.Unlock()
		}
	}()

	var nextIDs map[string]bool
	var nextEndpoints map[string][]string
	if decl, ok := c.read(key); ok && time.Since(started) <= catalogueDeadline {
		nextEndpoints, nextIDs = decl, make(map[string]bool, len(decl))
		for id := range decl {
			nextIDs[id] = true
		}
	} else {
		nextIDs, nextEndpoints = map[string]bool{}, map[string][]string{}
	}

	c.mu.Lock()
	c.readAt = started
	c.ids, c.endpoints = nextIDs, nextEndpoints
	c.refreshing = false
	committed = true
	c.mu.Unlock()
	return nextIDs
}

func (c *Catalogue) declared(model string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.endpoints[model]
}

// --- model routes ----------------------------------------------------------------

// routeSpec is CCMORPH_MODEL_ROUTE, handed over by the adapter.
type routeSpec struct {
	Adapter string `json:"adapter"`
	// AdapterArgs lead the --ensure-config arguments: the Go adapter is a
	// subcommand of ccmorph-core, so its command is "<exe> adapter ...".
	AdapterArgs []string           `json:"adapter_args"`
	Profile     string             `json:"profile"`
	Config      string             `json:"config"`
	Guarded     bool               `json:"guarded"`
	Port        any                `json:"port"`
	Identity    string             `json:"identity"`
	Models      []string           `json:"models"`
	ModelMap    map[string]*string `json:"model_map"`
	Upstream    string             `json:"upstream"`
	ModelsURL   string             `json:"models_url"`
	Key         string             `json:"key_sha256"`
	Timeout     any                `json:"timeout"`
}

type ensureLifecycle struct {
	lock   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// ModelRoutes prepares a selected model before sending its first request, never
// replays it. A spec without "config" fronts the gateway directly (no
// translator). Declared non-Messages mapped targets are rejected before
// incompatible forwarding.
type ModelRoutes struct {
	command         []string
	ensureFn        func(ctx context.Context, model string) error
	guarded         bool
	adapter         string
	adapterResolved string
	adapterInfo     os.FileInfo
	known           map[string]bool
	modelMap        map[string]*string
	catalogue       *Catalogue
	upstream        string
	keySHA256       string
	timeout         time.Duration
	usage           *UsageSidecar
	knownMu         sync.Mutex
	life            ensureLifecycle
}

func newModelRoutes(raw string, client *http.Client) (*ModelRoutes, error) {
	var spec routeSpec
	if err := jsonv2.Unmarshal([]byte(raw), &spec, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, fmt.Errorf("CCMORPH_MODEL_ROUTE: %w", err)
	}
	if spec.Key == "" {
		return nil, fmt.Errorf("CCMORPH_MODEL_ROUTE: key_sha256 missing")
	}
	var seconds float64
	switch t := spec.Timeout.(type) {
	case float64:
		seconds = t
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return nil, fmt.Errorf("CCMORPH_MODEL_ROUTE: bad timeout %q", t)
		}
		seconds = f
	default:
		return nil, fmt.Errorf("CCMORPH_MODEL_ROUTE: timeout missing")
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	r := &ModelRoutes{
		guarded: spec.Guarded, known: map[string]bool{}, modelMap: spec.ModelMap, keySHA256: spec.Key,
		timeout:   time.Duration((seconds + 5) * float64(time.Second)),
		catalogue: newCatalogue(spec.Upstream, spec.ModelsURL, client),
		upstream:  spec.Upstream,
		life:      ensureLifecycle{lock: make(chan struct{}, 1), ctx: lifeCtx, cancel: lifeCancel},
	}
	for _, m := range spec.Models {
		r.known[m] = true
	}
	if spec.Config != "" {
		port := ""
		switch p := spec.Port.(type) {
		case float64:
			port = strconv.FormatFloat(p, 'f', -1, 64)
		case string:
			port = p
		}
		r.command = append([]string{spec.Adapter}, spec.AdapterArgs...)
		r.command = append(r.command, spec.Profile, "--ensure-config", spec.Config,
			"--ensure-port", port, "--ensure-identity", spec.Identity)
		r.adapter = spec.Adapter
		r.adapterResolved, r.adapterInfo = adapterIdentity(spec.Adapter)
	}
	// The adapter always names the profile; without one there is no route to
	// attribute a row to, so the sidecar stays off and the shim writes nothing.
	if spec.Profile != "" {
		r.usage = newSidecar(spec.Profile, spec.Identity)
		r.usage.prices = newPriceBook(spec.Upstream)
		if r.usage.prices != nil {
			// a gateway (llmgate) is no models.dev provider, so its host table is empty: a row it bills
			// no cost for is priced at the model's own list price, the vendor's entry first
			r.usage.prices.fallback = newOwnedPriceBook("")
		}
	}
	return r, nil
}

// adapterIdentity records which file an adapter path resolves to: the
// symlink-free path and the file it stats to now, so a later check can tell
// when the install underneath the session was replaced.
func adapterIdentity(path string) (string, os.FileInfo) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil
	}
	resolved, _ := filepath.EvalSymlinks(path)
	return resolved, info
}

const (
	ensureStderrLimit = 2048
	// ensurePipeGrace bounds how long preparation waits after the adapter
	// exits or is stopped when a descendant still holds its stderr pipe.
	ensurePipeGrace = time.Second
	ensureTermGrace = 2 * time.Second
)

// boundedStderr keeps the first limit bytes written to it and drains the rest,
// so a chatty adapter cannot block on a full pipe or grow a refusal without
// bound.
type boundedStderr struct {
	limit int
	buf   []byte
}

func (b *boundedStderr) Write(p []byte) (int, error) {
	if room := b.limit - len(b.buf); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		b.buf = append(b.buf, p[:room]...)
	}
	return len(p), nil
}

func (b *boundedStderr) String() string { return string(b.buf) }

// mappingTarget is the explicit map target for a request's wire id.
func (r *ModelRoutes) mappingTarget(model string) (string, bool) {
	t := r.modelMap[modelid.TrimWindowMarker(model)]
	if t == nil { // a null target maps nothing, though its key still marks a mapped request
		return "", false
	}
	return *t, true
}

// behindTranslator is whether the upstream is the adapter's translator: its
// route spec names a translator config. Safe on a nil route (no translator).
func (r *ModelRoutes) behindTranslator() bool {
	return r != nil && r.command != nil
}

// firstParty reports whether the endpoint that ultimately receives the
// request is Anthropic's own API. The adapter's translator route fronts a
// loopback translator, so its route spec's upstream names the real endpoint;
// a shim started without a route uses its own Target.
func (r *ModelRoutes) firstParty(target string) bool {
	if r != nil && r.upstream != "" {
		target = r.upstream
	}
	u, err := url.Parse(target)
	if err != nil {
		return false
	}
	return netroute.IsFirstPartyHost(u.Hostname())
}

// alreadyMapped returns the pre-map model_map key when an upstream edge proxy
// already applied the single-hop rewrite for this request, verified against
// this shim's own model_map and the body's current model id.
func (r *ModelRoutes) alreadyMapped(h http.Header, bodyModel string) string {
	from := modelid.TrimWindowMarker(strings.TrimSpace(h.Get(mappedFromHeader)))
	if from == "" {
		return ""
	}
	if target, ok := r.mappingTarget(from); ok && modelid.TrimWindowMarker(target) == modelid.TrimWindowMarker(bodyModel) {
		return from
	}
	return ""
}

// resolve is (body to send, its doc, Anthropic id to answer as). It never
// fails. The doc in is the caller's parse of body; the doc out is the parse of
// the body out — the caller's own doc again when the model was left alone or
// the rewrite came back as the same bytes (an encoder that refused).
func (r *ModelRoutes) resolve(body []byte, d *doc, key string) ([]byte, *doc, string) {
	if d == nil {
		return body, d, ""
	}
	asked, ok := d.str("model")
	if !ok {
		return body, d, ""
	}
	base := modelid.TrimWindowMarker(asked)
	// One lookup, on the id this request will be routed by: the window marker is
	// stripped from it, the shell strips it before it hands a map its model and
	// refuses a key that carries it, so a second lookup on the exact spelling
	// could only pick a target nothing else resolved.
	if mapped, ok := r.mappingTarget(asked); ok {
		// Explicit maps are final: do not substitute even a newer Claude target.
		out := withModel(d, modelid.TrimWindowMarker(mapped))
		return out, reparse(out, d), base
	}
	if _, _, ok := claudeVersion(base); !ok {
		return body, d, ""
	}
	served := r.catalogue.served(key, base)
	chosen := resolveModel(base, served)
	if chosen == base {
		if len(served) > 0 && !served[base] {
			fmt.Fprintf(os.Stderr, "shim: %s is not served and no same-family model of "+
				"that version or newer is; sending it unchanged\n", base)
		}
		return body, d, base
	}
	fmt.Fprintf(os.Stderr, "shim: %s is not served; sending newest same-family %s\n", base, chosen)
	out := withModel(d, chosen+asked[len(base):])
	return out, reparse(out, d), chosen
}

// ensure prepares model; a non-empty result is the refusal message. d is the
// caller's parse of the request body (nil: not a JSON object, nothing to do).
func (r *ModelRoutes) ensure(d *doc, key string, requested *string, path string) string {
	if d == nil {
		return ""
	}
	model, ok := d.str("model")
	if !ok {
		return ""
	}
	model = modelid.TrimWindowMarker(model)
	if r.command == nil && r.ensureFn == nil {
		return r.nativeMapRefusal(model, key, requested, path)
	}
	if r.knowsModel(model) {
		return ""
	}
	if r.guarded {
		return fmt.Sprintf("Model %s was not prepared for this guarded launch; reconcile the remaining allowance and resume with the model selected.", pyRepr(model))
	}
	return r.prepareModel(model)
}

func (r *ModelRoutes) prepareModel(model string) string {
	parent := r.life.ctx
	select {
	case r.life.lock <- struct{}{}:
	case <-parent.Done():
		return deadlineRefusal(model)
	case <-time.After(r.timeout):
		return "Another model is being prepared; retry this request."
	}
	defer func() { <-r.life.lock }()
	// The slot and cancellation can both be ready during shutdown.
	if parent.Err() != nil {
		return deadlineRefusal(model)
	}
	if r.knowsModel(model) {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, r.timeout)
	defer cancel()
	if r.ensureFn != nil {
		return r.prepareWithFn(ctx, model)
	}
	return r.runAdapter(ctx, model)
}

// Close cancels the route and joins the current preparation.
// The slot is held until runAdapter has reaped its process group.
func (r *ModelRoutes) Close() {
	if r == nil {
		return
	}
	r.life.cancel()
	r.life.lock <- struct{}{}
	<-r.life.lock
}

// nativeMapRefusal is the check for a request fronted straight onto the
// gateway: a mapped target the gateway declares on a non-Messages endpoint
// only cannot be forwarded natively.
func (r *ModelRoutes) nativeMapRefusal(model, key string, requested *string, path string) string {
	// Same rule as resolve: one key, the wire id. A suffixed key decides
	// nothing, so this request must not count as mapped either.
	base := ""
	if requested != nil {
		base = modelid.TrimWindowMarker(*requested)
	}
	if _, mapped := r.modelMap[base]; requested == nil || !mapped {
		return ""
	}
	r.catalogue.served(key, model)
	endpoints := r.catalogue.declared(model)
	if endpoints != nil && !slices.Contains(endpoints, pathMessages) && !slices.Contains(endpoints, path) &&
		hasAny(endpoints, pathResp, pathChat) {
		return fmt.Sprintf("Mapped model %s requires translation: the gateway declares "+
			"a non-Messages endpoint only. This native edge cannot prepare "+
			"its adapter; use a translation-capable route for this map.", pyRepr(model))
	}
	return ""
}

func (r *ModelRoutes) knowsModel(model string) bool {
	r.knownMu.Lock()
	defer r.knownMu.Unlock()
	return r.known[model]
}

func (r *ModelRoutes) markKnown(model string) {
	r.knownMu.Lock()
	r.known[model] = true
	r.knownMu.Unlock()
}

// deadlineRefusal says preparation ran out of the compatibility deadline.
func deadlineRefusal(model string) string {
	return fmt.Sprintf("Could not prepare model %s within the compatibility deadline.", pyRepr(model))
}

// prepareRefusal reports a preparation that failed, with the adapter's or
// callback's own cause when it gave one.
func prepareRefusal(model, cause string) string {
	if cause != "" {
		return fmt.Sprintf("Model %s could not be prepared; check gateway availability and adapter compatibility: %s",
			pyRepr(model), cause)
	}
	return fmt.Sprintf("Model %s could not be prepared; check gateway availability and adapter compatibility.", pyRepr(model))
}

// prepareWithFn prepares model through the injected preparation callback.
func (r *ModelRoutes) prepareWithFn(ctx context.Context, model string) string {
	err := r.ensureFn(ctx, model)
	if ctx.Err() != nil {
		return deadlineRefusal(model)
	}
	if err != nil {
		return prepareRefusal(model, strings.TrimSpace(err.Error()))
	}
	r.markKnown(model)
	return ""
}

// adapterGone names why this session's adapter can no longer run, or "".
func (r *ModelRoutes) adapterGone(model string) string {
	// The adapter path is named by this session's route spec, so a ccmorph
	// update that deletes it (the v0.3.0 upgrade removed the pre-Go-port
	// Python adapter that way, #52) turns every later /model into a refusal
	// about gateway availability — naming neither the update that caused
	// it nor the restart that fixes it. Say what actually happened instead.
	if !paths.Exists(r.adapter) {
		return fmt.Sprintf("Model %s could not be prepared: the adapter this session "+
			"started with (%s) is gone from disk — a ccmorph update replaced the "+
			"install underneath this session. Restart the session to switch models.",
			pyRepr(model), r.adapter)
	}
	// A stable path (a Homebrew symlink, or a binary replaced in place) still
	// exists after an upgrade but resolves to a different file: the command
	// runAdapter runs would take the new binary through this session's old route.
	resolved, info := adapterIdentity(r.adapter)
	if r.adapterInfo != nil && !(resolved == r.adapterResolved && os.SameFile(r.adapterInfo, info)) {
		return fmt.Sprintf("Model %s could not be prepared: the adapter this session "+
			"started with (%s) now resolves to a different binary — a ccmorph update "+
			"replaced the install underneath this session. Restart the session to "+
			"switch models.", pyRepr(model), r.adapter)
	}
	return ""
}

// runAdapter prepares model by running this session's adapter command.
func (r *ModelRoutes) runAdapter(ctx context.Context, model string) string {
	if gone := r.adapterGone(model); gone != "" {
		return gone
	}
	args := append(slices.Clone(r.command[1:]), "--model", model)
	var stderr boundedStderr
	stderr.limit = ensureStderrLimit
	if ctx.Err() != nil {
		return deadlineRefusal(model)
	}
	cmd := exec.Command(r.command[0], args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = &stderr
	cmd.WaitDelay = ensurePipeGrace
	if err := cmd.Start(); err != nil {
		return deadlineRefusal(model)
	}
	var waitErr error
	done := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		proc.DrainGroup(cmd.Process.Pid, 0)
	case <-ctx.Done():
		proc.StopGroup(cmd.Process.Pid, done, ensureTermGrace)
		return deadlineRefusal(model)
	}
	err := waitErr
	// An adapter that exited 0 while a descendant still held its stderr pipe
	// past the grace made Wait report the pipe, not a failure: it prepared.
	if err != nil && ctx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	if ctx.Err() != nil || (err != nil && !isExit(err)) {
		return deadlineRefusal(model)
	}
	if err != nil {
		return prepareRefusal(model, strings.TrimSpace(stderr.String()))
	}
	r.markKnown(model)
	return ""
}

func isExit(err error) bool {
	_, ok := err.(*exec.ExitError)
	return ok
}

// PyRepr is pyRepr for the adapter's messages, which quote ids the same way.
func PyRepr(s string) string { return pyRepr(s) }

// pyRepr is repr() of a str: single quotes unless it holds one and no double.
func pyRepr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}
