package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
)

func TestStoreProfileHelpersAndReaders(t *testing.T) {
	t.Parallel()
	// EffortRows + pyStr
	rows := EffortRows(`{"modelSettings":{"b":{"effortLevel":"high"},"a":{"effortLevel":true},"c":{"effortLevel":false},"d":{"effortLevel":null},"e":{"effortLevel":42}}}`)
	if len(rows) != 5 || rows[0] != (EffortRow{"a", "True"}) || rows[1] != (EffortRow{"b", "high"}) ||
		rows[2] != (EffortRow{"c", "False"}) || rows[3] != (EffortRow{"d", "None"}) || rows[4] != (EffortRow{"e", "42"}) {
		t.Fatalf("EffortRows = %#v", rows)
	}
	if EffortRows(`not-json`) != nil || EffortRows(`{}`) != nil {
		t.Fatal("EffortRows should return nil on bad/empty doc")
	}

	// SavedProviderModels
	dir := t.TempDir()
	cj := filepath.Join(dir, ".claude.json")
	_ = os.WriteFile(cj, []byte(`{"additionalModelOptionsCache":[{"value":"m1"},{"value":"bad model"},{"value":""},{"value":"m2"}]}`), 0o600)
	if got := SavedProviderModels(cj); strings.Join(got, ",") != "m1,m2" {
		t.Fatalf("SavedProviderModels = %v", got)
	}

	// ValidateSettingsFile
	valid := filepath.Join(dir, "ok.json")
	badJSON := filepath.Join(dir, "bad.json")
	arrJSON := filepath.Join(dir, "arr.json")
	_ = os.WriteFile(valid, []byte(`{"a":1}`), 0o600)
	_ = os.WriteFile(badJSON, []byte(`{`), 0o600)
	_ = os.WriteFile(arrJSON, []byte(`[]`), 0o600)
	if err := ValidateSettingsFile(valid); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSettingsFile(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing settings: %v", err)
	}
	for _, path := range []string{badJSON, arrJSON} {
		if err := ValidateSettingsFile(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("invalid settings at %s: %v", path, err)
		}
	}

	// ACWString
	if got := ACWString(json.Number("200000")); got != "200000" {
		t.Fatalf("ACWString int = %q", got)
	}
	if got := ACWString(json.Number("200000.0")); got != "200000" {
		t.Fatalf("ACWString float = %q", got)
	}

	// LiveFile + ConfigStoreRead
	profiles := filepath.Join(dir, "profiles")
	if LiveFile(profiles, "p") != nil {
		t.Fatal("LiveFile should be nil before HoldLive")
	}
	live, err := HoldLive(profiles, "p", nil)
	if err != nil || live == nil {
		t.Fatalf("HoldLive: %v", err)
	}
	defer ReleaseLive(profiles, "p")
	if LiveFile(profiles, "p") != live {
		t.Fatal("LiveFile did not return held descriptor")
	}

	conf := filepath.Join(dir, "p.conf")
	settings := filepath.Join(profiles, "p", "settings.profile.json")
	shared := filepath.Join(dir, "shared.json")
	_ = os.MkdirAll(filepath.Dir(settings), 0o700)
	_ = os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.example\nmodel=claude-sonnet-4-6\neffort=high\n"), 0o600)
	_ = os.WriteFile(settings, []byte(`{}`), 0o600)
	_ = os.WriteFile(shared, []byte(`{}`), 0o600)
	rd, err := ConfigStoreRead(StoreArgs{Conf: conf, Settings: settings, Shared: shared})
	if err != nil || rd.Values["model"] != "claude-sonnet-4-6" || rd.Values["effort"] != "high" {
		t.Fatalf("ConfigStoreRead err=%v rd=%+v", err, rd)
	}

	// RewriteWhileOpen edits existing file and skips missing/noop.
	target := filepath.Join(dir, "rw.json")
	_ = os.WriteFile(target, []byte(`{"a":1}`), 0o600)
	if err := RewriteWhileOpen(target, func(doc *ordjson.Obj) bool { doc.Set("b", 2); return true }); err != nil {
		t.Fatalf("RewriteWhileOpen: %v", err)
	}
	if b, _ := os.ReadFile(target); !strings.Contains(string(b), `"b": 2`) {
		t.Fatalf("RewriteWhileOpen body = %q", string(b))
	}
	if err := RewriteWhileOpen(filepath.Join(dir, "absent.json"), func(*ordjson.Obj) bool { return true }); err != nil {
		t.Fatalf("RewriteWhileOpen absent: %v", err)
	}
}

func TestNormalizePluginIndexRewritesInstalledAndMarketplaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	basePlugins := filepath.Join(home, ".claude", "plugins")
	cacheTarget := filepath.Join(basePlugins, "cache", "demo", "v1")
	mktTarget := filepath.Join(basePlugins, "marketplaces", "demo")
	if err := os.MkdirAll(cacheTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mktTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	stalePrefix := filepath.Join(home, ".config", "ccmorph", "profiles", "work", "plugins")
	installedPath := filepath.Join(basePlugins, "installed_plugins.json")
	installed := `{"version":2,"plugins":{"demo@mkt":[{"installPath":"` + filepath.Join(stalePrefix, "cache", "demo", "v1") + `"},{"installPath":"` + filepath.Join(stalePrefix, "cache", "missing", "v1") + `"}]}}`
	if err := os.WriteFile(installedPath, []byte(installed), 0o600); err != nil {
		t.Fatal(err)
	}
	mktPath := filepath.Join(basePlugins, "known_marketplaces.json")
	mkt := `{"demo":{"installLocation":"` + filepath.Join(stalePrefix, "marketplaces", "demo") + `"}}`
	if err := os.WriteFile(mktPath, []byte(mkt), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok := NormalizePluginIndexIn(filepath.Join(home, ".claude"), filepath.Join(home, ".config", "ccmorph", "profiles")); !ok {
		t.Fatal("NormalizePluginIndexIn returned false")
	}
	gotInst, _ := os.ReadFile(installedPath)
	if !strings.Contains(string(gotInst), cacheTarget) || !strings.Contains(string(gotInst), filepath.Join(stalePrefix, "cache", "missing", "v1")) {
		t.Fatalf("installed_plugins = %s", string(gotInst))
	}
	gotMkt, _ := os.ReadFile(mktPath)
	if !strings.Contains(string(gotMkt), mktTarget) {
		t.Fatalf("known_marketplaces = %s", string(gotMkt))
	}
}

func TestStoredSigninFileFallbackAndKeychain(t *testing.T) {
	home := t.TempDir()
	// Empty dir -> not known.
	readKeychain := func(string, string) ([]byte, error) { return nil, os.ErrNotExist }
	if _, _, known := StoredSigninWith(home, readKeychain); known {
		t.Fatal("absent credentials should not be known")
	}
	// File fallback works when keychain fails or on non-darwin.
	cred := `{"claudeAiOauth":{"accessToken":"tok-a","refreshToken":"tok-r"}}`
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	a, r, known := StoredSigninWith(home, readKeychain)
	if !known || a != "tok-a" || r != "tok-r" {
		t.Fatalf("StoredSignin file = %q %q %v", a, r, known)
	}
}
