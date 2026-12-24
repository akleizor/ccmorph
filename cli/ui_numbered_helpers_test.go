package cli

// Guards and behavior pins for the GH-1758 extraction: the pure numbered-menu
// helpers — inputEndedStatus, numberWindow, the numberMode type with its
// numberPipe/numberDumb/numberFold constants, numberPrompt, numberMiss and
// matchRows — must live in ui_numbered_helpers.go, under the same package
// clause as ui_numbered.go, and the focused tests here pin what those helpers
// do. The guards place no rule on where ui_numbered.go's interactive methods
// live; that boundary is the landed #1705 guard's record.

import (
	"go/parser"
	"go/token"
	"syscall"
	"testing"
)

// numberedHelpersUnitDecls are the declarations the GH-1758 extraction moves
// out of ui_numbered.go into ui_numbered_helpers.go: the pure helpers the
// issue names. All are free functions, a type, or consts; no method moves.
var numberedHelpersUnitDecls = []string{
	"func inputEndedStatus", "func numberWindow",
	"type numberMode", "const numberPipe", "const numberDumb", "const numberFold",
	"func numberPrompt", "const numberMiss", "func matchRows",
}

// TestUINumberedHelpersLiveInTheHelpersFile is the record of the boundary
// #1758 draws: every declaration of the pure numbered-menu helpers resolves
// in ui_numbered_helpers.go and nowhere else in package cli. Before the move
// ui_numbered_helpers.go is not part of the package, so this test fails on
// the pre-change tree.
func TestUINumberedHelpersLiveInTheHelpersFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["ui_numbered_helpers.go"] == nil {
		t.Fatal("ui_numbered_helpers.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range numberedHelpersUnitDecls {
		if at := declared[want]; at != "ui_numbered_helpers.go" {
			t.Errorf("%s is declared in %q, want ui_numbered_helpers.go", want, at)
		}
	}
}

// TestUINumberedHelpersFileSamePackageClause guards that ui_numbered_helpers.go
// joins cli's package exactly as ui_numbered.go names it: cli holds one package
// clause, so the moved helpers stay package-private to cli and reachable from
// its tests.
func TestUINumberedHelpersFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"ui_numbered.go", "ui_numbered_helpers.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause ui_numbered.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestInputEndedStatusNamesOnlyEndedInput pins which picker statuses mean the
// input itself ended: the closed-terminal result and SIGHUP answer true; a
// clean 0 and the statuses of the other signals a picker can hand back —
// the deliberate leaves a caller reads apart — answer false.
func TestInputEndedStatusNamesOnlyEndedInput(t *testing.T) {
	t.Parallel()
	if !inputEndedStatus(uiInputEnded) {
		t.Errorf("inputEndedStatus(uiInputEnded) = false, want true")
	}
	if !inputEndedStatus(sigRC(syscall.SIGHUP)) {
		t.Errorf("inputEndedStatus(sigRC(SIGHUP)) = false, want true")
	}
	if inputEndedStatus(0) {
		t.Errorf("inputEndedStatus(0) = true, want false: an answered menu is not an ended input")
	}
	if inputEndedStatus(sigRC(syscall.SIGINT)) {
		t.Errorf("inputEndedStatus(sigRC(SIGINT)) = true, want false: a ctrl-C leave is deliberate")
	}
	if inputEndedStatus(sigRC(syscall.SIGTERM)) {
		t.Errorf("inputEndedStatus(sigRC(SIGTERM)) = true, want false: a term leave is the ordinary one")
	}
}

// TestNumberWindowCutsOnlyWhatTheScreenCannotHold pins the window at its
// boundaries: a list plus its chrome that exactly fills the screen shows
// whole; the standing note of a failed answer costs one more row than the
// unnamed round, so the same list cuts on a note it did not cut without one;
// a cut list keeps h-7 rows; and a screen too short for any of the chrome
// still shows one row — a window that showed nothing could not be answered.
func TestNumberWindowCutsOnlyWhatTheScreenCannotHold(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		rows, height int
		noted        bool
		wantShown    int
		wantCut      bool
	}{
		{"exact fit with no note", 10, 15, false, 10, false},
		{"a note makes the same list cut", 10, 15, true, 8, true},
		{"one row fewer fits with the note", 9, 15, true, 9, false},
		{"a cut window keeps h-7 rows", 20, 20, false, 13, true},
		{"a too-short screen still shows one row", 5, 3, false, 1, true},
		{"an empty list shows nothing and cuts nothing", 0, 5, false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shown, cut := numberWindow(tc.rows, tc.height, tc.noted)
			if shown != tc.wantShown || cut != tc.wantCut {
				t.Errorf("numberWindow(%d, %d, noted=%v) = (%d, %v), want (%d, %v)",
					tc.rows, tc.height, tc.noted, shown, cut, tc.wantShown, tc.wantCut)
			}
		})
	}
}

// TestNumberPromptNamesTheTwoAnswerForms pins the question's exact text for
// one row and for a window of many: both answer forms it names — a number in
// range or a typed name — the cancel key, and the trailing space a line
// reader expects after the colon.
func TestNumberPromptNamesTheTwoAnswerForms(t *testing.T) {
	t.Parallel()
	if got, want := numberPrompt(1), "Select [1-1] or type a name (q to cancel): "; got != want {
		t.Errorf("numberPrompt(1) = %q, want %q", got, want)
	}
	if got, want := numberPrompt(26), "Select [1-26] or type a name (q to cancel): "; got != want {
		t.Errorf("numberPrompt(26) = %q, want %q", got, want)
	}
}

// TestMatchRowsMatchesIdOrVisibleTextCaseFolded pins the typed half: a
// fragment is answered by the id column or the visible label — never only
// one of them — case-folded on both; several rows sharing the fragment all
// return, nothing sharing it returns none, and the empty fragment is every
// row (the caller only asks with letters it has).
func TestMatchRowsMatchesIdOrVisibleTextCaseFolded(t *testing.T) {
	t.Parallel()
	rows := []string{"alpha-1\tAlpha Model", "beta-2\tBeta Model", "gamma-3\tgamma thing"}
	if got := matchRows(rows, "-2", "labels"); len(got) != 1 || got[0] != "beta-2\tBeta Model" {
		t.Errorf(`matchRows id half = %q, want only "beta-2\tBeta Model"`, got)
	}
	if got := matchRows(rows, "MODEL", "labels"); len(got) != 2 || got[0] != rows[0] || got[1] != rows[1] {
		t.Errorf("matchRows visible half case-folded = %q, want the two Model rows in order", got)
	}
	if got := matchRows(rows, "GAMMA", "labels"); len(got) != 1 || got[0] != rows[2] {
		t.Errorf(`matchRows folded over a lowercase label = %q, want only %q`, got, rows[2])
	}
	if got := matchRows(rows, "zzz", "labels"); len(got) != 0 {
		t.Errorf("matchRows with no match = %q, want none", got)
	}
	if got := matchRows(rows, "", "labels"); len(got) != len(rows) {
		t.Errorf("matchRows with the empty fragment = %q, want every row", got)
	}
	if got := matchRows(nil, "a", "labels"); len(got) != 0 {
		t.Errorf("matchRows over no rows = %q, want none", got)
	}
}
