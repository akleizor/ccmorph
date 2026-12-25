package router

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/modelid"
)

// The month bar borrows quota's all-unpriced answer (#301): a month whose every
// turn carried no price has no share to show, so the router carries no month
// number at all — the profile then answers like one with no reading,
// quota-unknown — never a 0% picture of a month with no spend (#776). One
// priced turn makes the share numeric as before.
func TestTheMonthWindowCarriesNoShareWhenNoTurnWasPriced(t *testing.T) {
	budget := 10.0
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).Unix()
	entry := func(monthUSD float64, turns, unpriced int) quota.Entry {
		return quota.Entry{Profile: "budget", Kind: "budget", Spend: &quota.Spend{
			MonthUSD: monthUSD, BudgetUSD: &budget, MonthTurns: turns, UnpricedTurns: unpriced}}
	}
	for _, c := range []struct {
		name  string
		entry quota.Entry
		want  []float64 // the month window's share; none is the unknown answer
	}{
		{"all turns unpriced: the bar says unknown, never 0%", entry(0, 3, 3), nil},
		{"one priced turn: the numeric share", entry(2.5, 3, 2), []float64{0.25}},
	} {
		got := windows(c.entry, float64(now))
		if len(got) != len(c.want) {
			t.Errorf("%s: windows %+v, want %v", c.name, got, c.want)
			continue
		}
		for i, w := range got {
			if w.Name != "month" || math.Abs(w.Used-c.want[i]) > 1e-9 {
				t.Errorf("%s: window %+v, want month at %v", c.name, w, c.want[i])
			}
		}
	}
}

// TestAgyDisplayOnlyWindowsDoNotPace: a measured but unattributed pool is in
// the view and paces nothing. The window is decoded from JSON beside a normal
// attributed window with the same id and future reset, so the test proves the
// mark survives a cached reading and is skipped before any reset handling; an
// empty Models list would otherwise mean every model to the router.
func TestAgyDisplayOnlyWindowsDoNotPace(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Unix()
	reset := at + 3*86400
	raw := fmt.Sprintf(`{"profile":"agy","kind":"agy","windows":[
	 {"id":"7d","label":"7d Unattributed pool","used":0.95,"resets_at":%d,"display_only":true},
	 {"id":"7d","label":"7d Claude","used":0.1,"resets_at":%d,"models":["claude-opus-5-5-high"]}]}`,
		reset, reset)
	var e quota.Entry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatalf("decode a cached reading: %v", err)
	}
	got := windows(e, float64(at))
	if len(got) != 1 || got[0].Name != "7d" ||
		!slices.Equal(got[0].Models, []string{"claude-opus-5-5-high"}) {
		t.Fatalf("windows = %+v, want only the attributed pool's window", got)
	}
	if slack := Slack(Profile{Windows: got}, float64(at), "gpt-6-sol"); slack != 0 {
		t.Fatalf("a display-only window paced an unrelated model: slack %v", slack)
	}
}

