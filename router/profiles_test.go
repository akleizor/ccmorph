package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/quota"
)

// GH-848: the profile root is literal text, not a pattern — the zsh globbed a
// quoted "$_CCMORPH_DIR" so a `[` in it matched only that directory name. The
// router's own scan joined the root to "*.conf" unescaped, so on a root
// carrying a glob metacharacter filepath.Glob parses the whole path as syntax
// (an unclosed `[` is a bad pattern, and the ignored error answers nothing)
// while every cli verb lists the right files. The list must hold exactly the
// valid, non-symlinked confs whatever the root's spelling.
func TestProfileNamesSeesEveryConfUnderABracketedRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "confs[cd")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "bad-name"} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte("type=apikey\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "a.conf"), filepath.Join(root, "c.conf")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", root)
	if names := profileNames(); !slices.Equal(names, []string{"a", "b"}) {
		t.Fatalf("profileNames() under a root holding `[` = %v, want exactly [a b]", names)
	}
}

// GH-1138: since round 11 made profile.ParseConf the one strict conf syntax,
// a conf the launch refuses (a CR on any line) is refused by every Go reader.
// The launch names it; the router did not: readServed swallowed the refusal
// and Profiles skipped the profile, so `ccmorph router status` and dispatch
// showed a world smaller than the state dir held, with no row and no word
// (INTENT 8). Profiles must name it through the notes channel it already has.
func TestAProfileTheLaunchRefusesIsNamedInProfilesNotes(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	for name, body := range map[string]string{
		"good":   "type=sub\n",
		"broken": "email=a@b.c\r\n", // a CR on a line: the launch refuses this conf
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ps, notes := Profiles(Config{}, false, true, nil)
	if len(ps) != 1 || ps[0].Name != "good" {
		t.Fatalf("Profiles() = %v; want exactly the good profile", ps)
	}
	want := "skipping invalid profile 'broken' — fix broken.conf, or delete it: ccmorph rm broken"
	if !slices.Contains(notes, want) {
		t.Fatalf("notes = %q; want one naming the refused profile: %q", notes, want)
	}

	t.Run("override", func(t *testing.T) {
		override := filepath.Join(root, "broken.conf")
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", override)
		ps, notes := Profiles(Config{}, false, true, []string{"good"})
		want := "skipping invalid profile 'good' — MODEL_WINDOW_PROFILE_CONF=" + strconv.Quote(override) +
			": malformed config for 'broken'; fix that file or unset MODEL_WINDOW_PROFILE_CONF"
		if len(ps) != 0 || !slices.Equal(notes, []string{want}) {
			t.Fatalf("Profiles() = %v, %q; want no rows and %q", ps, notes, want)
		}
	})
}

// #1212: status now previews the pick, and a preview must not act. Building
// the preview's labels must neither ask the decider nor write the label cache;
// a cached label, the configured labels and the cached price book still apply.
func TestLabelerReadOnlyNeverAsksTheDeciderOrWritesTheCache(t *testing.T) {
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"tier":{"choice":"top"},"vision":{"choice":"yes"},"image_gen":{"choice":"no"}}}`))
	}))
	t.Cleanup(srv.Close)
	d := &Decider{URL: srv.URL}
	profiles := []Profile{{Name: "gw", Class: "api", Models: []string{"frobnicator"}, Enabled: true}}

	labels := labeler(Config{}, profiles, d, time.Time{}, true)
	l, ok := labels("gw", "frobnicator")
	if !ok || l.Family != "frobnicator" || l.Tier != "" {
		t.Fatalf("read-only labeler = %+v, %v; want family from ID with neutral tier (frobnicator/\"\")", l, ok)
	}
	if hits != 0 {
		t.Fatalf("the read-only labeler asked the decider %d times; status must not call it", hits)
	}
	if _, err := os.Stat(filepath.Join(routerDir(), "labels")); !os.IsNotExist(err) {
		t.Fatalf("the read-only labeler wrote its label cache (%v); status must write nothing", err)
	}

	// The same profile through the routing labeler keeps the old behaviour:
	// the decider answers a cache miss, and the answer is cached for status.
	labels = labeler(Config{}, profiles, d, time.Now().Add(5*time.Second), false)
	l, _ = labels("gw", "frobnicator")
	if l.Family != "frobnicator" || l.Tier != "top" || l.Vision == nil || !*l.Vision || hits != 1 {
		t.Fatalf("routing labeler = %+v after %d decider calls; want frobnicator/top/vision=true", l, hits)
	}
	if _, err := os.Stat(filepath.Join(routerDir(), "labels")); err != nil {
		t.Fatalf("the routing labeler did not cache the decider's answer: %v", err)
	}
	// And a status preview reads that cache without a second call.
	labels = labeler(Config{}, profiles, d, time.Time{}, true)
	if l, _ = labels("gw", "frobnicator"); l.Family != "frobnicator" || l.Tier != "top" || l.Vision == nil || !*l.Vision || hits != 1 {
		t.Fatalf("read-only labeler = %+v after %d decider calls; want the cached frobnicator/top and no new call", l, hits)
	}
}

// #1212: the preview's pin must keep an explicit empty only-list distinct
// from an unset one: [] excludes every model, nil allows any.
func TestTaskPinKeepsAnEmptyOnlyListExcludingEverything(t *testing.T) {
	c := Config{Only: map[string][]string{"mid": {}}}
	if pin := taskPin(c, Task{Domain: "writing", Tier: "mid"}, Request{}); pin.Only == nil {
		t.Fatal("taskPin turned an explicit empty only-list into nil; [] must exclude every model")
	}
	if pin := taskPin(Config{}, Task{Domain: "writing", Tier: "mid"}, Request{}); pin.Only != nil {
		t.Fatalf("taskPin invented an only-list for a tier the config does not name: %q", pin.Only)
	}
	if pin := taskPin(c, Task{Domain: "writing", Tier: "mid"}, Request{Model: "sonnet"}); pin.Only != nil {
		t.Fatalf("taskPin applied a tier's only-list to a named model: %q", pin.Only)
	}
}

func seedMultiPoolAgy(t *testing.T, claudeUsed, geminiUsed float64) (claudeReset int64) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	// Include a stale unpooled model name to prove multi-pool splitting never
	// leaks conf-only models past a spent pool.
	conf := "type=provider\nprovider=agy\nmodel=claude-sonnet-5-5\n"
	if err := os.WriteFile(filepath.Join(root, "agy.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	now := int64(nowSec())
	claudeReset = now + 5*86400
	geminiReset := now + 2*86400
	snap := snapshot{
		ReadAt: float64(now),
		Entries: []quota.Entry{{
			Profile: "agy",
			Kind:    "agy",
			Windows: []quota.Window{
				{ID: "7d", Label: "7d Gemini Models", Used: &geminiUsed, ResetsAt: &geminiReset, Models: []string{"gemini-4-carbon-high", "gemini-4-hydrogen-medium"}},
				{ID: "7d", Label: "7d Claude and GPT models", Used: &claudeUsed, ResetsAt: &claudeReset, Models: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-medium"}},
			},
		}},
	}
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return claudeReset
}

func TestMultiPoolProviderSplitsIntoIndependentRouterProfiles(t *testing.T) {
	seedMultiPoolAgy(t, 1.0, 0.1)

	ps, _ := Profiles(Config{}, false, true, nil)
	if len(ps) != 2 {
		t.Fatalf("Profiles = %+v, want 2 split pools", ps)
	}
	if ps[0].Name != "agy:claude" || ps[0].Conf != "agy" || ps[1].Name != "agy:gemini" || ps[1].Conf != "agy" {
		t.Fatalf("split pool identities = %q(%q), %q(%q); want agy:claude(agy), agy:gemini(agy)",
			ps[0].Name, ps[0].Conf, ps[1].Name, ps[1].Conf)
	}
	// Stale unpooled conf model "claude-sonnet-5-5" must not leak into either pool.
	for _, p := range ps {
		if slices.Contains(p.Models, "claude-sonnet-5-5") {
			t.Fatalf("pool %s leaked unpooled conf model claude-sonnet-5-5: %v", p.Name, p.Models)
		}
	}
	// Claude pool is 100% spent, Gemini pool is healthy: writing/mid picks agy:gemini
	// while executing against the underlying conf profile "agy".
	d, err := Resolve(Config{}, Request{Prompt: "draft release notes", Domain: "writing"})
	if err != nil || d.Pick == nil {
		t.Fatalf("Decide failed: pick=%+v err=%v", d.Pick, err)
	}
	if d.Pick.Profile != "agy" || d.Pick.Pool != "agy:gemini" || d.Pick.Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("pick = %+v, want profile=agy pool=agy:gemini model=gemini-4-hydrogen-medium", d.Pick)
	}
	// --profile agy:claude pins only Claude (which is spent), returning nil pick.
	dClaude, err := Resolve(Config{}, Request{Prompt: "fix bug", Domain: "code", Tier: "mid", Profile: "agy:claude"})
	if err != nil {
		t.Fatalf("Resolve(agy:claude): %v", err)
	}
	if dClaude.Pick != nil {
		t.Fatalf("spent agy:claude pool must not be picked: %+v", dClaude.Pick)
	}
}

func TestMultiPoolBackoffAndConfigControlArePerPool(t *testing.T) {
	claudeReset := seedMultiPoolAgy(t, 1.0, 0.2)

	// A quota refusal on agy:claude pauses ONLY agy:claude until Claude's
	// spent window resets; agy:gemini remains available.
	c := Config{}
	d := Decision{
		Task: Task{Domain: "code", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: "agy", Pool: "agy:claude", Model: "claude-sonnet-5-5-medium", Family: "claude", Effort: "medium"},
	}
	reserve("job-claude", d, "fix auth", nil)
	hint := complete(c, "job-claude", "", "quota")
	if !strings.Contains(hint, "agy:claude unavailable") {
		t.Fatalf("complete hint = %q, want agy:claude unavailable", hint)
	}
	if u := unavailableUntil("agy:claude"); int64(u) != claudeReset {
		t.Fatalf("agy:claude unavailableUntil = %v, want %d", u, claudeReset)
	}
	if u := unavailableUntil("agy:gemini"); u != 0 {
		t.Fatalf("agy:gemini must stay available after agy:claude quota hit, got %v", u)
	}
	if u := unavailableUntil("agy"); u != 0 {
		t.Fatalf("parent agy must stay available after agy:claude quota hit, got %v", u)
	}

	// Per-pool CLI controls: disable agy:claude, keep agy:gemini enabled; then
	// disable parent agy and re-enable agy:gemini (pushing disabled onto agy:claude).
	var out, errb bytes.Buffer
	if code := Main([]string{"off", "agy:claude"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("off agy:claude exit %d: %s", code, errb.String())
	}
	if code := Main([]string{"set", "agy:gemini", "--reserved"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("set agy:gemini --reserved exit %d: %s", code, errb.String())
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := Profiles(cfg, false, true, nil)
	if ps[0].Name != "agy:claude" || ps[0].Enabled || ps[0].Reserved {
		t.Fatalf("agy:claude state = %+v, want disabled and not reserved", ps[0])
	}
	if ps[1].Name != "agy:gemini" || !ps[1].Enabled || !ps[1].Reserved {
		t.Fatalf("agy:gemini state = %+v, want enabled and reserved", ps[1])
	}

	// Parent disable + enable one child splits parent flag onto the sibling pool.
	if err := SetProfileEnabled("agy", false); err != nil {
		t.Fatal(err)
	}
	if err := SetProfileEnabled("agy:gemini", true); err != nil {
		t.Fatal(err)
	}
	cfg, _ = LoadConfig()
	ps, _ = Profiles(cfg, false, true, nil)
	if ps[0].Name != "agy:claude" || ps[0].Enabled {
		t.Fatalf("agy:claude should remain disabled after enabling agy:gemini: %+v", ps[0])
	}
	if ps[1].Name != "agy:gemini" || !ps[1].Enabled || ps[1].Reserved {
		t.Fatalf("agy:gemini should be enabled and unreserved: %+v", ps[1])
	}

	// Status table prints both pools as separate rows.
	out.Reset()
	errb.Reset()
	if code := status(&out, &errb); code != 0 {
		t.Fatalf("status exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "agy:claude") || !strings.Contains(out.String(), "agy:gemini") {
		t.Fatalf("status must list both pools separately:\n%s", out.String())
	}
}

func TestSinglePoolClaudeSubscriptionDoesNotSplit(t *testing.T) {
	now := 1000.0
	used := 0.2
	reset := int64(now) + 3600
	e := quota.Entry{
		Profile: "work",
		Kind:    "sub",
		Windows: []quota.Window{
			{ID: "5h", Label: "5h", Used: &used, ResetsAt: &reset},
			{ID: "7d", Label: "7d", Used: &used, ResetsAt: &reset},
			{ID: "7d_opus", Label: "7d Opus", Used: &used, ResetsAt: &reset, Models: []string{"opus"}},
		},
	}
	if pools := assignStableSlugs(extractPoolGroups(e), nil); pools != nil {
		t.Fatalf("Claude subscription with profile-wide 5h/7d must not split, got %+v", pools)
	}
}

func TestSplitParentFlagsRefusesWhenSiblingsAreUnknown(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "agy.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetProfileEnabled("agy", false); err != nil {
		t.Fatal(err)
	}
	// With neither pools.json nor cached quota snapshot (siblings unknown),
	// enabling agy:gemini must return an error and keep the parent's disabled flag.
	if err := SetProfileEnabled("agy:gemini", true); err == nil {
		t.Fatal("expected error clearing parent disabled flag with unknown sibling pools, got nil")
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Profiles["agy"].Disabled {
		t.Fatalf("parent agy disabled flag was silently dropped with empty quota cache: %+v", cfg.Profiles)
	}
}

func TestPoolRegistryFailClosedAcrossColdErroredAndRelabelledReadings(t *testing.T) {
	seedMultiPoolAgy(t, 0.2, 0.2)
	// Seed pools.json by reading the initial healthy multi-pool snapshot.
	if _, _ = Profiles(Config{}, false, true, nil); !hasPoolRegistry() {
		t.Fatal("expected pools.json to be written after a healthy multi-pool reading")
	}
	reserved := true
	if err := SetProfileSettings("agy:claude", nil, &reserved); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}

	// (a) Cold / deleted quota.json: must still emit agy:claude (reserved) and agy:gemini.
	if err := os.Remove(filepath.Join(routerDir(), "quota.json")); err != nil {
		t.Fatal(err)
	}
	ps, _ := Profiles(cfg, false, true, nil)
	if len(ps) != 2 || ps[0].Name != "agy:claude" || !ps[0].Reserved || ps[1].Name != "agy:gemini" || ps[1].Reserved {
		t.Fatalf("cold cache leaked or lost pools: %+v", ps)
	}
	if len(ps[0].Windows) != 0 || len(ps[1].Windows) != 0 {
		t.Fatalf("cold cache must have unknown quota windows, got %+v", ps)
	}

	// (b) Errored reading: must keep split pools and reserved flag.
	now := int64(nowSec())
	errSnap, _ := json.Marshal(snapshot{
		ReadAt:  float64(now),
		Entries: []quota.Entry{{Profile: "agy", Kind: "agy", Error: "503 upstream down"}},
	})
	if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), errSnap, 0o600); err != nil {
		t.Fatal(err)
	}
	ps, notes := Profiles(cfg, false, true, nil)
	if len(ps) != 2 || ps[0].Name != "agy:claude" || !ps[0].Reserved || ps[1].Name != "agy:gemini" {
		t.Fatalf("errored reading broke fail-closed pools: %+v", ps)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "503 upstream down") {
		t.Fatalf("expected error note, got %v", notes)
	}

	// (c) Upstream label rename: model overlap preserves slug "claude" and its reserved flag.
	u1, u2 := 0.3, 0.1
	r1, r2 := now+4*86400, now+2*86400
	relabelSnap, _ := json.Marshal(snapshot{
		ReadAt: float64(now),
		Entries: []quota.Entry{{
			Profile: "agy",
			Kind:    "agy",
			Windows: []quota.Window{
				{ID: "7d", Label: "7d Vertex Pro", Used: &u2, ResetsAt: &r2, Models: []string{"gemini-4-carbon-high", "gemini-4-hydrogen-medium"}},
				{ID: "7d", Label: "7d Anthropic Tier", Used: &u1, ResetsAt: &r1, Models: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-medium"}},
			},
		}},
	})
	if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), relabelSnap, 0o600); err != nil {
		t.Fatal(err)
	}
	ps, _ = Profiles(cfg, false, true, nil)
	if len(ps) != 2 || ps[0].Name != "agy:claude" || !ps[0].Reserved || len(ps[0].Windows) != 1 {
		t.Fatalf("label rename detached agy:claude or lost windows: %+v", ps)
	}
	if ps[1].Name != "agy:gemini" || ps[1].Reserved || len(ps[1].Windows) != 1 {
		t.Fatalf("label rename detached agy:gemini: %+v", ps)
	}

	// (d) Even if pools.json and quota.json are both missing, router.json's agy:claude
	// still fails closed and never falls back to an unsplit unprotected agy row.
	_ = os.Remove(poolsPath())
	_ = os.Remove(filepath.Join(routerDir(), "quota.json"))
	ps, _ = Profiles(cfg, false, true, nil)
	if len(ps) != 1 || ps[0].Name != "agy:claude" || !ps[0].Reserved {
		t.Fatalf("router.json-only pool must fail closed without emitting unsplit agy: %+v", ps)
	}
}

func TestScopedSweepPerProfileMergeAndNonBlockingStatus(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	for name, body := range map[string]string{
		"codex": "type=provider\nprovider=codex\n",
		"off":   "type=sub\n",
		"gw":    "type=apikey\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Profiles: map[string]ProfileConfig{
		"codex": {Class: "subscription"},
		"off":   {Class: "subscription", Disabled: true},
		"gw":    {Class: "free"},
	}}
	// Save router.json so status() reads the same config.
	if err := writeJSON(ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}

	// Routine sweep polls ONLY enabled subscription/budget confs ("codex");
	// explicit --refresh includes disabled subscription/budget confs too.
	if got := sweepTargets(cfg, nil, []string{"codex", "off", "gw"}, false); !slices.Equal(got, []string{"codex"}) {
		t.Fatalf("routine sweepTargets = %v, want [codex]", got)
	}
	if got := sweepTargets(cfg, nil, []string{"codex", "off", "gw"}, true); !slices.Equal(got, []string{"codex", "off"}) {
		t.Fatalf("refresh sweepTargets = %v, want [codex off]", got)
	}

	// Seed a stale expired window in quota.json.
	old := int64(nowSec()) - 3600
	expiredReset := int64(nowSec()) - 60
	used := 0.9
	snap := snapshot{
		ReadAt: float64(old),
		Entries: []quota.Entry{{
			Profile: "codex",
			Kind:    "codex",
			ReadAt:  &old,
			Windows: []quota.Window{{ID: "5h", Label: "5h", Used: &used, ResetsAt: &expiredReset}},
		}},
	}
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snap); err != nil {
		t.Fatal(err)
	}

	syncCalls, bgCalls := 0, 0
	QuotaInput = func(names []string) string { syncCalls++; return "" }
	t.Cleanup(func() { QuotaInput = nil })
	prevSpawn := spawnRefresh
	spawnRefresh = func() { bgCalls++ }
	t.Cleanup(func() { spawnRefresh = prevSpawn })

	// status() must never block on a synchronous sweep, must trigger background
	// refresh on stale data, and must not roll an expired stale window to 0% used.
	var out, errb bytes.Buffer
	if code := status(&out, &errb); code != 0 {
		t.Fatalf("status exit %d: %s", code, errb.String())
	}
	if syncCalls != 0 {
		t.Fatalf("status ran %d synchronous sweeps, want 0", syncCalls)
	}
	if bgCalls != 1 {
		t.Fatalf("status triggered %d background refreshes on stale snapshot, want 1", bgCalls)
	}
	ps, _ := Profiles(cfg, false, true, []string{"codex"})
	if len(ps) != 1 || len(ps[0].Windows) != 0 {
		t.Fatalf("stale expired window must not roll over to 0%% free quota: %+v", ps)
	}

	// A recent refresh attempt (LastAttemptAt within quotaTTL) suppresses
	// repeated background refresh storms even while preserved data stays stale.
	bgCalls = 0
	snap.LastAttemptAt = nowSec()
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snap); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := status(&out, &errb); code != 0 {
		t.Fatalf("status exit %d: %s", code, errb.String())
	}
	if bgCalls != 0 {
		t.Fatalf("recent LastAttemptAt must suppress refresh storm, got %d spawns", bgCalls)
	}
}

func TestPoolRegistryFormatMatchesZshCompletionAndResetIgnoresUnrelatedWindows(t *testing.T) {
	seedMultiPoolAgy(t, 0.2, 0.2)
	_, _ = Profiles(Config{}, false, true, nil)
	raw, err := os.ReadFile(poolsPath())
	if err != nil {
		t.Fatal(err)
	}
	// Lock producer format to share/zsh/site-functions/_ccmorph's zero-subprocess parser.
	for _, want := range []string{"\n  \"agy:claude\": {", "\n  \"agy:gemini\": {"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("pools.json missing completion line %q:\n%s", want, string(raw))
		}
	}

	// spentQuotaReset must respect drawsOn: a spent 7d_opus window must not
	// pause sonnet when sonnet's own 5h window is not spent.
	now := 1000.0
	p := Profile{
		Name: "sub", Class: "subscription",
		Windows: []Window{
			{Name: "5h", Used: 0.4, ResetsAt: now + 3600, Length: 5 * 3600},
			{Name: "7d_opus", Used: 1.0, ResetsAt: now + 7*86400, Length: 7 * 86400, Models: []string{"opus"}},
		},
	}
	if got, spent := spentQuotaReset(p, "sonnet", now); spent {
		t.Fatalf("sonnet spentQuotaReset = (%v, true), want false (must ignore 7d_opus)", got)
	}
	if got, spent := spentQuotaReset(p, "opus", now); !spent || got != now+7*86400 {
		t.Fatalf("opus spentQuotaReset = (%v, %v), want (%v, true)", got, spent, now+7*86400)
	}
}

func TestMultiPoolValidationReportAndBackoffWindows(t *testing.T) {
	seedMultiPoolAgy(t, 0.2, 0.2)
	// Populate pools.json.
	_, _ = Profiles(Config{}, false, true, nil)

	// (1) Named pool + mismatched model is rejected by Decide.
	if _, err := Resolve(Config{}, Request{
		Prompt: "fix", Domain: "code", Tier: "mid", Profile: "agy:claude", Model: "gemini-4-carbon-high",
	}); err == nil || !strings.Contains(err.Error(), "does not belong to pool") {
		t.Fatalf("expected pool/model mismatch error, got %v", err)
	}

	// (2) report counts calls by pool (including legacy rows without pool via model lookup)
	// and detects reserved pool taking calls.
	reserved := true
	if err := SetProfileSettings("agy:claude", nil, &reserved); err != nil {
		t.Fatal(err)
	}
	dGemini := Decision{
		Task: Task{Domain: "writing", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: "agy", Pool: "agy:gemini", Model: "gemini-4-hydrogen-medium", Family: "gemini", Effort: "medium"},
	}
	reserve("job-g", dGemini, "draft", nil)
	// Legacy row with no pool field, matched to reserved agy:claude via pools.json model lookup.
	dClaudeLegacy := Decision{
		Task: Task{Domain: "code", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: "agy", Model: "claude-sonnet-5-5-medium", Family: "claude", Effort: "medium"},
	}
	reserve("job-c", dClaudeLegacy, "fix", nil)
	var out, errb bytes.Buffer
	code := report([]string{"--since", "24h"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected report failure on reserved agy:claude taking calls, got exit 0:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "reserved profile agy:claude took calls") {
		t.Fatalf("expected reserved agy:claude violation in report:\n%s", out.String())
	}
	if strings.Contains(out.String(), "agy:gemini took no calls") {
		t.Fatalf("report miscounted agy:gemini calls:\n%s", out.String())
	}

	// (3) Auth refusal backs off for modelBackoff (15m), not a multi-day 7d reset;
	// quota refusal picks the spent window (Used >= 1), not a non-spent tighter-pace window.
	now := int64(nowSec())
	uSpent, uPartial := 1.0, 0.8
	spentReset, partialReset := now+5*3600, now+7*86400
	snap, _ := json.Marshal(snapshot{
		ReadAt: float64(now),
		Entries: []quota.Entry{{
			Profile: "agy",
			Kind:    "agy",
			Windows: []quota.Window{
				{ID: "5h", Label: "5h Claude and GPT models", Used: &uSpent, ResetsAt: &spentReset, Models: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-medium"}},
				{ID: "7d", Label: "7d Claude and GPT models", Used: &uPartial, ResetsAt: &partialReset, Models: []string{"claude-opus-5-5-high", "claude-sonnet-5-5-medium"}},
				{ID: "7d", Label: "7d Gemini Models", Used: &uPartial, ResetsAt: &partialReset, Models: []string{"gemini-4-carbon-high", "gemini-4-hydrogen-medium"}},
			},
		}},
	})
	if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), snap, 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{}
	dAuth := Decision{
		Task: Task{Domain: "writing", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: "agy", Pool: "agy:gemini", Model: "gemini-4-hydrogen-medium", Family: "gemini", Effort: "medium"},
	}
	reserve("job-auth", dAuth, "draft", nil)
	complete(c, "job-auth", "", "auth")
	if u := unavailableUntil("agy"); u <= float64(now) || u > float64(now+modelBackoff+10) {
		t.Fatalf("auth refusal backed off base 'agy' until %v (now=%d), want ~15m not 7d reset %d", u, now, partialReset)
	}

	dQuota := Decision{
		Task: Task{Domain: "code", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: "agy", Pool: "agy:claude", Model: "claude-sonnet-5-5-medium", Family: "claude", Effort: "medium"},
	}
	reserve("job-quota", dQuota, "fix", nil)
	complete(c, "job-quota", "", "quota")
	if u := unavailableUntil("agy:claude"); int64(u) != spentReset {
		t.Fatalf("quota refusal picked reset %v, want spent 5h reset %d (not 7d %d)", u, spentReset, partialReset)
	}
}

func TestLabelerPrecedenceCanonicalFallbackAndCacheHygiene(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	// Profile conf declares an alias slot for m-alias (sonnet -> mid).
	conf := "env.ANTHROPIC_DEFAULT_SONNET_MODEL=m-alias\n"
	if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a legacy cache entry WITHOUT Source for m-legacy: must be treated as a miss and re-judged once.
	legacySum := labelCachePath("m-legacy")
	if err := writeJSON(legacySum, Label{Family: "qwen", Tier: "small"}); err != nil {
		t.Fatal(err)
	}

	var judged []string
	failNext := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			State map[string]string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		judged = append(judged, body.State["model"])
		if failNext {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"tier":{"choice":"mid"},"vision":{"choice":"yes"},"image_gen":{"choice":"no"}}}`))
	}))
	t.Cleanup(srv.Close)
	d := &Decider{URL: srv.URL}

	cfg := Config{Labels: map[string]Label{
		"gemini-4-carbon": {Family: "gemini", Tier: "top"},
	}}
	ps := []Profile{{
		Name: "gw", Class: "api", Enabled: true,
		Models: []string{"gemini-4-carbon-medium", "m-alias", "m-legacy"},
	}}
	labels := labeler(cfg, ps, d, time.Now().Add(5*time.Second), false)

	// Priority 1: effort variant inherits canonical base router.json label without calling judge.
	lCfg, _ := labels("gw", "gemini-4-carbon-medium")
	if lCfg.Family != "gemini" || lCfg.Tier != "top" || lCfg.Source != "config" {
		t.Fatalf("canonical config label = %+v, want gemini/top/config", lCfg)
	}
	// Priority 2: profile alias slot sets ceiling without calling judge.
	lAlias, _ := labels("gw", "m-alias")
	if lAlias.Tier != "mid" || lAlias.Source != "alias" {
		t.Fatalf("alias slot label = %+v, want mid/alias", lAlias)
	}
	// Priority 3: legacy sourceless cache entry is re-judged and replaced with Source="decider" + Vision.
	lLeg, _ := labels("gw", "m-legacy")
	if lLeg.Family != "m" || lLeg.Tier != "mid" || lLeg.Source != "decider" || lLeg.Vision == nil || !*lLeg.Vision || lLeg.imageOnly() {
		t.Fatalf("re-judged legacy label = %+v, want m/mid/decider/vision=true/image_gen=false", lLeg)
	}
	if !slices.Equal(judged, []string{"m-legacy"}) {
		t.Fatalf("judge calls = %v, want only [m-legacy]", judged)
	}

	// Priority 4: failed judge call returns neutral Tier="" and MUST NOT write a poisoned cache file.
	failNext = true
	psFail := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{"m-unseen"}}}
	labelsFail := labeler(Config{}, psFail, d, time.Now().Add(5*time.Second), false)
	lFail, _ := labelsFail("gw", "m-unseen")
	if lFail.Tier != "" || lFail.Source != "" {
		t.Fatalf("failed judge label = %+v, want neutral empty Tier/Source", lFail)
	}
	if _, err := os.Stat(labelCachePath("m-unseen")); !os.IsNotExist(err) {
		t.Fatalf("failed judge call wrote poisoned cache file: %v", err)
	}

	// Single-model default conf (all four alias slots pinned to one model) carries no
	// tier signal and must fall through to the judge instead of claiming Ceiling="top".
	singleConf := "env.ANTHROPIC_DEFAULT_FABLE_MODEL=m-single\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=m-single\nenv.ANTHROPIC_DEFAULT_SONNET_MODEL=m-single\nenv.ANTHROPIC_DEFAULT_HAIKU_MODEL=m-single\n"
	if err := os.WriteFile(filepath.Join(root, "single.conf"), []byte(singleConf), 0o600); err != nil {
		t.Fatal(err)
	}
	failNext = false
	psSingle := []Profile{{Name: "single", Class: "free", Enabled: true, Models: []string{"m-single"}}}
	labelsSingle := labeler(Config{}, psSingle, d, time.Now().Add(5*time.Second), false)
	lSingle, _ := labelsSingle("single", "m-single")
	if lSingle.Source != "decider" || lSingle.Tier != "mid" {
		t.Fatalf("all-slots-same conf wrongly claimed alias tier: %+v", lSingle)
	}
}

