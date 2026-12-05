package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The read form's one line, for each way a window is learned (#372): the
// count, its unit, the model it belongs to, and where the number came from —
// so a line copied out of the terminal is clear on its own.
func TestContextAnswerNamesTheCountItsUnitAndWhereItCameFromIssue372(t *testing.T) {
	cases := []struct {
		model    string
		n        int64
		label    string
		unprobed bool
		want     string
	}{
		{"claude-opus-5", 500000, "manual", false,
			"gw: claude-opus-5 context 500,000 tokens · set by hand"},
		{"known.model", 200000, "probed", false,
			"gw: known.model context 200,000 tokens · found by ccmorph"},
		{"claude-opus-5", 1000000, "catalogue-estimate", false,
			"gw: claude-opus-5 context 1,000,000 tokens · estimated from the model catalogue"},
		{"brand-new", 200000, "probed", true,
			"gw: brand-new context 200,000 tokens · left at Claude Code's default"},
		// #562: no window a caller prints is negative, but the line's count
		// keeps its minus before the digits — the cli spelling this replaced
		// printed -,123.
		{"claude-opus-5", -123, "probed", false,
			"gw: claude-opus-5 context -123 tokens · found by ccmorph"},
	}
	for _, c := range cases {
		if got := contextAnswer("gw", c.model, c.n, c.label, c.unprobed); got != c.want {
			t.Errorf("%s: got %q want %q", c.model, got, c.want)
		}
	}
}

// The read and inspect apply the profile's hand-set ceiling parsed as launch
// and Claude Code parse it (#372): 1e5 and 100,000 are the 100,000 a session
// runs at, and a value the engine rejects is no ceiling.
func TestEnvCeilingReadsTheHandSetCapAsLaunchDoesIssue372(t *testing.T) {
	const k = "env.CLAUDE_CODE_MAX_CONTEXT_TOKENS"
	for _, c := range []struct {
		f    map[string]string
		want int64
		ok   bool
	}{
		{map[string]string{k: "300000"}, 300000, true},
		{map[string]string{k: "1e5"}, 100000, true},
		{map[string]string{k: "100,000"}, 100000, true},
		{map[string]string{k: "0"}, 0, false},
		{map[string]string{k: "junk100000"}, 0, false},
		{map[string]string{}, 0, false},
		{nil, 0, false},
	} {
		if got, ok := envCeiling(c.f); got != c.want || ok != c.ok {
			t.Errorf("envCeiling(%v) = %d, %v; want %d, %v", c.f, got, ok, c.want, c.ok)
		}
	}
}

// #1229: the route knob reaches the quota core as the sixth field of the
// existing stdin row — never argv (INTENT 5). Every kind's row carries it; a
// profile without the knob carries the field empty, so the core's rows shift
// only in shape, never in what a knob-less profile sends.
func TestQuotaInputCarriesTheRouteKnobAsTheSixthField(t *testing.T) {
	dir := t.TempDir()
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles")}
	confs := map[string]string{
		"gw":    "type=apikey\nbase_url=https://gw.example\napi_key=k1\nenv.CCMORPH_UPSTREAM_PROXY=http://bridge.invalid:3128\n",
		"plain": "type=apikey\nbase_url=https://plain.example\napi_key=k2\n",
		"sub1":  "type=sub\nemail=sub1@example.test\n",
	}
	for name, body := range confs {
		if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := strings.Split(strings.TrimSuffix(l.quotaInput([]string{"gw", "plain", "sub1"}), "\n"), "\n")
	if len(got) != 3 {
		t.Fatalf("rows %d: %q", len(got), got)
	}
	fields := strings.Split(got[0], "\t")
	if len(fields) != 6 || fields[5] != "http://bridge.invalid:3128" {
		t.Errorf("knob row = %q, want the proxy as the sixth field", got[0])
	}
	for _, row := range got[1:] {
		if f := strings.Split(row, "\t"); len(f) < 6 || f[5] != "" {
			t.Errorf("row %q has no empty sixth field for a knob-less profile", row)
		}
	}
}
