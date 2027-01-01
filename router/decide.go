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

var metrics = map[string]string{"code": "eng", "mechanical": "intel", "writing": "writingElo", "vision": "visionElo", "design": "webdevElo", "search": "searchElo"}

func tiered(d string) bool { return d == "code" || d == "mechanical" }

type Task struct {
	Domain string `json:"domain"`
	Tier   string `json:"tier,omitempty"`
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
	aliases        []string
	kind           string
	spent          bool
	in, out, bonus float64
	order, rank    int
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
	return map[string]float64{"eng": b.Eng, "intel": b.Intel, "writingElo": b.WritingElo, "chineseElo": b.ChineseElo,
		"visionElo": b.VisionElo, "webdevElo": b.WebdevElo, "searchElo": b.SearchElo}[metric], b.CostPerTask
}

// benchmarkScale is the median implied benchmark volume (in millions of tokens)
// across unique models in scores that carry both CostPerTask and token prices,
// so suite-scale CostPerTask values normalize onto the same per-task USD unit
// as token-price fallbacks and measured history.
func benchmarkScale(scores map[string]benchmark, effort string) float64 {
	seen := make(map[string]bool, len(scores))
	var scales []float64
	for _, b := range scores {
		if b.ID != "" {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
		}
		blended := (3*b.PriceIn + b.PriceOut) / 4
		if blended <= 0 {
			continue
		}
		_, cpt := b.metric("", effort)
		if cpt > 0 {
			scales = append(scales, cpt/blended)
		}
	}
	if len(scales) == 0 {
		return 0
	}
	slices.Sort(scales)
	mid := len(scales) / 2
	if len(scales)%2 == 1 {
		return scales[mid]
	}
	return (scales[mid-1] + scales[mid]) / 2
}

var version = regexp.MustCompile(`\d+(?:[.-]\d+)*`)
var digits = regexp.MustCompile(`\d+`)
var punctuation = regexp.MustCompile(`[^a-z0-9]`)
var precision = regexp.MustCompile(`(?i)[-_](?:(?:nv|mx)?fp\d+|bf16|int\d+|awq|gptq)$`)
var routing = regexp.MustCompile(`:[^:/\\]+$`)
var dateSuffix = regexp.MustCompile(`[-_.](\d{8}|\d{4})$`)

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
func floor(c Config, r Request, metric string) float64 {
	if _, ok := c.Only[r.tier]; ok || r.model != "" {
		return 0
	}
	id := cmp.Or(r.ruler, c.Rulers[r.domain+":"+r.tier], c.Rulers[r.tier], c.Rulers[r.domain])
	if id != "" {
		score, _ := r.snap.scores[index(id)].metric(metric, r.effort)
		return score
	}
	for _, alias := range []string{"haiku", "sonnet", "opus"}[level(cmp.Or(r.tier, "mid")):] {
		if v, _ := r.snap.scores[alias].metric(metric, r.effort); v > 0 {
			return v
		}
	}
	return 0
}

// Shrink sparse task estimates toward one global observation. Cache creation
// is accounted for separately, only on cold routes.
type mean struct{ sum, n float64 }

func (m *mean) add(v float64) { m.sum += v; m.n++ }
func (m mean) estimate(all mean, prior float64) float64 {
	if all.n > 0 {
		prior = all.sum / all.n
	}
	return (m.sum + prior) / (m.n + 1)
}
func (o *Option) price(c Config, r Request, cost, benchScale float64) {
	var task, all [3]mean
	var measured mean
	for _, v := range r.snap.history {
		same := v.Domain == r.domain && v.Tier == r.tier
		if same && v.Model == o.Model && v.Profile == o.Profile {
			o.Samples++
			if v.Usage.In+v.Usage.Out+v.Usage.Read > 0 {
				measured.add((float64(v.Usage.In+v.Usage.Read)*o.details.in + float64(v.Usage.Out)*o.details.out) / 1e6)
			}
		}
		for i, x := range []float64{min(30, float64(v.End-v.Start)/60), float64(v.Usage.In + v.Usage.Out + v.Usage.Read), float64(v.Usage.Write)} {
			if x > 0 {
				all[i].add(x)
				if same {
					task[i].add(x)
				}
			}
		}
	}
	wait := task[0].estimate(all[0], 1)
	tokens := task[1].estimate(all[1], 50000)
	blended := (3*o.details.in + o.details.out) / 4
	switch {
	case measured.n >= 3:
		cost = measured.sum / measured.n
	case cost > 0 && benchScale > 0:
		cost = (cost / benchScale) * tokens / 1e6
	case cost == 0:
		cost = blended * tokens / 1e6
	}
	if !o.Warm {
		wait += .25
		cost += 1.25 * o.details.in * task[2].estimate(all[2], 50000) / 1e6
	}
	o.Cost = (o.Lambda*cost + cmp.Or(c.TimeValue, TimeValue)*wait) / o.quality(r.tier)
	o.details.bonus = math.Sqrt(2 * math.Log(float64(len(r.snap.history)+2)) / float64(o.Samples+1))
}

