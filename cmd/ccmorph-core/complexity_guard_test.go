package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"
)

const maxFunctionCC, maxFunctionLines, maxStructFields, maxTypeMethods = 30, 180, 15, 25

func packageUnder(dir, root string) bool {
	return root == "" || dir == root || strings.HasPrefix(dir, root+"/")
}

func loadModulePkgs(t *testing.T) []typedBuildPkg {
	t.Helper()
	builds, err := loadTypedBuilds(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	var out []typedBuildPkg
	for _, b := range builds {
		out = append(out, b.pkgs...)
	}
	return out
}

func eachModuleFile(pkgs []typedBuildPkg, prefix string, visit func(typedBuildPkg, *ast.File, string)) {
	seen := map[string]bool{}
	for _, p := range pkgs {
		rel := strings.TrimPrefix(p.pkg.Path(), guardModulePrefix)
		if !packageUnder(rel, prefix) {
			continue
		}
		for _, f := range p.files {
			if name := p.fset.PositionFor(f.Pos(), false).Filename; !seen[name] {
				seen[name] = true
				visit(p, f, rel)
			}
		}
	}
}

func eachModuleStruct(pkgs []typedBuildPkg, prefix string, visit func(typedBuildPkg, string, *ast.StructType, *ast.TypeSpec)) {
	eachModuleFile(pkgs, prefix, func(p typedBuildPkg, f *ast.File, rel string) {
		named := map[ast.Expr]*ast.TypeSpec{}
		for n := range ast.Preorder(f) {
			if ts, ok := n.(*ast.TypeSpec); ok {
				named[ast.Unparen(ts.Type)] = ts
			} else if st, ok := n.(*ast.StructType); ok {
				visit(p, rel, st, named[st])
			}
		}
	})
}

func unwrapPtr(typ types.Type) (t types.Type, ptr string) {
	for {
		t = types.Unalias(typ)
		p, ok := t.(*types.Pointer)
		if !ok {
			return t, ptr
		}
		ptr, typ = "*", p.Elem()
	}
}

func typedFieldCount(typ types.Type, seen map[*types.Struct]bool) int {
	switch t, _ := unwrapPtr(typ); t := t.(type) {
	case *types.Named:
		if obj := t.Obj(); obj.Pkg() != nil && strings.HasPrefix(obj.Pkg().Path(), guardModulePrefix) {
			return typedFieldCount(t.Underlying(), seen)
		}
	case *types.Struct:
		if seen[t] {
			return 0
		}
		seen[t] = true
		defer delete(seen, t)
		n := 0
		for i := range t.NumFields() {
			if f := t.Field(i); f.Embedded() {
				n += max(1, typedFieldCount(f.Type(), seen))
			} else {
				n++
			}
		}
		return n
	}
	return 0
}

func checkStructFields(t *testing.T, pkgs []typedBuildPkg, prefix string) {
	eachModuleStruct(pkgs, prefix, func(p typedBuildPkg, _ string, st *ast.StructType, spec *ast.TypeSpec) {
		if s, ok := p.info.Types[st].Type.(*types.Struct); ok {
			name, pos := "anonymous struct", p.fset.PositionFor(st.Pos(), false)
			if spec != nil {
				name, pos = spec.Name.Name, p.fset.PositionFor(spec.Pos(), false)
			}
			if n := typedFieldCount(s, map[*types.Struct]bool{}); n > maxStructFields {
				t.Errorf("%s: %s has %d fields (limit %d)", pos, name, n, maxStructFields)
			}
		}
	})
}

func checkTypeMethods(t *testing.T, pkgs []typedBuildPkg, prefix string) {
	counts := map[string]int{}
	eachModuleFile(pkgs, prefix, func(p typedBuildPkg, f *ast.File, rel string) {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				params := fn.Recv
				if params == nil {
					params = fn.Type.Params
				}
				if len(params.List) == 0 {
					continue
				}
				typ := types.Unalias(p.info.Types[params.List[0].Type].Type)
				if ptr, ok := typ.(*types.Pointer); ok {
					typ = types.Unalias(ptr.Elem())
				}
				if n, ok := typ.(*types.Named); ok && n.Obj().Pkg() == p.pkg && n.Obj().Parent() == p.pkg.Scope() {
					counts[rel+"/"+n.Obj().Name()]++
				}
			}
		}
	})
	for _, key := range slices.Sorted(maps.Keys(counts)) {
		if n := counts[key]; n > maxTypeMethods {
			t.Errorf("%s has %d methods and first-parameter functions (limit %d)", key, n, maxTypeMethods)
		}
	}
}

