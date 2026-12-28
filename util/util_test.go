package util

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	// 700,000 * (70/100): multiplying first lands one token high.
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

func TestUnwireStatuslineKeepsOthers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	write := func(command string) {
		os.WriteFile(path, []byte(`{"statusLine":{"command":"`+command+`"},"x":1}`), 0o600)
	}
	// Either directory ccmorph ever wired from is cleaned up, the other keys kept.
	for _, owned := range []string{"/state/statusline", "/lib/statusline"} {
		write(owned)
		UnwireStatusline(path, "/state/statusline", "/lib/statusline")
		if b, _ := os.ReadFile(path); string(b) != "{\n  \"x\": 1\n}\n" {
			t.Fatalf("%s: %q", owned, b)
		}
	}
	// A user's own bar stays, even one whose path merely collides with ccmorph's.
	for _, theirs := range []string{"/theirs", "/Users/me/bin/ccmorph/statusline"} {
		write(theirs)
		UnwireStatusline(path, "/state/statusline", "/lib/statusline")
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), theirs) {
			t.Fatalf("%s must stay: %q", theirs, b)
		}
	}
}

func migrateFixture(t *testing.T) (legacy, target string) {
	root := t.TempDir()
	legacy = filepath.Join(root, ".claude-profiles")
	target = filepath.Join(root, ".config", "ccmorph", "profiles")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(legacy, "fixture"), []byte("untouched"), 0o600)
	return
}

// pickerFile is a .claude.json in profile p's home under a fresh profiles dir:
// the picker's rewrite takes the profile's live lock beside that dir (#861).
func pickerFile(t *testing.T) (profiles, path string) {
	t.Helper()
	profiles = filepath.Join(t.TempDir(), "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "p"), 0o700); err != nil {
		t.Fatal(err)
	}
	return profiles, filepath.Join(profiles, "p", ".claude.json")
}

