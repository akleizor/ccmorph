package ctxwindow

import (
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	oversizedMaxTokens = 100_000_000
	// A model nothing could size is asked about again after this many days, not
	// on every launch: a new catalogue entry is worth finding, a repeated wait is not.
	missRetryDays = 7
	// Launch sizes unknown models a few at a time: each one can cost two bounded
	// validation POSTs, and serial they made a slow gateway's launch wait N × 6 s
	// before Claude started (#603).
	sizingWorkers = 8
)

var validationWindow = regexp.MustCompile(`(?i)(?:max_model_len|max_total_tokens|maximum context length is)\D{0,20}(\d[\d,]*)`)

// retryLater identifies HTTP replies that do not constitute a model verdict.
func retryLater(code int) bool {
	switch code {
	case 408, 429, 502, 503, 504:
		return true
	}
	return false
}

var validationShapes = []struct {
	path, stop string
	anthropic  bool
}{
	{"/v1/messages", "stop_sequences", true},
	{"/v1/chat/completions", "stop", false},
}

// ValidationWindow looks for an explicit size in a gateway validation refusal.
// answered excludes transport failures and retry-later statuses unless they
// state a size. Provider-bridge callers must not use this probe.
func ValidationWindow(ctx context.Context, base, key, model string, op Opener, timeout time.Duration) (window int64, answered bool) {
	op = pick(op)
	body := obj{"model": model, "max_tokens": oversizedMaxTokens,
		"messages": []obj{{"role": "user", "content": "hi"}}}
	for _, sh := range validationShapes {
		body[sh.stop] = []string{"\n\n"}
		headers := [][2]string{bearerHeader(key)}
		if sh.anthropic {
			headers = [][2]string{apiKeyHeader(key), anthropicVersion}
		}
		_, err := op.Open(ctx, jsonPOST(APIURL(base, sh.path), body, headers), timeout)
		delete(body, sh.stop)
		if err == nil {
			return 0, true // accepted: nothing stated, nothing more to ask
		}
		he, ok := err.(*HTTPError)
		if !ok {
			continue // no response at all says nothing; ask the other shape
		}
		detail := unicodeGT.Replace(DecodeHexBodies(decodeReplace(he.Body)))
		if m := validationWindow.FindStringSubmatch(detail); m != nil {
			if n, ok := parseCount(m[1]); ok {
				return n, true
			}
		}
		if !retryLater(he.Code) {
			answered = true // the gateway judged the request and named no window
		}
	}
	return 0, answered
}

func parseCount(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.ReplaceAll(s, ",", ""), 10, 64)
	return n, err == nil && n > 0
}

var unicodeGT = strings.NewReplacer(`\u003e`, ">")

// RecentlyMissed reports whether a dated miss is still inside the retry window.
func RecentlyMissed(day, today string) bool {
	d, de := time.Parse(time.DateOnly, day)
	t, te := time.Parse(time.DateOnly, today)
	return de == nil && te == nil && int(t.Sub(d).Hours()/24) < missRetryDays
}

// An unanswered lookup cannot become a dated miss.
type sized struct {
	model    string
	value    int64
	source   obj
	answered bool
}

// Discovery and launch prefer fresh gateway declarations to catalogue estimates.
func metadataSize(ctx context.Context, model, owner string, declared map[string]int64, cache *Cache, timeout time.Duration) sized {
	if n, ok := declared[model]; ok {
		return sized{model: model, value: n}
	}
	if found := CatalogueLookup(ctx, model, owner, cache, timeout); found != nil {
		return sized{model: model, value: found.Value, source: catalogueTag(found)}
	}
	return sized{model: model}
}

func collectSizes(results []sized, today string) (values map[string]int64, sources map[string]obj, missed map[string]string) {
	values = map[string]int64{}
	sources = map[string]obj{}
	missed = map[string]string{}
	for _, r := range results {
		switch {
		case r.value > 0:
			values[r.model] = r.value
			if r.source != nil {
				sources[r.model] = r.source
			}
		case r.answered:
			missed[r.model] = today
		}
	}
	return values, sources, missed
}

func unsizedRows(rows []obj, fields map[string]string, discovered Discovered, today string) []obj {
	known := discovered.Values
	maps.Copy(known, ManualValues(fields))
	excluded := excludedIDs(fields)
	var todo []obj
	for _, row := range rows {
		id, _ := row["id"].(string)
		if !ValidModel(id) || excluded[id] || RecentlyMissed(discovered.Misses[id], today) {
			continue
		}
		// Launch filters listing IDs as served; manual globs also suppress fetches.
		if _, covered := windowKey(known, id); !covered {
			todo = append(todo, row)
		}
	}
	return todo
}

