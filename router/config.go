package router

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

const WorkerEnv = "CCMORPH_ROUTER_WORKER"

// routerRuntime holds dependencies for one invocation, including its retries.
type routerRuntime struct {
	quotaInput      func([]string) string
	monthSpends     func() (map[string]float64, error)
	dispatchContext func(context.Context, time.Time) (context.Context, context.CancelFunc)
}

func newRouterRuntime(quotaInput func([]string) string) routerRuntime {
	return routerRuntime{quotaInput: quotaInput, monthSpends: quota.MonthSpends, dispatchContext: dispatchContext}
}

type Label struct {
	Family   string `json:"family,omitempty"`
	Vision   *bool  `json:"vision,omitempty"`
	ImageGen *bool  `json:"image_gen,omitempty"`
}
type Policy struct {
	Class          string   `json:"class,omitempty"`
	Disabled       bool     `json:"disabled,omitempty"`
	Reserved       bool     `json:"reserved,omitempty"`
	DisabledModels []string `json:"disabled_models,omitempty"`
}
type Config struct {
	Enabled        bool                `json:"enabled"`
	Profiles       map[string]Policy   `json:"profiles,omitempty"`
	Labels         map[string]Label    `json:"labels,omitempty"`
	Domains        map[string][]string `json:"domains,omitempty"`
	Order          []string            `json:"order,omitempty"`
	DisabledModels []string            `json:"disabled_models,omitempty"`
	AdvisorOnly    []string            `json:"advisor_only,omitempty"`
	TimeValue      float64             `json:"time_value,omitempty"`
	Timeout        float64             `json:"timeout,omitempty"`
	Benchmarks     benchmarkSources    `json:",embed"`
	Rulers         map[string]string   `json:"rulers,omitempty"`
	Decider        *judge              `json:"decider,omitempty"`
	Classifier     *judge              `json:"classifier,omitempty"`
}

type benchmarkSources struct {
	BenchmarksFile string `json:"benchmarks_file,omitempty"`
	BenchmarksURL  string `json:"benchmarks_url,omitempty"`
}

func configPath(dir string) string { return filepath.Join(dir, "router.json") }
func ConfigPath() string           { return configPath(paths.ProfileRoot()) }
func data(name string) string      { return filepath.Join(paths.StateDir(), "router", name) }
func LoadConfig() (Config, error)  { return loadConfig(ConfigPath()) }

// retiredTierRestrictions are the saved authorization filters #2348 removed
// with the difficulty tiers. The decoder no longer reads them, so a config
// that still carries one would silently route without the limit its owner
// saved: refuse the load, name each key, and let nothing be picked until a
// person re-saves the intent. ccmorph never rewrites these keys itself.
func retiredTierRestrictions(raw []byte) []string {
	var retired struct {
		TierCap json.RawMessage `json:"tier_cap"`
		Only    json.RawMessage `json:"only"`
	}
	if err := json.Unmarshal(raw, &retired); err != nil {
		return nil // the decode above produced the loud error for this config
	}
	var gone []string
	if retired.TierCap != nil {
		gone = append(gone, `"tier_cap"`)
	}
	if retired.Only != nil {
		gone = append(gone, `"only"`)
	}
	return gone
}

func loadConfig(path string) (Config, error) {
	raw, err := paths.ReadRegularFile(path)
	if errors.Is(err, os.ErrNotExist) && !paths.Lexists(path) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read router configuration %s: %w", path, err)
	}
	var c *Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if c == nil {
		return Config{}, fmt.Errorf("decode %s: expected a JSON object", path)
	}
	if gone := retiredTierRestrictions(raw); len(gone) > 0 {
		return Config{}, fmt.Errorf("decode %s: retired tier restrictions: %s. Difficulty tiers were removed, and a saved limit must fail loud rather than route without it; delete these keys and express the limit with \"domains\" family lists and \"disabled_models\" (see docs/guide.md)", path, strings.Join(gone, " and "))
	}
	return *c, nil
}

// Enabled reports whether routing is opted in. An absent config is disabled.
func Enabled(stateDir string) (bool, error) {
	c, err := loadConfig(configPath(stateDir))
	return c.Enabled, err
}
func SetEnabled(on bool) error {
	return update(ConfigPath(), func(m map[string]any) error { m["enabled"] = on; return nil })
}
func fields(name string) (map[string]string, error) {
	path, err := ctxwindow.ProfilePath(name)
	if err != nil {
		return nil, err
	}
	_, f, err := ctxwindow.ReadConf(path)
	if err != nil && path == os.Getenv("MODEL_WINDOW_PROFILE_CONF") {
		err = fmt.Errorf("MODEL_WINDOW_PROFILE_CONF=%q: %w", path, err)
	}
	return f, err
}

type snapshot struct {
	now     int64
	routes  []Option
	entries map[string]quota.Entry
	state   map[string]record
	scores  map[string]benchmark
	history []outcome
	notes   []string
}

func (rt routerRuntime) readings(ctx context.Context, names []string, now time.Time, refresh, preview bool) map[string]quota.Entry {
	var cache struct {
		At      float64       `json:"read_at"`
		Entries []quota.Entry `json:"entries"`
	}
	path := data("quota.json")
	_ = read(path, &cache)
	if rt.quotaInput != nil && ctx.Err() == nil && (refresh || !preview && float64(now.Unix())-cache.At >= 300) {
		entries, _ := quota.ReadEntriesContext(ctx, strings.NewReader(rt.quotaInput(names)))
		if ctx.Err() != nil {
			return map[string]quota.Entry{}
		}
		cache.Entries = entries
		cache.At = float64(now.Unix())
		_ = save(path, cache)
	}
	out := map[string]quota.Entry{}
	for _, e := range cache.Entries {
		out[e.Profile] = e
	}
	return out
}

