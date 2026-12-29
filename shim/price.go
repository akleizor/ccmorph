package shim

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/modelsdev"
	"github.com/akleizor/ccmorph/util/paths"
)

// --- estimated cost for upstreams that bill outside the response -----------------
// A gateway like llmgate puts its billed `cost` in the usage object. A provider
// reached directly (DeepSeek's own API) returns tokens only, so its rows would
// carry no spend at all. For those rows the shim computes the cost from the four
// token classes and the provider's published per-million-token price, read from
// models.dev (api.json), the catalogue ccmorph already uses for context windows.
// The provider is the one whose `api` host is this route's upstream host, so no
// per-profile table exists; an upstream models.dev does not know gets no cost,
// exactly as before. A billed cost always wins.

const (
	pricesMaxAge = 24 * time.Hour
	pricesWait   = 3 * time.Second
)

// price is US dollars per million tokens, as models.dev states it.
type price struct {
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

// estimate is the dollar cost of a usage row at price p, or false when the row
// has no usable token count. A class the provider lists no price for (DeepSeek
// has no cache write price) is charged at the input price.
// shortcut: models.dev context tiers (a dearer rate past ~272k tokens) are not
// applied, so a very long OpenAI-style prompt is under-estimated; upgrade when a
// direct profile on such a provider needs it.
func (p price) estimate(u usageRow) (float64, bool) {
	count := func(key string) float64 {
		for _, n := range u {
			if n.key == key {
				if f, ok := finiteNumber(n.raw); ok && f > 0 {
					return f
				}
			}
		}
		return 0
	}
	var write1h float64
	for _, n := range u {
		if n.key == "cache_creation" && len(n.raw) > 0 && n.raw[0] == '{' {
			ms, _ := Object(n.raw, 0)
			if sp, ok := lastMember(ms, "ephemeral_1h_input_tokens"); ok {
				if f, fin := finiteNumber(n.raw[sp.Start:sp.End]); fin && f > 0 {
					write1h = f
				}
			}
		}
	}
	in, out := count("input_tokens"), count("output_tokens")
	read, write := count("cache_read_input_tokens"), count("cache_creation_input_tokens")
	if write1h > 0 {
		if write >= write1h {
			write -= write1h
		} else if write > 0 {
			write1h = write
			write = 0
		}
	}
	return p.estimateSplitCounts(in, read, write, write1h, out)
}

func (p price) estimateCounts(in, read, write, out float64) (float64, bool) {
	return p.estimateSplitCounts(in, read, write, 0, out)
}

func (p price) write1hRate() float64 {
	// 1-hour ephemeral cache writes bill at 2x base input; models.dev's single
	// cache_write price is the 5-minute (1.25x) tier.
	r := 2 * p.Input
	if p.CacheWrite != nil && *p.CacheWrite > r {
		r = *p.CacheWrite
	}
	return r
}

func (p price) estimateSplitCounts(in, read, write5m, write1h, out float64) (float64, bool) {
	or := func(v *float64) float64 {
		if v == nil {
			return p.Input
		}
		return *v
	}
	if in < 0 || read < 0 || write5m < 0 || write1h < 0 || out < 0 || in+out+read+write5m+write1h == 0 {
		return 0, false
	}
	c := (in*p.Input + out*p.Output + read*or(p.CacheRead) + write5m*or(p.CacheWrite) + write1h*p.write1hRate()) / 1e6
	return math.Round(c*1e9) / 1e9, c >= 0 && c < costLimit
}

// priceBook resolves a served model's price for one upstream. It loads lazily on
// the first row that needs it and never blocks the relay: until it has loaded, a
// lookup finds nothing, and the row is rewritten with every usage update.
type priceBook struct {
	host       string
	path       string
	fetch      func() ([]byte, error)
	now        func() time.Time
	once       sync.Once
	done       chan struct{}                 // closed when the first load ends
	waited     sync.Once                     // only the first lookup waits for it
	parse      func([]byte) map[string]price // nil: parsePrices by host
	cachedOnly bool                          // read the disk slice, never fetch
	mu         sync.RWMutex
	table      map[string]price // models.dev id of this host's provider models
	fallback   *priceBook       // asked when this table has no price for a model
}

func newPriceBook(upstream string) *priceBook {
	u, err := url.Parse(upstream)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	return &priceBook{done: make(chan struct{}), host: strings.ToLower(u.Hostname()), path: filepath.Join(paths.StateDir(), "prices-"+strings.ToLower(u.Hostname())+".json"), fetch: func() ([]byte, error) { return FetchPrices() }, now: time.Now}
}

// FetchPrices reads the catalogue through modelsdev.Get, which owns the
// request and this book's right to serve a day-old copy of it; a package var
// so unit tests in callers (cli, adapter, agentproxy, shim) do not fetch 6 MB
// from models.dev into throwaway state roots.
var FetchPrices = fetchPrices

// fetchPrices reads the catalogue through modelsdev.Get, which owns the
// request and this book's right to serve a day-old copy of it. exchange is
// this side's transport: a background refresh with nothing waiting on it gets
// one budget over the whole transfer.
func fetchPrices() ([]byte, error) {
	return modelsdev.Get(context.Background(), 20*time.Second, exchange)
}

// exchange is the price book's transport for the catalogue: a plain client
// whose timeout caps the whole exchange, and a 64 MB read cap.
func exchange(ctx context.Context, url string, header [][2]string, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for _, h := range header {
		req.Header.Set(h[0], h[1])
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("models.dev: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// priceProvider is one provider row of models.dev/api.json: the api host the
// host-keyed table matches on, the npm package that marks a first-party
// vendor, and that provider's models.
type priceProvider struct {
	API    string                `json:"api"`
	NPM    string                `json:"npm"`
	Models map[string]priceModel `json:"models"`
}

// priceModel is one model of a provider; only its cost is read.
type priceModel struct {
	Cost *price `json:"cost"`
}

// priceDoc is the slice of models.dev/api.json both price parsers read.
type priceDoc = map[string]priceProvider

// walkPrices is the one pass over api.json both price tables read: the
// providers keep accepts, first provider id winning a shared model id.
// vendorsFirst is the vendor-nesting rule, in this one place: models.dev
// nests a first-party vendor under `npm: "@ai-sdk/<vendor>"` and gives it no
// `api` host, so when no provider is named a vendor's own entry is preferred
// to a reseller's; the first sorted id otherwise wins.
func walkPrices(api []byte, vendorsFirst bool, keep func(id string, p priceProvider) bool) map[string]price {
	var doc priceDoc
	if jsonv2.Unmarshal(api, &doc) != nil {
		return nil
	}
	ids := make([]string, 0, len(doc))
	for id := range doc {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if vendorsFirst {
		vendor := func(id string) bool {
			npm := doc[id].NPM
			return strings.HasPrefix(npm, "@ai-sdk/") && npm != "@ai-sdk/openai-compatible"
		}
		slices.SortStableFunc(ids, func(a, b string) int {
			switch va, vb := vendor(a), vendor(b); {
			case va == vb:
				return strings.Compare(a, b)
			case va:
				return -1
			default:
				return 1
			}
		})
	}
	out := map[string]price{}
	for _, id := range ids {
		if !keep(id, doc[id]) {
			continue
		}
		for m, v := range doc[id].Models {
			if _, taken := out[m]; !taken && v.Cost != nil {
				out[m] = *v.Cost
			}
		}
	}
	return out
}

// parsePrices is the models of every models.dev provider whose api host is host
// that state a price, first provider id winning a shared model id.
func parsePrices(api []byte, host string) map[string]price {
	return walkPrices(api, false, func(_ string, p priceProvider) bool {
		u, err := url.Parse(p.API)
		return err == nil && strings.ToLower(u.Hostname()) == host
	})
}

// parseOwnedPrices is the models of the models.dev provider named only, or of
// every provider when only is empty, first provider id winning a shared model id.
// models.dev gives a first-party vendor (anthropic, openai) no `api` host, so the
// host lookup above can never price a subscription's Claude models; this one asks
// by provider id instead. With no id, the vendor-nesting rule in walkPrices
// prefers a vendor's own entry to a reseller's.
func parseOwnedPrices(api []byte, only string) map[string]price {
	return walkPrices(api, only == "", func(id string, _ priceProvider) bool {
		return only == "" || id == only
	})
}

// newOwnedPriceBook prices by models.dev provider id: only names one provider
// (a subscription's own vendor), empty means any provider, its vendor's entry
// first. It reads the same api.json and keeps the same state-dir cache.
func newOwnedPriceBook(only string) *priceBook {
	label := only
	if label == "" || label == "any" { // "any" is the name a launch's hook passes
		label, only = "any", ""
	}
	return &priceBook{
		done:  make(chan struct{}),
		host:  "owned:" + label,
		path:  filepath.Join(paths.StateDir(), "prices-owned-"+label+".json"),
		fetch: func() ([]byte, error) { return FetchPrices() },
		now:   time.Now,
		parse: func(api []byte) map[string]price { return parseOwnedPrices(api, only) },
	}
}

// priceCache is one host's slice of api.json, kept in the state dir so a session
// does not re-download 6 MB.
type priceCache struct {
	Host    string           `json:"host"`
	Fetched int64            `json:"fetched"`
	Models  map[string]price `json:"models"`
}

func (b *priceBook) refresh() {
	api, err := b.fetch()
	if err != nil {
		return // a stale table keeps serving; the next session retries
	}
	var models map[string]price
	if b.parse != nil {
		models = b.parse(api)
	} else {
		models = parsePrices(api, b.host)
	}
	if models == nil {
		return
	}
	b.set(models)
	if data, err := jsonv2.Marshal(priceCache{b.host, b.now().Unix(), models}); err == nil {
		os.MkdirAll(filepath.Dir(b.path), 0o700)
		paths.AtomicWrite(paths.WriteIn{Path: b.path, Temp: filepath.Base(b.path) + ".*.tmp", Data: data, Mode: 0o600})
	}
}

func (b *priceBook) load() {
	if c, ok := b.readCacheDoc(); ok {
		b.set(c.Models)
		if b.now().Sub(time.Unix(c.Fetched, 0)) < pricesMaxAge {
			return
		}
	}
	b.refresh()
}

func (b *priceBook) set(m map[string]price) {
	b.mu.Lock()
	b.table = m
	b.mu.Unlock()
}

// CachedOwnedPriceBook prices one models.dev provider from the slice already on
// disk. A Stop hook runs once a turn inside the session's stop: it must answer
// from the cache or not at all, never wait on a catalogue fetch.
func CachedOwnedPriceBook(only string) *priceBook {
	b := newOwnedPriceBook(only)
	b.cachedOnly = true
	return b
}

// HasCachedPrices reports whether this provider slice has any cached model
// prices. It never fetches the catalogue.
func (b *priceBook) HasCachedPrices() bool {
	return len(b.readCache()) > 0
}

// ModelPrice is one model's cached list rates per million tokens.
type ModelPrice struct {
	Input        float64  `json:"input"`
	Output       float64  `json:"output"`
	CacheRead    *float64 `json:"cache_read,omitempty"`
	CacheWrite   *float64 `json:"cache_write,omitempty"`
	CacheWrite1h *float64 `json:"cache_write_1h,omitempty"`
}

// Lookup returns the input and output list prices per million tokens for model.
func (b *priceBook) Lookup(model string) (input, output float64, ok bool) {
	p, ok := b.lookup(model)
	return p.Input, p.Output, ok
}

// LookupPrice returns the full cached list prices (including cache read, 5m
// cache write, and derived 1h cache write when cache write is priced).
func (b *priceBook) LookupPrice(model string) (ModelPrice, bool) {
	p, ok := b.lookup(model)
	if !ok {
		return ModelPrice{}, false
	}
	out := ModelPrice{
		Input:      p.Input,
		Output:     p.Output,
		CacheRead:  p.CacheRead,
		CacheWrite: p.CacheWrite,
	}
	if p.CacheWrite != nil && *p.CacheWrite > 0 {
		r := p.write1hRate()
		out.CacheWrite1h = &r
	}
	return out, true
}

// EstimateTokens estimates the US dollar cost of one turn's token counts using
// this price book's input, output, cache-read and cache-write list prices.
func (b *priceBook) EstimateTokens(model string, in, cacheRead, cacheWrite, out int64) (float64, bool) {
	p, ok := b.lookup(model)
	if !ok {
		return 0, false
	}
	return p.estimateCounts(float64(in), float64(cacheRead), float64(cacheWrite), float64(out))
}

// RefreshOwnedPrices fetches the models.dev slice and caches it, so a later
// hook can price a turn. The launcher calls it in the background at launch.
func RefreshOwnedPrices(only string) { newOwnedPriceBook(only).load() }

type priceMemoEntry struct {
	stamp paths.FileStamp
	doc   priceCache
}

var (
	priceMemoMu        sync.RWMutex
	priceMemo          = map[string]priceMemoEntry{}
	priceCacheReadFile = os.ReadFile
)

// readCacheDoc is the cache read load and readCache share: this book's slice
// on disk, or false when it is missing, corrupt or another book's. Unchanged
// files are served from a bounded stat-identity memo so repeated lookups in
// Stop hooks and long-lived proxies avoid re-decoding multi-MB price tables.
func (b *priceBook) readCacheDoc() (priceCache, bool) {
	info, err := os.Stat(b.path)
	if err != nil {
		return priceCache{}, false
	}
	stamp, haveStamp := paths.UsageFileStamp(info)
	if haveStamp {
		priceMemoMu.RLock()
		entry, hit := priceMemo[b.path]
		priceMemoMu.RUnlock()
		if hit && entry.stamp == stamp {
			if entry.doc.Host != b.host {
				return priceCache{}, false
			}
			return entry.doc, true
		}
	}
	var c priceCache
	data, err := priceCacheReadFile(b.path)
	if err != nil || jsonv2.Unmarshal(data, &c) != nil {
		return priceCache{}, false
	}
	if haveStamp {
		if afterInfo, err := os.Stat(b.path); err == nil {
			if after, ok := paths.UsageFileStamp(afterInfo); ok && after == stamp {
				priceMemoMu.Lock()
				if len(priceMemo) >= 32 {
					clear(priceMemo)
				}
				priceMemo[b.path] = priceMemoEntry{stamp: stamp, doc: c}
				priceMemoMu.Unlock()
			}
		}
	}
	if c.Host != b.host {
		return priceCache{}, false
	}
	return c, true
}

// readCache is the cached slice for this book, or an empty table.
func (b *priceBook) readCache() map[string]price {
	if c, ok := b.readCacheDoc(); ok {
		return c.Models
	}
	return map[string]price{}
}

// lookup is the price of model, starting the load on first use.
func (b *priceBook) lookup(model string) (price, bool) {
	if b.cachedOnly {
		b.mu.Lock()
		if b.table == nil {
			b.table = b.readCache()
		}
		table := b.table
		b.mu.Unlock()
		return lookupIn(table, model)
	}
	b.once.Do(func() {
		if c, ok := b.readCacheDoc(); ok {
			b.set(c.Models)
			close(b.done)
			if b.now().Sub(time.Unix(c.Fetched, 0)) >= pricesMaxAge {
				go b.refresh()
			}
			return
		}
		go func() { defer close(b.done); b.refresh() }()
	})
	// When no cached table exists on disk, the first turn waits briefly for the
	// cold fetch so it is priced; a slow cold fetch that outlasts the wait leaves
	// that row unpriced until the fetch finishes.
	b.waited.Do(func() {
		select {
		case <-b.done:
		case <-time.After(pricesWait):
		}
	})
	b.mu.RLock()
	p, ok := lookupIn(b.table, model)
	b.mu.RUnlock()
	if !ok && b.fallback != nil {
		return b.fallback.lookup(model)
	}
	return p, ok
}

// lookupIn finds model in one price table. Claude Code can name a dated id
// (claude-opus-4-5-20251101) for a model models.dev lists undated too, a gateway
// names the weights it serves (Qwen3.8-Flash-Next-FP8), and reasoning tiers can
// carry an effort suffix (gemini-4-carbon-high); those are spelling, not another model.
func lookupIn(table map[string]price, model string) (price, bool) {
	name := modelid.TrimWindowMarker(model)
	if p, ok := table[name]; ok {
		return p, true
	}
	if i := strings.LastIndexByte(name, '-'); i > 0 && len(name)-i-1 == 8 && allDigits(name[i+1:]) {
		p, ok := table[name[:i]]
		return p, ok
	}
	if base := precision.ReplaceAllString(name, ""); base != name {
		p, ok := table[base]
		return p, ok
	}
	if base := effort.ReplaceAllString(name, ""); base != name {
		p, ok := table[base]
		return p, ok
	}
	return price{}, false
}

// precision is a served-weights suffix: -FP8, -NVFP4, -BF16, -INT4, -AWQ, -GPTQ.
var precision = regexp.MustCompile(`(?i)[-_](?:(?:nv|mx)?fp\d+|bf16|int\d+|awq|gptq)$`)

// effort is a reasoning-effort suffix: -minimal, -low, -medium, -high, -xhigh, -max.
var effort = regexp.MustCompile(`(?i)-(?:minimal|low|medium|high|xhigh|max)$`)