func sizeRow(ctx context.Context, row obj, declared map[string]int64, cache *Cache, to time.Duration, isProvider bool, base, key string, op Opener) sized {
	model, _ := row["id"].(string)
	owner, _ := row["owned_by"].(string)
	r := metadataSize(ctx, model, owner, declared, cache, to)
	if r.value > 0 {
		return r
	}
	// A provider bridge answers from the user's subscription, and a probe it
	// accepts generates a reply: size such a model from metadata only.
	switch {
	case isProvider:
		// No request may ask a bridge, so its catalogue-only lookup is the
		// pass's verdict.
		r.answered = true
	case base != "" && key != "":
		// The probe reports whether it got an answer at all: a request that
		// timed out on its own deadline or was cancelled stated nothing and
		// must not become a miss (#775).
		r.value, r.answered = validationWindowFn(ctx, base, key, r.model, op, to)
	}
	// With no route there was nothing to ask, so there is no verdict: the
	// model stays unsized and unrecorded for a launch that has a route.
	return r
}

func sizeRowsParallel(ctx context.Context, rest []obj, declared map[string]int64, cache *Cache, to time.Duration, isProvider bool, base, key string, op Opener) []sized {
	results := make([]sized, len(rest))
	work := make(chan int, len(rest))
	var wg sync.WaitGroup
	for range min(sizingWorkers, len(rest)) {
		wg.Go(func() {
			for i := range work {
				results[i] = sizeRow(ctx, rest[i], declared, cache, to, isProvider, base, key, op)
			}
		})
	}
	for i := range rest {
		work <- i
	}
	close(work)
	wg.Wait()
	return results
}

func logSizedListing(log io.Writer, profile string, values map[string]int64, sources map[string]obj, missed map[string]string) {
	for _, model := range slices.Sorted(maps.Keys(values)) {
		note := ""
		if _, tagged := sources[model]; tagged {
			note = " (catalogue estimate)"
		}
		fmt.Fprintf(log, "sized %s:%s %d%s\n", profile, model, values[model], note)
	}
	for _, model := range slices.Sorted(maps.Keys(missed)) {
		fmt.Fprintf(log, "no size for %s:%s; launch fallback applies\n", profile, model)
	}
}

// SizeListing fills gaps in the already-fetched listing before launch. It logs
// results and records a retry date only for completed lookups without a size.
func SizeListing(ctx context.Context, log io.Writer, profile, body, base, key string, op Opener) int {
	doc, err := parseJSON([]byte(body))
	if err != nil {
		return 0 // not a listing: nothing to size
	}
	data, verdict := ListingShape(doc)
	if verdict == ListingNotAListing {
		// A 200 error envelope is no endpoint's empty listing, and reading it
		// as one is the confident verdict #767's guard forbids. Nothing to
		// size, and no profile read is spent on it.
		return 0
	}
	// One read of the profile carries both the fields and the identity the
	// save pins, so the conf and its sidecar are each opened once — the
	// snapshot form discovery uses (#485, GH-522).
	snap, serr := profileSnapshot(profile)
	if serr != nil || snap == nil {
		return 0
	}
	fields := snap.Fields
	today := time.Now().UTC().Format(time.DateOnly)
	todo := unsizedRows(ListingRows(data), fields, ParseDiscovered(fields), today)
	if len(todo) == 0 {
		return 0
	}
	cache := NewCache(true)
	cache.log = log
	to := launchCatalogueTimeout * time.Second
	declared, pending := ProviderWindows(ctx, DeclaredSizes(todo), todo, fields, to, cache)
	var rest []obj
	for _, row := range todo {
		if id, _ := asStr(row["id"]); !pending[id] { // retried next launch
			rest = append(rest, row)
		}
	}
	// The remaining models are independent: the catalogue fetch is shared once
	// and each validation POST is bounded on its own, so size a few at a time.
	// Serial, a slow gateway listing N unknown models spent N × 6 s before
	// Claude started (#603). Each row keeps its own outcome, applied in listing
	// order afterwards: a listing can name one model twice, and the serial loop
	// let the later row's answer win.
	results := sizeRowsParallel(ctx, rest, declared, cache, to, fields["type"] == "provider", base, key, op)
	values, sources, missed := collectSizes(results, today)
	// SaveDiscoveredCtx, not SaveDiscovered: the profile lock this save takes
	// may be held by a person at `ccmorph rm`'s prompt, and the caller's
	// deadline bounds that wait (#757).
	if saved, err := SaveDiscoveredCtx(ctx, profile, values, snap.ID, false, sources, missed); err != nil {
		fmt.Fprintf(log, "ccmorph: %s\n", err)
		return 1
	} else if !saved {
		return 1
	}
	logSizedListing(log, profile, values, sources, missed)
	return 0
}

var validationWindowFn = ValidationWindow
