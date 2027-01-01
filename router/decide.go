package router

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/agymodel"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

const TimeValue = 0.05

const (
	eloK              = math.Ln10 / 400
	imputationPenalty = 0.15
	defaultPrior      = 0.40
)

var (
	metrics = map[string]string{
		"mechanical":   "intel",
		"code":         "eng",
		"architecture": "eng",
		"design":       "webdevElo",
		"writing":      "writingElo",
		"vision":       "visionElo",
		"search":       "searchElo",
	}
	eloMetrics    = []string{"writingElo", "chineseElo", "visionElo", "webdevElo", "searchElo"}
	domainMinutes = map[string]float64{
		"mechanical":   2,
		"code":         15,
		"architecture": 60,
		"design":       20,
		"writing":      15,
		"vision":       15,
		"search":       15,
	}
	domainDefaultEffort = map[string]string{"mechanical": "low", "architecture": "high"}
	effortWait          = map[string]float64{"low": 0.5, "medium": 1.0, "high": 2.0, "xhigh": 3.5, "max": 6.0}
)

type Task struct {
	Domain string `json:"domain"`
}
type Option struct {
	Profile string  `json:"profile"`
	Model   string  `json:"model"`
	Class   string  `json:"class"`
	Effort  string  `json:"effort"`
	Label   Label   `json:",embed"`
	Lambda  float64 `json:"lambda"`
	Runway  float64 `json:"runway"`
	Window  string  `json:"runway_window,omitempty"`
	Cost    float64 `json:"expected_cost"`
	Score   float64 `json:"benchmark_score,omitempty"`
	Warm    bool    `json:"warm"`
	Samples int     `json:"observations"`
	details routeDetails
}

type routeDetails struct {
	aliases       []string
	kind          string
	spent         bool
	in, out, prob float64
	order         int
}
type Decision struct {
	Task      Task     `json:"task"`
	Pick      *Option  `json:"pick"`
	Shortlist []Option `json:"shortlist"`
	Dropped   []string `json:"dropped"`
}

func pace(o *Option, e quota.Entry, now int64) {
	o.Lambda = 1
	switch o.Class {
	case "free":
		o.Lambda = 0
		return
	case "subscription":
		o.Lambda = 0
	case "budget":
	default:
		return
	}
	for _, w := range e.Windows {
		id, model, _ := strings.Cut(w.ID, "_")
		if w.DisplayOnly || w.ResetsAt == nil || *w.ResetsAt <= now || w.Used == nil {
			continue
		}
		if o.Model != "" {
			if len(w.Models) > 0 {
				if !slices.ContainsFunc(w.Models, o.matches) {
					continue
				}
			} else if model != "" && !o.matches(model) {
				continue
			}
		}
		o.details.spent = o.details.spent || *w.Used >= 1
		duration := w.DurationSeconds
		if !(duration > 0) {
			if days, ok := strings.CutSuffix(id, "d"); ok {
				n, _ := strconv.Atoi(days)
				duration = float64(n) * 86400
			} else {
				d, _ := time.ParseDuration(id)
				duration = d.Seconds()
			}
		}
		if duration <= 0 {
			continue
		}
		runway := max(0, 1-*w.Used) / min(1, float64(*w.ResetsAt-now)/duration)
		if o.Window == "" || runway < o.Runway {
			o.Runway, o.Window, o.Lambda = runway, w.ID, min(1, max(0, 1-runway))
		}
	}
}

type benchmark struct {
	ID, Effort                                                          string
	Eng, Intel, WritingElo, ChineseElo, VisionElo, WebdevElo, SearchElo float64
	PriceIn, PriceOut, CostPerTask                                      float64
	Variants                                                            []benchmark
}

