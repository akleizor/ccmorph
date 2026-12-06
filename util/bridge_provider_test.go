package util

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProviderOfReadsTheRouteKind: bridge-start picks cliproxyapi or the agy
// adapter from the conf alone, and the auth directory it is handed locates
// that conf. An unreadable conf keeps the bridge path.
func TestProviderOfReadsTheRouteKind(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "p.conf")
	if err := os.WriteFile(conf, []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ProviderOf(conf); got != "agy" {
		t.Fatalf("ProviderOf = %q, want agy", got)
	}
	if got := ProviderOf(filepath.Join(dir, "missing.conf")); got != "" {
		t.Fatalf("unreadable conf = %q, want empty", got)
	}
	if got := providerConf("p", filepath.Join(dir, "auth", "p")); got != conf {
		t.Fatalf("providerConf = %q, want %q", got, conf)
	}
}
