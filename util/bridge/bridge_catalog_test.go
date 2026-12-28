package bridge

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
	t.Parallel()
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
	t.Parallel()
	const banner = "CLIProxyAPI Version: 8.0.76-akleizor.7"
	plain, _ := bridgeConfig("p", 1234, "/auth/p", "k", banner, "", "")
	if strings.Contains(plain, "catalog:") {
		t.Fatalf("a bridge with no catalogue rendered one:\n%s", plain)
	}
	catalog := "/tmp/b/antigravity-models.json"
	with, _ := bridgeConfig("p", 1234, "/auth/p", "k", banner, catalog, "")
	if !strings.Contains(with, "models:\n  catalog: \""+catalog+"\"\n") {
		t.Fatalf("bridge config does not point at the catalogue %q:\n%s", catalog, with)
	}
	if !strings.Contains(with, "antigravity-credits: false") || !strings.Contains(with, "sensitive-patterns-replace") {
		t.Fatalf("adding the catalogue dropped the config's own sections:\n%s", with)
	}
}

// TestAntigravityOnlyGuardsTheCatalogue: models.catalog replaces the binary's
// whole catalogue, so it is handed over only when every sign-in is Antigravity;
// a mixed dir keeps its other providers' sections. Sign-ins are discovered the
// way the login and quota readers glob the same dir (cli/add.go,
// quota/refresh.go): *.json and one level of account subdirectories, while
// kv.db (SQLite) and dot entries beside them are not sign-ins.
func TestAntigravityOnlyGuardsTheCatalogue(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		sub  string // auth dir name under the temp root; metacharacters test GlobQuote
		file map[string]string
		want bool
	}{
		{
			name: "antigravity-only at top level",
			file: map[string]string{
				"kv.db":  "\x00SQLite format 3\x00",
				"a.json": `{"type":"antigravity","antigravity_capability_hints":{"model_ids":["gemini-4-carbon-low"]}}`,
			},
			want: true,
		},
		{
			name: "hintless antigravity at top level",
			file: map[string]string{
				"kv.db":  "\x00SQLite format 3\x00",
				"c.json": `{"type":"antigravity"}`,
			},
			want: true,
		},
		{
			name: "mixed at top level",
			file: map[string]string{
				"a.json": `{"type":"antigravity"}`,
				"b.json": `{"type":"claude"}`,
			},
			want: false,
		},
		{
			name: "other provider one level down",
			file: map[string]string{
				"a.json":        `{"type":"antigravity"}`,
				"gemini/b.json": `{"type":"gemini"}`,
			},
			want: false,
		},
		{
			name: "antigravity only one level down",
			file: map[string]string{
				"account/x.json": `{"type":"antigravity"}`,
			},
			want: true,
		},
		{
			name: "empty dir",
			want: false,
		},
		{
			name: "dot files and dot dirs are not sign-ins",
			file: map[string]string{
				"a.json":        `{"type":"antigravity"}`,
				".b.json":       `{"type":"claude"}`,
				".cache/x.json": `{"type":"claude"}`,
			},
			want: true,
		},
		{
			name: "unparseable files are not sign-ins",
			file: map[string]string{
				"a.json":        `{"type":"antigravity"}`,
				"broken/x.json": "not json at all",
			},
			want: true,
		},
		{
			name: "discovery is one glob deep",
			file: map[string]string{
				"a.json":             `{"type":"antigravity"}`,
				"gemini/deep/x.json": `{"type":"gemini"}`,
			},
			want: true,
		},
		{
			name: "sign-ins are json files",
			file: map[string]string{
				"a.json": `{"type":"antigravity"}`,
				"b.yaml": `{"type":"claude"}`,
			},
			want: true,
		},
		{
			name: "glob metacharacters in the auth dir path",
			sub:  "we[ir]d",
			file: map[string]string{
				"a.json": `{"type":"antigravity"}`,
			},
			want: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), c.sub)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range c.file {
				p := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := antigravityOnly(dir); got != c.want {
				t.Fatalf("antigravityOnly with files %v = %v, want %v", c.file, got, c.want)
			}
		})
	}
}