func (b benchmark) metric(metric, effort string) (float64, float64) {
	for _, v := range b.Variants {
		if v.Effort != effort {
			continue
		}
		if v.CostPerTask > 0 {
			b.CostPerTask = v.CostPerTask
		}
		if metric == "eng" && v.Eng != 0 || metric == "intel" && v.Intel != 0 {
			b.Eng, b.Intel = v.Eng, v.Intel
		}
	}
	switch metric {
	case "eng":
		return b.Eng, b.CostPerTask
	case "intel":
		return b.Intel, b.CostPerTask
	case "writingElo":
		return b.WritingElo, b.CostPerTask
	case "chineseElo":
		return b.ChineseElo, b.CostPerTask
	case "visionElo":
		return b.VisionElo, b.CostPerTask
	case "webdevElo":
		return b.WebdevElo, b.CostPerTask
	case "searchElo":
		return b.SearchElo, b.CostPerTask
	default:
		return 0, b.CostPerTask
	}
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	slices.Sort(xs)
	mid := len(xs) / 2
	if len(xs)%2 == 1 {
		return xs[mid]
	}
	return (xs[mid-1] + xs[mid]) / 2
}

func logit(p float64) float64 {
	p = min(0.99, max(0.01, p))
	return math.Log(p / (1 - p))
}

func sigmoid(x float64) float64 { return 1 / (1 + math.Exp(-x)) }

func uniqueBenchmarks(scores map[string]benchmark) []benchmark {
	seen := make(map[string]bool, len(scores))
	rows := make([]benchmark, 0, len(scores))
	for _, b := range scores {
		if b.ID != "" {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
		}
		rows = append(rows, b)
	}
	return rows
}

// benchmarkScale is the median implied benchmark volume (in millions of tokens)
// from top-level CostPerTask and token prices across unique models in rows, so
// suite-scale CostPerTask values normalize onto the same per-task USD unit as
// token-price fallbacks and measured history without mixing effort variants.
func benchmarkScale(rows []benchmark) float64 {
	var scales []float64
	for _, b := range rows {
		blended := (3*b.PriceIn + b.PriceOut) / 4
		if blended > 0 && b.CostPerTask > 0 {
			scales = append(scales, b.CostPerTask/blended)
		}
	}
	return median(scales)
}

// calibrateElo aligns each Arena Elo metric onto the natural log-odds scale of
// eng (falling back to intel, then centering the metric's own median at 0).
func calibrateElo(rows []benchmark) map[string]float64 {
	offsets := make(map[string]float64, len(eloMetrics))
	for _, m := range eloMetrics {
		var engDiffs, intelDiffs, raw []float64
		for _, b := range rows {
			v, _ := b.metric(m, "")
			if v <= 0 {
				continue
			}
			s := eloK * v
			raw = append(raw, s)
			if b.Eng > 0 {
				engDiffs = append(engDiffs, s-logit(b.Eng/100))
			}
			if b.Intel > 0 {
				intelDiffs = append(intelDiffs, s-logit(b.Intel/100))
			}
		}
		switch {
		case len(engDiffs) > 0:
			offsets[m] = median(engDiffs)
		case len(intelDiffs) > 0:
			offsets[m] = median(intelDiffs)
		default:
			offsets[m] = median(raw)
		}
	}
	return offsets
}

func solveProb(b benchmark, metric, effort string, cal map[string]float64) (prob, score float64) {
	score, _ = b.metric(metric, effort)
	if score > 0 {
		if metric == "eng" || metric == "intel" {
			return sigmoid(logit(score / 100)), score
		}
		return sigmoid(eloK*score - cal[metric]), score
	}
	var thetas []float64
	for _, k := range []string{"eng", "intel"} {
		if v, _ := b.metric(k, effort); v > 0 {
			thetas = append(thetas, logit(v/100))
		}
	}
	for _, k := range eloMetrics {
		if v, _ := b.metric(k, ""); v > 0 {
			thetas = append(thetas, eloK*v-cal[k])
		}
	}
	if len(thetas) > 0 {
		return sigmoid(median(thetas) - imputationPenalty), 0
	}
	return defaultPrior, 0
}

