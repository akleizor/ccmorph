package util

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAntigravityCatalogueIsTheRoutableFamily: the embedded catalogue is what a
// translator that lost its remote entries still routes, so it must parse, carry
// the account families, and name the probe model the detection reads.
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
	for _, want := range []string{antigravityProbeID, "gemini-4-carbon-high", "claude-sonnet-5-5-high"} {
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

// TestAntigravitySignInReadsTheAccountAndIgnoresOtherProviders: the catalogue
// is read for an Antigravity sign-in and for no other profile, and a sign-in
// with no hints still counts (the profile kind decides, not the hint list).
func TestAntigravitySignInReadsTheAccountAndIgnoresOtherProviders(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte(`{"type":"claude","antigravity_capability_hints":{"model_ids":["gemini-4-carbon-low"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found := antigravitySignIn(dir); found {
		t.Fatal("a Claude sign-in was read as an Antigravity one")
	}
	// The real auth directory names the sign-in by account and carries a SQLite
	// kv.db beside it; neither may hide the sign-in.
	if err := os.WriteFile(filepath.Join(dir, "kv.db"), []byte("\x00SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b"), []byte(`{"type":"antigravity","antigravity_capability_hints":{"model_ids":["gemini-4-carbon-low","gemini-4-carbon-high"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, found := antigravitySignIn(dir)
	if !found || !ids["gemini-4-carbon-low"] || !ids["gemini-4-carbon-high"] {
		t.Fatalf("antigravity sign-in = %v, %v", ids, found)
	}
	if err := os.WriteFile(filepath.Join(dir, "c"), []byte(`{"type":"antigravity"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasAntigravitySignIn(dir) {
		t.Fatal("an Antigravity sign-in with no hints was not recognized")
	}
	if _, found := antigravitySignIn(t.TempDir()); found {
		t.Fatal("an empty auth dir reported a sign-in")
	}
}
