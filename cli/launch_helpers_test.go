package cli

// Guards and focused behavior pins for the GH-1752 extraction: the pure
// env/store/numeric unit — libexecForExecutable, storeSaves, digits, posInt,
// envGet, envHas and envDrop — must live in launch_helpers.go, under the same
// package clause as launch.go, and the tests here pin what those helpers do.
// The guards place no rule on where launch.go's other declarations live.

import (
	"go/parser"
	"go/token"
	"math"
	"slices"
	"strconv"
	"testing"
)

// launchHelpersUnitDecls are the declarations the GH-1752 extraction moves
// out of launch.go into launch_helpers.go: the seven the issue names. All are
// free functions or the digits regexp; none is a method.
var launchHelpersUnitDecls = []string{
	"func libexecForExecutable", "func storeSaves", "func posInt",
	"func envGet", "func envHas", "func envDrop", "var digits",
}

// TestLaunchHelpersUnitLivesInLaunchHelpersFile is the record of the boundary
// #1752 draws: every declaration of the extracted unit resolves in
// launch_helpers.go and nowhere else in package cli. Before the move
// launch_helpers.go is not part of the package, so this test fails on the
// pre-change tree.
func TestLaunchHelpersUnitLivesInLaunchHelpersFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["launch_helpers.go"] == nil {
		t.Fatal("launch_helpers.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range launchHelpersUnitDecls {
		if at := declared[want]; at != "launch_helpers.go" {
			t.Errorf("%s is declared in %q, want launch_helpers.go", want, at)
		}
	}
}

// TestLaunchHelpersFileSamePackageClause guards that launch_helpers.go joins
// cli's package exactly as launch.go names it: cli holds one package clause,
// so the moved helpers stay package-private and reachable from its tests.
func TestLaunchHelpersFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"launch.go", "launch_helpers.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause launch.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestEnvGetLastValueWins pins the lookup the zsh loops kept: the last copy
// of a key answers, a value carries its own '=' whole, an empty value is
// still an answer, a key that only prefixes another name never matches, and
// anything absent gives the zero value with false.
func TestEnvGetLastValueWins(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", "B=x=y", "A=2", "EMPTY=", "AB=3"}
	if v, ok := envGet(env, "A"); !ok || v != "2" {
		t.Errorf(`envGet last: got %q %v, want "2" true`, v, ok)
	}
	if v, ok := envGet(env, "B"); !ok || v != "x=y" {
		t.Errorf(`envGet value with '=': got %q %v, want "x=y" true`, v, ok)
	}
	if v, ok := envGet(env, "EMPTY"); !ok || v != "" {
		t.Errorf(`envGet empty value: got %q %v, want "" true`, v, ok)
	}
	if v, ok := envGet(env, "AB"); !ok || v != "3" {
		t.Errorf(`envGet prefix key: got %q %v, want "3" true`, v, ok)
	}
	if v, ok := envGet(env, "C"); ok || v != "" {
		t.Errorf("envGet absent: got %q %v, want \"\" false", v, ok)
	}
	if _, ok := envGet(nil, "A"); ok {
		t.Error("envGet on a nil env must answer absent")
	}
	if _, ok := envGet([]string{"NOEQ"}, ""); ok {
		t.Error(`an entry with no '=' must not match even the empty key`)
	}
}

// TestEnvHasPresentAndAbsent pins presence: a key answers true even with an
// empty value, a missing key and a nil env answer false.
func TestEnvHasPresentAndAbsent(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", "EMPTY="}
	if !envHas(env, "A") {
		t.Error(`envHas("A") = false, want true`)
	}
	if !envHas(env, "EMPTY") {
		t.Error(`envHas("EMPTY") = false, want true: an empty value is still present`)
	}
	if envHas(env, "B") {
		t.Error(`envHas("B") = true, want false`)
	}
	if envHas(nil, "A") {
		t.Error("envHas on a nil env = true, want false")
	}
}