// router.json labels must be able to clear a false-positive decider image_gen
// (and vision) answer. A model the decider called image_gen-only was
// permanently dropped from routing because the override merged with OR.
func TestRouterJSONLabelOverrideClearsFalseDeciderCapabilities(t *testing.T) {
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	writeConfig := func(t *testing.T, body string) Config {
		t.Helper()
		if err := os.WriteFile(ConfigPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	newDecider := func(t *testing.T, answer func(model string) string, calls *atomic.Int32) *Decider {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var body struct {
				State map[string]string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(answer(body.State["model"])))
		}))
		t.Cleanup(srv.Close)
		return &Decider{URL: srv.URL}
	}

	t.Run("uncached false positive cleared on first label", func(t *testing.T) {
		t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var calls atomic.Int32
		d := newDecider(t, func(string) string {
			return `{"answers":{"tier":{"choice":"small"},"vision":{"choice":"yes"},"image_gen":{"choice":"yes"}}}`
		}, &calls)
		const model = "local/muse-glimmer-1.5"
		ps := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{model}}}
		cfg := writeConfig(t, `{"labels":{"local/muse-glimmer-1.5":{"image_gen":false,"vision":false}}}`)

		labels := labeler(cfg, ps, d, time.Now().Add(5*time.Second), false)
		got, ok := labels("gw", model)
		if !ok || got.Source != "decider" || got.imageOnly() || got.Vision == nil || *got.Vision {
			t.Fatalf("uncached router.json override label = %+v, %v; want decider image_gen=false vision=false", got, ok)
		}
		if calls.Load() != 1 {
			t.Fatalf("decider calls = %d, want 1", calls.Load())
		}
		opts, dropped, err := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{})
		if err != nil || len(opts) != 1 || opts[0].Model != model {
			t.Fatalf("uncached override options = %+v dropped=%v err=%v; want [%s] routed", opts, dropped, err, model)
		}
	})

	t.Run("cached false positive cleared and routable", func(t *testing.T) {
		t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var calls atomic.Int32
		d := newDecider(t, func(string) string {
			return `{"answers":{"tier":{"choice":"small"},"vision":{"choice":"yes"},"image_gen":{"choice":"yes"}}}`
		}, &calls)
		const model = "local/muse-glimmer-1.5"
		ps := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{model}}}

		labels := labeler(Config{}, ps, d, time.Now().Add(5*time.Second), false)
		got, ok := labels("gw", model)
		if !ok || got.Source != "decider" || !got.imageOnly() || got.Vision == nil || !*got.Vision {
			t.Fatalf("decider label = %+v, %v; want decider image_gen=true vision=true", got, ok)
		}
		if calls.Load() != 1 {
			t.Fatalf("decider calls = %d, want 1", calls.Load())
		}
		if _, err := os.Stat(labelCachePath(model)); err != nil {
			t.Fatalf("decider label was not cached: %v", err)
		}
		if opts, dropped, err := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{}); err != nil || len(opts) != 0 || !slices.Contains(dropped, "gw/"+model+": image generation model only") {
			t.Fatalf("pre-override options = %+v dropped=%v err=%v; want model dropped as image generation only", opts, dropped, err)
		}

		cfg := writeConfig(t, `{"labels":{"local/muse-glimmer-1.5":{"image_gen":false,"vision":false}}}`)
		labels = labeler(cfg, ps, d, time.Now().Add(5*time.Second), false)
		got, _ = labels("gw", model)
		if got.Source != "decider" || got.imageOnly() || got.Vision == nil || *got.Vision {
			t.Fatalf("router.json override label = %+v; want cached decider with image_gen=false vision=false", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("override re-asked the decider: calls=%d want 1", calls.Load())
		}
		opts, dropped, err := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{})
		if err != nil || len(opts) != 1 || opts[0].Model != model {
			t.Fatalf("post-override options = %+v dropped=%v err=%v; want [%s] routed", opts, dropped, err, model)
		}
	})

	t.Run("canonical base override clears effort variant", func(t *testing.T) {
		t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var calls atomic.Int32
		d := newDecider(t, func(string) string {
			return `{"answers":{"tier":{"choice":"small"},"vision":{"choice":"no"},"image_gen":{"choice":"yes"}}}`
		}, &calls)
		const served = "local/muse-glimmer-1.5-high"
		ps := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{served}}}

		labels := labeler(Config{}, ps, d, time.Now().Add(5*time.Second), false)
		if got, _ := labels("gw", served); got.Source != "decider" || !got.imageOnly() {
			t.Fatalf("decider label = %+v; want decider image_gen=true", got)
		}
		cfg := writeConfig(t, `{"labels":{"local/muse-glimmer-1.5":{"image_gen":false}}}`)
		labels = labeler(cfg, ps, d, time.Now().Add(5*time.Second), false)
		if got, _ := labels("gw", served); got.Source != "decider" || got.imageOnly() {
			t.Fatalf("canonical base override label = %+v; want decider image_gen=false", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("canonical override re-asked the decider: calls=%d want 1", calls.Load())
		}
		opts, dropped, err := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{})
		if err != nil || len(opts) != 1 || opts[0].Model != served {
			t.Fatalf("canonical override options = %+v dropped=%v err=%v; want [%s] routed", opts, dropped, err, served)
		}
	})

	t.Run("unset image_gen preserves judged label and explicit true still filters", func(t *testing.T) {
		t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var calls atomic.Int32
		d := newDecider(t, func(model string) string {
			if model == "local/muse-keep" {
				return `{"answers":{"tier":{"choice":"small"},"vision":{"choice":"yes"},"image_gen":{"choice":"yes"}}}`
			}
			return `{"answers":{"tier":{"choice":"small"},"vision":{"choice":"no"},"image_gen":{"choice":"no"}}}`
		}, &calls)
		models := []string{"local/muse-keep", "local/muse-mark", "local/muse-vision"}
		ps := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: models}}
		cfg := writeConfig(t, `{"labels":{
			"local/muse-keep":{"family":"muse"},
			"local/muse-mark":{"image_gen":true},
			"local/muse-vision":{"vision":true}
		}}`)
		labels := labeler(cfg, ps, d, time.Now().Add(5*time.Second), false)
		if keep, _ := labels("gw", "local/muse-keep"); !keep.imageOnly() {
			t.Fatalf("override omitting image_gen cleared judged image_gen=true: %+v", keep)
		}
		if mark, _ := labels("gw", "local/muse-mark"); !mark.imageOnly() {
			t.Fatalf("router.json image_gen=true did not set image_gen: %+v", mark)
		}
		progPS := []Profile{{Name: "gw", Class: "api", Enabled: true, Models: []string{"local/muse-programmatic"}}}
		progCfg := Config{Labels: map[string]Label{"local/muse-programmatic": {ImageGen: new(true)}}}
		progLabels := labeler(progCfg, progPS, d, time.Now().Add(5*time.Second), false)
		if got, _ := progLabels("gw", "local/muse-programmatic"); !got.imageOnly() {
			t.Fatalf("programmatic Label{ImageGen:true} did not set image_gen: %+v", got)
		}
		if vis, _ := labels("gw", "local/muse-vision"); vis.Vision == nil || !*vis.Vision {
			t.Fatalf("router.json vision=true did not override judged vision=false: %+v", vis)
		}
		opts, dropped, err := Options(Task{Domain: "code", Tier: "small"}, ps, labels, nil, 0, Pin{})
		if err != nil || len(opts) != 1 || opts[0].Model != "local/muse-vision" {
			t.Fatalf("options = %+v dropped=%v err=%v; want only local/muse-vision", opts, dropped, err)
		}
		for _, want := range []string{
			"gw/local/muse-keep: image generation model only",
			"gw/local/muse-mark: image generation model only",
		} {
			if !slices.Contains(dropped, want) {
				t.Fatalf("dropped = %v, missing %q", dropped, want)
			}
		}
	})
}

