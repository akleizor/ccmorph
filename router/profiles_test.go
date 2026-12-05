package router

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
