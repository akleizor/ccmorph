package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProviderOfReadsTheRouteKind: bridge-start picks cliproxyapi or the agy
// adapter from the conf it is handed, and an unreadable conf keeps the bridge
// path.
func TestProviderOfReadsTheRouteKind(t *testing.T) {
	t.Parallel()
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
}