func TestRouterDiscoversAgyModelsFromMissesAndQuotaPools(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", root) // the cached reading goes to routerDir, which XDG_STATE_HOME decides: pin it, never the operator's (rule 3, as #774 pinned the proxy env)
	route := ctxwindow.RouteFingerprint(map[string]string{"type": "provider", "provider": "agy"})
	disc, _ := json.Marshal(map[string]any{
		"route":  route,
		"misses": map[string]string{"claude-alpha-high": "2026-12-10"},
	})
	conf := "type=provider\nprovider=agy\nmodel=gemini-gamma-low\ncontext_discovered=" + string(disc) + "\n"
	if err := os.WriteFile(filepath.Join(root, "agy.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	at := float64(time.Now().Unix())
	used := 0.1
	resets := int64(at) + 3*86400
	snap := snapshot{
		ReadAt: at,
		Entries: []quota.Entry{{
			Profile: "agy",
			Kind:    "agy",
			Windows: []quota.Window{{
				ID:       "7d",
				Label:    "7d Claude",
				Used:     &used,
				ResetsAt: &resets,
				Models:   []string{"claude-beta-medium"},
			}},
		}},
	}
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	ps, _ := Profiles(Config{}, false, true, []string{"agy"})
	if len(ps) != 1 {
		t.Fatalf("Profiles = %+v, want 1", ps)
	}
	for _, want := range []string{"gemini-gamma-low", "claude-alpha-high", "claude-beta-medium"} {
		if !slices.Contains(ps[0].Models, want) {
			t.Fatalf("agy models = %v, missing %q", ps[0].Models, want)
		}
	}
}

func TestSlackIsElapsedMinusUsedOfTheTightestWindow(t *testing.T) {
	now := 1000.0
	p := Profile{Windows: []Window{
		{Name: "5h", Used: 0.2, ResetsAt: now + 9000, Length: 18000},                                 // half elapsed: +30
		{Name: "7d", Used: 0.9, ResetsAt: now + 302400, Length: 604800},                              // half elapsed: -40
		{Name: "7d_opus", Used: 1, ResetsAt: now + 302400, Length: 604800, Models: []string{"opus"}}, // -50, opus only
	}}
	if got := Slack(p, now, "sonnet"); math.Abs(got+40) > 1e-9 {
		t.Fatalf("sonnet slack %v, want -40", got)
	}
	if got := Slack(p, now, "opus"); math.Abs(got+50) > 1e-9 {
		t.Fatalf("opus draws on its own spent pool: slack %v", got)
	}
	if Slack(Profile{}, now, "") != 0 {
		t.Fatal("no reading is zero slack")
	}
}

func TestChooseTakesBehindPaceThenFreeThenAheadThenPaid(t *testing.T) {
	opts := []Option{
		{Profile: "paid", Model: "m", Class: "api", Lambda: 1, Price: 10, Rank: 1},
		{Profile: "ahead", Model: "m", Class: "subscription", Runway: 0.4, Lambda: 0.6, Price: 10, Rank: 1},
		{Profile: "unread", Model: "m", Class: "subscription", QuotaUnknown: true, Lambda: 0, Price: 10, Rank: 1},
		{Profile: "behind-a", Model: "m", Class: "subscription", Runway: 1.1, Lambda: 0, Price: 10, Rank: 1},
		{Profile: "behind-b", Model: "m", Class: "subscription", Runway: 1.8, Lambda: 0, Price: 10, Rank: 1},
		{Profile: "free", Model: "m", Class: "free", Lambda: 0, Price: math.Inf(1), Rank: 1},
	}
	scoreOptions(Config{}, opts, Task{Domain: "code", Tier: "mid"}, loadBanditStats(nil))
	var got []string
	for _, o := range Choose(opts, nil) {
		got = append(got, o.Profile)
	}
	if want := "behind-b behind-a free unread ahead paid"; strings.Join(got, " ") != want {
		t.Fatalf("order %v, want %s", got, want)
	}
	if Choose(opts, []string{"x"})[0].Profile != "behind-b" {
		t.Fatal("an order naming no option changes nothing")
	}
	opts[0].Model = "x"
	if Choose(opts, []string{"x"})[0].Profile != "paid" {
		t.Fatal("the user's order comes first")
	}
}

func TestChooseTakesTheCheapestModelInsideOnePaidProfile(t *testing.T) {
	opts := []Option{
		{Profile: "gw", Model: "dear", Class: "api", Lambda: 1, Price: 10, Rank: 1},
		{Profile: "gw", Model: "cheap", Class: "api", Lambda: 1, Price: 1, Rank: 2},
		{Profile: "gw", Model: "unpriced", Class: "api", Lambda: 1, Price: math.Inf(1), Rank: 1},
	}
	scoreOptions(Config{}, opts, Task{Domain: "code", Tier: "mid"}, loadBanditStats(nil))
	if got := Choose(opts, nil)[0].Model; got != "cheap" {
		t.Fatalf("got %s", got)
	}
}

// 2026-11-25: on the free gateway every writing task went to a GPT model whose
// list price was lower than Gemini's, though writing prefers Gemini.
func TestChooseOnAFreeProfileFollowsTheKindBeforeListPrice(t *testing.T) {
	opts := []Option{
		{Profile: "gw", Model: "gpt-cheap", Class: "free", Price: 1, Rank: 3},
		{Profile: "gw", Model: "gemini-dear", Class: "free", Price: 10, Rank: 1},
		{Profile: "gw", Model: "unranked", Class: "free", Price: 0.5, Rank: 4},
	}
	if got := Choose(opts, nil)[0].Model; got != "gemini-dear" {
		t.Fatalf("got %s, want the kind's first family", got)
	}
	opts = []Option{
		{Profile: "gw", Model: "a", Class: "free", Price: 10, Rank: 4},
		{Profile: "gw", Model: "b", Class: "free", Price: 1, Rank: 4},
	}
	if got := Choose(opts, nil)[0].Model; got != "b" {
		t.Fatalf("got %s: equally ranked free options still go cheapest first", got)
	}
}

func TestOptionsDropReservedProfilesAndKeepUnrankedFamiliesOnTopTier(t *testing.T) {
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{
		{Name: "main", Class: "subscription", Models: []string{"opus"}, Reserved: true, Enabled: true},
		{Name: "gw", Class: "api", Models: []string{"claude-opus-5", "claude-opus-4", "gemini-3-pro", "gpt-6-sol"}, Enabled: true},
	}
	kinds := map[string][]string{"code": {"claude", "gpt"}}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "top"}, ps, labels, kinds, 0, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	ranks := map[string]int{}
	var got []string
	for _, o := range opts {
		got = append(got, o.Model)
		ranks[o.Model] = o.Rank
	}
	if strings.Join(got, ",") != "claude-opus-5,gemini-3-pro,gpt-6-sol" {
		t.Fatalf("options %v; dropped %v", got, dropped)
	}
	if ranks["claude-opus-5"] != 1 || ranks["gpt-6-sol"] != 2 || ranks["gemini-3-pro"] != 3 {
		t.Fatalf("ranks = %v, want claude=1 gpt=2 gemini=3", ranks)
	}
	joined := strings.Join(dropped, "\n")
	for _, want := range []string{"main: reserved", "gw/claude-opus-4: older served model"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dropped %q missing from:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "outside the kind's top two families") {
		t.Fatalf("hard top-two family filter still active:\n%s", joined)
	}
	if _, _, err := Options(Task{Domain: "nonsense", Tier: "mid"}, ps, labels, kinds, 0, Pin{}); err == nil {
		t.Fatal("an unknown kind is refused")
	}
}

func TestOnlyLimitsATierWithNoFallback(t *testing.T) {
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{{Name: "gw", Class: "api", Models: []string{"claude-haiku-5", "qwen-9-flash"}, Enabled: true}}
	opts, _, _ := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{Only: []string{"qwen-9-flash"}})
	if len(opts) != 1 || opts[0].Model != "qwen-9-flash" {
		t.Fatalf("got %+v", opts)
	}
	opts, _, _ = Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{Only: []string{}})
	if len(opts) != 0 {
		t.Fatalf("an empty only allows none: %+v", opts)
	}
}