// .claude.json is the user's file: a rewrite that changes one key keeps the others where they were.
func TestPickerRewriteKeepsTheUsersKeyOrder(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	if err := os.WriteFile(path, []byte(`{"zeta": 1.0, "alpha": {"y": 1, "b": 2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(doc *ordjson.Obj) bool { doc.Set("mid", true); return true })
	got, _ := os.ReadFile(path)
	if want := "{\n  \"zeta\": 1.0,\n  \"alpha\": {\n    \"y\": 1,\n    \"b\": 2\n  },\n  \"mid\": true\n}"; string(got) != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestMigrateRefusesACrossDeviceMoveWithoutCopying(t *testing.T) {
	legacy, target := migrateFixture(t)
	old := rename
	rename = func(string, string) error { return &os.LinkError{Op: "rename", Err: syscall.EXDEV} }
	defer func() { rename = old }()
	if _, err := MigrateProfileHome(legacy, target); err == nil {
		t.Fatal("a cross-device move must fail")
	}
	if b, _ := os.ReadFile(filepath.Join(legacy, "fixture")); string(b) != "untouched" {
		t.Fatal("legacy home must stay")
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("nothing may be copied")
	}
}

func TestMigrateRestoresTheOriginalWhenTheAliasFails(t *testing.T) {
	legacy, target := migrateFixture(t)
	old := symlink
	symlink = func(string, string) error { return errors.New("simulated alias failure") }
	defer func() { symlink = old }()
	if _, err := MigrateProfileHome(legacy, target); err == nil {
		t.Fatal("a failed alias must fail the migration")
	}
	fi, err := os.Lstat(legacy)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("the original directory must be back, not a link")
	}
	if b, _ := os.ReadFile(filepath.Join(legacy, "fixture")); string(b) != "untouched" {
		t.Fatal("content lost")
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the moved copy must be gone")
	}
}

func storeFixture(t *testing.T) (conf, settings string) {
	dir := t.TempDir()
	conf = filepath.Join(dir, "demo.conf")
	settings = filepath.Join(dir, "profiles", "demo", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o700)
	os.WriteFile(conf, []byte("type=apikey\napi_key=k\nbase_url=https://old.invalid\n"), 0o600)
	os.WriteFile(settings, []byte(`{"env":{"ANTHROPIC_MODEL":"old"},"other":true}`), 0o600)
	return
}

func leftovers(t *testing.T, dirs ...string) {
	for _, d := range dirs {
		if m, _ := filepath.Glob(filepath.Join(d, ".configure.*")); len(m) > 0 {
			t.Fatalf("staging files left in %s: %v", d, m)
		}
	}
}

func TestConfigStoreFailedConfReplacementLeavesBothFilesAlone(t *testing.T) {
	conf, settings := storeFixture(t)
	beforeConf, _ := os.ReadFile(conf)
	beforeSettings, _ := os.ReadFile(settings)
	old := replaceFile
	replaceFile = func(string, string) error { return errors.New("simulated replace failure") }
	defer func() { replaceFile = old }()
	var errw bytes.Buffer
	if _, rc := ConfigStore(StoreArgs{Op: "set", Conf: conf, Settings: settings, Shared: filepath.Join(filepath.Dir(conf), "shared.json"),
		Change: StoreChange{Model: "new"}}, &errw); rc != 1 {
		t.Fatalf("rc=%d", rc)
	}
	if !strings.Contains(errw.String(), "simulated replace failure") {
		t.Fatal(errw.String())
	}
	if a, _ := os.ReadFile(conf); string(a) != string(beforeConf) {
		t.Fatalf("conf changed: %q", a)
	}
	if a, _ := os.ReadFile(settings); string(a) != string(beforeSettings) {
		t.Fatalf("settings changed: %q", a)
	}
	leftovers(t, filepath.Dir(conf), filepath.Dir(settings))
}

func TestConfigStoreRollsTheConfBackWhenTheSettingsReplacementFails(t *testing.T) {
	conf, settings := storeFixture(t)
	beforeConf, _ := os.ReadFile(conf)
	beforeSettings, _ := os.ReadFile(settings)
	old := replaceFile
	replaceFile = func(from, to string) error {
		if to == settings {
			return errors.New("simulated replace failure")
		}
		return os.Rename(from, to)
	}
	defer func() { replaceFile = old }()
	var errw bytes.Buffer
	if _, rc := ConfigStore(StoreArgs{Op: "prepare-launch", Conf: conf, Settings: settings, Shared: filepath.Join(filepath.Dir(conf), "shared.json")}, &errw); rc != 1 {
		t.Fatalf("rc=%d %s", rc, errw.String())
	}
	if a, _ := os.ReadFile(conf); string(a) != string(beforeConf) {
		t.Fatalf("the seed must be rolled back: %q", a)
	}
	if a, _ := os.ReadFile(settings); string(a) != string(beforeSettings) {
		t.Fatalf("native settings changed: %q", a)
	}
	leftovers(t, filepath.Dir(conf), filepath.Dir(settings))
}

func TestLaunchDiagnosticsKeepsTheWarningsWhenALayerCannotBeMerged(t *testing.T) {
	// A null $ccmorphUnset makes the merge raise TypeError; Python dropped only the
	// env answers and still printed the warnings that read settings.json.
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	layer := filepath.Join(dir, "settings.profile.json")
	if err := os.WriteFile(settings, []byte(`{"model":"claude-x-dd-ved"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layer, []byte(`{"$ccmorphUnset": null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := LaunchDiagnostics(DiagIn{Paths: []string{layer}, Settings: settings, PctInEnv: true})
	if len(got) != 1 || got[0] != (Record{"disguised", "dev"}) {
		t.Fatalf("records = %q", got)
	}
}

// .claude.json is the user's file: a value Python round-tripped unchanged
// must come back byte-for-byte. An unpaired \ud83d escape used to be decoded
// to a surrogate and written out as U+FFFD, silently mutating the file.
func TestPickerRewriteKeepsALoneSurrogateByteForByte(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	want := "{\n  \"history\": [\n    \"a b\\ud83d c\"\n  ]\n}"
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(*ordjson.Obj) bool { return true })
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("the rewrite changed the file:\n got %q\nwant %q", got, want)
	}
}

// A file with raw invalid UTF-8 is refused, never accepted and rewritten with
// the replacement character.
func TestPickerRewriteLeavesInvalidUTF8Alone(t *testing.T) {
	t.Parallel()
	profiles, path := pickerFile(t)
	want := "{\"k\":\"l\xe9on\"}"
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(profiles, "p", path, func(doc *ordjson.Obj) bool { doc.Set("x", true); return true })
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("the rewrite changed the file:\n got %q\nwant %q", got, want)
	}
}

// SLIM-03: `util profile-read` and `util profile-env` left with the zsh launch
// that read them (SLIM-02). The words answer like any other unknown verb:
// usage on stderr, exit 2, stdout silent — even in a v0.4.3 launcher's
// 5-operand form (#137).
func TestLegacyProfileVerbsAnswerUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, verb := range []string{"profile-read", "profile-env"} {
		if verbs[verb] != nil {
			t.Errorf("util still dispatches %q", verb)
		}
		for _, args := range [][]string{
			{verb, dir, "gone", "0", "PL", "ML"},
			{verb, dir, "gone", "0"},
			{verb, dir, "gone"},
		} {
			var out, errw bytes.Buffer
			if got := Main(args, nil, &out, &errw); got != 2 {
				t.Errorf("%v = %d, want 2", args, got)
			}
			if !strings.HasPrefix(errw.String(), "usage: ccmorph-core util") {
				t.Errorf("%v answered stderr %q, want the usage line", args, errw.String())
			}
			if out.Len() != 0 {
				t.Errorf("%v wrote %q to stdout, want nothing", args, out.String())
			}
		}
	}
}

// TestRetiredInstallerUtilVerbsAreRejected ensures the shell-era installer
// verbs removed in SLIM-13 stay off the `util` dispatch table now that the
// installer calls Go helpers in-process.
func TestRetiredInstallerUtilVerbsAreRejected(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"normalize-plugin-index", "compinit-runs", "fpath-bound"} {
		if got := Main([]string{verb}, nil, io.Discard, io.Discard); got != 2 {
			t.Errorf("Main(%q) = %d, want 2 (retired verb)", verb, got)
		}
	}
}
