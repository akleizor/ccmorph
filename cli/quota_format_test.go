package cli

// Guards and behavior pins for the GH-1745 extraction: the context/warning
// formatting unit — envCeiling, contextAnswer, notServedAdvice, listingAdvice,
// unlistedWarningText and warnLines — must live in quota_format.go, under the
// same package clause as quota.go, and the focused tests here pin what those
// six helpers do. The guards place no rule on where quota.go's other
// declarations live.

import (
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// quotaFormatUnitDecls are the declarations the GH-1745 extraction moves out
// of quota.go into quota_format.go: the six helpers the issue names. All six
// are free functions; a method would be keyed by receiver and name.
var quotaFormatUnitDecls = []string{
	"func envCeiling", "func contextAnswer", "func notServedAdvice",
	"func listingAdvice", "func unlistedWarningText", "func warnLines",
}

// TestQuotaFormatUnitLivesInQuotaFormatFile is the record of the boundary
// #1745 draws: every declaration of the context/warning formatting unit
// resolves in quota_format.go and nowhere else in package cli. Before the
// move quota_format.go is not part of the package, so this test fails on the
// pre-change tree.
func TestQuotaFormatUnitLivesInQuotaFormatFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["quota_format.go"] == nil {
		t.Fatal("quota_format.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range quotaFormatUnitDecls {
		if at := declared[want]; at != "quota_format.go" {
			t.Errorf("%s is declared in %q, want quota_format.go", want, at)
		}
	}
}

// TestQuotaFormatFileSamePackageClause guards that quota_format.go joins cli's
// package exactly as quota.go names it: cli holds one package clause, so the
// moved helpers stay package-private to cli and reachable from its tests.
func TestQuotaFormatFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"quota.go", "quota_format.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause quota.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestEnvCeilingAnswersOnlyForAKeyTheEngineAccepts pins envCeiling at its own
// seam (#372): the count comes from the one profile key and nowhere else, and
// a value the engine's parse refuses is no ceiling. The engine's grammar is
// util's to pin — TestEnvCeilingReadsTheHandSetCapAsLaunchDoesIssue372 holds
// the spellings a profile actually carries; these are the delegation and the
// key: an absent or nil conf answers nothing, padding does not change the
// count launch reads, and a negative or empty value is refused.
func TestEnvCeilingAnswersOnlyForAKeyTheEngineAccepts(t *testing.T) {
	t.Parallel()
	const k = "env.CLAUDE_CODE_MAX_CONTEXT_TOKENS"
	for _, tc := range []struct {
		f    map[string]string
		want int64
		ok   bool
	}{
		{nil, 0, false},
		{map[string]string{"type": "apikey"}, 0, false},
		{map[string]string{k: "  200000  "}, 200000, true},
		{map[string]string{k: "-200000"}, 0, false},
		{map[string]string{k: ""}, 0, false},
	} {
		if got, ok := envCeiling(tc.f); got != tc.want || ok != tc.ok {
			t.Errorf("envCeiling(%v) = %d, %v; want %d, %v", tc.f, got, ok, tc.want, tc.ok)
		}
	}
}

// TestContextAnswerTellsTheLoudestProvenance pins the one provenance a read
// line names when more than one could claim it (#372): the switch's order is
// the sentence's meaning — a cap set by hand outranks the untouched default,
// and untouched outranks an estimate, because what the session runs is the
// cap, else the default, else the estimate. The count is comma-grouped so a
// seven-digit window reads with its separators.
func TestContextAnswerTellsTheLoudestProvenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label    string
		unprobed bool
		want     string
	}{
		{"manual", true, "set by hand"},
		{"manual", false, "set by hand"},
		{"catalogue-estimate", true, "left at Claude Code's default"},
		{"catalogue-estimate", false, "estimated from the model catalogue"},
		{"probed", true, "left at Claude Code's default"},
		{"", true, "left at Claude Code's default"},
		{"", false, "found by ccmorph"},
	} {
		got := contextAnswer("gw", "m", 1234567, tc.label, tc.unprobed)
		want := "gw: m context 1,234,567 tokens · " + tc.want
		if got != want {
			t.Errorf("contextAnswer(label %q, unprobed=%v) = %q, want %q", tc.label, tc.unprobed, got, want)
		}
	}
}