// The tier's effort is the pick's, not a filter on the call, and inside a
// family the earlier entry of the user's order wins even when both served
// models are in it (GH-693).
func TestOptionsHonorsExplicitEffortAndOrderBeatsNewer(t *testing.T) {
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{{Name: "gw", Class: "api", Models: []string{"claude-opus-5", "claude-opus-4", "gpt-6-sol"}, Enabled: true}}
	kinds := map[string][]string{"code": {"claude", "gpt"}}
	task := Task{Domain: "code", Tier: "top"}
	base, baseDropped, err := Options(task, ps, labels, kinds, 0, Pin{})
	if err != nil {
		t.Fatalf("no effort: %v", err)
	}
	if len(base) == 0 {
		t.Fatalf("no effort: no options at all, dropped %v", baseDropped)
	}
	for _, c := range []struct {
		name       string
		pin        Pin
		want       string // models in order
		wantEffort string
	}{
		{"an explicit effort low keeps the same models and carries effort low", Pin{Effort: "low"}, "claude-opus-5,gpt-6-sol", "low"},
		{"an explicit effort medium keeps the same models and carries effort medium", Pin{Effort: "medium"}, "claude-opus-5,gpt-6-sol", "medium"},
		{"the older of two ordered models is the family's pick", Pin{Order: []string{"claude-opus-4", "claude-opus-5"}}, "claude-opus-4,gpt-6-sol", Efforts["top"]},
		{"the newer of two ordered models is the family's pick", Pin{Order: []string{"claude-opus-5", "claude-opus-4"}}, "claude-opus-5,gpt-6-sol", Efforts["top"]},
	} {
		opts, dropped, err := Options(task, ps, labels, kinds, 0, c.pin)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []string
		for _, o := range opts {
			got = append(got, o.Model)
			if o.Effort != c.wantEffort {
				t.Errorf("%s: option %s carries effort %q, want %q", c.name, o.Model, o.Effort, c.wantEffort)
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: options %v, want %s; dropped %v", c.name, got, c.want, dropped)
		}
	}
}

func TestUncoveredModelIsQuotaUnknownAndDefaultFallbackSkipsGatedKinds(t *testing.T) {
	now := 1000.0
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	// Only opus has a covering window; sonnet has none and must be QuotaUnknown.
	ps := []Profile{{
		Name: "sub", Class: "subscription", Models: []string{"sonnet"}, Enabled: true,
		Windows: []Window{{Name: "7d_opus", Used: 0.5, ResetsAt: now + 3600, Length: 7 * 86400, Models: []string{"opus"}}},
	}}
	opts, _, err := Options(Task{Domain: "code", Tier: "mid"}, ps, labels, nil, now, Pin{})
	if err != nil || len(opts) != 1 {
		t.Fatalf("Options = %+v, err=%v; want 1 option", opts, err)
	}
	if !opts[0].QuotaUnknown {
		t.Fatalf("sonnet with no covering window must have QuotaUnknown=true: %+v", opts[0])
	}

	// Without a decider or classifier, classifyTask falls back to neutral code/mid
	// instead of guessing via keyword tables.
	for _, prompt := range []string{
		"check the latest Go API for this bug",
		"Rename every file in the folder",
		"Fix the race in the scheduler",
		"寫一篇關於緩存設計嘅短文",
	} {
		got, note := classifyTask(prompt, nil, nil, 0)
		if got.Domain != "code" || got.Tier != "mid" || got.Source != "default" || note != "" {
			t.Errorf("classifyTask(%q) = %+v note=%q, want code/mid/default", prompt, got, note)
		}
	}
}

func TestHeuristicLabelDerivesFamilyStructurallyWithoutTables(t *testing.T) {
	for model, wantFamily := range map[string]string{
		"haiku":                       "claude",
		"claude-opus-5[1m]":           "claude",
		"gpt-6.1-terra":               "gpt",
		"gemini-3.5-flash-lite":       "gemini",
		"deepseek-ai/DeepSeek-V4":     "deepseek",
		"Qwen/Qwen3.8-Flash-Next-FP8": "qwen",
		"qwen4-max":                   "qwen",
		"ernie-5.0":                   "ernie",
	} {
		if got := HeuristicLabel(model); got.Family != wantFamily || got.Tier != "" {
			t.Errorf("%s: got %+v, want {Family:%s Tier:\"\"}", model, got, wantFamily)
		}
	}
}

func TestHardFailureProtocolAndJudgeFallback(t *testing.T) {
	// Claude Code prints this startup warning on every run, so it rides along
	// with any failure's stderr; its word "auth" is routine, not a refusal.
	connector := "claude.ai connectors are disabled because ANTHROPIC_API_KEY or another auth source is set and takes precedence over your claude.ai login"
	for text, want := range map[string]string{
		"API Error: 429 rate limit exceeded": "quota",
		"Error: 401 unauthorized":            "auth",
		"Error: 403 forbidden":               "auth",
		"":                                   "empty",
		"The quota module has a bug at line 3; fixed.": "",
		"API Error: 500 Post \"https://gw.example:18443/v1/messages?beta=true\": net/http: TLS handshake timeout\n" + connector: "timeout",
		"API Error: 500 Bad Gateway\n" + connector:  "",
		"API Error: 401 Unauthorized\n" + connector: "auth",
	} {
		if got := hardFailure(text, false, ""); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
	if got := hardFailure(connector, true, ""); got != "" {
		t.Errorf("a failed run whose only stderr is the routine connector warning: got %q, want empty", got)
	}
	// Unstructured error without an HTTP status code delegates to the judge when configured.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"kind":{"choice":"quota"}}}`))
	}))
	t.Cleanup(srv.Close)
	got := classifyFailure(Config{Decider: &Decider{URL: srv.URL}}, "credit balance is too low", true, "")
	if got != "quota" {
		t.Fatalf("judge failure classification = %q, want quota", got)
	}
	// Without a judge, an unstructured failure falls back to generic "error".
	if got := classifyFailure(Config{}, "credit balance is too low", true, ""); got != "error" {
		t.Fatalf("offline unstructured failure = %q, want error", got)
	}
}

