package quota

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexExpiredSignInIsRefreshedThenRead(t *testing.T) {
	useClock(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sent := ""
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		sent = r.Header.Get("Authorization")
		return reply(200, `{}`), nil
	})
	dir := t.TempDir()
	write := func(token, expired string) error {
		cred := `{"type":"codex","access_token":"` + token + `","expired":"` + expired + `"}`
		return os.WriteFile(filepath.Join(dir, "a.json"), []byte(cred), 0o600)
	}
	if err := write("old", "2026-11-19T08:00:00Z"); err != nil {
		t.Fatal(err)
	}
	refreshed := false
	useRefresh(t, func(context.Context, string) error { refreshed = true; return write("new", "2026-11-26T08:00:00Z") })
	readCodex(context.Background(), httpClient(), "cx", dir)
	if !refreshed || sent != "Bearer new" {
		t.Fatalf("refreshed=%v sent %q", refreshed, sent)
	}
}

// #852: findClipAuth globs the profile's auth dir, under the user-settable
// state root, which must stay literal. A root with an unclosed `[` made both
// joined patterns invalid, the ignored errors found no auth file, and quota
// read a signed-in profile as signed out and fired refreshes that cannot help.
func TestFindClipAuthReadsTheAuthFileUnderABracketedRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth[6")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.json"),
		[]byte(`{"type":"codex","access_token":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := findClipAuth(dir, "codex")
	if err != nil || a.AccessToken != "tok" {
		t.Fatalf("findClipAuth under a root holding `[` = %+v (%v), want the codex sign-in", a, err)
	}
}

func TestRefreshConfigIncludesProviderProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	base := t.TempDir()
	auth := filepath.Join(base, "auth", "codex")
	got := refreshConfig(auth)
	if want := "proxy-url: \"http://proxy.example:3128\"\n"; !strings.Contains(got, want) {
		t.Fatalf("refreshConfig missing %q:\n%s", want, got)
	}

	// Per-profile override takes precedence.
	if err := os.WriteFile(filepath.Join(base, "codex.conf"),
		[]byte("type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=http://192.0.2.5:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = refreshConfig(auth)
	if want := "proxy-url: \"http://192.0.2.5:8080\"\n"; !strings.Contains(got, want) {
		t.Fatalf("refreshConfig did not apply per-profile proxy %q:\n%s", want, got)
	}
}
