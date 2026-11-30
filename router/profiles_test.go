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
