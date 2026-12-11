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
	"testing"
	"time"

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
		_, _ = w.Write([]byte(`{"answers":{"family":{"choice":"gpt"},"tier":{"choice":"top"}}}`))
	}))
	t.Cleanup(srv.Close)
	d := &Decider{URL: srv.URL}
	profiles := []Profile{{Name: "gw", Class: "api", Models: []string{"frobnicator"}, Enabled: true}}

	labels := labeler(Config{}, profiles, d, time.Time{}, true)
	l, ok := labels("gw", "frobnicator")
	if !ok || l.Family != "frobnicator" || l.Tier != "mid" {
		t.Fatalf("read-only labeler = %+v, %v; want the ID's own words (frobnicator/mid)", l, ok)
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
	if l.Family != "gpt" || l.Tier != "top" || hits != 1 {
		t.Fatalf("routing labeler = %+v after %d decider calls; want the decider's gpt/top", l, hits)
	}
	if _, err := os.Stat(filepath.Join(routerDir(), "labels")); err != nil {
		t.Fatalf("the routing labeler did not cache the decider's answer: %v", err)
	}
	// And a status preview reads that cache without a second call.
	labels = labeler(Config{}, profiles, d, time.Time{}, true)
	if l, _ = labels("gw", "frobnicator"); l.Family != "gpt" || l.Tier != "top" || hits != 1 {
		t.Fatalf("read-only labeler = %+v after %d decider calls; want the cached gpt/top and no new call", l, hits)
	}
}

// #1212: the preview's pin must keep an explicit empty only-list distinct
// from an unset one: [] excludes every model, nil allows any.
func TestTaskPinKeepsAnEmptyOnlyListExcludingEverything(t *testing.T) {
	c := Config{Only: map[string][]string{"mid": {}}}
	if pin := taskPin(c, Task{Kind: "writing", Tier: "mid"}, Request{}); pin.Only == nil {
		t.Fatal("taskPin turned an explicit empty only-list into nil; [] must exclude every model")
	}
	if pin := taskPin(Config{}, Task{Kind: "writing", Tier: "mid"}, Request{}); pin.Only != nil {
		t.Fatalf("taskPin invented an only-list for a tier the config does not name: %q", pin.Only)
	}
	if pin := taskPin(c, Task{Kind: "writing", Tier: "mid"}, Request{Model: "sonnet"}); pin.Only != nil {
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
	d, err := Decide(Config{Kinds: defaultKinds}, Request{Prompt: "draft release notes", Kind: "writing", Tier: "mid"})
	if err != nil || d.Pick == nil {
		t.Fatalf("Decide failed: pick=%+v err=%v", d.Pick, err)
	}
	if d.Pick.Profile != "agy" || d.Pick.Pool != "agy:gemini" || d.Pick.Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("pick = %+v, want profile=agy pool=agy:gemini model=gemini-4-hydrogen-medium", d.Pick)
	}
	// --profile agy:claude pins only Claude (which is spent), returning nil pick.
	dClaude, err := Decide(Config{Kinds: defaultKinds}, Request{Prompt: "fix bug", Kind: "code", Tier: "mid", Profile: "agy:claude"})
	if err != nil {
		t.Fatalf("Decide(agy:claude): %v", err)
	}
	if dClaude.Pick != nil {
		t.Fatalf("spent agy:claude pool must not be picked: %+v", dClaude.Pick)
	}
}

func TestMultiPoolBackoffAndConfigControlArePerPool(t *testing.T) {
	claudeReset := seedMultiPoolAgy(t, 0.2, 0.2)

	// A quota refusal on agy:claude pauses ONLY agy:claude until Claude's reset;
	// agy:gemini remains available.
	c := Config{Kinds: defaultKinds}
	d := Decision{
		Task: Task{Kind: "code", Tier: "mid", Source: "given"},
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
	if code := Main([]string{"disable", "agy:claude"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("disable agy:claude exit %d: %s", code, errb.String())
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
	if pools := quotaPools(e); pools != nil {
		t.Fatalf("Claude subscription with profile-wide 5h/7d must not split, got %+v", pools)
	}
}

func TestSplitParentFlagsKeepsParentFlagWhenCacheIsEmpty(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "agy.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetProfileEnabled("agy", false); err != nil {
		t.Fatal(err)
	}
	// With no cached quota snapshot (siblings unknown), enabling agy:gemini must
	// not silently drop the parent's disabled flag.
	if err := SetProfileEnabled("agy:gemini", true); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Profiles["agy"].Disabled {
		t.Fatalf("parent agy disabled flag was silently dropped with empty quota cache: %+v", cfg.Profiles)
	}
}
