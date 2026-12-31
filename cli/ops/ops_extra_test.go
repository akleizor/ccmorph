package ops

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

func TestEngineInt(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"100000": "100000", "1e5": "100000", "2E4": "20000", "100_000": "100000", "100,000": "100000", "100 000": "100000", "100000junk": "100000",
		"junk100000": "", "0": "", "-5": "", "1e999": "", "-1e999": "", "1e309": "", "1e21": "1000000000000000000", "\u00a0100000": "100000",
		" 100000": "100000", "\t100000": "100000", "\u0085100000": "", "1.5e0": "", "100_00": "100", "100,000_000": "100",
	} {
		got := ""
		if n, ok := EngineInt(in); ok {
			got = strconv.FormatInt(n, 10)
		}
		if got != want {
			t.Errorf("EngineInt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnginePctAndTrigger(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]float64{"80": 80, "90junk": 90, "\xef\xbb\xbf70": 70, "1e1": 10, ".5": 0.5, "": 0, "0": 0, "101": 0, "x": 0, "-5": 0, "nan": 0} {
		if got, ok := enginePct(in); ok != (want > 0) || (ok && got != want) {
			t.Errorf("enginePct(%q) = %v,%v want %v", in, got, ok, want)
		}
	}
	pct := 70.0
	if got := engineTrigger(680_000, &pct); got != 475_999 && got != 476_000 {
		t.Fatalf("trigger = %d", got)
	}
	if got := engineTrigger(100_000, nil); got != 87_000 {
		t.Fatalf("no-pct trigger = %d", got)
	}
}

func TestHazardMessage(t *testing.T) {
	t.Parallel()
	rows, many := []string{"135000", "40000\tkimi-k3"}, []string{"100000", "5000\ta", "4000\tb", "3000\tc", "2000\td", "1000\te"}
	chk := func(r []string, w bool, want string) {
		if got := HazardMessage(r, w); got != want {
			t.Errorf("HazardMessage(%v,%v) = %q, want %q", r, w, got, want)
		}
	}
	chk(rows, false, "")
	chk(rows, true, "hid kimi-k3 (40k) from /model (limit < 135k compact threshold)")
	chk(many, true, "hid a (5k), b (4k), c (3k) +2 more from /model (limit < 100k compact threshold)")
	chk([]string{"1"}, true, "")
}

func TestPickerRewrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, in, want string
		mutate         func(*ordjson.Obj) bool
	}{
		{"key-order", `{"zeta": 1.0, "alpha": {"y": 1, "b": 2}}`, "{\n  \"zeta\": 1.0,\n  \"alpha\": {\n    \"y\": 1,\n    \"b\": 2\n  },\n  \"mid\": true\n}", func(d *ordjson.Obj) bool { d.Set("mid", true); return true }},
		{"lone-surrogate", "{\n  \"history\": [\n    \"a b\\ud83d c\"\n  ]\n}", "{\n  \"history\": [\n    \"a b\\ud83d c\"\n  ]\n}", func(*ordjson.Obj) bool { return true }},
		{"invalid-utf8", "{\"k\":\"l\xe9on\"}", "{\"k\":\"l\xe9on\"}", func(d *ordjson.Obj) bool { d.Set("x", true); return true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profiles := filepath.Join(t.TempDir(), "profiles")
			path := putFile(t, profiles, "p/.claude.json", tc.in)
			rewriteJSONWithin(profiles, "p", path, paths.LockWait, tc.mutate, savePickerJSON)
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
				t.Fatalf("got %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestLaunchDiagnosticsKeepsTheWarningsWhenALayerCannotBeMerged(t *testing.T) {
	dir := t.TempDir()
	settings, layer := putFile(t, dir, "settings.json", `{"model":"claude-x-dd-ved"}`), putFile(t, dir, "settings.profile.json", `{"$ccmorphUnset": null}`)
	if got := LaunchDiagnostics(DiagIn{Source: DiagSource{Paths: []string{layer}, Settings: settings}, PctInEnv: true}); len(got) != 1 || got[0] != (Record{"disguised", "dev"}) {
		t.Fatalf("records = %q", got)
	}
}