var (
	version     = regexp.MustCompile(`\d+(?:\.\d+)*`)
	paramToken  = regexp.MustCompile(`^a?\d+(?:\.\d+)?[bmkt]$`)
	digits      = regexp.MustCompile(`\d+`)
	punctuation = regexp.MustCompile(`[^a-z0-9]`)
	precision   = regexp.MustCompile(`(?i)[-_](?:(?:nv|mx)?fp\d+|bf16|int\d+|awq|gptq)$`)
	routing     = regexp.MustCompile(`:[^:/\\]+$`)
	dateSuffix  = regexp.MustCompile(`[-_.](\d{8}|\d{4})$`)
)

// seriesKey normalizes version numbers inside a model name while keeping
// parameter-count tokens (8b, 70b, 35b, a3b, 128k, 1m) intact so distinct
// model sizes never collapse onto one line.
func seriesKey(m string) string {
	b := base(m)
	prefix, name := "", b
	if slash := strings.LastIndexByte(b, '/'); slash >= 0 {
		prefix, name = b[:slash+1], b[slash+1:]
	}
	parts := strings.Split(name, "-")
	out := make([]string, 0, len(parts))
	for _, tok := range parts {
		if paramToken.MatchString(tok) {
			out = append(out, tok)
			continue
		}
		t := version.ReplaceAllString(tok, "#")
		if t == "#" && len(out) > 0 && strings.HasSuffix(out[len(out)-1], "#") {
			continue
		}
		out = append(out, t)
	}
	return prefix + strings.Join(out, "-")
}

func base(m string) string {
	v, _ := agymodel.StripAgyEffortSuffix(modelid.TrimWindowMarker(m))
	return strings.ToLower(v)
}
func lookupBase(m string) string {
	v := modelid.TrimWindowMarker(m)
	for {
		prev := v
		v, _ = agymodel.StripAgyEffortSuffix(v)
		v = precision.ReplaceAllString(v, "")
		v = routing.ReplaceAllString(v, "")
		if v == prev {
			break
		}
	}
	return strings.ToLower(v)
}
func index(m string) string {
	return punctuation.ReplaceAllString(filepath.Base(lookupBase(m)), "")
}
func newer(a, b string) bool {
	n := func(s string) []int {
		var ns []int
		for _, v := range digits.FindAllString(s, -1) {
			i, _ := strconv.Atoi(v)
			ns = append(ns, i)
		}
		return ns
	}
	return cmp.Or(slices.Compare(n(a), n(b)), cmp.Compare(a, b)) > 0
}
func splitDate(m string) (string, string, bool) {
	v := lookupBase(m)
	loc := dateSuffix.FindStringSubmatchIndex(v)
	if loc == nil {
		return "", "", false
	}
	key := punctuation.ReplaceAllString(filepath.Base(v[:loc[0]]), "")
	return key, v[loc[2]:loc[3]], true
}

func parseBenchmarkDate(digits string, ref time.Time, haveRef bool) (time.Time, bool) {
	if len(digits) == 8 {
		t, err := time.Parse("20060102", digits)
		if err != nil {
			return time.Time{}, false
		}
		return t.UTC(), true
	}
	md, err := time.Parse("0102", digits)
	if err != nil {
		return time.Time{}, false
	}
	year := 0
	if haveRef {
		refDate := time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, time.UTC)
		year = refDate.Year()
		if time.Date(year, md.Month(), md.Day(), 0, 0, 0, 0, time.UTC).After(refDate) {
			year--
		}
	}
	t := time.Date(year, md.Month(), md.Day(), 0, 0, 0, 0, time.UTC)
	if t.Month() != md.Month() || t.Day() != md.Day() {
		return time.Time{}, false
	}
	return t, true
}

func datedKey(m string, ref time.Time, haveRef bool) (string, time.Time, bool) {
	key, digits, ok := splitDate(m)
	if !ok {
		return "", time.Time{}, false
	}
	at, ok := parseBenchmarkDate(digits, ref, haveRef)
	return key, at, ok
}

