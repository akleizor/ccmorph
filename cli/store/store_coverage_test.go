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
	rows := EffortRows(`{"modelSettings":{"b":{"effortLevel":"high"},"a":{"effortLevel":true},"c":{"effortLevel":false},"d":{"effortLevel":null},"e":{"effortLevel":42}}}`)
	if len(rows) != 5 || rows[0] != (EffortRow{"a", "True"}) || rows[1] != (EffortRow{"b", "high"}) ||
		rows[2] != (EffortRow{"c", "False"}) || rows[3] != (EffortRow{"d", "None"}) || rows[4] != (EffortRow{"e", "42"}) ||
		EffortRows(`not-json`) != nil || EffortRows(`{}`) != nil {
		t.Fatalf("EffortRows = %#v", rows)
	}
	dir := t.TempDir()
	cj := filepath.Join(dir, ".claude.json")
	mustWrite(t, cj, `{"additionalModelOptionsCache":[{"value":"m1"},{"value":"bad model"},{"value":""},{"value":"m2"}]}`)
	if got := SavedProviderModels(cj); strings.Join(got, ",") != "m1,m2" {
		t.Fatalf("SavedProviderModels = %v", got)
	}
	valid, bad, arr := filepath.Join(dir, "ok.json"), filepath.Join(dir, "bad.json"), filepath.Join(dir, "arr.json")
	mustWrite(t, valid, `{"a":1}`)
	mustWrite(t, bad, `{`)
	mustWrite(t, arr, `[]`)
	if err := ValidateSettingsFile(valid); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSettingsFile(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing settings: %v", err)
	}
	for _, p := range []string{bad, arr} {
		if err := ValidateSettingsFile(p); err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("invalid settings at %s: %v", p, err)
		}
	}
	for _, raw := range []string{"200000", "200000.0"} {
		if got := ACWString(json.Number(raw)); got != "200000" {
			t.Fatalf("ACWString(%s) = %q", raw, got)
		}
	}
	profiles := filepath.Join(dir, "profiles")
	if LiveFile(profiles, "p") != nil {
		t.Fatal("LiveFile should be nil before HoldLive")
	}
	live, err := HoldLive(profiles, "p", nil)
	if err != nil || live == nil || LiveFile(profiles, "p") != live {
		t.Fatalf("HoldLive/LiveFile: %v %v", live, err)
	}
	defer ReleaseLive(profiles, "p")
	conf, settings, shared := filepath.Join(dir, "p.conf"), filepath.Join(profiles, "p", "settings.profile.json"), filepath.Join(dir, "shared.json")
	mustWrite(t, conf, "type=apikey\nbase_url=https://gw.example\nmodel=claude-sonnet-4-6\neffort=high\n")
	mustWrite(t, settings, `{}`)
	mustWrite(t, shared, `{}`)
	if rd, err := ConfigStoreRead(StoreArgs{Conf: conf, Settings: settings, Shared: shared}); err != nil || rd.Values["model"] != "claude-sonnet-4-6" || rd.Values["effort"] != "high" {
		t.Fatalf("ConfigStoreRead err=%v rd=%+v", err, rd)
	}
	rw := filepath.Join(dir, "rw.json")
	mustWrite(t, rw, `{"a":1}`)
	if err := RewriteWhileOpen(rw, func(doc *ordjson.Obj) bool { doc.Set("b", 2); return true }); err != nil {
		t.Fatalf("RewriteWhileOpen: %v", err)
	}
	if b, _ := os.ReadFile(rw); !strings.Contains(string(b), `"b": 2`) {
		t.Fatalf("RewriteWhileOpen body = %q", b)
	}
	if err := RewriteWhileOpen(filepath.Join(dir, "absent.json"), func(*ordjson.Obj) bool { return true }); err != nil {
		t.Fatalf("RewriteWhileOpen absent: %v", err)
	}
}

func TestStoredSigninFileFallbackAndKeychain(t *testing.T) {
	home := t.TempDir()
	miss := func(string, string) ([]byte, error) { return nil, os.ErrNotExist }
	if _, _, known := StoredSigninWith(home, miss); known {
		t.Fatal("absent credentials should not be known")
	}
	mustWrite(t, filepath.Join(home, ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok-a","refreshToken":"tok-r"}}`)
	if a, r, known := StoredSigninWith(home, miss); !known || a != "tok-a" || r != "tok-r" {
		t.Fatalf("StoredSignin file = %q %q %v", a, r, known)
	}
}