func (o Option) quality(taskTier string) float64 {
	if gap := level(taskTier) - level(o.Label.Tier); o.Label.Tier != "" && gap > 0 {
		return 1 / float64(2+gap)
	}
	switch o.details.rank {
	case 0:
		return .75
	case 1:
		return 2.0 / 3
	default:
		return .5
	}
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
func tieBand(cost float64) float64 { return max(.01, .05*cost) }

func taskMetric(r Request) string {
	m := metrics[r.domain]
	if r.domain == "writing" && r.lang == "zh" {
		return "chineseElo"
	}
	return m
}

// Decide only reads its arguments. Anchor each tie band at its minimum,
// never use pairwise epsilon comparisons (which are non-transitive).
func Decide(c Config, r Request) (Decision, error) {
	d := Decision{Task: Task{r.domain, r.tier}}
	metric := taskMetric(r)
	if metric == "" || tiered(r.domain) && level(r.tier) < 0 {
		return d, errors.New("invalid task")
	}
	minimum := floor(c, r, metric)
	opts, drops := Authorize(c, r)
	d.Dropped = drops
	scales := map[string]float64{}
	lines := map[string]int{}
	for _, o := range opts {
		b := r.snap.scores[index(o.Model)]
		score, cost := b.metric(metric, o.Effort)
		if score < minimum || r.domain == "vision" && o.Label.Vision == nil && score == 0 && !r.mode.fullPin {
			d.Dropped = append(d.Dropped, o.key()+": below floor")
			continue
		}
		o.Score = score
		o.details.order, o.details.rank = position(c.Order, o.Model), position(c.Domains[r.domain], o.Label.Family)
		o.Warm = r.snap.state[o.key()].Warm > r.snap.now || r.home == o.Profile && o.matches(r.homeModel)
		fallback := cmp.Or(map[string]float64{"small": 2, "top": 30}[r.tier], 10)
		o.details.in, o.details.out = cmp.Or(o.details.in, b.PriceIn, fallback), cmp.Or(o.details.out, b.PriceOut, fallback)
		scale, ok := scales[o.Effort]
		if !ok {
			scale = benchmarkScale(r.snap.scores, o.Effort)
			scales[o.Effort] = scale
		}
		o.price(c, r, cost, scale)
		line := o.Profile + "/" + version.ReplaceAllString(base(o.Model), "#")
		i, ok := lines[line]
		if !ok {
			lines[line] = len(d.Shortlist)
			d.Shortlist = append(d.Shortlist, o)
			continue
		}
		prev := d.Shortlist[i]
		preferred := newer(base(o.Model), base(prev.Model))
		if base(o.Model) == base(prev.Model) {
			preferred = effortRank(o.Model, r.effort) < effortRank(prev.Model, r.effort)
		}
		if o.details.order > prev.details.order || o.details.order == prev.details.order && !preferred {
			continue
		}
		d.Shortlist[i] = o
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
			warm := map[bool]int{true: 1}
			return cmp.Or(cmp.Compare(a.details.rank, b.details.rank), cmp.Compare(b.Score, a.Score), cmp.Compare(warm[b.Warm], warm[a.Warm]),
				cmp.Compare(a.Cost, b.Cost), cmp.Compare(level(a.Label.Tier), level(b.Label.Tier)), cmp.Compare(b.details.bonus, a.details.bonus), cmp.Compare(a.key(), b.key()))
		})
		rest = rest[n:]
	}
	d.Pick = &d.Shortlist[0]
	return d, nil
}