// Two subscriptions, one far behind its pace: the router consumes expiring
// behind-pace quota before hammering a free gateway, and falls back to the
// free gateway once subscriptions catch up to pace.
func TestDecideSendsWorkToTheSubscriptionFurthestBehindItsPace(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	for name, conf := range map[string]string{"busy": "type=sub\n", "idle": "type=sub\n", "main": "type=sub\n"} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reset := time.Now().Add(150 * time.Minute).Unix() // half of a 5h window elapsed
	entry := func(name string, used float64) quota.Entry {
		return quota.Entry{Profile: name, Kind: "claude", Windows: []quota.Window{{ID: "5h", Used: &used, ResetsAt: &reset}}}
	}
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snapshot{ReadAt: nowSec(),
		Entries: []quota.Entry{entry("busy", 0.8), entry("idle", 0.1), entry("main", 0)}}); err != nil {
		t.Fatal(err)
	}
	c, _ := LoadConfig()
	c.Profiles = map[string]ProfileConfig{"main": {Reserved: true}}
	d, err := Decide(c, Request{Prompt: "x", Domain: "code", Tier: "mid"})
	if err != nil || d.Pick == nil {
		t.Fatalf("no pick: %v %+v", err, d)
	}
	if d.Pick.Profile != "idle" || d.Pick.Model != "sonnet" || d.Pick.Effort != "medium" {
		t.Fatalf("pick %+v", d.Pick)
	}
	if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=claude-sonnet-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.Profiles["gw"] = ProfileConfig{Class: "free"}
	// Behind-pace expiring subscription (+40% slack) is consumed ahead of free at equal quality.
	if d, _ = Decide(c, Request{Prompt: "x", Domain: "code", Tier: "mid"}); d.Pick == nil || d.Pick.Profile != "idle" {
		t.Fatalf("behind-pace subscription should consume expiring quota first: %+v", d.Pick)
	}
	// Once every subscription is ahead of pace, the free gateway takes over.
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snapshot{ReadAt: nowSec(),
		Entries: []quota.Entry{entry("busy", 0.8), entry("idle", 0.7), entry("main", 0)}}); err != nil {
		t.Fatal(err)
	}
	if d, _ = Decide(c, Request{Prompt: "x", Domain: "code", Tier: "mid"}); d.Pick == nil || d.Pick.Profile != "gw" {
		t.Fatalf("free gateway should take over when subscriptions are ahead of pace: %+v", d.Pick)
	}
}

