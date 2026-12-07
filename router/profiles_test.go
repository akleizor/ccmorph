package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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

// TestAntigravityRouterPacesByModel (#1250): the router reads the Antigravity
// coverage fields through the real snapshot decoder, paces each model only on
// a window that names it — never a Claude window on a Gemini option — and says
// which of paced, exempt or unknown every id is. Exhaustion drops a pool's own
// members; exempt and unknown are never shown as a healthy zero slack; a
// stale, partial-legacy, wildcard-legacy or missing reading says so instead of
// answering 0.0.
func TestAntigravityRouterPacesByModel(t *testing.T) {
	const exemptReason = "no usable Antigravity quota window reported"
	r5 := time.Now().Add(150 * time.Minute).Unix() // half of a 5h window elapsed
	r7 := time.Now().Add(84 * time.Hour).Unix()    // half of a 7d window elapsed
	// One profile, two pools, a spent pool, a served id no window covers, and
	// one routing candidate the listing never carried — all through the JSON
	// shape quota.Main prints and readQuota decodes.
	entry1250 := `{"profile":"gultra","kind":"antigravity","windows":[` +
		`{"id":"5h","label":"5h claude","used":0.75,"resets_at":%d,"models":["claude-sonnet-4-6"]},` +
		`{"id":"7d","label":"7d claude","used":0.75,"resets_at":%d,"models":["claude-sonnet-4-6"]},` +
		`{"id":"5h","label":"5h gemini","used":0.25,"resets_at":%d,"models":["gemini-4-carbon-high","gemini-4-hydrogen"]},` +
		`{"id":"5h","label":"5h gemini spent","used":1,"resets_at":%d,"models":["gemini-4-neon","gemini-5-boron"]}],` +
		`"read_at":null,"age_seconds":null,"stale":false,"error":"","spend":null,"balance":"",` +
		`"served_models":["claude-sonnet-4-6","gemini-4-carbon-high","gemini-4-hydrogen","gemini-4-neon","gemini-4-argon"],` +
		`"pacing_exemptions":{"gemini-4-argon":"` + exemptReason + `"}}`
	conf := "type=provider\nprovider=antigravity\n" +
		"model=gemini-4-carbon-high\n" +
		"env.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6\n" +
		"env.ANTHROPIC_DEFAULT_OPUS_MODEL=gemini-4-hydrogen\n" +
		"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=gemini-4-neon\n" +
		"env.ANTHROPIC_DEFAULT_FABLE_MODEL=gemini-5-boron\n"
	home := func(t *testing.T) string {
		t.Helper()
		root, state := t.TempDir(), t.TempDir()
		t.Setenv("CCMORPH_STATE_DIR", root)
		t.Setenv("XDG_STATE_HOME", state)
		if err := os.WriteFile(filepath.Join(root, "gultra.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		return root
	}
	snapshot := func(t *testing.T, readAt float64, body string) {
		t.Helper()
		if err := os.MkdirAll(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := `{"read_at":` + strconv.FormatFloat(readAt, 'f', -1, 64) + `,"entries":[` + body + `]}`
		if err := os.WriteFile(filepath.Join(routerDir(), "quota.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := func(t *testing.T) (Profile, bool) {
		t.Helper()
		ps, _ := Profiles(Config{}, false, true, nil)
		for _, p := range ps {
			if p.Name == "gultra" {
				return p, true
			}
		}
		return Profile{}, false
	}

	t.Run("decode-verdicts-and-status", func(t *testing.T) {
		home(t)
		snapshot(t, nowSec(), fmt.Sprintf(entry1250, r5, r7, r5, r5))
		p, ok := profile(t)
		if !ok || !p.Antigravity || p.Class != "subscription" {
			t.Fatalf("profile %+v", p)
		}
		if len(p.Windows) != 4 {
			t.Fatalf("all four named windows convert: %+v", p.Windows)
		}
		carbon := ModelPacing(p, "gemini-4-carbon-high", nowSec())
		if carbon.Status != QuotaPaced || !slices.Equal(carbon.Windows, []string{"5h"}) || carbon.Stale {
			t.Fatalf("carbon: %+v", carbon)
		}
		// Elapsed 50% and used 25%: +25 points for the Gemini pool, drifting
		// a hair as the clock moves.
		if carbon.Slack < 24.9 || carbon.Slack > 25.5 {
			t.Fatalf("gemini slack %f, want just past +25", carbon.Slack)
		}
		claude := ModelPacing(p, "claude-sonnet-4-6", nowSec())
		if claude.Status != QuotaPaced || !slices.Equal(claude.Windows, []string{"5h", "7d"}) || claude.Slack > -24.9 || claude.Slack < -25.1 {
			t.Fatalf("claude: %+v", claude)
		}
		neon := ModelPacing(p, "gemini-4-neon", nowSec())
		if neon.Status != QuotaPaced {
			t.Fatalf("neon is paced by its own (spent) pool: %+v", neon)
		}
		argon := ModelPacing(p, "gemini-4-argon", nowSec())
		if argon.Status != QuotaExempt || argon.Reason != exemptReason {
			t.Fatalf("argon: %+v", argon)
		}
		boron := ModelPacing(p, "gemini-5-boron", nowSec())
		if boron.Status != QuotaUnknown || poolSpent(p, "gemini-5-boron", nowSec()) {
			t.Fatalf("boron: %+v", boron)
		}
		var out bytes.Buffer
		if rc := status(&out, &out); rc != 0 {
			t.Fatalf("status rc %d", rc)
		}
		text := out.String()
		for _, want := range []string{
			fmt.Sprintf("%-28s paced 5h slack ", "gemini-4-carbon-high"),
			fmt.Sprintf("%-28s paced 5h,7d slack ", "claude-sonnet-4-6"),
			fmt.Sprintf("%-28s exempt %s", "gemini-4-argon", exemptReason),
			fmt.Sprintf("%-28s unknown", "gemini-5-boron"),
			fmt.Sprintf("%-28s paced", "gemini-4-neon"),
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("status missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("options-pace-per-model-and-exhaustion", func(t *testing.T) {
		home(t)
		snapshot(t, nowSec(), fmt.Sprintf(entry1250, r5, r7, r5, r5))
		p, _ := profile(t)
		now := float64(r5 - 150*60) // exact window starts
		labels := func(_, m string) (Label, bool) {
			l := map[string]Label{
				"gemini-4-carbon-high": {Family: "gemini", Tier: "mid"},
				"gemini-4-hydrogen":    {Family: "gemini", Tier: "mid"},
				"gemini-4-neon":        {Family: "gemini", Tier: "mid"},
				"claude-sonnet-4-6":    {Family: "claude", Tier: "mid"},
			}[m]
			return l, l.Family != ""
		}
		opts, dropped, err := Options(Task{Kind: "code", Tier: "mid"}, []Profile{p}, labels,
			map[string][]string{"code": {"claude", "gemini"}}, now, Pin{})
		if err != nil {
			t.Fatal(err)
		}
		byModel := map[string]Option{}
		for _, o := range opts {
			byModel[o.Model] = o
		}
		// The spent Gemini pool drops only its own member; the newest
		// remaining Gemini and the Claude each stay, each paced by its pool.
		if len(opts) != 2 || byModel["gemini-4-hydrogen"].Model == "" || byModel["claude-sonnet-4-6"].Model == "" {
			t.Fatalf("opts %+v dropped %v", opts, dropped)
		}
		if !slices.Contains(dropped, "gultra/gemini-4-neon: its quota pool is used up") {
			t.Fatalf("spent pool must drop its own member: %v", dropped)
		}
		for _, d := range dropped {
			if strings.Contains(d, "quota pool") && !strings.Contains(d, "gemini-4-neon") {
				t.Fatalf("exhaustion dropped a foreign member: %v", dropped)
			}
		}
		// Elapsed 50% both: used 25% → +25, used 75% → -25, exactly.
		if byModel["gemini-4-hydrogen"].Slack != 25.0 || byModel["claude-sonnet-4-6"].Slack != -25.0 {
			t.Fatalf("slack %+v", opts)
		}
		h := byModel["gemini-4-hydrogen"]
		if h.QuotaStatus != QuotaPaced || !slices.Equal(h.QuotaWindows, []string{"5h"}) || h.QuotaUnknown {
			t.Fatalf("hydrogen verdict %+v", h)
		}
		c := byModel["claude-sonnet-4-6"]
		if c.QuotaStatus != QuotaPaced || !slices.Equal(c.QuotaWindows, []string{"5h", "7d"}) {
			t.Fatalf("claude verdict %+v", c)
		}
	})

	// An old snapshot stands in, but every verdict it carries is stale.
	t.Run("stale-snapshot-tags-verdicts", func(t *testing.T) {
		home(t)
		snapshot(t, nowSec()-quotaTTL-1, fmt.Sprintf(entry1250, r5, r7, r5, r5))
		p, _ := profile(t)
		if !p.QuotaStale {
			t.Fatal("an old snapshot's readings are stale")
		}
		mq := ModelPacing(p, "gemini-4-argon", nowSec())
		if mq.Status != QuotaExempt || !mq.Stale {
			t.Fatalf("the reader's exemption stands, tagged stale: %+v", mq)
		}
		p.Models = []string{"gemini-4-argon"}
		opts, _, err := Options(Task{Kind: "code", Tier: "mid"}, []Profile{p}, func(_, _ string) (Label, bool) {
			return Label{Family: "gemini", Tier: "mid"}, true
		}, map[string][]string{"code": {"gemini"}}, nowSec(), Pin{})
		if err != nil || len(opts) != 1 {
			t.Fatalf("exempt option: %v %v", opts, err)
		}
		encoded, _ := json.Marshal(opts[0])
		if !strings.Contains(string(encoded), `"quota_stale":true`) || slackWords(opts[0]) != "pacing-exempt: "+exemptReason+" (stale reading)" {
			t.Fatalf("dry run must explain stale exempt quota: %s; %s", encoded, slackWords(opts[0]))
		}
	})

	// A legacy row: a wildcard window (empty models) never paces anything,
	// and a partial one paces only the id it names.
	t.Run("legacy-rows-never-wildcard", func(t *testing.T) {
		home(t)
		legacy := `{"profile":"gultra","kind":"antigravity","windows":[` +
			`{"id":"5h","label":"5h","used":0.5,"resets_at":` + strconv.FormatInt(r5, 10) + `},` +
			`{"id":"7d","label":"7d claude","used":0.5,"resets_at":` + strconv.FormatInt(r7, 10) + `,"models":["claude-sonnet-4-6"]}],` +
			`"stale":false,"error":""}`
		snapshot(t, nowSec(), legacy)
		p, _ := profile(t)
		if len(p.Windows) != 1 || !slices.Equal(p.Windows[0].Models, []string{"claude-sonnet-4-6"}) {
			t.Fatalf("the wildcard window must not be converted: %+v", p.Windows)
		}
		if p.Antigravity {
			if mq := ModelPacing(p, "gemini-4-carbon-high", nowSec()); mq.Status != QuotaUnknown {
				t.Fatalf("a legacy row leaves the unlisted model unknown, not paced: %+v", mq)
			}
			if mq := ModelPacing(p, "claude-sonnet-4-6", nowSec()); mq.Status != QuotaPaced {
				t.Fatalf("the named id is still paced: %+v", mq)
			}
		}
	})

	// A missing reading is quota-unknown as it always was — and the hook path
	// stays cache-only: no listing is asked without a live read.
	t.Run("missing-row-and-cache-only-hook", func(t *testing.T) {
		home(t)
		snapshot(t, nowSec(), `{"profile":"other","kind":"claude","windows":[],"stale":false,"error":""}`)
		p, ok := profile(t)
		if !ok || !p.Antigravity || len(p.Windows) != 0 {
			t.Fatalf("no reading: %+v", p)
		}
		var out bytes.Buffer
		if rc := status(&out, &out); rc != 0 || !strings.Contains(out.String(), "gemini-4-carbon-high         unknown no quota reading") ||
			!strings.Contains(out.String(), "per-model quota") || strings.Contains(out.String(), "slack +0.0") {
			t.Fatalf("missing snapshot must show per-model unknown: %s", out.String())
		}
		asked := false
		oldIn, oldServed := QuotaInput, QuotaServed
		t.Cleanup(func() { QuotaInput, QuotaServed = oldIn, oldServed })
		QuotaInput = nil
		QuotaServed = func(string, string) ([]string, error) { asked = true; return nil, nil }
		readQuota([]string{"gultra"}, true, true)
		readQuota([]string{"gultra"}, true, false)
		if asked {
			t.Fatal("the hook path and a read with no QuotaInput must never reach the bridge listing")
		}
	})

	// A configured class override stays the routing class and says outright
	// that quota is not applied; the served inventory is still listed.
	t.Run("class-override-says-no-quota", func(t *testing.T) {
		root := home(t)
		snapshot(t, nowSec(), fmt.Sprintf(entry1250, r5, r7, r5, r5))
		c := Config{Profiles: map[string]ProfileConfig{"gultra": {Class: "api"}}}
		var out bytes.Buffer
		ps, _ := Profiles(c, false, true, nil)
		if len(ps) != 1 || !ps[0].Antigravity || ps[0].Class != "api" || len(ps[0].Windows) != 0 {
			t.Fatalf("%+v", ps)
		}
		_ = os.WriteFile(filepath.Join(root, "keep"), []byte(""), 0o600)
		statusAntigravity(&out, ps[0], nowSec())
		if !strings.Contains(out.String(), "configured api class — the router is not applying Antigravity quota") {
			t.Fatalf("override line missing: %q", out.String())
		}
	})
}
