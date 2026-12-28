package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	thinkingProbeVersion = 2
	// refusalVerdicts marks caches written since a gateway's refused message
	// stopped settling as an unusable verdict (#375): an older unusable row may
	// hide the refusal behind a later probe's 404, so it is re-asked.
	refusalVerdicts = 1
	jobs            = 8
	// fallbackTTL is how long a degraded chat/chat-noreason verdict stays cached
	// before re-probing, so gateway upgrades adding /v1/messages or /v1/responses
	// (or transient 403 downgrades) heal automatically without manual cache edits.
	fallbackTTL = 7 * 24 * time.Hour
)

// How long to wait for another process's classification before falling back
// to the cache. Must stay under the caller's readiness budget (600 s).
var lockWait = 120 * time.Second

var nowFn = time.Now

type classifyFatalError struct{ msg string }

func (e classifyFatalError) Error() string { return e.msg }

// Row is one model's cached classification.
type Row struct {
	Model     string    `json:"model"`
	Dialect   string    `json:"dialect"`
	Note      string    `json:"note"`
	Status    int       `json:"status"`
	Cap       *int      `json:"cap"`
	Nothink   bool      `json:"nothink"`
	IDRecycle bool      `json:"id_recycle"`
	ProbedAt  int64     `json:"probed_at,omitempty"`
	origin    rowOrigin // never serialized; cache reads reconstruct age and legacy evidence
}

type rowOrigin uint8

const (
	probeRow         rowOrigin = iota // includes persisted settled verdicts
	legacyRefusal                     // the pre-refusal cache may have hidden a gateway refusal
	provisionalProbe                  // higher-priority probe had a transport failure
	expiredFallback                   // working chat verdict due for an upgrade attempt
	declaredRow                       // model listing, not an inference or output-cap probe
)

// upgradeDeclaredRow admits new metadata or a strictly better declared dialect
// for an expired fallback. Moving dialects invalidates the old dialect's cap.
func upgradeDeclaredRow(prev Row, dialect string) (Row, bool) {
	if dialectRank(dialect) == 0 || (prev.Dialect != "" && (prev.origin != expiredFallback || dialectRank(dialect) <= dialectRank(prev.Dialect))) {
		return prev, false
	}
	return Row{Model: prev.Model, Dialect: dialect, origin: declaredRow}, true
}

// canReplaceWorking is stronger than cacheable: even a definitive "unusable"
// verdict cannot evict a model already serving traffic.
func (r Row) canReplaceWorking() bool {
	return r.Dialect != "" && r.Dialect != "unusable" && !unsettled(r) && !strings.HasPrefix(r.Note, noInference)
}

func mergeProbeRow(prev, fresh Row, auto bool) Row {
	if prev.origin != expiredFallback {
		return fresh
	}
	if !fresh.canReplaceWorking() {
		return prev
	}
	if fresh.origin == declaredRow {
		if _, upgrade := upgradeDeclaredRow(prev, fresh.Dialect); !upgrade {
			// Metadata confirms chat, but cannot measure reasoning support or the cap.
			prev.ProbedAt = fresh.ProbedAt
			prev.origin = probeRow
			return prev
		}
	}
	if auto && dialectRank(fresh.Dialect) == dialectRank("chat") && fresh.Cap == nil {
		fresh.Cap = prev.Cap
	}
	return fresh
}

func (r Row) capped() bool { return r.Cap != nil && *r.Cap != 0 }

// rowKeys is every key a cached row must carry; a row from an older schema (or a
// truncated write) is dropped at load, which re-probes exactly that model.
var rowKeys = []string{"model", "dialect", "note", "cap", "nothink", "id_recycle", "status"}

// classifyFallback is the inventory failure the last classification pass fell
// back to its cache from; nil when the pass reached the endpoint, or had no
// cache to fall back on and returned the error itself. A fallback returns the
// cached rows with no error, so the failure is invisible to the caller unless
// it reads this. Main clears it before each pass and reads it after for
// --print-config (GH-592): a print that fell back cannot know the endpoint
// answered, and must carry the failure as the note a failed probe carries.
var classifyFallback error

