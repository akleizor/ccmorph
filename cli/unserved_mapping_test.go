package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLaunchNamesAStaleTierMappingBeforeClaudeStarts pins the one line a launch
// owes a profile whose tier mapping the route no longer serves: the mapping's
// key and id, the conf to repair, and the command that lists what is served.
// The session still starts (the line is a warning), but it is said before the
// subagent or /model that would answer the gateway's 400.
func TestLaunchNamesAStaleTierMappingBeforeClaudeStarts(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "prov.conf")
	body := "type=provider\nprovider=antigravity\n" +
		"env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking\n" +
		"env.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5-high\n"
	if err := os.WriteFile(conf, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	listing := `{"data":[{"id":"claude-sonnet-5-5-high"},{"id":"gemini-4-carbon-high"}]}`

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	l := &launcher{dir: dir}
	l.noteUnservedMappings("prov", listing)
	w.Close()
	os.Stderr = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{
		"ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6-thinking",
		"does not serve",
		conf,
		"ccmorph models prov",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("launch note %q does not name %q", got, want)
		}
	}
	if strings.Contains(got, "SONNET") {
		t.Fatalf("a served mapping was named as stale:\n%s", got)
	}
}
