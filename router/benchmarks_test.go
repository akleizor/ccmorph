package router

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func snapshotConfig(t *testing.T, models ...BenchmarkEntry) Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "benchmarks.json")
	if err := writeJSON(path, BenchmarkSnapshot{FetchedAt: "2026-01-02T00:00:00Z", Models: models}); err != nil {
		t.Fatal(err)
	}
	return Config{BenchmarksFile: path}
}

func TestBenchmarkRemoteCacheAndFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CCMORPH_BENCHMARKS_OFF", "")
	root := t.TempDir()
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(root, "lib"))
	bundle := filepath.Join(root, "share", "benchmarks.json")
	if err := writeJSON(bundle, BenchmarkSnapshot{FetchedAt: "bundled", Models: []BenchmarkEntry{{ID: "bundled"}}}); err != nil {
		t.Fatal(err)
	}
	requests := make(chan struct{}, 4)
	fail := make(chan bool, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests <- struct{}{}
		if <-fail {
			http.Error(w, "offline", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"fetchedAt":"remote","models":[{"id":"remote"}]}`)
	}))
	defer server.Close()
	c := Config{BenchmarksURL: server.URL}
	fail <- false
	if b := loadBenchmarks(c, false); b == nil || b.at != "remote" {
		t.Fatalf("fetch: %+v", b)
	}
	<-requests
	if b := loadBenchmarks(c, false); b == nil || b.at != "remote" {
		t.Fatalf("cache: %+v", b)
	}
	select {
	case <-requests:
		t.Fatal("fresh cache made a request")
	default:
	}
	cache := filepath.Join(routerDir(), "benchmarks.json")
	old := time.Now().Add(-2 * benchmarksTTL)
	if err := os.Chtimes(cache, old, old); err != nil {
		t.Fatal(err)
	}
	fail <- true
	if b := loadBenchmarks(c, false); b == nil || b.at != "remote" {
		t.Fatalf("stale: %+v", b)
	}
	<-requests
	fail <- true
	if b := loadBenchmarks(c, true); b == nil || b.at != "remote" {
		t.Fatalf("refresh failure: %+v", b)
	}
	<-requests
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	fail <- true
	if b := loadBenchmarks(c, false); b == nil || b.at != "bundled" {
		t.Fatalf("bundled: %+v", b)
	}
	<-requests
	if b := loadBenchmarks(Config{BenchmarksURL: "off"}, false); b != nil {
		t.Fatalf("off: %+v", b)
	}
	t.Setenv("CCMORPH_BENCHMARKS_OFF", "1")
	if b := loadBenchmarks(Config{BenchmarksFile: bundle}, false); b == nil || b.at != "bundled" {
		t.Fatalf("explicit file: %+v", b)
	}
}

func TestBenchmarkDeadlineUsesLocalData(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CCMORPH_BENCHMARKS_OFF", "")
	root := t.TempDir()
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(root, "lib"))
	bundle := filepath.Join(root, "share", "benchmarks.json")
	if err := writeJSON(bundle, BenchmarkSnapshot{FetchedAt: "bundled", Models: []BenchmarkEntry{{ID: "bundle"}}}); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		http.Error(w, "offline", http.StatusInternalServerError)
	}))
	defer server.Close()
	defer close(release)
	c := Config{BenchmarksURL: server.URL}
	if b := loadBenchmarksForDeadline(c, false, time.Now()); b == nil || b.at != "bundled" {
		t.Fatalf("deadline without cache: %+v", b)
	}
	<-started
	cache := filepath.Join(routerDir(), "benchmarks.json")
	if err := writeJSON(cache, BenchmarkSnapshot{FetchedAt: "cached", Models: []BenchmarkEntry{{ID: "cache"}}}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * benchmarksTTL)
	if err := os.Chtimes(cache, old, old); err != nil {
		t.Fatal(err)
	}
	if b := loadBenchmarksForDeadline(c, true, time.Now()); b == nil || b.at != "cached" {
		t.Fatalf("deadline with stale cache: %+v", b)
	}
}

func TestBenchmarkIDs(t *testing.T) {
	for in, want := range map[string]string{"ms/Qwen/Qwen4-35B-A3B": "qwen435ba3b", "gpt-6.1-terra": "gpt61terra", "gpt-6-1-terra": "gpt61terra", "agy/gemini-4-hydrogen-high[1m]": "gemini4hydrogen", "Opus[1M]": "opus"} {
		if got := benchmarkID(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestBenchmarkRulers(t *testing.T) {
	c := snapshotConfig(t,
		BenchmarkEntry{ID: "claude-haiku-9", Eng: new(1.0), VisionElo: new(900.0)},
		BenchmarkEntry{ID: "claude-haiku-10", Eng: new(2.0)},
		BenchmarkEntry{ID: "claude-haiku-10-20300101", PriceIn: new(2.0)},
		BenchmarkEntry{ID: "claude-haiku-11-fallback", Eng: new(3.0)},
		BenchmarkEntry{ID: "claude-sonnet-9", Eng: new(3.0)},
		BenchmarkEntry{ID: "claude-sonnet-10", Eng: new(4.0), VisionElo: new(1200.0)},
		BenchmarkEntry{ID: "claude-opus-9", Eng: new(5.0)},
		BenchmarkEntry{ID: "claude-opus-10", Eng: new(6.0), SearchElo: new(1300.0)},
		BenchmarkEntry{ID: "gpt-6.1-terra", Eng: new(7.0), Intel: new(8.0)},
		BenchmarkEntry{ID: "gpt-6-1-terra", Eng: new(0.0)})
	t.Setenv("HOME", filepath.Dir(c.BenchmarksFile))
	c.BenchmarksFile = "~/benchmarks.json"
	check := func(domain, tier, id string, want float64, r Request) {
		t.Helper()
		b := taskPin(c, Task{Domain: domain, Tier: tier}, r).floor
		if b == nil || b.ruler != id || b.value != want {
			t.Fatalf("%s/%s: got %+v, want %s %g", domain, tier, b, id, want)
		}
	}
	check("code", "small", "claude-haiku-10", 2, Request{})
	check("code", "mid", "claude-sonnet-10", 4, Request{})
	check("code", "top", "claude-opus-10", 6, Request{})
	check("vision", "small", "claude-sonnet-10", 1200, Request{})
	check("search", "", "claude-opus-10", 1300, Request{})
	c.Rulers = map[string]string{"small": "claude-opus-9", "mechanical:small": "gateway/gpt-6-1-terra", "vision": "claude-haiku-9"}
	check("vision", "", "claude-haiku-9", 900, Request{})
	check("code", "small", "claude-opus-9", 5, Request{})
	check("mechanical", "small", "gpt-6.1-terra", 8, Request{})
	check("code", "small", "claude-sonnet-9", 3, Request{Ruler: "claude-sonnet-9"})
	task := Task{Domain: "code", Tier: "small"}
	for _, r := range []Request{{Ruler: "absent"}, {Model: "fixed"}} {
		if taskPin(c, task, r).floor != nil {
			t.Fatalf("unexpected floor for %+v", r)
		}
	}
	c.Only = map[string][]string{"small": {}}
	if taskPin(c, task, Request{}).floor != nil {
		t.Fatal("explicit only-list must bypass floor")
	}
}

func TestBenchmarkMetricsAndVariants(t *testing.T) {
	e := BenchmarkEntry{Eng: new(1.0), Intel: new(2.0), WritingElo: new(3.0), ChineseElo: new(4.0), VisionElo: new(5.0), WebdevElo: new(6.0), SearchElo: new(7.0), CostPerTask: new(8.0)}
	for _, spec := range DomainSpecs {
		if spec.Metric == "" {
			t.Fatalf("every router domain must map to a benchmark metric; %q has none", spec.Name)
		}
	}
	for _, tc := range []struct {
		domain, lang, metric string
		score                float64
	}{{"code", "", "eng", 1}, {"mechanical", "", "intel", 2}, {"writing", "en", "writingElo", 3}, {"writing", "zh", "chineseElo", 4}, {"vision", "", "visionElo", 5}, {"design", "", "webdevElo", 6}, {"search", "", "searchElo", 7}, {"unknown", "", "", 0}} {
		m := benchmarkMetric(Task{Domain: tc.domain, Lang: tc.lang})
		score, _ := e.lookup(m, "high")
		if m != tc.metric || tc.score == 0 && score != nil || tc.score != 0 && (score == nil || *score != tc.score) {
			t.Errorf("%+v: %s %v", tc, m, score)
		}
	}
	for i, effort := range []string{"low", "medium", "high", "xhigh"} {
		v := float64(i + 10)
		e.Variants = append(e.Variants, BenchmarkVariant{Effort: strings.ToUpper(effort), Eng: new(v), Intel: new(v + 10), CostPerTask: new(v + 20)})
		for metric, want := range map[string]float64{"eng": v, "intel": v + 10} {
			score, cost := e.lookup(metric, effort)
			if *score != want || *cost != v+20 {
				t.Errorf("%s %s: %g %g", effort, metric, *score, *cost)
			}
		}
	}
	e.Variants[0].Eng = nil
	if score, cost := e.lookup("eng", "low"); *score != 1 || *cost != 8 {
		t.Fatal("missing variant score must use base cost and score")
	}
}

func TestBenchmarkEligibilityAndMeasuredCost(t *testing.T) {
	hookEnv(t, true)
	c := snapshotConfig(t, BenchmarkEntry{ID: "sonnet", Eng: new(50.0)},
		BenchmarkEntry{ID: "model-1", Eng: new(50.0), PriceIn: new(10.0), PriceOut: new(20.0)},
		BenchmarkEntry{ID: "model-2", Eng: new(55.0), PriceIn: new(1.0), PriceOut: new(2.0)},
		BenchmarkEntry{ID: "model-3", Eng: new(49.0)},
		BenchmarkEntry{ID: "other", Intel: new(99.0)})
	task := Task{Domain: "code", Tier: "mid"}
	pin := taskPin(c, task, Request{})
	ps := []Profile{{Name: "gateway", Class: "api", Enabled: true, Models: []string{"model-1", "model-2", "model-3", "other", "absent"}}}
	opts, drops, err := Options(task, ps, func(string, string) (Label, bool) { return Label{Family: "test"}, true }, nil, nowSec(), pin)
	if err != nil || len(opts) != 2 || !slices.Equal(drops, []string{"gateway/model-3: below ruler sonnet (49 < 50 on eng)", "gateway/other: not in benchmark snapshot for eng", "gateway/absent: not in benchmark snapshot for eng"}) {
		t.Fatalf("%v %v %v", opts, drops, err)
	}
	row := Row{"model": "vendor/model.1[1m]", "domain": "code", "tier": "mid", "outcome": "completed", "in_tok": 100, "out_tok": 50, "cache_read": 1000, "cache_write": 1000000}
	rows := banditRows(t, row, row, Row{"model": "model-1", "domain": "code", "tier": "top", "outcome": "completed", "in_tok": 10000},
		Row{"model": "model-1", "domain": "code", "tier": "mid", "in_tok": 20000})
	stats2 := loadBanditStats(rows)
	pin.score(c, opts, task, stats2, nil)
	wantEst2 := 1.25 * stats2.expectedTokens(task.Domain, task.Tier) / 1e6
	if pick := Choose(opts, nil)[0]; pick.Model != "model-2" || math.Abs(pick.orderCost-wantEst2) > 1e-10 {
		t.Fatalf("two samples: %+v (want est %g)", pick, wantEst2)
	}
	// Three heavy runs on expensive model-1 must NOT beat cheap model-2 (same $/request unit).
	heavy := Row{"model": "model-1", "domain": "code", "tier": "mid", "outcome": "completed", "in_tok": 40000, "out_tok": 10000}
	pin.score(c, opts, task, loadBanditStats(banditRows(t, heavy, heavy, heavy)), nil)
	if pick := Choose(opts, nil)[0]; pick.Model != "model-2" {
		t.Fatalf("heavy measured model-1 must lose to cheaper est model-2: %+v", pick)
	}
	// Three tiny runs on model-1 truly cost less per request than model-2's estimated $/request.
	pin.score(c, opts, task, loadBanditStats(append(rows, rows[0])), nil)
	pick := Choose(opts, nil)[0]
	if pick.Model != "model-1" || math.Abs(pick.orderCost-.003) > 1e-10 || pick.Observations != 3 || pick.RulerFloor != 50 || pick.BenchmarkScore != 50 || !strings.Contains(pick.Reason, "measured") {
		t.Fatalf("three samples: %+v", pick)
	}
	// Unknown-vendor models with benchmark scores qualify even without a family label.
	unlabeled, _, err := Options(task, ps, func(string, string) (Label, bool) { return Label{}, false }, nil, nowSec(), pin)
	if err != nil || len(unlabeled) != 2 {
		t.Fatalf("unlabeled benchmark models dropped: %v %v", unlabeled, err)
	}
	if !hasHan("寫一篇中文摘要") || hasHan("write an english summary") {
		t.Fatal("hasHan detection failed")
	}
}

func TestBenchmarkEconomics(t *testing.T) {
	opts := []Option{{Class: "api", Model: "api"},
		{Class: "subscription", QuotaUnknown: true, Model: "unknown"},
		{Class: "budget", Runway: .5, Lambda: .5, Model: "hot"},
		{Class: "subscription", Runway: .8, Lambda: .2, Model: "ahead"},
		{Class: "free", Model: "free"},
		{Class: "subscription", Runway: 1, Model: "paced"},
		{Class: "budget", Runway: 2, Model: "expiring"}}
	for i := range opts {
		opts[i].BenchmarkMetric = "eng"
		opts[i].orderCost = float64(i)
	}
	for i, o := range Choose(opts, nil) {
		if o.Model != opts[len(opts)-1-i].Model {
			t.Fatalf("position %d: %+v", i, o)
		}
	}
	if got := Choose(opts, []string{"api"})[0]; got.Model != "api" {
		t.Fatalf("order ignored: %+v", got)
	}
}

func TestBenchmarkEffortChangesEligibilityAndCost(t *testing.T) {
	hookEnv(t, true)
	c := snapshotConfig(t,
		BenchmarkEntry{ID: "sonnet", Eng: new(50.0), Variants: []BenchmarkVariant{{Effort: "high", Eng: new(60.0)}}},
		BenchmarkEntry{ID: "first", Eng: new(55.0), CostPerTask: new(1.0), Variants: []BenchmarkVariant{{Effort: "high", Eng: new(61.0), CostPerTask: new(.25)}}},
		BenchmarkEntry{ID: "second", Eng: new(65.0), CostPerTask: new(.5)},
		BenchmarkEntry{ID: "third", Eng: new(58.0), CostPerTask: new(.75)})
	task := Task{Domain: "code", Tier: "mid"}
	ps := []Profile{{Name: "gateway", Class: "free", Enabled: true, Models: []string{"first", "second", "third"}}}
	for _, tc := range []struct {
		effort, model string
		floor, cost   float64
		count         int
	}{{"medium", "second", 50, .5, 3}, {"high", "first", 60, .25, 2}} {
		pin := taskPin(c, task, Request{Effort: tc.effort})
		opts, _, err := Options(task, ps, func(string, string) (Label, bool) { return Label{Family: "test"}, true }, nil, nowSec(), pin)
		if err != nil || len(opts) != tc.count {
			t.Fatalf("%s: %v %v", tc.effort, opts, err)
		}
		pin.score(c, opts, task, banditStats{}, nil)
		if pick := Choose(opts, nil)[0]; pick.Model != tc.model || pick.RulerFloor != tc.floor || pick.orderCost != tc.cost {
			t.Fatalf("%s: %+v", tc.effort, pick)
		}
	}
}

func TestBenchmarkCooldownIsPairScoped(t *testing.T) {
	hookEnv(t, true)
	c := snapshotConfig(t, BenchmarkEntry{ID: "sonnet", Eng: new(50.0)},
		BenchmarkEntry{ID: "peer", Eng: new(51.0)})
	task := Task{Domain: "code", Tier: "mid"}
	profiles := []Profile{{Name: "gw:a", Conf: "gw", Enabled: true, Models: []string{"sonnet", "peer"}},
		{Name: "gw:b", Conf: "gw", Enabled: true, Models: []string{"sonnet"}}}
	for _, hard := range []string{"aborted", "error", "empty", "timeout"} {
		ledgerAppend(Row{"id": hard, "profile": "gw", "pool": "gw:a", "model": "sonnet"})
		now := nowSec()
		complete(c, hard, "", hard)
		until := unavailableUntil("gw:a/sonnet")
		if hard == "aborted" {
			if until != 0 {
				t.Fatal("aborted route cooled down")
			}
			continue
		}
		if until < now+modelBackoff || until > nowSec()+modelBackoff || unavailableUntil("gw/sonnet") != 0 || unavailableUntil("gw:a") != 0 {
			t.Fatalf("%s: incorrect mask %g", hard, until)
		}
		check := func(ts float64, want int) {
			t.Helper()
			opts, drops, err := Options(task, profiles, func(string, string) (Label, bool) { return Label{Family: "test"}, true }, nil, ts, taskPin(c, task, Request{}))
			if err != nil || len(opts) != want || want == 2 && (!slices.Equal(drops, []string{"gw:a/sonnet: cooling down"}) || opts[0].Model != "peer" || opts[1].RouterProfile() != "gw:b" || opts[0].RulerFloor != 50) {
				t.Fatalf("%s: %v %v %v", hard, opts, drops, err)
			}
		}
		check(now, 2)
		check(until, 3)
	}
}

func TestAuditVerdictsNeverInvertQuality(t *testing.T) {
	var rows []Row
	for range 50 {
		rows = append(rows, Row{"model": "haiku", "domain": "code", "tier": "top", "outcome": "completed", "verdict": "pass", "quality": true},
			Row{"model": "opus", "domain": "code", "tier": "top", "outcome": "quality_fail", "verdict": "wrong", "quality": false})
	}
	opts := []Option{{Model: "haiku", Rank: 1, Ceiling: "small"}, {Model: "opus", Rank: 1, Ceiling: "top"}}
	scoreOptions(Config{}, opts, Task{Domain: "code", Tier: "top"}, loadBanditStats(banditRows(t, rows...)))
	if opts[0].Quality != .25 || opts[1].Quality != .75 || Choose(opts, nil)[0].Model != "opus" {
		t.Fatalf("audit altered ranking: %+v", opts)
	}
}

func TestBenchmarkCLIAndFallback(t *testing.T) {
	dispatchEnv(t)
	t.Setenv("CCMORPH_BENCHMARKS_OFF", "1")
	run := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := Main(args, strings.NewReader(""), &out, &stderr); code != 0 {
			t.Fatalf("%v: %d %s", args, code, stderr.String())
		}
		return out.String()
	}
	c := snapshotConfig(t, BenchmarkEntry{ID: "reference", Eng: new(10.0), WritingElo: new(1000.0)},
		BenchmarkEntry{ID: "gpt-6-terra", Eng: new(20.0), WritingElo: new(1100.0), CostPerTask: new(.5)})
	run("set", "--benchmarks-file", c.BenchmarksFile, "--ruler", "mid=reference", "--ruler", "code:mid=reference")
	for _, out := range []string{run("status"), run("dispatch", "--dry-run", "--explain", "--no-decider", "test")} {
		for _, want := range []string{"2026-01-02T00:00:00Z", "ruler reference ≥", "gpt-6-terra", "benchmark $/task 0.5"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %s: %s", want, out)
			}
		}
	}
	if out := run("dispatch", "--dry-run", "--json", "--no-decider", "test"); !strings.Contains(out, `"benchmarks_at": "2026-01-02T00:00:00Z"`) {
		t.Fatal(out)
	}
	run("set", "--benchmarks-file", "", "--ruler", "mid=", "--ruler", "code:mid=")
	cfg, err := LoadConfig()
	if err != nil || cfg.BenchmarksFile != "" || len(cfg.Rulers) != 0 || cfg.Profiles["gw"].Class != "free" {
		t.Fatalf("clear: %+v %v", cfg, err)
	}
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing"), ConfigPath()} {
		cfg.BenchmarksFile = path
		d, err := Resolve(cfg, Request{NoDecider: true})
		if err != nil || d.Pick == nil || d.Pick.Model != "gpt-6-terra" || d.BenchmarksAt != "" || d.Pick.ExpectedCost == 0 {
			t.Fatalf("fallback: %+v %v", d, err)
		}
	}
	fakeWorker(t, `printf '%s\n' '{"type":"result","result":"done","usage":{"input_tokens":50,"cache_read_input_tokens":100,"cache_creation_input_tokens":25,"output_tokens":10}}'`)
	run("dispatch", "--no-decider", "test")
	row := lastLedgerRow(t)
	if row["in_tok"] != 50.0 || row["out_tok"] != 10.0 || row["cache_read"] != 100.0 || row["cache_write"] != 25.0 {
		t.Fatalf("missing worker usage: %v", row)
	}
}

func TestReadBenchmarkIndexMemoizesUnchangedFileAndInvalidatesOnChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "benchmarks.json")
	writeSnap := func(at string, score float64) {
		t.Helper()
		if err := writeJSON(path, BenchmarkSnapshot{
			FetchedAt: at,
			Models:    []BenchmarkEntry{{ID: "m1", Eng: &score}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	writeSnap("2026-01-01T00:00:00Z", 50)
	first := readBenchmarkIndex(path)
	if first == nil || first.at != "2026-01-01T00:00:00Z" {
		t.Fatalf("first read = %+v", first)
	}
	second := readBenchmarkIndex(path)
	if second != first {
		t.Fatalf("expected unchanged file to reuse memoized *benchmarkIndex")
	}

	writeSnap("2026-01-02T00:00:00Z", 75)
	third := readBenchmarkIndex(path)
	if third == nil || third == first || third.at != "2026-01-02T00:00:00Z" {
		t.Fatalf("updated file must invalidate memo: got %+v", third)
	}
}