// usableRow converts a cached row, or reports it unusable.
func usableRow(v any) (Row, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return Row{}, false
	}
	for _, k := range rowKeys {
		if _, has := m[k]; !has {
			return Row{}, false
		}
	}
	model, ok1 := m["model"].(string)
	dialect, ok2 := m["dialect"].(string)
	if !ok1 || !ok2 {
		return Row{}, false
	}
	r := Row{Model: model, Dialect: dialect, Nothink: truthy(m["nothink"]), IDRecycle: truthy(m["id_recycle"])}
	r.Note, _ = m["note"].(string)
	if f, ok := m["status"].(float64); ok {
		r.Status = int(f)
	}
	if f, ok := m["cap"].(float64); ok {
		n := int(f)
		r.Cap = &n
	}
	if f, ok := m["probed_at"].(float64); ok && f > 0 {
		r.ProbedAt = int64(f)
	}
	return r, true
}

func sortRows(rows []Row) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Dialect != rows[j].Dialect {
			return rows[i].Dialect < rows[j].Dialect
		}
		return rows[i].Model < rows[j].Model
	})
}

// usableNative folds classified rows the way the one decision doctor and
// launch share needs them: the usable rows (a row that speaks no known dialect
// serves nothing), whether every usable row is plain Anthropic with no
// workaround behavior (native), and whether any recycles tool_use ids. A Row
// field that changes what a native launch can serve joins this fold once, in
// the one place both callers read (#479) — the manual sync between
// TranslatorVerdict and serve is what #412 and #475 paid for.
func usableNative(rows []Row) (usable []Row, native, recyclesIDs bool) {
	native = true
	for _, r := range rows {
		if r.Dialect == "unusable" {
			continue
		}
		usable = append(usable, r)
		native = native && r.Dialect == "anthropic" && !r.capped() && !r.Nothink && !r.IDRecycle
		recyclesIDs = recyclesIDs || r.IDRecycle
	}
	return usable, native, recyclesIDs
}

// cachedRows is every well-formed cached row for this endpoint, or none. The
// stored endpoint is re-checked on every read, so a moved base_url or a hash
// collision falls through to a fresh probe.
func cachedRows(base, cache string) []Row {
	raw, err := os.ReadFile(cache)
	if err != nil {
		return nil
	}
	var blob map[string]any
	if json.Unmarshal(raw, &blob) != nil || blob["endpoint"] != base {
		return nil
	}
	rowsIn, ok := blob["rows"].([]any)
	if !ok && blob["rows"] != nil {
		return nil
	}
	// Rows written before the anthropic_path marker probed the wrong URL, so
	// every verdict from that era is unreliable.
	if blob["anthropic_path"] != "/v1/messages" {
		return nil
	}
	oldThinking := blob["thinking_probe"] != float64(thinkingProbeVersion)
	// Rows written before #375 settled a gateway's refused message as unusable,
	// carrying the LAST probe's 404 and its note instead of the refusal, so an
	// old unusable row is listed but marked: it is not knowledge about the model.
	oldRefusals := blob["refusal_verdicts"] != float64(refusalVerdicts)
	now := nowFn()
	var rows []Row
	for _, v := range rowsIn {
		if r, ok := usableRow(v); ok && !(oldThinking && r.Nothink) {
			if r.stale(now) {
				r.origin = expiredFallback
			} else if oldRefusals && r.Dialect == "unusable" {
				r.origin = legacyRefusal
			}
			rows = append(rows, r)
		}
	}
	return rows
}

func (r Row) stale(now time.Time) bool {
	return (dialectRank(r.Dialect) == dialectRank("chat")) &&
		(r.ProbedAt <= 0 || now.Unix()-r.ProbedAt >= int64(fallbackTTL.Seconds()))
}

// unsettled is true of a cached or fresh row whose unusable verdict the gateway
// itself caused -- a refusal, or no answer at all -- of an unusable row a
// cache from before refusal_verdicts holds, or of a provisional fallback reached
// after a higher-priority probe hit a transport error. Such a verdict is not
// permanent knowledge about the model: it is not written back as settled (#375).
func unsettled(r Row) bool {
	return r.origin == provisionalProbe || (r.Dialect == "unusable" && (r.origin == legacyRefusal || indeterminate(r.Status)))
}