// TestEnvDropRemovesKeyCopiesAndNeverMutates pins the delete: every copy of
// key goes and the list order of the rest survives, a longer name sharing the
// prefix stays ("A" never drops "APPLE=2"), and the input slice is never
// touched — neither on the path that deletes nor on the no-op path.
func TestEnvDropRemovesKeyCopiesAndNeverMutates(t *testing.T) {
	t.Parallel()
	orig := []string{"A=1", "APPLE=2", "B=3", "A=4"}
	want := []string{"A=1", "APPLE=2", "B=3", "A=4"}
	if got := envDrop(orig, "A"); !slices.Equal(got, []string{"APPLE=2", "B=3"}) {
		t.Errorf(`envDrop "A": got %q, want ["APPLE=2" "B=3"]`, got)
	}
	if !slices.Equal(orig, want) {
		t.Errorf("envDrop mutated its input: %q, want %q", orig, want)
	}
	if got := envDrop(orig, "A"); &got[0] == &orig[0] {
		t.Error("envDrop must return a copy, never the input's backing array")
	}
	if got := envDrop([]string{"A=1"}, "A"); len(got) != 0 {
		t.Errorf(`envDrop of the only key: got %q, want empty`, got)
	}
	if got := envDrop(nil, "A"); len(got) != 0 {
		t.Errorf(`envDrop on a nil env: got %q, want empty`, got)
	}
	kept := envDrop(orig, "C")
	if !slices.Equal(kept, want) {
		t.Errorf(`envDrop absent key: got %q, want %q`, kept, want)
	}
	kept[0] = "CLOBBERED"
	if !slices.Equal(orig, want) {
		t.Errorf("envDrop's no-op result shares the input's backing array: %q", orig)
	}
}

// TestPosIntAcceptsOnlyPositiveDecimalDigits pins the numeric gate: only an
// all-digit string naming a positive int64 passes; zero, a sign, a stray
// character or space, the empty string and an int64 overflow all fail.
func TestPosIntAcceptsOnlyPositiveDecimalDigits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		s    string
		want int64
		ok   bool
	}{
		{"42", 42, true},
		{"007", 7, true}, // leading zeros are digits too
		{strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64, true},
		{"0", 0, false}, // positive means greater than zero
		{"-5", 0, false},
		{"+5", 0, false},
		{"5x", 0, false},
		{" 5", 0, false},
		{"", 0, false},
		{"9223372036854775808", 0, false}, // all digits, past int64: no answer
	} {
		n, ok := posInt(tc.s)
		if ok != tc.ok {
			t.Errorf("posInt(%q) ok = %v, want %v", tc.s, ok, tc.ok)
			continue
		}
		if tc.ok && n != tc.want {
			t.Errorf("posInt(%q) = %d, want %d", tc.s, n, tc.want)
		}
	}
}

// TestDigitsMatchOnlyWholeDecimalRuns pins the regexp the numeric gate reads:
// a run of digits answers only when it is the whole string — anchors and all.
func TestDigitsMatchOnlyWholeDecimalRuns(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"42", "0", "007", strconv.FormatInt(math.MaxInt64, 10)} {
		if !digits.MatchString(s) {
			t.Errorf("digits.MatchString(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "5x", "x5", " 5", "5 ", "-5", "+5", "1_0", "0x5", "١٢"} {
		if digits.MatchString(s) {
			t.Errorf("digits.MatchString(%q) = true, want false", s)
		}
	}
}

// TestStoreSavesClassifiesStoreOps pins which ops drop the memoized store and
// conf reads: the five save ops util/store.go writes with, and nothing else —
// the read ops, the empty op and a wrong-case spelling are not saves.
func TestStoreSavesClassifiesStoreOps(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"set", "configure", "seed-model-defaults", "prepare-launch", "migrate-native"} {
		if !storeSaves(op) {
			t.Errorf("storeSaves(%q) = false, want true", op)
		}
	}
	for _, op := range []string{"get", "model-settings", "snapshot", "", "SET", "set-model-defaults"} {
		if storeSaves(op) {
			t.Errorf("storeSaves(%q) = true, want false", op)
		}
	}
}

// TestLibexecForExecutableMapsInstallLayouts pins the path mapping: an
// executable hard-linked into <root>/bin resolves to <root>/libexec, one
// already in libexec and one in any other directory stay where they sit, and
// a bare name with no directory has no bin/ to trade.
func TestLibexecForExecutableMapsInstallLayouts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ exe, want string }{
		{"/opt/ccmorph/bin/ccmorph", "/opt/ccmorph/libexec"},
		{"/opt/ccmorph/libexec/ccmorph-core", "/opt/ccmorph/libexec"},
		{"/opt/homebrew/Cellar/ccmorph/1.2/bin/ccmorph-core", "/opt/homebrew/Cellar/ccmorph/1.2/libexec"},
		{"/bin/ccmorph", "/libexec"},
		{"/opt/ccmorph/misc/ccmorph-core", "/opt/ccmorph/misc"},
		{"/opt/ccmorph/bin/extra/ccmorph", "/opt/ccmorph/bin/extra"},
		{"ccmorph", "."},
	} {
		if got := libexecForExecutable(tc.exe); got != tc.want {
			t.Errorf("libexecForExecutable(%q) = %q, want %q", tc.exe, got, tc.want)
		}
	}
}