// inventoryContext is the serveability boundary. Never synthesize a model from a request.
func (rt routerRuntime) inventoryContext(ctx context.Context, c Config, r Request, now time.Time) (snapshot, error) {
	if err := ctx.Err(); err != nil {
		return snapshot{}, err
	}
	s := snapshot{now: now.Unix(), state: map[string]record{}}
	if err := read(data("state.json"), &s.state); err != nil || s.state == nil {
		return s, fmt.Errorf("invalid router state: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return s, err
	}
	var names []string
	for _, path := range util.ValidConfs(paths.ProfileRoot()) {
		names = append(names, strings.TrimSuffix(filepath.Base(path), ".conf"))
	}
	s.entries = rt.readings(ctx, names, now, r.mode.refresh, r.mode.preview)
	if err := ctx.Err(); err != nil {
		return s, err
	}
	s.scores = benchmarks(ctx, c, r.mode.refresh)
	if err := ctx.Err(); err != nil {
		return s, err
	}
	s.history = history()
	book := shim.CachedOwnedPriceBook("")
	var monthSpends map[string]float64
	var monthSpendsLoaded bool
	for _, name := range names {
		f, err := fields(name)
		if err != nil {
			s.notes = append(s.notes, err.Error())
			continue
		}
		e := s.entries[name]
		if e.Spend == nil && e.Error == "" {
			if lim, err := profile.ParseMonthlyBudget(strings.TrimSpace(f["monthly_budget_usd"])); err == nil {
				if !monthSpendsLoaded {
					monthSpends, _ = rt.monthSpends()
					monthSpendsLoaded = true
				}
				if spent := monthSpends[name]; spent > 0 {
					e.Spend = &quota.Spend{MonthUSD: spent, BudgetUSD: &lim}
				}
			}
		}
		if v := e.Spend; v != nil && v.BudgetUSD != nil && *v.BudgetUSD > 0 && !v.AllUnpriced() && v.UnreadableReceipts == 0 && !v.NoReceiptsYet {
			start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
			end := start.AddDate(0, 1, 0)
			reset, used := end.Unix(), v.MonthUSD / *v.BudgetUSD
			e.Windows = append(e.Windows, quota.Window{ID: "month", Used: &used, ResetsAt: &reset, DurationSeconds: end.Sub(start).Seconds()})
		}
		s.entries[name] = e
		for _, o := range served(name, f, r, e) {
			o.Class = servedClass(c.Profiles[name].Class, f)
			o.details.in, o.details.out, _ = book.Lookup(o.Model)
			o.Label = labels(c, o, s.state)
			s.routes = append(s.routes, o)
		}
	}
	return s, nil
}

func served(name string, f map[string]string, r Request, e quota.Entry) []Option {
	models := map[string][]string{}
	add := func(id, alias string) {
		m := modelid.TrimWindowMarker(id)
		if m != "" && !ctxwindow.IsExcluded(f, m) {
			models[m] = append(models[m], strings.Fields(alias)...)
		}
	}
	d := ctxwindow.ParseDiscovered(f)
	for m := range d.Values {
		add(m, "")
	}
	for m := range d.Misses {
		add(m, "")
	}
	add(cmp.Or(f["env.ANTHROPIC_MODEL"], f["model"]), "")
	if f["type"] == "provider" && !e.Stale && e.Error == "" {
		for _, w := range e.Windows {
			if w.DisplayOnly {
				continue
			}
			for _, m := range w.Models {
				add(m, "")
			}
		}
	}
	var mapping map[string]string
	_ = json.Unmarshal([]byte(f["model_map"]), &mapping)
	first := f["type"] == "sub" || f["type"] == "token" ||
		f["type"] == "apikey" && cmp.Or(f["base_url"], f["env.ANTHROPIC_BASE_URL"], wire.AnthropicBaseURL) == wire.AnthropicBaseURL
	var held map[string]string
	if r.mode.edge {
		bridge := agentproxy.BridgeDir(paths.ProfileRoot())
		port, _ := util.LoopbackProxyPort()
		if name == agentproxy.EdgeRoute(bridge, port) {
			if t, mm, ok := agentproxy.EdgeRouteTiers(bridge, port); ok {
				held, mapping = t, mm
			}
		} else if name == filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR")) {
			held = agentproxy.AccountTiers(bridge)
		}
	}
	for _, a := range modelid.TierWords() {
		key := modelid.TierEnvKey(a)
		id := cmp.Or(held[a], f["env."+key])
		if name == r.home && !r.mode.edge {
			id = cmp.Or(os.Getenv(key), id)
		}
		if first && id == "" {
			id = a
		}
		add(cmp.Or(mapping[a], mapping[id], id), a)
	}
	var opts []Option
	for _, m := range slices.Sorted(maps.Keys(models)) {
		if target := mapping[m]; target != "" && target != m {
			continue
		}
		opts = append(opts, Option{Profile: name, Model: m, details: routeDetails{aliases: models[m], kind: f["type"]}})
	}
	return opts
}
