package router

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// routerExportAllowlist freezes the exported surface of router/ at the narrow
// #1941 boundary. Adding to it requires editing this file, so growth is a
// review decision.
var routerExportAllowlist = map[string]bool{
	"Main":       true,
	"Usage":      true,
	"SetHelp":    true,
	"TaskHelp":   true,
	"WorkerEnv":  true,
	"Enabled":    true,
	"SetEnabled": true,
	"ConfigPath": true,
	"Config":     true,
	"LoadConfig": true,
	"Decision":   true,
	"Task":       true,
	"Label":      true,
	"Policy":     true,
	"Option":     true,
	"Request":    true,
	"Decide":     true,
	"Authorize":  true,
	"TimeValue":  true,
}

func productionRouterFiles(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	if len(files) == 0 {
		t.Fatal("router/ has no production Go files")
	}
	return fset, files
}

func exportedRouterSymbols(files map[string]*ast.File) []string {
	var names []string
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil {
					names = append(names, d.Name.Name)
					continue
				}
				if len(d.Recv.List) == 1 {
					if recv := receiverName(d.Recv.List[0].Type); recv != "" {
						names = append(names, recv+"."+d.Name.Name)
					}
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.IsExported() {
								names = append(names, id.Name)
							}
						}
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							names = append(names, s.Name.Name)
						}
					}
				}
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func receiverName(e ast.Expr) string {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func TestRouterExportedSurfaceIsFrozen(t *testing.T) {
	t.Parallel()
	_, files := productionRouterFiles(t)
	got := exportedRouterSymbols(files)
	var want []string
	for name := range routerExportAllowlist {
		want = append(want, name)
	}
	slices.Sort(want)
	for _, name := range got {
		if !routerExportAllowlist[name] {
			t.Errorf("router/ exports %s outside the frozen surface; keep it package-private or edit routerExportAllowlist", name)
		}
	}
	for _, name := range want {
		if !slices.Contains(got, name) {
			t.Errorf("routerExportAllowlist names %s but router/ no longer exports it", name)
		}
	}
}

func TestRouterArchitectureLimits(t *testing.T) {
	t.Parallel()
	const maxFields, maxComplexity, maxLines = 15, 30, 180
	fset, files := productionRouterFiles(t)
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.StructType:
				if fields := v.Fields.NumFields(); fields > maxFields {
					t.Errorf("%s: struct has %d fields (max %d)", fset.Position(v.Pos()), fields, maxFields)
				}
			case *ast.FuncDecl:
				if v.Body != nil {
					checkRouterFunction(t, fset, v, v.Body, maxComplexity, maxLines)
				}
			case *ast.FuncLit:
				checkRouterFunction(t, fset, v, v.Body, maxComplexity, maxLines)
			}
			return true
		})
	}
}

func checkRouterFunction(t *testing.T, fset *token.FileSet, fn ast.Node, body *ast.BlockStmt, maxComplexity, maxLines int) {
	t.Helper()
	start, end := fset.Position(fn.Pos()), fset.Position(fn.End())
	if lines := end.Line - start.Line + 1; lines > maxLines {
		t.Errorf("%s: function spans %d lines (max %d)", start, lines, maxLines)
	}
	// Count decisions using gocyclo's convention, including nested literals.
	complexity := 1
	ast.Inspect(body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			complexity++
		case *ast.CaseClause:
			if v.List != nil {
				complexity++
			}
		case *ast.CommClause:
			if v.Comm != nil {
				complexity++
			}
		case *ast.BinaryExpr:
			if v.Op == token.LAND || v.Op == token.LOR {
				complexity++
			}
		}
		return true
	})
	if complexity > maxComplexity {
		t.Errorf("%s: function has cyclomatic complexity %d (max %d)", start, complexity, maxComplexity)
	}
}

func TestRouterAuthorizeIsSingleChokepoint(t *testing.T) {
	t.Parallel()
	fset, files := productionRouterFiles(t)
	var auths []*ast.FuncDecl
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == "Authorize" {
				auths = append(auths, fn)
			}
		}
	}
	if len(auths) != 1 {
		t.Fatalf("router/ must declare exactly one package-level Authorize, got %d", len(auths))
	}
	at := fset.Position(auths[0].Pos())
	if filepath.Base(at.Filename) != "policy.go" {
		t.Fatalf("Authorize must live in policy.go, found at %s", at)
	}
	if !sameSliceOptionAndStrings(auths[0].Type.Results) {
		t.Fatalf("Authorize must return ([]Option, []string)")
	}
	// No other package-level function may return the eligibility shape.
	for name, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name == "Authorize" {
				continue
			}
			if sameSliceOptionAndStrings(fn.Type.Results) {
				t.Errorf("%s: %s returns ([]Option, []string); only Authorize may produce eligible routes", name, fn.Name.Name)
			}
		}
	}
	decide := findFunc(files, "Decide")
	if decide == nil {
		t.Fatal("router/ declares no Decide consumer")
	}
	calls := 0
	ast.Inspect(decide.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "Authorize" {
				calls++
			}
		}
		return true
	})
	if calls == 0 {
		t.Fatal("Decide never calls Authorize; the ranking loop must consume the chokepoint")
	}
}

func findFunc(files map[string]*ast.File, name string) *ast.FuncDecl {
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
				return fn
			}
		}
	}
	return nil
}

func sameSliceOptionAndStrings(results *ast.FieldList) bool {
	if results == nil || len(results.List) != 2 {
		return false
	}
	isSlice := func(e ast.Expr, elem string) bool {
		at, ok := e.(*ast.ArrayType)
		if !ok || at.Len != nil {
			return false
		}
		id, ok := at.Elt.(*ast.Ident)
		return ok && id.Name == elem
	}
	return isSlice(results.List[0].Type, "Option") && isSlice(results.List[1].Type, "string")
}

// TestAuthorizeFailsClosed proves the chokepoint fails closed at runtime: an
// unknown profile kind is denied with a reason, and an empty candidate set is
// an error, never an empty success the caller could misread as "allowed".
func TestAuthorizeFailsClosed(t *testing.T) {
	t.Run("unknown_profile_kind_denied", func(t *testing.T) {
		supported := route("p1", "model-a", "api", "mid", "fam", 1, 1)
		if allowed, drops := Authorize(Config{}, baseReq("code", "mid", supported)); len(allowed) != 1 {
			t.Fatalf("baseline: a supported kind must pass the chokepoint, allowed=%v drops=%v", allowed, drops)
		}
		unknown := supported
		unknown.details.kind = "carrier-pigeon"
		allowed, drops := Authorize(Config{}, baseReq("code", "mid", unknown))
		if len(allowed) != 0 {
			t.Fatalf("Authorize opened for an unknown profile kind: allowed=%v", allowed)
		}
		assertDropped(t, drops, "unsupported profile")
	})
	t.Run("empty_candidates_denied_not_silent", func(t *testing.T) {
		d, err := Decide(Config{}, baseReq("code", "mid"))
		if err == nil || !strings.Contains(err.Error(), "no authorized candidates") {
			t.Fatalf("Decide with no routes: err=%v, want a no authorized candidates denial", err)
		}
		if d.Pick != nil {
			t.Fatalf("Decide picked %v from no authorized candidates", d.Pick)
		}
	})
}