func checkCLIControllers(t *testing.T, pkgs []typedBuildPkg) {
	type fieldRef struct {
		pos                   token.Position
		dir, owner, name, ptr string
	}
	controllers, fields := map[string]bool{}, []fieldRef(nil)
	eachModuleStruct(pkgs, "cli", func(p typedBuildPkg, rel string, st *ast.StructType, spec *ast.TypeSpec) {
		if spec == nil {
			return
		}
		for _, f := range st.Fields.List {
			t, ptr := unwrapPtr(p.info.Types[f.Type].Type)
			name := ""
			if n, ok := t.(*types.Named); ok && n.Obj().Pkg() == p.pkg {
				name = n.Obj().Name()
			}
			if name == "sessionState" {
				controllers[rel+"/"+spec.Name.Name] = true
			}
			fields = append(fields, fieldRef{p.fset.PositionFor(f.Pos(), false), rel, spec.Name.Name, name, ptr})
		}
	})
	for _, ref := range fields {
		if ref.name == "launcher" || ref.name == "launchController" || controllers[ref.dir+"/"+ref.name] {
			t.Errorf("%s: %s holds forbidden field type %s%s", ref.pos, ref.owner, ref.ptr, ref.name)
		}
	}
}

func TestNoFunctionExceedsComplexityOrLength(t *testing.T) {
	t.Parallel()
	eachModuleFile(loadModulePkgs(t), "", func(p typedBuildPkg, f *ast.File, _ string) {
		for fn := range ast.Preorder(f) {
			name := "function literal"
			if d, ok := fn.(*ast.FuncDecl); ok {
				name = d.Name.Name
			} else if _, ok := fn.(*ast.FuncLit); !ok {
				continue
			}
			start, cc := p.fset.PositionFor(fn.Pos(), false), 1
			for n := range ast.Preorder(fn) {
				switch n := n.(type) {
				case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
					cc++
				case *ast.CaseClause:
					if n.List != nil {
						cc++
					}
				case *ast.CommClause:
					if n.Comm != nil {
						cc++
					}
				case *ast.BinaryExpr:
					if n.Op == token.LAND || n.Op == token.LOR {
						cc++
					}
				}
			}
			if cc > maxFunctionCC {
				t.Errorf("%s: %s complexity %d > %d", start, name, cc, maxFunctionCC)
			}
			if lines := p.fset.PositionFor(fn.End(), false).Line - start.Line + 1; lines > maxFunctionLines {
				t.Errorf("%s: %s length %d > %d lines", start, name, lines, maxFunctionLines)
			}
		}
	})
}

func TestNoStructExceedsFieldLimit(t *testing.T) {
	t.Parallel()
	checkStructFields(t, loadModulePkgs(t), "")
}
func TestNoTypeExceedsMethodLimit(t *testing.T) {
	t.Parallel()
	checkTypeMethods(t, loadModulePkgs(t), "")
}

func TestUtilPackageScopeBudget(t *testing.T) {
	t.Parallel()
	utilPkg, lines, seen := guardModulePrefix+"util", 0, map[string]bool{}
	exports, higher, other := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range loadModulePkgs(t) {
		if p.pkg.Path() == utilPkg {
			for _, f := range p.files {
				if name := p.fset.PositionFor(f.Pos(), false).Filename; !seen[name] {
					seen[name] = true
					lines += p.fset.File(f.Pos()).LineCount()
				}
			}
			for _, name := range p.pkg.Scope().Names() {
				if ast.IsExported(name) {
					exports[name] = true
				}
			}
			continue
		}
		rel, refs := strings.TrimPrefix(p.pkg.Path(), guardModulePrefix), other
		if packageUnder(rel, "cli") || packageUnder(rel, "cmd") {
			refs = higher
		}
		for _, obj := range p.info.Uses {
			if obj.Pkg() != nil && obj.Pkg().Path() == utilPkg && ast.IsExported(obj.Name()) && obj.Parent() == obj.Pkg().Scope() {
				refs[obj.Name()] = true
			}
		}
	}
	maps.DeleteFunc(higher, func(k string, _ bool) bool { return !exports[k] || other[k] })
	exclusive := slices.Sorted(maps.Keys(higher))
	if lines >= 2000 {
		t.Errorf("util has %d production lines, want fewer than 2000", lines)
	}
	if len(exclusive) > 5 {
		t.Errorf("util has %d exports used only by cli/ or cmd/ (limit 5): %s", len(exclusive), strings.Join(exclusive, ", "))
	}
	t.Logf("util: %d production lines; %d exports used only by cli/ or cmd/", lines, len(exclusive))
}

func TestCLIStructAndMethodLimits(t *testing.T) {
	t.Parallel()
	pkgs := loadModulePkgs(t)
	checkStructFields(t, pkgs, "cli")
	checkTypeMethods(t, pkgs, "cli")
	checkCLIControllers(t, pkgs)
}
