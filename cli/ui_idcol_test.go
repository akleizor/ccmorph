package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// idColHelpers are the ID-column truncation layout functions #1690 moved from
// ui.go into ui_idcol.go; the layout guard is the record of that boundary.
var idColHelpers = []string{
	"cutIDs", "cutOneEach", "cutOneEachShowing", "ownPlaces",
	"cutAtDifferences", "commonPrefix", "commonSuffix", "idColumn",
}

// The unit moved as one piece: every helper is declared in ui_idcol.go, the
// file is part of package cli, and it declares no exported symbol — the
// extraction is mechanical (#1690).
func TestIDColLayoutLivesInUIIDCol(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	pkg, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !fi.IsDir() && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := pkg["cli"]
	if p == nil {
		t.Fatal("package cli does not parse in this directory")
	}
	var col *ast.File
	for name, f := range p.Files {
		if path.Base(name) == "ui_idcol.go" {
			col = f
		}
	}
	if col == nil {
		t.Fatal("ui_idcol.go is not part of package cli")
	}
	declared := map[string]string{}
	for _, f := range p.Files {
		name := path.Base(fset.Position(f.Pos()).Filename)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				declared[fd.Name.Name] = name
			}
		}
	}
	for _, fn := range idColHelpers {
		if at := declared[fn]; at != "ui_idcol.go" {
			t.Errorf("%s is declared in %s, want ui_idcol.go", fn, at)
		}
	}
	// The moved unit is not a surface: it declares no exported symbol.
	for _, d := range col.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.IsExported() {
				t.Errorf("ui_idcol.go declares exported func %s", d.Name.Name)
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				var ids []*ast.Ident
				switch s := s.(type) {
				case *ast.TypeSpec:
					ids = []*ast.Ident{s.Name}
				case *ast.ValueSpec:
					ids = s.Names
				}
				for _, id := range ids {
					if id.IsExported() {
						t.Errorf("ui_idcol.go declares exported %s", id.Name)
					}
				}
			}
		}
	}
}

func TestIDColCommonPrefix(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"", "", 0},       // empty
		{"", "abc", 0},    // one side empty
		{"abc", "abc", 3}, // identical: the whole run
		{"abc", "abd", 2}, // stop at the first difference
		{"abc", "xyz", 0}, // no common start
		{"ab", "abcd", 2}, // one id begins the other, and ends
		{"日本a", "日本b", 2}, // a CJK rune is one rune
	} {
		if got := commonPrefix([]rune(c.a), []rune(c.b)); got != c.want {
			t.Errorf("commonPrefix(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestIDColCommonSuffix(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"", "", 0},       // empty
		{"abc", "", 0},    // one side empty
		{"abc", "abc", 3}, // identical: the whole run
		{"xab", "yab", 2}, // stop at the first difference from the end
		{"abc", "xyz", 0}, // no common end
		{"bc", "abbc", 2}, // a suffix run cannot pass the shorter id's start
		{"a日本", "b日本", 2}, // a CJK rune is one rune
	} {
		if got := commonSuffix([]rune(c.a), []rune(c.b)); got != c.want {
			t.Errorf("commonSuffix(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// cutIDs holds its promises at the edges of its inputs: an empty list is an
// empty column of the given width, ids that fit are shown whole, and at a
// narrow width — one or two cells, and beside a column-wide id — the cut ids
// still read apart, keep their own characters in order, and fit the column (#385).
func TestIDColCutIDs(t *testing.T) {
	t.Parallel()
	if out, width := cutIDs(nil, 5); len(out) != 0 || width != 5 {
		t.Errorf("cutIDs(nil, 5) = %q at %d, want no ids at 5", out, width)
	}
	if out, width := cutIDs([]string{"ab", "cd"}, 2); width != 2 || out[0] != "ab" || out[1] != "cd" {
		t.Errorf("cutIDs two ids that fit = %q at %d, want them whole", out, width)
	}
	lists := [][]string{
		{"aaaa1", "aaaa2", "aaaa3", "aa"},
		{"shared-prefix-one", "shared-prefix-two"}, // an identical prefix up to the last rune
		{"aaa", "aaa"}, // one id twice: copies read alike, never apart
		{"abcdefghijkl"},
	}
	for _, ids := range lists {
		for _, width := range []int{1, 2, 6} {
			out, w := cutIDs(ids, width)
			if w < width {
				t.Errorf("%q at %d: the column shrank to %d", ids, width, w)
			}
			reads := map[string]string{}
			for i, id := range ids {
				if cells(out[i]) > w {
					t.Errorf("%q at %d: %q is %d cells, the column %d", ids, width, out[i], cells(out[i]), w)
				}
				if other, ok := reads[out[i]]; ok && other != id {
					t.Errorf("%q at %d: %q and %q both read %q", ids, width, other, id, out[i])
				}
				reads[out[i]] = id
				if cells(id) <= width && out[i] != id {
					t.Errorf("%q at %d: %q fits and is cut to %q", ids, width, id, out[i])
				}
				rest := id
				for _, piece := range strings.Split(out[i], "…") {
					at := strings.Index(rest, piece)
					if at < 0 {
						t.Fatalf("%q at %d: %q is not %q's own characters in order", ids, width, out[i], id)
					}
					rest = rest[at+len(piece):]
				}
			}
			if len(ids) == 2 && ids[0] == ids[1] && out[0] != out[1] {
				t.Errorf("%q at %d: one id read two ways: %q and %q", ids, width, out[0], out[1])
			}
		}
	}
	// A long id in a narrow column keeps a head, an ellipsis and a tail.
	out, w := cutIDs([]string{"abcdefghijkl"}, 4)
	if w != 4 || cells(out[0]) > 4 || !strings.HasPrefix(out[0], "a") || !strings.HasSuffix(out[0], "l") || !strings.Contains(out[0], "…") {
		t.Errorf("cutIDs one long id at 4 = %q at %d, want a head, an ellipsis and a tail in 4 cells", out[0], w)
	}
}

// idColumn is cutIDs behind a picker row: an empty list is an empty column,
// the label is what gets cut in "labels" display while the TAB-detail stays
// whole beside it, and the id is what gets cut in "all" display.
func TestIDColIDColumn(t *testing.T) {
	t.Parallel()
	if out, width := idColumn(nil, "labels", 10); len(out) != 0 || width != 10 {
		t.Errorf("idColumn(nil, \"labels\", 10) = %q at %d, want no rows at 10", out, width)
	}
	rows := []string{"id1\tLabel One\tsame owner"}
	if out, width := idColumn(rows, "labels", 20); width != 20 || out[0] != "Label One\tsame owner" {
		t.Errorf("idColumn a label that fits = %q at %d, want it whole with its detail", out, width)
	}
	rows = []string{"id1\tLabelOneXtra\tsame owner"}
	out, width := idColumn(rows, "labels", 8)
	label, detail, has := strings.Cut(out[0], "\t")
	if !has || detail != "same owner" || label == "LabelOneXtra" || !strings.Contains(label, "…") || cells(label) > width {
		t.Errorf("idColumn a long label at 8 = %q at %d, want the label cut and the detail kept", out[0], width)
	}
	rows = []string{"abcdefghijkl"}
	out, width = idColumn(rows, "all", 4)
	if width < 4 || out[0] == "abcdefghijkl" || !strings.Contains(out[0], "…") || cells(out[0]) > width {
		t.Errorf("idColumn a long id in all display at 4 = %q at %d, want it cut into the column", out[0], width)
	}
}
