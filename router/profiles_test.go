package router

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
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

// #1211: the class the router weighs is the class the user can set. A fresh
// gateway is api by inference and says so; a valid router_class in the named
// conf outranks a legacy router.json override, which outranks inference; a
// value the validator would refuse never classes anything; and a
// MODEL_WINDOW_PROFILE_CONF pointing at another file steers the served-model
// reads, never every profile's class.
func TestProfilesResolveClassAndSourceFromTheMostSpecificSource(t *testing.T) {
	isolate := func(t *testing.T, confs map[string]string) string {
		t.Helper()
		root := t.TempDir()
		t.Setenv("CCMORPH_STATE_DIR", root)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
		for name, conf := range confs {
			if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	classOf := func(t *testing.T, c Config, name string) (string, string) {
		t.Helper()
		ps, _ := Profiles(c, false, true, []string{name})
		if len(ps) != 1 {
			t.Fatalf("Profiles() = %v, want one row for %q", ps, name)
		}
		return ps[0].Class, ps[0].ClassSource
	}
	gw := "type=apikey\nbase_url=https://example.test\nmodel=m\n"

	t.Run("a fresh gateway is api, automatically", func(t *testing.T) {
		isolate(t, map[string]string{"gw": gw})
		if c, s := classOf(t, Config{}, "gw"); c != "api" || s != ClassAutomatic {
			t.Fatalf("fresh gateway = %q/%q, want api/%q", c, s, ClassAutomatic)
		}
	})
	t.Run("the profile setting classes it, even as api", func(t *testing.T) {
		for _, class := range []string{"free", "subscription", "api"} {
			isolate(t, map[string]string{"gw": gw + "router_class=" + class + "\n"})
			if c, s := classOf(t, Config{}, "gw"); c != class || s != ClassFromProfile {
				t.Fatalf("router_class=%q answered %q/%q", class, c, s)
			}
		}
	})
	t.Run("a malformed class is not believed, least of all free", func(t *testing.T) {
		for _, bad := range []string{"free ", "Free", "cheap", "budget", ""} {
			isolate(t, map[string]string{"gw": gw + "router_class=" + bad + "\n"})
			if c, s := classOf(t, Config{}, "gw"); c != "api" || s != ClassAutomatic {
				t.Fatalf("router_class=%q answered %q/%q, want api/%q", bad, c, s, ClassAutomatic)
			}
		}
	})
	t.Run("router.json alone is the legacy source", func(t *testing.T) {
		isolate(t, map[string]string{"gw": gw})
		c := Config{Profiles: map[string]ProfileConfig{"gw": {Class: "free"}}}
		if c2, s := classOf(t, c, "gw"); c2 != "free" || s != ClassFromRouter {
			t.Fatalf("router.json class = %q/%q, want free/%q", c2, s, ClassFromRouter)
		}
	})
	t.Run("the profile setting outranks router.json, and resetting re-exposes it", func(t *testing.T) {
		root := isolate(t, map[string]string{"gw": gw + "router_class=api\n"})
		c := Config{Profiles: map[string]ProfileConfig{"gw": {Class: "free"}}}
		if c2, s := classOf(t, c, "gw"); c2 != "api" || s != ClassFromProfile {
			t.Fatalf("conflict answered %q/%q, want the profile setting api", c2, s)
		}
		if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(gw), 0o600); err != nil {
			t.Fatal(err)
		}
		if c2, s := classOf(t, c, "gw"); c2 != "free" || s != ClassFromRouter {
			t.Fatalf("after reset = %q/%q, want the re-exposed router.json free", c2, s)
		}
	})
	t.Run("an override file cannot class every profile", func(t *testing.T) {
		root := isolate(t, map[string]string{
			"gw": gw,
			"g2": "type=apikey\nbase_url=https://other.test\nmodel=n\n",
		})
		override := filepath.Join(t.TempDir(), "other.conf")
		if err := os.WriteFile(override, []byte("type=apikey\nbase_url=https://example.test\nmodel=z\nrouter_class=free\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", override)
		if c, s := classOf(t, Config{}, "gw"); c != "api" || s != ClassAutomatic {
			t.Fatalf("override file's class leaked onto gw: %q/%q", c, s)
		}
		// The override still answers the reads it always answered: the served
		// model comes from the file it points at.
		ps, _ := Profiles(Config{}, false, true, []string{"gw"})
		if len(ps) != 1 || !slices.Contains(ps[0].Models, "z") {
			t.Fatalf("served models ignored MODEL_WINDOW_PROFILE_CONF: %v", ps)
		}
		// The named conf's own class still applies through an override.
		if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(gw+"router_class=subscription\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, s := classOf(t, Config{}, "gw"); c != "subscription" || s != ClassFromProfile {
			t.Fatalf("named class lost under an override: %q/%q", c, s)
		}
	})
	t.Run("pacing classes keep their automatic source", func(t *testing.T) {
		isolate(t, map[string]string{
			"sub":  "type=sub\nemail=a@b\n",
			"bud":  "type=apikey\nbase_url=https://example.test\nmodel=m\nmonthly_budget_usd=20\n",
			"prov": "type=provider\nprovider=codex\n",
		})
		for name, want := range map[string]string{"sub": "subscription", "bud": "budget", "prov": "subscription"} {
			if c, s := classOf(t, Config{}, name); c != want || s != ClassAutomatic {
				t.Fatalf("%s class = %q/%q, want %q/%q", name, c, s, want, ClassAutomatic)
			}
		}
	})
}