func TestANamedProfileAndModelRunAsNamedPastEveryRoutingFilter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "boss.conf"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{Enabled: true, AdvisorOnly: []string{"fable"},
		Profiles: map[string]ProfileConfig{"boss": {Disabled: true}}}
	d, err := Decide(c, Request{Prompt: "review", Domain: "design", Profile: "boss", Model: "claude-fable-5-2"})
	if err != nil || d.Pick == nil || d.Pick.Profile != "boss" || d.Pick.Model != "claude-fable-5-2" {
		t.Fatalf("an explicit choice must run as named: %+v %v", d.Pick, err)
	}
	if _, err := Decide(c, Request{Prompt: "x", Domain: "code", Tier: "mid", Profile: "nope", Model: "m"}); err == nil {
		t.Fatal("an unknown named profile must fail loudly")
	}
}

func TestConfigLoadsOnlyDeclaredKindsAndTierCapWithoutHardcodedDefaults(t *testing.T) {
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	if err := os.WriteFile(ConfigPath(), []byte(`{"domains":{"writing":["gpt"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Domains["writing"], []string{"gpt"}) || len(c.Domains) != 1 {
		t.Fatalf("unexpected hardcoded kinds merged in: %v", c.Domains)
	}
	if len(c.TierCap) != 0 {
		t.Fatalf("unexpected hardcoded tier_cap default: %v", c.TierCap)
	}
}

func TestMechanicalTopKeepsAProfileWithoutItsFamilies(t *testing.T) {
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{{Name: "paid", Class: "api", Models: []string{"claude-opus-5"}, Enabled: true}}
	opts, dropped, err := Options(Task{Domain: "mechanical", Tier: "top"}, ps, labels, map[string][]string{"mechanical": {"qwen", "deepseek"}}, 0, Pin{})
	if err != nil || len(opts) != 1 {
		t.Fatalf("options %v, dropped %v, err %v: a top pick must not need a qwen or deepseek model", opts, dropped, err)
	}
}

// 2026-12-01: routed subagents spawn cold — prompt cache is per account and
// model, so a pick that leaves the session's own aliases writes its whole
// prefix again (measured: spawn warm rate 70% before the router, 42% after).
// A cold pick therefore compares at list price plus that write.
func TestAColdPickPaysItsPrefixWrite(t *testing.T) {
	task := Task{Domain: "code", Tier: "mid"}
	score := func(opts []Option) []Option {
		scoreOptions(Config{}, opts, task, loadBanditStats(nil))
		return Choose(opts, nil)
	}
	warm := Option{Profile: "home", Model: "warm", Class: "api", Lambda: 1, Price: 10, Rank: 1}
	cold := Option{Profile: "other", Model: "cold", Class: "api", Lambda: 1, Price: 10, Rank: 1, Cold: true}
	if got := score([]Option{cold, warm})[0]; got.Model != "warm" {
		t.Fatalf("got %s: at one price the warm route goes first", got.Model)
	}
	cold.Price = 4 // 4 × 2.25 = 9, under warm's 10
	if got := score([]Option{cold, warm})[0]; got.Model != "cold" {
		t.Fatalf("got %s: a cold route dear by less than the write still wins", got.Model)
	}
	cold.Price = 5 // 5 × 2.25 = 11.25, over warm's 10
	if got := score([]Option{cold, warm})[0]; got.Model != "warm" {
		t.Fatalf("got %s: past the write it loses again", got.Model)
	}
	sub := []Option{{Profile: "sub", Model: "m", Class: "subscription", Lambda: 0, Price: 5, Rank: 1, Cold: true}}
	scoreOptions(Config{}, sub, task, loadBanditStats(nil))
	if sub[0].CashCost != 0 {
		t.Fatalf("behind-pace subscription (lambda=0) must spend $0 cash on cold write, got %.4f", sub[0].CashCost)
	}
}

func TestMarkColdWarmsOnlyTheSessionsOwnModel(t *testing.T) {
	// aliasFor reads all three tier aliases from the process env, and the
	// launcher exports all three for every session: pin the other two, or the
	// run inherits the operator's models and calls one of them warm (#1146).
	t.Setenv(modelid.TierEnvKey("haiku"), "gpt-haiku")
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	t.Setenv(modelid.TierEnvKey("opus"), "gpt-opus")
	opts := []Option{
		{Profile: "home", Model: "claude-sonnet-5-5"},
		{Profile: "home", Model: "claude-opus-5-5"},
		{Profile: "other", Model: "claude-sonnet-5-5"},
	}
	// No reading of the session's model: its profile's aliases stand in.
	markCold("home", "", opts)
	if opts[0].Cold {
		t.Fatal("the session's own alias is warm")
	}
	if !opts[1].Cold || !opts[2].Cold {
		t.Fatalf("another model or another account is cold: %+v", opts)
	}
	// The transcript names the model the last turn ran: only that one is warm.
	markCold("home", "claude-opus-5-5", opts)
	if !opts[0].Cold || opts[1].Cold || !opts[2].Cold {
		t.Fatalf("only the model the session ran, on its own profile, is warm: %+v", opts)
	}
	markCold("", "claude-opus-5-5", opts)
	if opts[0].Cold || opts[1].Cold || opts[2].Cold {
		t.Fatal("a run with no session has no cache to miss")
	}
}

func TestSessionModelReadsTheLastAssistantTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	lines := `{"type":"user","message":{"role":"user","content":"hi"}}
{"type":"assistant","message":{"role":"assistant","model":"claude-sonnet-5-5","content":[]}}
{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := sessionModel(path); got != "claude-opus-5-5" {
		t.Fatalf("got %q, want the last turn's model", got)
	}
	// A transcript past the tail window still answers from its own end.
	pad := strings.Repeat(`{"type":"user","message":{"role":"user","content":"`+strings.Repeat("x", 2000)+`"}}`+"\n", 200)
	tail := `{"type":"assistant","message":{"role":"assistant","model":"claude-haiku-5-5","content":[]}}` + "\n"
	if err := os.WriteFile(path, []byte(pad+tail), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := sessionModel(path); got != "claude-haiku-5-5" {
		t.Fatalf("got %q, want the model past the tail window", got)
	}
	if got := sessionModel(filepath.Join(dir, "absent.jsonl")); got != "" {
		t.Fatalf("got %q, want nothing for a transcript that cannot be read", got)
	}
}

// A turn that ends in an error or refusal leaves a synthetic assistant record
// last (#1147). The session's model must stay the last real turn's: read as
// "<synthetic>", it matches no route option, and the cold-mark prices the
// session's own warm model as a cold write. Only that real model's option is
// warm.
func TestSessionModelSkipsSyntheticTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	lines := `{"type":"user","message":{"role":"user","content":"hi"}}
{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}
{"type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[]}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	got := sessionModel(path)
	if got != "claude-opus-5-5" {
		t.Fatalf("sessionModel = %q, want the last real turn's model", got)
	}
	opts := []Option{
		{Profile: "home", Model: "claude-opus-5-5"},
		{Profile: "home", Model: "claude-haiku-5-5"},
	}
	markCold("home", got, opts)
	if opts[0].Cold {
		t.Fatal("the session's own warm model is cold-marked by a synthetic tail")
	}
	if !opts[1].Cold {
		t.Fatal("another model on the profile is cold")
	}
}

// GH-1254: a spent whole-profile 5h/7d window (empty Models list) must
// disqualify every model on that profile, never offer the exhausted
// subscription ahead of a healthy profile.
func TestPoolSpentDisqualifiesWholeProfileWindow(t *testing.T) {
	now := 1000.0
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{
		{Name: "spent", Class: "subscription", Models: []string{"sonnet"}, Enabled: true,
			Windows: []Window{{Name: "5h", Used: 1.0, ResetsAt: now + 3600, Length: 18000}}},
		{Name: "healthy", Class: "api", Models: []string{"claude-sonnet-5"}, Enabled: true},
	}
	opts, dropped, err := Options(Task{Domain: "code", Tier: "mid"}, ps, labels, nil, now, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 1 || opts[0].Profile != "healthy" {
		t.Fatalf("spent subscription was not disqualified: opts=%+v dropped=%v", opts, dropped)
	}
	if !strings.Contains(strings.Join(dropped, "\n"), "spent/sonnet: its quota pool is used up") {
		t.Fatalf("missing spent reason in dropped: %v", dropped)
	}
	// An expired window no longer disqualifies.
	ps[0].Windows[0].ResetsAt = now - 10
	opts, _, err = Options(Task{Domain: "code", Tier: "mid"}, ps, labels, nil, now, Pin{})
	if err != nil || len(opts) != 2 {
		t.Fatalf("expired window wrongly disqualified: opts=%+v err=%v", opts, err)
	}
}

func TestWarmCacheIsPreferredOnFreeAndSubscriptionClasses(t *testing.T) {
	task := Task{Domain: "code", Tier: "mid"}
	for _, class := range []string{"free", "subscription"} {
		opts := []Option{
			{Profile: "other", Model: "claude-sonnet-5", Class: class, Family: "claude", Tier: "mid", Rank: 1, Cold: true},
			{Profile: "home", Model: "claude-sonnet-5", Class: class, Family: "claude", Tier: "mid", Rank: 1, Cold: false},
		}
		if got := Choose(opts, nil); got[0].Profile != "home" {
			t.Fatalf("unscored %s: cold route beat warm route: %+v", class, got)
		}
		scoreOptions(Config{}, opts, task, loadBanditStats(nil))
		if got := Choose(opts, nil); got[0].Profile != "home" {
			t.Fatalf("scored %s: cold route beat warm route: %+v", class, got)
		}
	}
}

func TestTranscriptUsageDeduplicatesStreamingBlocksAndRecordsLedgerUsage(t *testing.T) {
	hookEnv(t, true)
	path := filepath.Join(t.TempDir(), "subagent.jsonl")
	// Streaming chunks for msg_1 share an id and carry growing output_tokens;
	// only the final chunk of msg_1 counts, plus msg_2.
	lines := `{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[],"usage":{"input_tokens":100,"cache_creation_input_tokens":40000,"cache_read_input_tokens":0,"output_tokens":50}}}
{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[],"usage":{"input_tokens":100,"cache_creation_input_tokens":40000,"cache_read_input_tokens":0,"output_tokens":200}}}
{"type":"assistant","message":{"id":"msg_2","role":"assistant","content":[],"usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":40200,"output_tokens":300}}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	u := transcriptUsage(path)
	if u.In != 120 || u.CacheWrite != 40000 || u.CacheRead != 40200 || u.Out != 500 {
		t.Fatalf("transcriptUsage = %+v, want {120 40200 40000 500}", u)
	}
	// Settle via PostToolUse without usage, then attach transcript usage in SubagentStop.
	ledgerAppend(Row{"id": "r1", "tool_use_id": "tu1", "agent_id": "ag1", "profile": "gw", "model": "claude-sonnet-5", "domain": "code", "tier": "mid", "outcome": nil})
	completeWithUsage(Config{}, "tu1", "done", "", turnUsage{})
	completeWithUsage(Config{}, "ag1", "done", "", u)
	rows := readRows(ledgerPath())
	if len(rows) != 1 || rows[0]["in_tok"] != float64(120) || rows[0]["cache_write"] != float64(40000) || rows[0]["cache_read"] != float64(40200) || rows[0]["out_tok"] != float64(500) {
		t.Fatalf("ledger row did not record transcript usage: %+v", rows)
	}

	// Tail scan on a >256 KiB transcript and FIFO non-blocking guard.
	big := filepath.Join(t.TempDir(), "big.jsonl")
	pad := strings.Repeat(`{"type":"user","message":{"role":"user","content":"`+strings.Repeat("x", 1000)+`"}}`+"\n", 300)
	tail := `{"type":"assistant","message":{"role":"assistant","content":"final-answer"}}` + "\n"
	if err := os.WriteFile(big, []byte(pad+tail), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(big); got != "final-answer" {
		t.Fatalf("lastAssistant(big) = %q, want final-answer", got)
	}
	fifo := filepath.Join(t.TempDir(), "pipe.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(fifo); got != "" {
		t.Fatalf("lastAssistant(fifo) = %q, want empty", got)
	}
	if got := transcriptUsage(fifo); got != (turnUsage{}) {
		t.Fatalf("transcriptUsage(fifo) = %+v, want zero", got)
	}
}

func TestOptionsDedupeByModelLineAndMatchBakedEffortVariant(t *testing.T) {
	labels := func(_, m string) (Label, bool) { return HeuristicLabel(m), true }
	ps := []Profile{{
		Name: "agy:gemini", Conf: "agy", Class: "subscription", Enabled: true,
		Models: []string{
			"gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-high", "gemini-4-neon-xhigh",
			"gemini-4-carbon-low", "gemini-4-carbon-high",
			"claude-opus-4", "claude-opus-5", "claude-opus-5-5",
		},
	}}
	// Sibling lines in one family (gemini-4-neon and gemini-4-carbon) both survive,
	// versioned releases collapse (claude-opus-5-5 drops 4 and 5), and effort variants
	// select the exact match for Efforts[task.Tier] rather than ASCII newer().
	opts, _, err := Options(Task{Domain: "code", Tier: "top"}, ps, labels, nil, 0, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, o := range opts {
		models = append(models, o.Model)
	}
	for _, want := range []string{"gemini-4-neon-high", "gemini-4-carbon-high", "claude-opus-5-5"} {
		if !slices.Contains(models, want) {
			t.Fatalf("top options = %v, missing %q", models, want)
		}
	}
	if slices.Contains(models, "gemini-4-neon-xhigh") || slices.Contains(models, "claude-opus-5") {
		t.Fatalf("top options kept wrong variant or older release: %v", models)
	}
	// Explicit --effort xhigh selects the -xhigh variant over -high.
	optsX, _, err := Options(Task{Domain: "writing"}, ps, labels, nil, 0, Pin{Effort: "xhigh"})
	if err != nil {
		t.Fatal(err)
	}
	var modelsX []string
	for _, o := range optsX {
		modelsX = append(modelsX, o.Model)
	}
	if !slices.Contains(modelsX, "gemini-4-neon-xhigh") {
		t.Fatalf("explicit effort xhigh options = %v, want gemini-4-neon-xhigh", modelsX)
	}

	// Capabilities (vision and image_gen) are driven purely by Label fields
	// (from config or judge), never hardcoded family lists or name regexes.
	noVis := false
	yesVis := true
	capLabels := func(_, m string) (Label, bool) {
		l := HeuristicLabel(m)
		switch m {
		case "gpt-image-2.6", "gemini-imagen-4":
			l.ImageGen = true
		case "text-only-v1":
			l.Vision = &noVis
		case "ernie-5.0":
			l.Vision = &yesVis
		}
		return l, true
	}
	psImg := []Profile{{Name: "codex", Class: "subscription", Enabled: true, Models: []string{"gpt-6.2-sol", "gpt-image-2.6", "gemini-imagen-4"}}}
	codeOpts, codeDropped, err := Options(Task{Domain: "code", Tier: "top"}, psImg, capLabels, nil, 0, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(codeOpts) != 1 || codeOpts[0].Model != "gpt-6.2-sol" {
		t.Fatalf("code/top kept image-only model: opts=%+v dropped=%v", codeOpts, codeDropped)
	}
	// Vision drops explicit Vision=false and keeps Vision=true (any family) or unjudged nil.
	psVis := []Profile{{Name: "gw", Class: "free", Enabled: true, Models: []string{"text-only-v1", "ernie-5.0", "unjudged-v2"}}}
	visOpts, visDropped, err := Options(Task{Domain: "vision"}, psVis, capLabels, nil, 0, Pin{})
	if err != nil {
		t.Fatal(err)
	}
	if len(visOpts) != 2 || !strings.Contains(strings.Join(visDropped, "\n"), "text-only-v1: cannot read images") {
		t.Fatalf("vision filtering mismatch: opts=%+v dropped=%v", visOpts, visDropped)
	}
}

func TestDomainTierSemantics(t *testing.T) {
	for _, tc := range []struct {
		domain, tier, label, effort string
		valid                       bool
	}{
		{"code", "mid", "code/mid", "medium", true},
		{"mechanical", "small", "mechanical/small", "low", true},
		{"writing", "", "writing", "medium", true},
		{"vision", "", "vision", "medium", true},
		{"writing", "mid", "writing", "medium", false},
		{"code", "", "code", "", false},
		{"unknown", "", "unknown", "medium", false},
	} {
		t.Run(tc.domain+"/"+tc.tier, func(t *testing.T) {
			task := Task{Domain: tc.domain, Tier: tc.tier}
			if task.Label() != tc.label || defaultEffort(task) != tc.effort {
				t.Fatalf("label=%q effort=%q", task.Label(), defaultEffort(task))
			}
			_, _, err := Options(task, nil, nil, nil, 0, Pin{})
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t err=%v", tc.valid, err)
			}
		})
	}
}
