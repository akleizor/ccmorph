package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestNormalizePluginIndexFailsClosedAndPreservesSymlink(t *testing.T) {
	root := t.TempDir()
	profiles := filepath.Join(root, "profiles")

	t.Run("malformed json returns false", func(t *testing.T) {
		claude := filepath.Join(root, "bad-json")
		if err := os.MkdirAll(filepath.Join(claude, "plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(claude, "plugins", "installed_plugins.json"), `{"plugins":`)
		if NormalizePluginIndexIn(claude, profiles) {
			t.Fatal("expected false on malformed installed_plugins.json")
		}
	})

	t.Run("dangling symlink returns false", func(t *testing.T) {
		claude := filepath.Join(root, "dangling")
		if err := os.MkdirAll(filepath.Join(claude, "plugins"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "missing.json"), filepath.Join(claude, "plugins", "known_marketplaces.json")); err != nil {
			t.Fatal(err)
		}
		if NormalizePluginIndexIn(claude, profiles) {
			t.Fatal("expected false on dangling symlink")
		}
	})

	t.Run("symlinked index updates target without replacing link", func(t *testing.T) {
		claude := filepath.Join(root, "linked")
		plugins := filepath.Join(claude, "plugins")
		if err := os.MkdirAll(filepath.Join(plugins, "marketplaces", "foo"), 0o755); err != nil {
			t.Fatal(err)
		}
		realFile := filepath.Join(root, "dotfiles-known.json")
		body := `{"foo":{"installLocation":"` +
			filepath.ToSlash(filepath.Join(profiles, "p1", "plugins", "marketplaces", "foo")) + `"}}` + "\n"
		mustWrite(t, realFile, body)
		link := filepath.Join(plugins, "known_marketplaces.json")
		if err := os.Symlink(realFile, link); err != nil {
			t.Fatal(err)
		}
		if !NormalizePluginIndexIn(claude, profiles) {
			t.Fatal("NormalizePluginIndexIn returned false on symlinked index")
		}
		fi, err := os.Lstat(link)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was not preserved: fi=%v err=%v", fi, err)
		}
		b, err := os.ReadFile(realFile)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.ToSlash(filepath.Join(plugins, "marketplaces", "foo"))
		if string(b) == body || !json.Valid(b) {
			t.Fatalf("target file was not rewritten validly: %s", b)
		}
		var rec map[string]struct {
			InstallLocation string `json:"installLocation"`
		}
		if err := json.Unmarshal(b, &rec); err != nil || rec["foo"].InstallLocation != want {
			t.Fatalf("target installLocation = %q (err=%v), want %q", rec["foo"].InstallLocation, err, want)
		}
	})

	t.Run("malformed marketplaces still repairs valid installed_plugins", func(t *testing.T) {
		claude := filepath.Join(root, "partial")
		plugins := filepath.Join(claude, "plugins")
		if err := os.MkdirAll(filepath.Join(plugins, "cache", "p"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(plugins, "known_marketplaces.json"), `{bad`)
		stale := filepath.ToSlash(filepath.Join(profiles, "p1", "plugins", "cache", "p"))
		mustWrite(t, filepath.Join(plugins, "installed_plugins.json"), `{"plugins":{"k":[{"installPath":"`+stale+`"}]}}`+"\n")
		if NormalizePluginIndexIn(claude, profiles) {
			t.Fatal("expected false when known_marketplaces.json is malformed")
		}
		b, err := os.ReadFile(filepath.Join(plugins, "installed_plugins.json"))
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.ToSlash(filepath.Join(plugins, "cache", "p"))
		if !strings.Contains(string(b), want) {
			t.Fatalf("installed_plugins.json was not repaired despite malformed sibling:\n%s", b)
		}
	})

	t.Run("fifo index returns false without hanging", func(t *testing.T) {
		claude := filepath.Join(root, "fifo")
		plugins := filepath.Join(claude, "plugins")
		if err := os.MkdirAll(plugins, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(plugins, "known_marketplaces.json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if NormalizePluginIndexIn(claude, profiles) {
			t.Fatal("expected false on FIFO plugin index")
		}
	})
}