func cachedSelection(base, cache string, cached []Row, required string) ([]Row, error) {
	var row *Row
	for i := range cached {
		if cached[i].Model == required {
			row = &cached[i]
			break
		}
	}
	if row == nil || (row.origin == expiredFallback && !guardedLaunch()) {
		return nil, nil
	}
	if row.Dialect == "unusable" {
		// A row the gateway itself refused (or never answered) is stale the
		// moment it is read: ask again instead of dying on it (#375).
		if unsettled(*row) {
			return nil, nil
		}
		note := row.Note
		if note == "" {
			note = "no usable dialect answered"
		}
		return nil, classifyFatalError{msg: fmt.Sprintf("model %s is cached as unusable on %s (%s); choose another model. Cache: %s",
			shim.PyRepr(required), profile.RedactURL(base), note, cache)}
	}
	out := append([]Row(nil), cached...)
	sortRows(out)
	return out, nil
}

// classifyFn is the classification entry point tests can swap. A nil variable
// runs classifyContext with no listing and classifyFallback.
var classifyFn func(ctx context.Context, base, key, cache, required string, auto bool) ([]Row, error)

func classifyWith(ctx context.Context, base, key, cache, required string, auto bool, listing []any, fallback *error) ([]Row, error) {
	if classifyFn != nil {
		return classifyFn(ctx, base, key, cache, required, auto)
	}
	return classifyContext(ctx, base, key, cache, required, auto, listing, fallback)
}

// classify returns every model's row, probing the ones never seen on this
// endpoint. A selected-model launch takes the cached fast path before touching
// inventory or the lock. The whole load-probe-write is serialized on a per-cache
// lock, which is an optimisation and never a precondition: if it cannot be
// opened the work is done unlocked, because losing the launch costs the session.
func classify(base, key, cache, required string, auto bool) ([]Row, error) {
	return classifyWith(context.Background(), base, key, cache, required, auto, nil, &classifyFallback)
}

