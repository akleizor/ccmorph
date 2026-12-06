package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPriceJSON(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	dir := filepath.Join(root, "ccmorph")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := `{"host":"owned:any","fetched":0,"models":{"model":{"input":0.15,"output":0.6}}}`
	if err := os.WriteFile(filepath.Join(dir, "prices-owned-any.json"), []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	out, rc := captureStdout(t, func() int {
		return (&launcher{}).verb([]string{"price", "--json", "model-FP8", "missing"})
	})
	if rc != 0 || out != "{\"model-FP8\":{\"input\":0.15,\"output\":0.6}}\n" {
		t.Fatalf("rc %d, output %q", rc, out)
	}
}

func TestPriceEmptyCache(t *testing.T) {
	// #1219: the hint names a real invocation, and a run that supplies no
	// price exits nonzero so a script sees the miss without parsing prose.
	const hint = "Start a browser or device sign-in profile with ccmorph run <profile> to populate the price cache."
	// The encoder HTML-escapes angle brackets, as it always has: the JSON
	// shape is unchanged; only the hint's words are.
	const escapedHint = "Start a browser or device sign-in profile with ccmorph run \\u003cprofile\\u003e to populate the price cache."
	for _, tc := range []struct {
		name  string
		cache string
		args  []string
		json  bool
		want  string
		wantR int
	}{
		{
			name: "missing cache plain",
			want: "No cached model prices. " + hint + "\n" +
				"claude-sonnet-4-5  no cached price\nnosuchmodel  no cached price\n",
			wantR: 1,
		},
		{
			name:  "empty cache plain",
			cache: `{"host":"owned:any","fetched":0,"models":{}}`,
			want: "No cached model prices. " + hint + "\n" +
				"claude-sonnet-4-5  no cached price\nnosuchmodel  no cached price\n",
			wantR: 1,
		},
		// JSON keeps both current shapes; the empty-cache answer supplied no
		// price, so it is nonzero like the text.
		{
			name:  "missing cache json",
			json:  true,
			want:  "{\"cache\":\"empty\",\"hint\":\"" + escapedHint + "\",\"prices\":{}}\n",
			wantR: 1,
		},
		{
			name:  "empty cache json",
			cache: `{"host":"owned:any","fetched":0,"models":{}}`,
			json:  true,
			want:  "{\"cache\":\"empty\",\"hint\":\"" + escapedHint + "\",\"prices\":{}}\n",
			wantR: 1,
		},
		{
			name:  "populated cache miss names the next step and is nonzero",
			cache: `{"host":"owned:any","fetched":0,"models":{"priced":{"input":0.1,"output":0.2}}}`,
			args:  []string{"price", "missing"},
			want:  "missing  unpriced\nNo requested model has a cached price. " + hint + "\n",
			wantR: 1,
		},
		{
			name:  "any priced model among misses is still zero",
			cache: `{"host":"owned:any","fetched":0,"models":{"priced":{"input":0.1,"output":0.2}}}`,
			args:  []string{"price", "missing", "priced"},
			want:  "missing  unpriced\npriced  $0.1/$0.2 per 1M tokens\n",
		},
		{
			name:  "zero price remains priced",
			cache: `{"host":"owned:any","fetched":0,"models":{"free":{"input":0,"output":0}}}`,
			args:  []string{"price", "free"},
			want:  "free  $0/$0 per 1M tokens\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", root)
			dir := filepath.Join(root, "ccmorph")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.cache != "" {
				if err := os.WriteFile(filepath.Join(dir, "prices-owned-any.json"), []byte(tc.cache), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := tc.args
			if args == nil {
				args = []string{"price", "claude-sonnet-4-5", "nosuchmodel"}
			}
			if tc.json {
				args = append(args, "--json")
			}
			out, rc := captureStdout(t, func() int { return (&launcher{}).verb(args) })
			if rc != tc.wantR || out != tc.want {
				t.Fatalf("rc %d, output %q; want rc %d %q", rc, out, tc.wantR, tc.want)
			}
		})
	}
}