func snapshotReference(fetchedAt string, models []benchmark) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, fetchedAt); err == nil {
		return t.UTC(), true
	}
	var latest time.Time
	found := false
	for _, b := range models {
		_, digits, ok := splitDate(b.ID)
		if !ok || len(digits) != 8 {
			continue
		}
		t, ok := parseBenchmarkDate(digits, time.Time{}, false)
		if ok && (!found || t.After(latest)) {
			latest, found = t, true
		}
	}
	if !found {
		return time.Time{}, false
	}
	return time.Date(latest.Year(), time.December, 31, 0, 0, 0, 0, time.UTC), true
}
func mergeDated(older, latest benchmark) benchmark {
	latest.Eng = cmp.Or(latest.Eng, older.Eng)
	latest.Intel = cmp.Or(latest.Intel, older.Intel)
	latest.WritingElo = cmp.Or(latest.WritingElo, older.WritingElo)
	latest.ChineseElo = cmp.Or(latest.ChineseElo, older.ChineseElo)
	latest.VisionElo = cmp.Or(latest.VisionElo, older.VisionElo)
	latest.WebdevElo = cmp.Or(latest.WebdevElo, older.WebdevElo)
	latest.SearchElo = cmp.Or(latest.SearchElo, older.SearchElo)
	latest.PriceIn = cmp.Or(latest.PriceIn, older.PriceIn)
	latest.PriceOut = cmp.Or(latest.PriceOut, older.PriceOut)
	latest.CostPerTask = cmp.Or(latest.CostPerTask, older.CostPerTask)
	latest.Effort = cmp.Or(latest.Effort, older.Effort)
	for _, v := range older.Variants {
		if !slices.ContainsFunc(latest.Variants, func(x benchmark) bool { return x.Effort == v.Effort }) {
			latest.Variants = append(latest.Variants, v)
		}
	}
	return latest
}

type benchmarkSnapshot struct {
	Models    []benchmark
	Source    string
	FetchedAt string `json:"fetchedAt"`
}

func loadRemoteBenchmarks(ctx context.Context, url string, refresh bool) benchmarkSnapshot {
	var doc benchmarkSnapshot
	cache := data("benchmarks.json")
	_ = read(cache, &doc)
	if doc.Source != url {
		doc.Models, doc.FetchedAt = nil, ""
	}
	if !refresh && len(doc.Models) > 0 {
		return doc
	}
	client := http.Client{
		Timeout:   4 * time.Second,
		Transport: netroute.Transport(http.ProxyFromEnvironment),
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return doc
	}
	resp, err := client.Do(req)
	if err != nil {
		return doc
	}
	defer resp.Body.Close()
	var fresh benchmarkSnapshot
	if resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(&fresh) == nil && len(fresh.Models) > 0 {
		doc.Models, doc.Source, doc.FetchedAt = fresh.Models, url, fresh.FetchedAt
		_ = save(cache, doc)
	}
	return doc
}

