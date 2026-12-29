package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// plantIndex plants a marketplace index under home whose one installLocation is
// an absolute path under profiles, alongside the shared-plugins target the repair
// rewrites it to; it reports the index path and the body as planted.
func plantIndex(t *testing.T, claudeHome, profiles string) (index, body string) {
	t.Helper()
	plugins := filepath.Join(claudeHome, "plugins")
	if err := os.MkdirAll(filepath.Join(plugins, "marketplaces", "foo"), 0o755); err != nil {
		t.Fatal(err)
	}
	index = filepath.Join(plugins, "known_marketplaces.json")
	body = `{"foo":{"installLocation":"` +
		filepath.ToSlash(filepath.Join(profiles, "p1", "plugins", "marketplaces", "foo")) + `"}}` + "\n"
	mustWrite(t, index, body)
	return index, body
}

// GH-1065: a non-absolute claudeHome (empty or relative) resolves through
// paths.ClaudeHome, never against the cwd; an absolute claudeHome stays the
// caller's own, which is how an isolated test home or a redirected install
// gets its index repaired.
func TestNormalizePluginIndexHomeIsNeverTheCwd(t *testing.T) {
	root := t.TempDir()
	acct, cwd, profiles := filepath.Join(root, "acct"), filepath.Join(root, "cwd"), filepath.Join(root, "profiles")
	for _, d := range []string{acct, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", acct)
	t.Chdir(cwd)

	for _, tc := range []struct{ name, claude string }{
		{"empty", ""},
		{"relative", "relative-claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index, planted := plantIndex(t, filepath.Join(cwd, tc.claude), profiles)
			if !NormalizePluginIndexIn(tc.claude, profiles) {
				t.Fatal("repair failed even though there is no index under HOME")
			}
			if got, err := os.ReadFile(index); err != nil || string(got) != planted {
				t.Fatalf("the cwd's plugin index was rewritten:\n got %q (%v)\nwant %q", got, err, planted)
			}
		})
	}

	given := filepath.Join(root, "given", ".claude")
	index, _ := plantIndex(t, given, profiles)
	if !NormalizePluginIndexIn(given, profiles) {
		t.Fatal("the repair failed on an absolute claude home it was handed")
	}
	rec := map[string]struct {
		InstallLocation string `json:"installLocation"`
	}{}
	b, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	want := filepath.ToSlash(filepath.Join(given, "plugins", "marketplaces", "foo"))
	if rec["foo"].InstallLocation != want {
		t.Fatalf("an absolute home is the caller's own:\n got %q\nwant %q", rec["foo"].InstallLocation, want)
	}
}