// TestNotServedAdviceIsOneSentenceNamingTheListingCommand pins the read
// form's refusal (#268) as the whole sentence, not just a substring: the
// model, the profile it is not served by, and the one command that lists what
// the route does carry — spelled exactly as listingAdvice answers, including
// the kind the validator lets through unnamed, which keeps the plain listing.
func TestNotServedAdviceIsOneSentenceNamingTheListingCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, want string }{
		{"apikey", "m-1 is not served by gw. Run: ccmorph models gw"},
		{"provider", "m-1 is not served by gw. Run: ccmorph models probe gw"},
		{"sub", "m-1 is not served by gw. Run: ccmorph set gw model -i"},
		{"token", "m-1 is not served by gw. Run: ccmorph set gw model -i"},
		{"", "m-1 is not served by gw. Run: ccmorph models gw"},
	} {
		if got := notServedAdvice("m-1", "gw", tc.typ); got != tc.want {
			t.Errorf("notServedAdvice with type %q = %q, want %q", tc.typ, got, tc.want)
		}
	}
}

// TestListingAdviceNamesTheCommandPerRoute pins the listing policy at its own
// seam (#449, from #390): models refuses a sub or token profile and so does
// probe, a provider's listing is read by its probe, and everything else —
// including a kind spelled neither way — answers through the plain listing.
// #562's noModelList line reads this same function, so the table is the whole
// policy and it lives here alone.
func TestListingAdviceNamesTheCommandPerRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, want string }{
		{"provider", "ccmorph models probe p"},
		{"sub", "ccmorph set p model -i"},
		{"token", "ccmorph set p model -i"},
		{"apikey", "ccmorph models p"},
		{"", "ccmorph models p"},
		{"gateway-ish", "ccmorph models p"},
	} {
		if got := listingAdvice("p", tc.typ); got != tc.want {
			t.Errorf("listingAdvice(p, %q) = %q, want %q", tc.typ, got, tc.want)
		}
	}
}

// TestUnlistedWarningTextIsTheSentenceWithItsAdvice pins the set form's
// warning (#370) as the exact sentence: the quoted model, the profile whose
// listing omits it, the reason the saved limit still stands, and advice that
// follows listingAdvice's route rule — a provider is sent to its probe, a sub
// or token profile to set's picker, never to a command that would refuse them.
func TestUnlistedWarningTextIsTheSentenceWithItsAdvice(t *testing.T) {
	t.Parallel()
	const head = "'x-model' is not listed by p; the limit is saved for when it appears. Check the listing with: "
	for _, tc := range []struct{ typ, advice string }{
		{"provider", "ccmorph models probe p"},
		{"sub", "ccmorph set p model -i"},
		{"token", "ccmorph set p model -i"},
		{"apikey", "ccmorph models p"},
	} {
		if got, want := unlistedWarningText("x-model", "p", tc.typ), head+tc.advice; got != want {
			t.Errorf("unlistedWarningText with type %q = %q, want %q", tc.typ, got, want)
		}
	}
}

// TestWarnLinesPrefixesAndNeverCutsAWord pins warnLines at its seam (#364,
// #370): an empty message prints nothing; width 0 — a pipe or file — keeps the
// whole warning on one prefixed line; a wrapped warning keeps every line
// within the width, carries the prefix on the first line alone, and loses or
// splits no word; and a word wider than the width stands on a line of its own
// rather than being cut.
func TestWarnLinesPrefixesAndNeverCutsAWord(t *testing.T) {
	t.Parallel()
	if lines := warnLines("", 80); lines != nil {
		t.Errorf(`warnLines("", 80) = %q, want nothing printed`, lines)
	}
	if one := warnLines("single line message", 0); len(one) != 1 || one[0] != "ccmorph: warning: single line message" {
		t.Errorf("width 0 must keep the whole warning on one full line, got %q", one)
	}
	lines := warnLines("alpha beta gamma delta epsilon zeta", 25)
	if len(lines) < 2 {
		t.Fatalf("a warning of 53 cells must wrap at 25 columns: %q", lines)
	}
	if !strings.HasPrefix(lines[0], "ccmorph: warning: ") {
		t.Errorf("the prefix belongs on the first line: %q", lines)
	}
	if got := strings.Count(strings.Join(lines, " "), "ccmorph: warning: "); got != 1 {
		t.Errorf("the prefix appears exactly once, seen %d times: %q", got, lines)
	}
	for _, line := range lines {
		if cells(line) > 25 {
			t.Errorf("line of %d cells exceeds the 25-column width: %q", cells(line), line)
		}
	}
	if got, want := strings.Join(strings.Fields(strings.Join(lines, " ")), " "),
		"ccmorph: warning: alpha beta gamma delta epsilon zeta"; got != want {
		t.Errorf("wrapping cut or lost words:\n got: %q\nwant: %q", got, want)
	}
	long := warnLines("supercalifragilisticexpialidocious tail", 10)
	if !slices.ContainsFunc(long, func(l string) bool { return strings.HasPrefix(l, "supercali") }) ||
		!slices.Contains(long, "tail") {
		t.Errorf("a word wider than the width keeps a line of its own, unsplit: %q", long)
	}
}