func benchmarks(ctx context.Context, c Config, refresh bool) map[string]benchmark {
	var doc benchmarkSnapshot
	path := cmp.Or(c.Benchmarks.BenchmarksFile, filepath.Join(filepath.Dir(paths.LibDir()), "share", "benchmarks.json"))
	if c.Benchmarks.BenchmarksFile == "" && c.Benchmarks.BenchmarksURL != "" {
		doc = loadRemoteBenchmarks(ctx, c.Benchmarks.BenchmarksURL, refresh)
	}
	if len(doc.Models) == 0 {
		_ = read(path, &doc)
	}
	type datedBenchmark struct {
		b  benchmark
		at time.Time
	}
	ref, haveRef := snapshotReference(doc.FetchedAt, doc.Models)
	out := map[string]benchmark{}
	exact := map[string]bool{}
	dated := map[string][]datedBenchmark{}
	for _, b := range doc.Models {
		key := index(b.ID)
		out[key] = b
		exact[key] = true
		if alias, at, ok := datedKey(b.ID, ref, haveRef); ok {
			dated[alias] = append(dated[alias], datedBenchmark{b, at})
		}
		for _, a := range modelid.TierWords() {
			if strings.HasPrefix(b.ID, "claude-"+a+"-") && !strings.Contains(b.ID, "fallback") && newer(b.ID, out[a].ID) {
				out[a] = b
			}
		}
	}
	for key, entries := range dated {
		if exact[key] {
			continue
		}
		slices.SortStableFunc(entries, func(a, b datedBenchmark) int {
			return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.b.ID, b.b.ID))
		})
		merged := entries[0].b
		for _, e := range entries[1:] {
			merged = mergeDated(merged, e.b)
		}
		out[key] = merged
	}
	return out
}
func rulerBenchmark(c Config, r Request) (benchmark, bool) {
	if r.model != "" || r.mode.fullPin {
		return benchmark{}, false
	}
	id := cmp.Or(r.ruler, c.Rulers[r.domain])
	if id == "" {
		return benchmark{}, false
	}
	return r.snap.scores[index(id)], true
}

func timeCost(c Config, domain, effort string) float64 {
	rework := cmp.Or(domainMinutes[domain], domainMinutes["code"])
	wait := cmp.Or(effortWait[effort], effortWait["medium"])
	return cmp.Or(c.TimeValue, TimeValue) * (rework + wait)
}

func defaultEffort(domain string) string {
	return cmp.Or(domainDefaultEffort[domain], "medium")
}

