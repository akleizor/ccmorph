package cli

// Guards and behavior pins for the GH-1747 extraction: the menu row
// formatting unit — modelRows, nativeAliases, effortLabel, title and
// menuRows — must live in menus_format.go, under the same package clause as
// menus.go, and the focused tests here pin what those five helpers do. The
// guards place no rule on where menus.go's other declarations live.

import (
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

// menusFormatUnitDecls are the declarations the GH-1747 extraction moves out
// of menus.go into menus_format.go: the five helpers the issue names. All
// five are free functions; a method would be keyed by receiver and name.
var menusFormatUnitDecls = []string{
	"func modelRows", "func nativeAliases", "func effortLabel",
	"func title", "func menuRows",
}

// TestMenusFormatUnitLivesInMenusFormatFile is the record of the boundary
// #1747 draws: every declaration of the menu row formatting unit resolves in
// menus_format.go and nowhere else in package cli. Before the move
// menus_format.go is not part of the package, so this test fails on the
// pre-change tree.
func TestMenusFormatUnitLivesInMenusFormatFile(t *testing.T) {
	t.Parallel()
	_, files, err := setupParsePackage()
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	if files["menus_format.go"] == nil {
		t.Fatal("menus_format.go is not part of package cli")
	}
	declared := map[string]string{}
	for file, f := range files {
		for _, d := range f.Decls {
			for _, key := range setupDeclNames(d) {
				declared[key] = file
			}
		}
	}
	for _, want := range menusFormatUnitDecls {
		if at := declared[want]; at != "menus_format.go" {
			t.Errorf("%s is declared in %q, want menus_format.go", want, at)
		}
	}
}

// TestMenusFormatFileSamePackageClause guards that menus_format.go joins cli's
// package exactly as menus.go names it: cli holds one package clause, so the
// moved helpers stay package-private to cli and reachable from its tests.
func TestMenusFormatFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"menus.go", "menus_format.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause menus.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestModelRowsJoinsOneTabbedLinePerGatewayModel pins the gateway picker's
// text at its own seam: one "<id>\t<label>" line per row, joined with
// newlines, the label kept verbatim even when empty — and no line at all,
// and no leading or trailing newline, when there are no rows.
func TestModelRowsJoinsOneTabbedLinePerGatewayModel(t *testing.T) {
	t.Parallel()
	if got := modelRows(nil); got != "" {
		t.Errorf("modelRows(nil) = %q, want the empty text", got)
	}
	if got := modelRows([]util.ModelRow{}); got != "" {
		t.Errorf("modelRows(no rows) = %q, want the empty text", got)
	}
	rows := []util.ModelRow{{ID: "a", Label: "Alpha"}, {ID: "b", Label: ""}, {ID: "c", Label: "owner/c"}}
	if got, want := modelRows(rows), "a\tAlpha\nb\t\nc\towner/c"; got != want {
		t.Errorf("modelRows(...) = %q, want %q", got, want)
	}
}

// TestNativeAliasesOffersExactlyTheTierWords pins the subscription picker's
// rows: one "<word>\tClaude Code <Word> alias" per word of modelid.TierWords,
// in that order and no others (#539), so the picker cannot offer a word the
// store does not resolve or miss one it does — and the exact template is
// spelled out for the words the store carries today.
func TestNativeAliasesOffersExactlyTheTierWords(t *testing.T) {
	t.Parallel()
	rows := splitRows(nativeAliases())
	if len(rows) != len(modelid.TierWords) {
		t.Fatalf("the picker offers %d aliases, the store resolves %d", len(rows), len(modelid.TierWords))
	}
	for i, w := range modelid.TierWords {
		want := w + "\tClaude Code " + strings.ToUpper(w[:1]) + w[1:] + " alias"
		if rows[i] != want {
			t.Errorf("the alias for %q is %q, want %q", w, rows[i], want)
		}
	}
	want := "fable\tClaude Code Fable alias\nopus\tClaude Code Opus alias\n" +
		"sonnet\tClaude Code Sonnet alias\nhaiku\tClaude Code Haiku alias"
	if got := nativeAliases(); got != want {
		t.Errorf("nativeAliases() = %q, want %q", got, want)
	}
}

// TestEffortLabelNamesTheValueTheCommandsAccept pins the effort picker's
// label (#367): the plain name with its first letter capitalized and the
// rest lowercased, and the one name the picker spells out — Extra high —
// still naming the word set accepts in parentheses. A word that only
// capitalizes differently keeps the plain name: the special row belongs to
// the exact spelling "xhigh" alone.
func TestEffortLabelNamesTheValueTheCommandsAccept(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ value, want string }{
		{"low", "Low"},
		{"medium", "Medium"},
		{"high", "High"},
		{"xhigh", "Extra high (xhigh)"},
		{"max", "Max"},
		{"MEDIUM", "Medium"},
		{"xHIGH", "Xhigh"},
	} {
		if got := effortLabel(tc.value); got != tc.want {
			t.Errorf("effortLabel(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
	for _, lvl := range []string{"low", "medium", "high", "xhigh", "max"} {
		if label := effortLabel(lvl); !strings.Contains(strings.ToLower(label), lvl) {
			t.Errorf("the picker labels %q as %q, which does not name the value", lvl, label)
		}
	}
}

// TestTitleCapitalizesTheFirstLetterAndKeepsTheRest pins the word-titler the
// picker headings and the tier aliases share: the first letter uppercased,
// every later byte exactly as it came — unlike effortLabel, the rest is not
// lowercased, so a slot word spelled oddly keeps its own spelling.
func TestTitleCapitalizesTheFirstLetterAndKeepsTheRest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"model", "Model"},
		{"effort", "Effort"},
		{"a", "A"},
		{"xhigh", "Xhigh"},
		{"eFFORT", "EFFORT"},
		{"Already", "Already"},
	} {
		if got := title(tc.in); got != tc.want {
			t.Errorf("title(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestMenuRowsOffersKeepCurrentFilteredCatalogueAndCustom pins the list every
// model menu opens on at the seams the #377 cases do not cross: the Keep row
// only when keep is set, the current value removed from the catalogue
// whether or not the Keep row offers it, extra detail columns carried after
// the duplicated value, the catalogue's order kept, and the custom-ID escape
// added only for the model slot — an effort menu with custom set gets none.
func TestMenuRowsOffersKeepCurrentFilteredCatalogueAndCustom(t *testing.T) {
	t.Parallel()
	const rows = "picker-alpha\tFake Alpha\npicker-beta\tPicker Beta\npicker-gamma\tdetail\tmore"
	for _, tc := range []struct {
		name                          string
		slot, current, typ, base, cat string
		keep, custom                  bool
		want                          []string
	}{
		{
			name: "current kept out of the catalogue even without a Keep row",
			slot: "model", current: "picker-beta", cat: rows, keep: false, custom: false,
			want: []string{
				"picker-alpha\tpicker-alpha\tFake Alpha",
				"picker-gamma\tpicker-gamma\tdetail\tmore",
			},
		},
		{
			name: "a current the catalogue does not carry still gets its Keep row and every row",
			slot: "model", current: "saved elsewhere", cat: rows, keep: true, custom: false,
			want: []string{
				"@keep\tKeep saved elsewhere",
				"picker-alpha\tpicker-alpha\tFake Alpha",
				"picker-beta\tpicker-beta\tPicker Beta",
				"picker-gamma\tpicker-gamma\tdetail\tmore",
			},
		},
		{
			name: "the custom escape belongs to the model slot alone",
			slot: "effort", current: "high", cat: "low\tFastest, least thorough\nhigh\tMore reasoning", keep: true, custom: true,
			want: []string{
				"@keep\tKeep high",
				"low\tlow\tFastest, least thorough",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := menuRows(tc.slot, tc.current, tc.typ, tc.base, tc.cat, tc.keep, tc.custom)
			if !slices.Equal(got, tc.want) {
				t.Errorf("menuRows(%q, %q, keep=%v, custom=%v) = %q, want %q",
					tc.slot, tc.current, tc.keep, tc.custom, got, tc.want)
			}
		})
	}
	if empty := menuRows("model", "", "", "", "", false, false); len(empty) != 0 {
		t.Errorf("menuRows over an empty catalogue = %q, want no rows", empty)
	}
}
