package util

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSignInFilesIsTheOneDiscovery: the owner every reader goes through finds
// a sign-in at the top and one account directory down, skips dot entries and
// non-JSON records at either level, and stops at one level. The auth dir is
// user-settable, so a metacharacter in its path stays literal (#852).
func TestSignInFilesIsTheOneDiscovery(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "auth[6")
	for name, body := range map[string]string{
		"a.json":         `{"type":"antigravity"}`,
		"account/b.json": `{"type":"gemini"}`,
		".hidden.json":   `{"type":"claude"}`,
		".cache/c.json":  `{"type":"claude"}`,
		"kv.db":          "SQLite format 3",
		"account/n.yml":  "not json",
		"deep/x/y.json":  `{"type":"claude"}`,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := SignInFiles(dir)
	want := []string{filepath.Join(dir, "a.json"), filepath.Join(dir, "account", "b.json")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("SignInFiles = %v, want %v", got, want)
	}
}
