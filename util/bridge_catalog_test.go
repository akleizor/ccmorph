package util

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAntigravityCatalogueIsTheRoutableFamily: the embedded catalogue is what a
// translator that lost its remote entries still routes, so it must parse and
// carry the account families the repair exists for.
func TestAntigravityCatalogueIsTheRoutableFamily(t *testing.T) {
	var cat struct {
		Antigravity []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"antigravity"`
	}
	if err := json.Unmarshal(antigravityCatalogJSON, &cat); err != nil {
		t.Fatalf("embedded catalogue does not parse: %v", err)
	}
	ids := map[string]bool{}
	for _, m := range cat.Antigravity {
		if m.Type != "antigravity" || m.ID == "" {
			t.Fatalf("catalogue entry %q has type %q, want a named antigravity model", m.ID, m.Type)
		}
		ids[m.ID] = true
	}
	for _, want := range []string{"gemini-4-carbon-low", "gemini-4-carbon-high", "claude-sonnet-5-5-high"} {
		if !ids[want] {
			t.Fatalf("embedded catalogue does not carry %s", want)
		}
	}
}

// TestBridgeConfigWritesTheCatalogueOnlyWhenGiven: models.catalog is the one
// field the repair adds, and a bridge without a catalogue must render exactly
// as before.
func TestBridgeConfigWritesTheCatalogueOnlyWhenGiven(t *testing.T) {
	const banner = "CLIProxyAPI Version: 8.0.76-akleizor.7"
	plain, _ := bridgeConfig("p", 1234, "/auth/p", "k", banner, "")
	if strings.Contains(plain, "catalog:") {
		t.Fatalf("a bridge with no catalogue rendered one:\n%s", plain)
	}
	catalog := "/tmp/b/antigravity-models.json"
	with, _ := bridgeConfig("p", 1234, "/auth/p", "k", banner, catalog)
	if !strings.Contains(with, "models:\n  catalog: \""+catalog+"\"\n") {
		t.Fatalf("bridge config does not point at the catalogue %q:\n%s", catalog, with)
	}
	if !strings.Contains(with, "antigravity-credits: false") || !strings.Contains(with, "sensitive-patterns-replace") {
		t.Fatalf("adding the catalogue dropped the config's own sections:\n%s", with)
	}
}

// TestAntigravityOnlyGuardsTheCatalogue: models.catalog replaces the binary's
// whole catalogue, so it is handed over only when every sign-in is Antigravity;
// a mixed dir keeps its other providers' sections. The real auth directory
// names the sign-in by account and carries a SQLite kv.db beside it.
func TestAntigravityOnlyGuardsTheCatalogue(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("kv.db", "\x00SQLite format 3\x00")
	write("a", `{"type":"antigravity","antigravity_capability_hints":{"model_ids":["gemini-4-carbon-low"]}}`)
	if !antigravityOnly(dir) {
		t.Fatal("an Antigravity-only auth dir was refused the catalogue")
	}
	write("b", `{"type":"claude"}`)
	if antigravityOnly(dir) {
		t.Fatal("a mixed auth dir was handed the catalogue")
	}
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	write("c", `{"type":"antigravity"}`)
	if !antigravityOnly(dir) {
		t.Fatal("a hintless Antigravity sign-in was refused the catalogue")
	}
	if antigravityOnly(t.TempDir()) {
		t.Fatal("an empty auth dir was handed the catalogue")
	}
}