func TestReadQuotaPreservesFreshGatewayProbeVerdictOverStaleSpend(t *testing.T) {
	root := hookEnv(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":{"message":"insufficient balance"}}`))
	}))
	t.Cleanup(srv.Close)

	if err := os.WriteFile(filepath.Join(root, "gw.conf"),
		[]byte("type=apikey\nbase_url="+srv.URL+"\nmodel=m1\napi_key=test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed a stale healthy snapshot carrying Spend (as attached by prior sweeps).
	stale := int64(nowSec() - 3600)
	yes := true
	budget := 50.0
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snapshot{
		ReadAt:        float64(stale),
		LastAttemptAt: float64(stale),
		Entries: []quota.Entry{{
			Profile: "gw",
			Kind:    "gateway",
			Checked: &yes,
			ReadAt:  &stale,
			Spend:   &quota.Spend{MonthUSD: 1.5, BudgetUSD: &budget},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Make the usage store unreadable (regular file instead of directory) so
	// spendEntry sets e.Error with e.Spend=nil while endpointProbe still records
	// Checked=false and GatewayProbeError{Status: 402}.
	usagePath := filepath.Join(filepath.Dir(routerDir()), "usage")
	if err := os.WriteFile(usagePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldInput := QuotaInput
	QuotaInput = func(names []string) string {
		return "gw\tgateway\t" + srv.URL + "\t50\ttest-key\n"
	}
	t.Cleanup(func() { QuotaInput = oldInput })

	entries, readAts, _ := readQuotaFor(Config{}, map[string]PoolRecord{}, []string{"gw"}, true, false, false)
	e := entries["gw"]
	if e.Checked == nil || *e.Checked {
		t.Fatalf("fresh gateway probe Checked=false was dropped: %+v", e)
	}
	if e.GatewayProbeError == nil || e.GatewayProbeError.Status != 402 {
		t.Fatalf("fresh GatewayProbeError(402) was dropped: %+v", e)
	}
	if readAts["gw"] <= float64(stale) {
		t.Fatalf("readAt remained stale (%v <= %v)", readAts["gw"], stale)
	}
	if e.Spend == nil || e.Spend.MonthUSD != 1.5 {
		t.Fatalf("prior Spend was lost on usage-store error: %+v", e.Spend)
	}
	if got := profileProbeError(e, !isStale(readAts["gw"], nowSec())); got == "" {
		t.Fatalf("expected profileProbeError to drop 402 gateway after fresh sweep; entry=%+v", e)
	}
}

func TestReadProfileConfMemoizesUnchangedFiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	confPath := filepath.Join(root, "memo.conf")
	if err := os.WriteFile(confPath, []byte("type=apikey\nmodel=m1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	orig := profileConfRead
	profileConfRead = func(p string) (string, map[string]string, error) {
		reads.Add(1)
		return orig(p)
	}
	t.Cleanup(func() { profileConfRead = orig })

	f1, err := readProfileConf("memo")
	if err != nil || f1["model"] != "m1" {
		t.Fatalf("first read: %v %v", f1, err)
	}
	f2, err := readProfileConf("memo")
	if err != nil || f2["model"] != "m1" {
		t.Fatalf("second read: %v %v", f2, err)
	}
	if reads.Load() != 1 {
		t.Fatalf("unchanged conf read disk %d times, want 1", reads.Load())
	}

	// Adding a sidecar invalidates the memo.
	discPath := ctxwindow.DiscoveredPath(confPath)
	if err := os.MkdirAll(filepath.Dir(discPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(discPath, []byte(`{"served":["m1","m2"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f3, err := readProfileConf("memo")
	if err != nil || !strings.Contains(f3["context_discovered"], `"m2"`) {
		t.Fatalf("sidecar add not seen: %v %v", f3, err)
	}
	if reads.Load() != 2 {
		t.Fatalf("after sidecar add reads = %d, want 2", reads.Load())
	}

	// Replacing the conf invalidates the memo.
	if err := os.WriteFile(confPath, []byte("type=apikey\nmodel=m3-longer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f4, err := readProfileConf("memo")
	if err != nil || f4["model"] != "m3-longer" {
		t.Fatalf("conf edit not seen: %v %v", f4, err)
	}
	if reads.Load() != 3 {
		t.Fatalf("after conf edit reads = %d, want 3", reads.Load())
	}

	// Deleting the conf returns an error rather than stale cached fields.
	if err := os.Remove(confPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readProfileConf("memo"); err == nil {
		t.Fatal("deleted conf unexpectedly returned cached fields")
	}
}
