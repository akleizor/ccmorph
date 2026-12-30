package cli

// Guards and behavior pins for the GH-1737 extraction: the context helper
// unit — engineInt, withheld, projectionArgs and (*launcher).reportInvariant —
// must live in context_helpers.go, under the same package clause as
// context.go, and the focused tests here pin what those four helpers do.
// The guards place no rule on where context.go's other declarations live.

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/settingscompose"
)

// TestEngineIntNormalizesEngineIntegers pins engineInt: a value the engine
// reads comes back as its plain decimal form (a grouped spelling normalized),
// and anything the engine rejects — unparseable, empty, non-positive — comes
// back as "".
func TestEngineIntNormalizesEngineIntegers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"200000", "200000"},
		{"100,000", "100000"},
		{"1e5", "100000"},
		{"abc", ""},
		{"", ""},
		{"0", ""},
		{"-5", ""},
	} {
		if got := engineInt(tc.in); got != tc.want {
			t.Errorf("engineInt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestWithheldDefaultsToZeroAndHonorsEnv pins withheld: the fatal-withhold
// flag reads "0" when CCMORPH_WITHHOLD_FATAL carries nothing, and the
// variable's own value when it carries one.
func TestWithheldDefaultsToZeroAndHonorsEnv(t *testing.T) {
	t.Setenv("CCMORPH_WITHHOLD_FATAL", "")
	if got := withheld(); got != "0" {
		t.Errorf("withheld() with the variable unset-read = %q, want \"0\"", got)
	}
	t.Setenv("CCMORPH_WITHHOLD_FATAL", "1")
	if got := withheld(); got != "1" {
		t.Errorf("withheld() with CCMORPH_WITHHOLD_FATAL=1 = %q, want \"1\"", got)
	}
}

// TestProjectionArgsPreservesOptionsAndAppendsStrips pins projectionArgs: the
// launch's options lead in their own order, every penv entry with an "=" adds
// one --strip <key> pair after them, an entry without "=" adds nothing, and
// the caller's option slice is not the answer's backing store.
func TestProjectionArgsPreservesOptionsAndAppendsStrips(t *testing.T) {
	t.Parallel()
	opts := []string{"--acw", "200000", "--model-acw", "{}"}
	got := projectionArgs(opts, []string{"A=1", "junk", "B=", "C=2"})
	want := []string{"--acw", "200000", "--model-acw", "{}", "--strip", "A", "--strip", "B", "--strip", "C"}
	if !slices.Equal(got, want) {
		t.Fatalf("projectionArgs = %q, want %q", got, want)
	}
	if !slices.Equal(opts, []string{"--acw", "200000", "--model-acw", "{}"}) {
		t.Fatalf("caller's opts were mutated: %q", opts)
	}
	if got := projectionArgs(nil, nil); len(got) != 0 {
		t.Fatalf("projectionArgs(nil, nil) = %q, want no args", got)
	}
}

// TestReportInvariantWarnsDisguisedAndMultilineUnsafe pins reportInvariant: a
// disguised record warns once naming the profile and the suggested id, an
// unsafe record warns once per non-empty line, and records of other kinds
// print nothing. A warning, never a refusal: the launcher keeps running.
func TestReportInvariantWarnsDisguisedAndMultilineUnsafe(t *testing.T) {
	l := &launcher{}
	saved := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	l.ctx().reportInvariant("p", []ops.Record{
		{Kind: "disguised", Text: "claude-opus-5-5"},
		{Kind: "unsafe", Text: "first line\n\nsecond line\n"},
		{Kind: "policy", Text: "75"},
	})
	w.Close()
	os.Stderr = saved
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	want := []string{
		"ccmorph: 'p' uses a disguised model id (capped at 200k) — select claude-opus-5-5",
		"ccmorph: 'p': first line",
		"ccmorph: 'p': second line",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reportInvariant printed\n%q\nwant\n%q", got, want)
	}
}

func TestProjectionFallbackNeedsUsableSettingsAudit57(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		usable     bool
	}{
		{"missing", "", true}, {"valid", `{}`, true}, {"garbage", `{`, false},
		{"empty", "", false}, {"null", `null`, false}, {"array", `[]`, false}, {"fifo", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, l.conf("demo"), "type=sub\nemail=fixture@example.test\n", 0o600)
			home := filepath.Join(l.profileDirs, "demo")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			extraWrite(t, filepath.Join(home, "cache"), "blocks the projection lock", 0o600)
			extraWrite(t, filepath.Join(home, settingscompose.LayerFile), `{}`, 0o600)
			gen := filepath.Join(home, settingscompose.GeneratedFile)
			switch tc.name {
			case "missing":
			case "fifo":
				if err := syscall.Mkfifo(gen, 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				extraWrite(t, gen, tc.body, 0o600)
			}
			var ok bool
			_, stderr, _ := capturePrepareOutput(t, func() int {
				ok = (contextPlanner{env: l.runtimeEnv()}).projectContextSettings("demo", nil, nil, false, contextProjection{})
				return 0
			})
			want := gen
			if tc.usable {
				want = "using previously generated settings"
			}
			if ok != tc.usable || !strings.Contains(stderr, want) {
				t.Fatalf("unexpected fallback result: ok=%t, want %q in %q", ok, want, stderr)
			}
		})
	}
}