// candidateEfforts lists the valid effort levels to evaluate for a model on
// metric. Explicit caller effort locks to that single value; otherwise models
// with measured effort variants on eng/intel are evaluated jointly across all
// supported variants so Decide picks the best (model, effort) pair.
func candidateEfforts(r Request, b benchmark, metric string) []string {
	if r.effort != "" {
		return []string{r.effort}
	}
	if metric == "eng" || metric == "intel" {
		valid := profile.Efforts()
		var out []string
		for _, v := range b.Variants {
			if !slices.Contains(valid, v.Effort) || slices.Contains(out, v.Effort) {
				continue
			}
			if metric == "eng" && v.Eng > 0 || metric == "intel" && v.Intel > 0 {
				out = append(out, v.Effort)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{defaultEffort(r.domain)}
}

// Shrink sparse task estimates toward one global observation.
type mean struct{ sum, n float64 }

func (m *mean) add(v float64) { m.sum += v; m.n++ }
func (m mean) estimate(all mean, prior float64) float64 {
	if all.n > 0 {
		prior = all.sum / all.n
	}
	return (m.sum + prior) / (m.n + 1)
}

type historyKey struct{ profile, model, effort string }
type tokenStats struct {
	samples int
	effIn   float64
	out     float64
	priced  int
}
type historySummary struct {
	tokens float64
	byKey  map[historyKey]tokenStats
}

func summarizeHistory(history []outcome, domain string) historySummary {
	var task, all mean
	byKey := make(map[historyKey]tokenStats)
	for _, v := range history {
		effIn := float64(v.Usage.In) + 0.1*float64(v.Usage.Read)
		out := float64(v.Usage.Out)
		if v.Domain == domain {
			k := historyKey{v.Profile, v.Model, v.Effort}
			st := byKey[k]
			st.samples++
			if effIn+out > 0 {
				st.effIn += effIn
				st.out += out
				st.priced++
			}
			byKey[k] = st
		}
		if x := effIn + out; x > 0 {
			all.add(x)
			if v.Domain == domain {
				task.add(x)
			}
		}
	}
	return historySummary{tokens: task.estimate(all, 50000), byKey: byKey}
}

func (h historySummary) lookup(profile, model, effort string) tokenStats {
	st := h.byKey[historyKey{profile, model, effort}]
	if effort != "" {
		if any := h.byKey[historyKey{profile, model, ""}]; any.samples > 0 {
			st.samples += any.samples
			st.effIn += any.effIn
			st.out += any.out
			st.priced += any.priced
		}
	}
	return st
}

func (o *Option) price(c Config, r Request, dc decideCtx, cost, benchBlended, prob float64) {
	st := dc.hist.lookup(o.Profile, o.Model, o.Effort)
	o.Samples = st.samples
	blended := (3*o.details.in + o.details.out) / 4
	useSuiteCost := dc.metric == "eng" || dc.metric == "intel"
	switch {
	case st.priced >= 3:
		cost = (st.effIn*o.details.in + st.out*o.details.out) / 1e6 / float64(st.priced)
	case useSuiteCost && cost > 0 && dc.scale > 0:
		if benchBlended > 0 {
			cost = blended * ((cost / benchBlended) / dc.scale) * dc.hist.tokens / 1e6
		} else {
			cost = (cost / dc.scale) * dc.hist.tokens / 1e6
		}
	case useSuiteCost && cost > 0:
		// Synthetic benchmark fixture without token prices: keep raw CostPerTask.
	default:
		cost = blended * dc.hist.tokens / 1e6
	}
	o.details.prob = prob
	o.Cost = (o.Lambda*cost + timeCost(c, r.domain, o.Effort)) / prob
}

func position(order []string, v string) int {
	if i := slices.Index(order, v); i >= 0 {
		return i
	}
	return len(order) + 2
}
func effortRank(m, want string) int {
	_, e, ok := agymodel.SplitAgyEffortSuffix(m)
	if !ok {
		return 1
	}
	if e == want {
		return 0
	}
	efforts := profile.Efforts()
	return 2 + int(math.Abs(float64(slices.Index(efforts, e)-slices.Index(efforts, want))))
}
func tieBand(cost float64) float64 { return max(.01, .02*cost) }

func taskMetric(r Request) string {
	m := metrics[r.domain]
	if r.domain == "writing" && r.lang == "zh" {
		return "chineseElo"
	}
	return m
}

// dedupSeries keeps only the newest version (or closest effort suffix) per
// profile/series before scoring, so an unmeasured new generation is never
// displaced by an older generation on the same line.
func dedupSeries(c Config, r Request, opts []Option) []Option {
	wantEffort := cmp.Or(r.effort, defaultEffort(r.domain))
	lines := make(map[string]int, len(opts))
	kept := make([]Option, 0, len(opts))
	for _, o := range opts {
		o.details.order = position(c.Order, o.Model)
		line := o.Profile + "/" + seriesKey(o.Model)
		i, ok := lines[line]
		if !ok {
			lines[line] = len(kept)
			kept = append(kept, o)
			continue
		}
		prev := kept[i]
		preferred := newer(base(o.Model), base(prev.Model))
		if base(o.Model) == base(prev.Model) {
			preferred = effortRank(o.Model, wantEffort) < effortRank(prev.Model, wantEffort)
		}
		if o.details.order > prev.details.order || o.details.order == prev.details.order && !preferred {
			continue
		}
		kept[i] = o
	}
	return kept
}

type decideCtx struct {
	metric   string
	scale    float64
	cal      map[string]float64
	hist     historySummary
	ruler    benchmark
	hasRuler bool
}

func boolOrder(b bool) int {
	if b {
		return 1
	}
	return 0
}

func pickEffort(c Config, r Request, dc decideCtx, o Option, b benchmark) (Option, string) {
	key := o.key()
	o.Warm = r.snap.state[key].Warm > r.snap.now || r.home == o.Profile && o.matches(r.homeModel)
	o.details.in, o.details.out = cmp.Or(o.details.in, b.PriceIn, 10.0), cmp.Or(o.details.out, b.PriceOut, 10.0)
	benchBlended := (3*b.PriceIn + b.PriceOut) / 4
	var best Option
	var hasBest bool
	var dropReason string
	for _, eff := range candidateEfforts(r, b, dc.metric) {
		cand := o
		cand.Effort = eff
		if r.exclude[cand.effortKey(eff)] {
			dropReason = cmp.Or(dropReason, "unavailable")
			continue
		}
		if r.backingOff(cand) {
			dropReason = cmp.Or(dropReason, "backoff")
			continue
		}
		_, cpt := b.metric(dc.metric, eff)
		prob, score := solveProb(b, dc.metric, eff, dc.cal)
		if dc.hasRuler {
			if minimum, _ := dc.ruler.metric(dc.metric, eff); minimum > 0 && score < minimum {
				dropReason = cmp.Or(dropReason, "below floor")
				continue
			}
		}
		if r.domain == "vision" && o.Label.Vision == nil && score == 0 && !r.mode.fullPin {
			return Option{}, "no vision"
		}
		cand.Score = score
		cand.price(c, r, dc, cpt, benchBlended, prob)
		if !hasBest || cand.Cost < best.Cost || (cand.Cost == best.Cost && cand.details.prob > best.details.prob) {
			best, hasBest = cand, true
		}
	}
	if !hasBest {
		return Option{}, cmp.Or(dropReason, "unavailable")
	}
	return best, ""
}

// Decide only reads its arguments. Ranks authorized (model, effort) pairs by
// expected cost to solve (λ*C + TimeValue*(rework + wait)) / P(success),
// anchoring near-tie bands at each band's minimum so comparisons stay transitive.
func Decide(c Config, r Request) (Decision, error) {
	d := Decision{Task: Task{r.domain}}
	metric := taskMetric(r)
	if metric == "" || r.effort != "" && !slices.Contains(profile.Efforts(), r.effort) {
		return d, errors.New("invalid task")
	}
	opts, drops := Authorize(c, r)
	d.Dropped = drops
	opts = dedupSeries(c, r, opts)
	rows := uniqueBenchmarks(r.snap.scores)
	ruler, hasRuler := rulerBenchmark(c, r)
	dc := decideCtx{
		metric:   metric,
		scale:    benchmarkScale(rows),
		cal:      calibrateElo(rows),
		hist:     summarizeHistory(r.snap.history, r.domain),
		ruler:    ruler,
		hasRuler: hasRuler,
	}
	for _, o := range opts {
		b := r.snap.scores[index(o.Model)]
		picked, reason := pickEffort(c, r, dc, o, b)
		if reason != "" {
			d.Dropped = append(d.Dropped, o.key()+": "+reason)
			continue
		}
		d.Shortlist = append(d.Shortlist, picked)
	}
	if len(d.Shortlist) == 0 {
		return d, errors.New(strings.Join(append([]string{"no authorized candidates"}, d.Dropped...), "; "))
	}
	slices.SortStableFunc(d.Shortlist, func(a, b Option) int {
		return cmp.Or(cmp.Compare(a.details.order, b.details.order), cmp.Compare(a.Cost, b.Cost))
	})
	for rest := d.Shortlist; len(rest) > 0; {
		best := rest[0]
		n := 1
		for n < len(rest) && rest[n].details.order == best.details.order && rest[n].Cost <= best.Cost+tieBand(best.Cost) {
			n++
		}
		slices.SortStableFunc(rest[:n], func(a, b Option) int {
			if a.Runway != b.Runway && max(a.Runway, b.Runway) >= 1 {
				return cmp.Compare(b.Runway, a.Runway)
			}
			return cmp.Or(cmp.Compare(b.details.prob, a.details.prob), cmp.Compare(boolOrder(b.Warm), boolOrder(a.Warm)),
				cmp.Compare(a.Cost, b.Cost), cmp.Compare(a.key(), b.key()))
		})
		rest = rest[n:]
	}
	d.Pick = &d.Shortlist[0]
	return d, nil
}
