package ops

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
)

func TestEngineInt(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"100000": "100000", "1e5": "100000", "2E4": "20000", "100_000": "100000", "100,000": "100000",
		"100 000": "100000", "100000junk": "100000", "junk100000": "", "0": "", "-5": "", "1e999": "",
		"-1e999": "", "1e309": "", "1e21": "1000000000000000000", "\u00a0100000": "100000", " 100000": "100000", "\t100000": "100000",
		"\u0085100000": "", "1.5e0": "", "100_00": "100", "100,000_000": "100",
	} {
		got := ""
		if n, ok := EngineInt(in); ok {
			got = strconv.FormatInt(n, 10)
		}
		if got != want {
			t.Errorf("engine-int %q = %q, want %q", in, got, want)
		}
	}
}

func TestEnginePct(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]float64{"80": 80, "90junk": 90, "\xef\xbb\xbf70": 70, "1e1": 10, ".5": 0.5} {
		if got, ok := enginePct(in); !ok || got != want {
			t.Errorf("enginePct(%q) = %v %v, want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "0", "101", "x", "-5", "nan"} {
		if _, ok := enginePct(in); ok {
			t.Errorf("enginePct(%q) must be invalid", in)
		}
	}
}

func TestEngineTriggerDividesBeforeMultiplying(t *testing.T) {
	t.Parallel()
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
	rows := []string{"135000", "40000\tkimi-k3"}
	if got := HazardMessage(rows, false); got != "" {
		t.Fatalf("expected silent default hazard message, got %q", got)
	}
	if got := HazardMessage(rows, true); got != "hid kimi-k3 (40k) from /model (limit < 135k compact threshold)" {
		t.Fatal(got)
	}
	many := append([]string{"100000"}, "5000\ta", "4000\tb", "3000\tc", "2000\td", "1000\te")
	if got := HazardMessage(many, true); got != "hid a (5k), b (4k), c (3k) +2 more from /model (limit < 100k compact threshold)" {
		t.Fatal(got)
	}
	if HazardMessage([]string{"1"}, true) != "" {
		t.Fatal("a trigger alone says nothing")
	}
}

func pickerFile(t *testing.T) (profiles, path string) {
	t.Helper()
	profiles = filepath.Join(t.TempDir(), "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "p"), 0o700); err != nil {
		t.Fatal(err)
	}
	return profiles, filepath.Join(profiles, "p", ".claude.json")
}

func TestPickerRewriteKeepsTheUsersKeyOrder(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	if err := os.WriteFile(path, []byte(`{"zeta": 1.0, "alpha": {"y": 1, "b": 2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(doc *ordjson.Obj) bool { doc.Set("mid", true); return true }, savePickerJSON)
	got, _ := os.ReadFile(path)
	if want := "{\n  \"zeta\": 1.0,\n  \"alpha\": {\n    \"y\": 1,\n    \"b\": 2\n  },\n  \"mid\": true\n}"; string(got) != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLaunchDiagnosticsKeepsTheWarningsWhenALayerCannotBeMerged(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	layer := filepath.Join(dir, "settings.profile.json")
	if err := os.WriteFile(settings, []byte(`{"model":"claude-x-dd-ved"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layer, []byte(`{"$ccmorphUnset": null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := LaunchDiagnostics(DiagIn{Source: DiagSource{Paths: []string{layer}, Settings: settings}, PctInEnv: true})
	if len(got) != 1 || got[0] != (Record{"disguised", "dev"}) {
		t.Fatalf("records = %q", got)
	}
}

func TestPickerRewriteKeepsALoneSurrogateByteForByte(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	want := "{\n  \"history\": [\n    \"a b\\ud83d c\"\n  ]\n}"
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(*ordjson.Obj) bool { return true }, savePickerJSON)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("the rewrite changed the file:\n got %q\nwant %q", got, want)
	}
}

func TestPickerRewriteLeavesInvalidUTF8Alone(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	want := "{\"k\":\"l\xe9on\"}"
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(doc *ordjson.Obj) bool { doc.Set("x", true); return true }, savePickerJSON)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("the rewrite changed the file:\n got %q\nwant %q", got, want)
	}
}