func classifyContext(ctx context.Context, base, key, cache, required string, auto bool, listing []any, fallback *error) ([]Row, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if required != "" {
		if rows, err := cachedSelection(base, cache, cachedRows(base, cache), required); rows != nil || err != nil {
			return rows, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0o777); err != nil {
		logf("cache directory unavailable (%s); classifying without a lock", pyOSError(err))
		return classifyLockedContext(ctx, base, key, cache, required, auto, listing, fallback)
	}
	lock, err := os.OpenFile(cache+".lock", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		logf("lock unavailable (%s); classifying without one -- a concurrent run may duplicate this sweep, which is slow but correct", pyOSError(err))
		return classifyLockedContext(ctx, base, key, cache, required, auto, listing, fallback)
	}
	defer lock.Close()
	deadline := time.Now().Add(lockWait)
	announced := false
	for syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		if !time.Now().Before(deadline) {
			cached := cachedRows(base, cache)
			// A selected model waits for ITS OWN row, not merely for any cache --
			// and a row the gateway refused is not one worth waiting for (#375).
			if required != "" {
				found := false
				for _, r := range cached {
					found = found || (r.Model == required && !unsettled(r))
				}
				if !found {
					return nil, classifyFatalError{msg: fmt.Sprintf("another classification of %s has held the lock for %ds and %s is still not cached; retry after the active check finishes",
						profile.RedactURL(base), int(lockWait.Seconds()), shim.PyRepr(required))}
				}
			}
			if len(cached) > 0 {
				logf("another classification of %s still running after %ds; using %d cached row(s)",
					profile.RedactURL(base), int(lockWait.Seconds()), len(cached))
				sortRows(cached)
				return cached, nil
			}
			return nil, classifyFatalError{msg: fmt.Sprintf("another classification of %s has held the lock for %ds and nothing is cached yet; retry after the active check finishes",
				profile.RedactURL(base), int(lockWait.Seconds()))}
		}
		if !announced {
			logf("waiting for an in-flight classification of %s (up to %ds)", profile.RedactURL(base), int(lockWait.Seconds()))
			announced = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return classifyLockedContext(ctx, base, key, cache, required, auto, listing, fallback)
}

// autoVerdictContext answers one fresh model's protocol for the auto sweep from
// the model listing this classify pass already fetched. Only a pass holding no
// listing — a selected-model launch never ran inventory, or inventory failed —
// falls back to dialectAuto's own GET; re-fetching the same document once per
// model is what shoved a large gateway's launch past selectTimeout (#598).
func autoVerdictContext(ctx context.Context, listing []any, dialects map[string]string, base, key, model string) (string, string, int) {
	if listing == nil || dialectAutoFn != nil {
		return dialectAuto(ctx, base, key, model)
	}
	return verdictForDeclared(dialects[model])
}

func classifyLockedContext(ctx context.Context, base, key, cache, required string, auto bool, listing []any, fallback *error) ([]Row, error) {
	// Load the cache FIRST so an inventory failure can fall back to it.
	cached := cachedRows(base, cache)
	known := settledClassificationRows(cached)
	// The launch we waited on may have just cached the selected model.
	if required != "" {
		if rows, err := cachedSelection(base, cache, cached, required); rows != nil || err != nil {
			return rows, err
		}
	}

	shownBase := profile.RedactURL(base)
	listing, models, fellBackToCache, err := classificationInventory(ctx, base, key, required, shownBase, listing, known, fallback)
	if err != nil {
		return nil, err
	}

	var dialects map[string]string
	if auto && listing != nil {
		dialects = declaredDialects(listing)
	}

	fresh := freshClassificationModels(models, known, dialects, required, fellBackToCache, auto)
	if len(fresh) > 0 {
		logf("probing %d new model(s) of %d on %s", len(fresh), len(models), shownBase)
		if auto {
			logf("automatic compatibility checks prefer endpoint metadata; only the selected model may need bounded inference")
		} else {
			logf("Compatibility checks send inference requests and may incur charges; usage depends on the model and gateway.")
		}
		logf("Cache: %s", cache)

		one := func(model string) Row {
			return probeClassificationRow(ctx, listing, dialects, base, key, required, model, auto)
		}
		applyProbeResult := func(r Row) { known[r.Model] = mergeProbeRow(known[r.Model], r, auto) }
		if required != "" {
			row := one(required)
			// A key the endpoint rejected is not a verdict about the model: the
			// refusal reaches the ready-file reader as its true cause, never a
			// model-unusable death that names no repair (#374).
			if auto && row.Dialect == "unusable" && (row.Status == 401 || row.Status == 403) {
				return nil, refusingStatus{row.Status}
			}
			applyProbeResult(row)
		} else {
			results := make([]Row, len(fresh))
			sem := make(chan struct{}, jobs)
			var wg sync.WaitGroup
			for i, m := range fresh {
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					results[i] = one(m)
				}()
			}
			wg.Wait()
			for _, r := range results {
				applyProbeResult(r)
			}
		}
	} else {
		logf("%d model(s) known for %s", len(models), shownBase)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows := make([]Row, 0, len(models))
	for _, m := range models {
		rows = append(rows, known[m])
	}
	sortRows(rows)

	cacheClassificationRows(base, cache, rows, known, auto)

	if err := classifySelectionError(rows, required, shownBase); err != nil {
		return nil, err
	}
	return rows, nil
}

func settledClassificationRows(cached []Row) map[string]Row {
	known := map[string]Row{}
	for _, r := range cached {
		if unsettled(r) {
			continue
		}
		known[r.Model] = r
	}
	return known
}

func classificationInventory(ctx context.Context, base, key, required, shownBase string, listing []any, known map[string]Row, fallback *error) ([]any, []string, bool, error) {
	knownNames := func() []string {
		names := make([]string, 0, len(known))
		for m := range known {
			names = append(names, m)
		}
		sort.Strings(names)
		return names
	}
	// A selected model absent from the cache is classified ALONE: a full
	// inventory sweep buys nothing this launch needs. Every cached row is kept.
	// listing is the model listing this pass fetched, nil when none was fetched
	// (the selected-model path skips inventory, or inventory failed); the auto
	// sweep answers its fresh models from it rather than GET it once per model.
	var models []string
	fellBackToCache := false
	if cur, have := known[required]; required != "" && (!have || (cur.origin == expiredFallback && !guardedLaunch())) {
		logf("classifying only the requested model %s on %s (%d cached row(s) kept, no inventory scan)",
			shim.PyRepr(required), shownBase, len(known))
		models = knownNames()
		if !have {
			models = append(models, required)
		}
	} else {
		// Inventory only discovers models NEW since the last launch; if it fails,
		// fall back to the cache rather than dying.
		var err error
		listing, models, err = inventoryListing(ctx, base, key, nil)
		if err != nil {
			listing = nil
			// A refusal the endpoint answered is not a discovery failure: with no
			// model named, cached rows are endpoint knowledge, not a model choice,
			// and a launch must not front a session that never picked one (#357).
			var refused refusingStatus
			if required == "" && errors.As(err, &refused) {
				return nil, nil, false, err
			}
			if len(known) == 0 {
				return nil, nil, false, err // no cache to fall back on
			}
			// The cache answers with no error from here on, so record why: a
			// --print-config pass must still know its probes failed (GH-592).
			*fallback = err
			fellBackToCache = true
			logf("inventory failed (%v); falling back to %d cached model(s) for %s", redactURLErr(err), len(known), shownBase)
			models = knownNames()
		} else {
			// A gateway listing may name the same model id more than once;
			// deduplicate before probing so each id is probed and returned once.
			models = slices.Clone(models)
			sort.Strings(models)
			models = slices.Compact(models)
		}
	}
	return listing, models, fellBackToCache, nil
}

func freshClassificationModels(models []string, known map[string]Row, dialects map[string]string, required string, fellBackToCache, auto bool) []string {
	var fresh []string
	for _, m := range models {
		cur, ok := known[m]
		if !ok {
			fresh = append(fresh, m)
			continue
		}
		if fellBackToCache || cur.origin != expiredFallback {
			continue
		}
		if required != "" {
			if m == required && !guardedLaunch() {
				fresh = append(fresh, m)
			}
			continue
		}
		// In a no-model auto sweep, only re-probe a stale fallback row when the
		// listing declares a strictly higher-precedence dialect (anthropic or
		// responses); never overwrite chat-noreason / Cap with metadata-only chat.
		if auto {
			if _, upgrade := upgradeDeclaredRow(cur, dialects[m]); !upgrade {
				continue
			}
		}
		fresh = append(fresh, m)
	}
	return fresh
}

func probeClassificationRow(ctx context.Context, listing []any, dialects map[string]string, base, key, required, model string, auto bool) Row {
	var r Row
	if auto {
		dialect, note, status := autoVerdictContext(ctx, listing, dialects, base, key, model)
		fromMeta := dialect != "unusable"
		if dialect == "unusable" && model == required && status != 401 && status != 403 {
			// A key the endpoint rejected answers every inference request
			// the same way; the listing already said so (#374).
			if guardedLaunch() {
				// A guarded launch (#1285) sends nothing it has not
				// admitted, and a probe is a billed message like any
				// other: the metadata verdict stands, and a launch that
				// needs more than metadata refuses rather than buying
				// the answer with the caller's allowance.
				return Row{Model: model, Dialect: dialect, Note: noInference + ": guarded launch needs declared endpoints or a cached dialect"}
			}
			logf("Checking compatibility for %s: up to four small inference requests (8/16 output tokens each); charges may apply.", shim.PyRepr(model))
			dialect, note, status = dialectOf(ctx, base, key, model, true)
		}
		r = Row{Model: model, Dialect: dialect, Note: note, Status: status}
		if fromMeta {
			r.origin = declaredRow
		}
	} else {
		dialect, note, status := dialectOf(ctx, base, key, model, false)
		r = Row{Model: model, Dialect: dialect, Note: note, Status: status, Cap: outputCap(ctx, base, key, model, dialect)}
		if dialect == "anthropic" {
			r.Nothink = reasonsByDefault(ctx, base, key, model)
			r.IDRecycle = recyclesToolIDs(ctx, base, key, model)
		}
	}
	r.ProbedAt = nowFn().Unix()
	if r.Dialect != "unusable" && r.Status == 0 {
		r.origin = provisionalProbe
	}
	return r
}

func cacheClassificationRows(base, cache string, rows []Row, known map[string]Row, auto bool) {
	// An unsettled verdict (the gateway's own refusal, or no answer) says nothing
	// about the model, so it is not cached -- but it must not suppress the
	// verdicts of the models that answered cleanly either: omitting a shaky model
	// re-probes exactly it next launch.
	shaky := map[string]bool{}
	var shakyNames []string
	for _, r := range rows {
		if unsettled(r) || (auto && strings.HasPrefix(r.Note, noInference)) {
			shaky[r.Model] = true
			shakyNames = append(shakyNames, r.Model)
		}
	}
	if len(shakyNames) > 0 {
		sort.Strings(shakyNames)
		logf("not caching indeterminate verdict(s) for %s; caching %d settled",
			strings.Join(shakyNames, ", "), len(rows)-len(shaky))
	}
	// Write the union, not this key's slice: the cache is shared by every profile
	// on the endpoint, and a key with a narrower entitlement must not truncate a
	// wider key's rows. `known` IS that union and the flock has been held
	// throughout; unsettled rows never reach it -- the cached ones are skipped on
	// read, the fresh ones here.
	var keep []Row
	for m, r := range known {
		if !shaky[m] {
			keep = append(keep, r)
		}
	}
	if len(keep) > 0 {
		sortRows(keep)
		if err := writeCache(cache, base, keep); err != nil {
			logf("cache not written (%s)", pyOSError(err))
		}
	}

}

func classifySelectionError(rows []Row, required, shownBase string) error {
	// A requested model that just probed unusable is a named failure, not a
	// silent fall-through to whatever else is cached.
	if required != "" {
		for _, r := range rows {
			if r.Model == required && r.Dialect == "unusable" {
				if guardedLaunch() && strings.HasPrefix(r.Note, noInference) {
					return fmt.Errorf("model %s has no known dialect; use a gateway that declares its endpoints or relaunch without the budget knobs", shim.PyRepr(required))
				}
				// A refusal the gateway answered is the launch's true cause: it
				// must reach the ready-file reader with the gateway's own words,
				// never end as an adapter death (#375).
				if unsettled(r) && r.Status != 0 {
					return messageRefusal{model: required, status: r.Status, text: r.Note}
				}
				note := r.Note
				if note == "" {
					note = "no usable dialect answered"
				}
				return classifyFatalError{msg: fmt.Sprintf("model %s is unusable on %s (%s)", shim.PyRepr(required), shownBase, note)}
			}
		}
	}
	return nil
}

func writeCache(cache, base string, rows []Row) error {
	if err := os.MkdirAll(filepath.Dir(cache), 0o777); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(struct {
		Endpoint        string `json:"endpoint"`
		AnthropicPath   string `json:"anthropic_path"`
		ThinkingProbe   int    `json:"thinking_probe"`
		RefusalVerdicts int    `json:"refusal_verdicts"`
		Rows            []Row  `json:"rows"`
	}{base, "/v1/messages", thinkingProbeVersion, refusalVerdicts, rows})
	return paths.AtomicWrite(paths.WriteIn{Path: cache, Temp: ".cls.", Data: bytes.TrimRight(buf.Bytes(), "\n"), Mode: 0o600})
}

// pyOSError spells an os error the way Python's OSError str does for the cases
// users read: "[Errno N] strerror".
func pyOSError(err error) string {
	var errno syscall.Errno
	for e := error(err); e != nil; {
		if n, ok := e.(syscall.Errno); ok {
			errno = n
			break
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			break
		}
		e = u.Unwrap()
	}
	if errno == 0 {
		return err.Error()
	}
	return fmt.Sprintf("[Errno %d] %s", int(errno), errno.Error())
}
