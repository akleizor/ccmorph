package router

// Surface and chokepoint guards (GH-2008).
//
// PR #1938 had grown router/ to 87 exported symbols — 77 of them reachable
// only from internal white-box tests — and 7,281 lines of prod code carrying
// scattered leak patches. PR #1941 rewrote it to a narrow exported surface and
// one fail-closed chokepoint: Authorize in policy.go is the only producer of
// eligible routes. Both are properties, not artifacts, and until this file
// nothing failed when a change added an export or a second filter beside the
// chokepoint. These guards refuse, at the layer where each breach is born —
// the package's own production sources:
//
//   - every externally reachable top-level symbol of router/ (exported const,
//     var, type, function, and exported methods written RecvType.Method) must
//     be on the frozen allowlist below, exactly;
//   - exactly one declaration named Authorize exists, as a package-level
//     function declared in policy.go, whose results the type checker resolves
//     to ([]Option, []string) — and to nothing else, spelled however: a type
//     alias is not a different type, so eligibility is decided by the real
//     type checker (go/types), never by comparing how a type was written;
//   - no other function's results may be assignable to that eligibility
//     shape, so aliases ([]dropList) and defined wrappers (type optionList
//     []Option) cannot stand beside the chokepoint; and
//   - the ranking loop in Decide provably consumes the chokepoint's output:
//     the options are bound from exactly one direct call to the checked
//     Authorize object (a same-named local, an alias, or a method of that
//     name binds nothing), that binding is never rebound, element-assigned,
//     copied to another name, or address-taken anywhere inside Decide, and
//     every range over an option list inside Decide ranges over that
//     binding itself — the bare identifier, not an expression that merely
//     mentions it (append(opts, …), a closure returning opts, a field or
//     subslice of it). A guard that only checked that a call to Authorize
//     still appears could not see an inline reassignment swap its result for
//     another slice before the ranking loop read it, nor an inline expression
//     wrap the binding with options the chokepoint never returned; these
//     dataflow rules reject both, which introduce no callee.
//
// The shape is the one adapter/client_factory_test.go and
// util/shared_identity_guard_test.go set: parse and type-check, refuse by
// node, and pin every detector on synthetic breaches and a compliant source
// so the guard cannot rot. Limits it does not model: interface method sets
// (router declares no interfaces today), option lists handed out of Decide
// through closures or fields and refilled through those, and types the type
// checker cannot see (an unresolvable import reads as invalid, never as
// eligibility) — a breach in a genuinely new shape edits this file to pass,
// which is the point: the reviewer sees the boundary move.

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// routerExportAllowlist freezes the exported surface of router/ at the one
// #1941 left behind (pruned of orphans by #1951, unchanged since): 22 names,
// each consumed through cli/ or the ccmorph-router plugin path, none a
// white-box test hook. Adding to it requires editing this file, so a growth
// is a review decision, not an accident.
var routerExportAllowlist = map[string]bool{
	// cli/ verbs and the launch path.
	"Main":       true,
	"Usage":      true,
	"SetHelp":    true,
	"TaskHelp":   true,
	"WorkerEnv":  true,
	"Enabled":    true,
	"SetEnabled": true,
	"ConfigPath": true,
	"QuotaInput": true,
	// router.json schema types read by cli/ help and the plugin.
	"Config":     true,
	"LoadConfig": true,
	"Decision":   true,
	"Task":       true,
	"Label":      true,
	"Policy":     true,
	"Option":     true,
	"Request":    true,
	// decision pipeline entry points, exercised through the CLI and tests.
	"Decide":    true,
	"Dispatch":  true,
	"Resolve":   true,
	"Authorize": true,
	// one tuned constant quoted in docs and cost math.
	"TimeValue": true,
}

const (
	surfaceFix = " Fix: keep the symbol package-private — router's tests are in package router and reach unexported names directly, which is why 77 of #1938's 87 exports existed as white-box hooks — or, if cli/ genuinely needs it, edit routerExportAllowlist in the same commit so the review sees the boundary move (#1941, GH-2008)."
	chokeFix   = " Authorize in policy.go is the single fail-closed producer of eligible routes; combining two independent filters cannot grant what one denies (#1941, GH-2008)."
)

// srcFile keeps a production source with its declared name: the chokepoint
// rule names policy.go, so the file a declaration sits in is evidence.
type srcFile struct {
	name string
	src  string
}

// view is one parsed and type-checked pass over a set of sources. Eligibility
// is decided from v.info — real types — so an alias or wrapper spelling of
// []Option or []string cannot slip past a textual comparison.
type view struct {
	fset   *token.FileSet
	files  []*ast.File
	names  []string // per file, aligned with files
	info   *types.Info
	pkg    *types.Package
	optRes types.Type // []Option
	strRes types.Type // []string
}

// buildView parses srcs into one file set and type-checks them. Import errors
// are tolerated: router-declared eligibility types (Option, string) resolve
// fully even when an ambient import cannot be found, and what the checker
// cannot see reads as invalid — never as a match for the eligibility shape.
func buildView(t *testing.T, srcs []srcFile) view {
	t.Helper()
	v := view{fset: token.NewFileSet()}
	for _, s := range srcs {
		f, err := parser.ParseFile(v.fset, s.name, s.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", s.name, err)
		}
		v.files = append(v.files, f)
		v.names = append(v.names, s.name)
	}
	var soft []error
	conf := types.Config{
		Importer: guardImporter(),
		Error:    func(err error) { soft = append(soft, err) },
	}
	v.info = &types.Info{
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{},
	}
	pkg, err := conf.Check("github.com/akleizor/ccmorph/router", v.fset, v.files, v.info)
	if pkg == nil {
		t.Fatalf("type-check produced no package (hard: %v, soft: %d)", err, len(soft))
	}
	v.pkg = pkg
	opt := pkg.Scope().Lookup("Option")
	if opt == nil {
		t.Fatalf("the checked package declares no Option — the eligibility types must resolve for the guard to mean anything")
	}
	v.optRes = types.NewSlice(opt.Type())
	v.strRes = types.NewSlice(types.Typ[types.String])
	return v
}

// guardImporter resolves the package's ambient imports (util, quota, …) once
// per test binary. The eligibility types live in the package being checked,
// and every view reads the same on-disk imports, so one cached importer keeps
// the pin's eight views affordable; the checker tolerates an import it cannot
// find the same way for every view.
var guardImporter = sync.OnceValue(func() types.Importer {
	return importer.ForCompiler(token.NewFileSet(), "source", nil)
})

var (
	realViewOnce sync.Once
	realView     view
	realSrcs     []srcFile
)

// productionSources returns every non-test .go file in dir with its contents.
// Test files stay out of the freeze on purpose: router's white-box tests are
// the package itself and declare exported fixtures the outside world never
// sees; the invariant guards the shipped surface.
func productionSources(t *testing.T, dir string) []srcFile {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var srcs []srcFile
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatalf("read %s: %v", n, err)
		}
		srcs = append(srcs, srcFile{name: n, src: string(b)})
	}
	if len(srcs) == 0 {
		t.Fatalf("no production sources under %s", dir)
	}
	sort.Slice(srcs, func(i, j int) bool { return srcs[i].name < srcs[j].name })
	return srcs
}

func viewOf(t *testing.T, srcs []srcFile) view { return buildView(t, srcs) }

// realProduction returns the package's production sources and their checked
// view, built once per test binary (type-checking the tree costs a second).
func realProduction(t *testing.T) ([]srcFile, view) {
	t.Helper()
	realViewOnce.Do(func() {
		realSrcs = productionSources(t, ".")
		realView = buildView(t, realSrcs)
	})
	return realSrcs, realView
}

// funcAt binds a top-level function declaration to the file that declares it.
type funcAt struct {
	file string
	decl *ast.FuncDecl
	v    *view
}

func (f funcAt) label() string {
	if f.decl.Recv != nil {
		return f.decl.Name.Name + " in " + f.file
	}
	return "func " + f.decl.Name.Name + " in " + f.file
}

// sig returns the checked signature of a declaration, or nil when the
// checker gave this name no object (a duplicate declaration, an unresolved
// tree under repair).
func (f funcAt) sig() *types.Signature {
	if f.v == nil || f.v.info == nil {
		return nil
	}
	if obj, ok := f.v.info.Defs[f.decl.Name].(*types.Func); ok {
		sig, _ := obj.Type().(*types.Signature)
		return sig
	}
	return nil
}

// recvBase digs the receiver type's name out of pointer, paren and generic
// type-argument wrappers; "" when it names no identifier.
func recvBase(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return recvBase(e.X)
	case *ast.ParenExpr:
		return recvBase(e.X)
	case *ast.IndexExpr:
		return recvBase(e.X)
	case *ast.IndexListExpr:
		return recvBase(e.X)
	case *ast.Ident:
		return e.Name
	}
	return ""
}

// funcDecls lists every top-level function declaration of a view.
func funcDecls(v view) []funcAt {
	var out []funcAt
	for i, f := range v.files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				out = append(out, funcAt{file: v.names[i], decl: fd, v: &v})
			}
		}
	}
	return out
}

// eligibleSlice reports whether a checked type carries options where the
// chokepoint's result does: identical, or assignable ([]dropList alias,
// optionList wrapper). Types the checker could not resolve are invalid and
// answer no — never mistaken for eligibility.
func (v view) eligibleSlice(t types.Type) bool {
	return t != nil && t != types.Typ[types.Invalid] && types.AssignableTo(t, v.optRes)
}

func (v view) eligibleShape(sig *types.Signature) bool {
	if sig == nil || sig.Results().Len() != 2 {
		return false
	}
	return v.eligibleSlice(sig.Results().At(0).Type()) && types.AssignableTo(sig.Results().At(1).Type(), v.strRes)
}

// identOf roots an expression at the identifier it is built on (opts, opts[i],
// (&opts), opts.f all root at opts).
func identOf(e ast.Expr) *ast.Ident {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return e
	case *ast.IndexExpr:
		return identOf(e.X)
	case *ast.IndexListExpr:
		return identOf(e.X)
	case *ast.SelectorExpr:
		return identOf(e.X)
	case *ast.StarExpr:
		return identOf(e.X)
	case *ast.ParenExpr:
		return identOf(e.X)
	}
	return nil
}

// objOf resolves an identifier to the checked object it names: the object it
// defines (a :=-bound name) or the object it uses. Identity across the body
// of Decide must go through objects — every mention of opts is a distinct
// syntax node, so node pointers prove nothing.
func (v view) objOf(id *ast.Ident) types.Object {
	if obj, ok := v.info.Defs[id]; ok {
		return obj
	}
	return v.info.Uses[id]
}

// refsObject reports whether expr mentions obj as the identifier it names.
func (v view) refsObject(expr ast.Expr, obj types.Object) bool {
	if obj == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if i, ok := n.(*ast.Ident); ok && v.objOf(i) == obj {
			found = true
		}
		return true
	})
	return found
}

// callSig resolves the signature a call expression runs: the checked object
// for a direct call, the callee expression's type for anything else (a
// variable or field holding the function).
func (v view) callSig(call *ast.CallExpr) (*types.Func, *types.Signature) {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if fn, ok := v.info.Uses[id].(*types.Func); ok {
			sig, _ := fn.Type().(*types.Signature)
			return fn, sig
		}
	}
	if tv, ok := v.info.Types[ast.Unparen(call.Fun)]; ok {
		if sig, ok := tv.Type.(*types.Signature); ok {
			return nil, sig
		}
	}
	return nil, nil
}

// optListType returns the checked type of expr when it carries options the
// way the chokepoint's result does; nil otherwise. Idents resolve through
// Defs/Uses — the opts in `opts, drops := Authorize(...)` is a definition and
// appears in neither Types — other expressions through Types.
func (v view) optListType(e ast.Expr) types.Type {
	e = ast.Unparen(e)
	if id, ok := e.(*ast.Ident); ok {
		if obj, ok := v.info.Defs[id]; ok && obj != nil {
			if v.eligibleSlice(obj.Type()) {
				return obj.Type()
			}
			return nil
		}
		if obj, ok := v.info.Uses[id]; ok && obj != nil {
			if v.eligibleSlice(obj.Type()) {
				return obj.Type()
			}
			return nil
		}
	}
	if tv, ok := v.info.Types[e]; ok && v.eligibleSlice(tv.Type) {
		return tv.Type
	}
	return nil
}

// chokepointFindings enforces the single-Authorize invariant over a checked
// view: one package-level Authorize declared in policy.go whose checked
// results are ([]Option, []string) — spelled by any type assignable to those
// — no other function whose results are assignable to that shape, and a
// Decide whose options are provably the chokepoint's own binding.
func chokepointFindings(v view) []string {
	var findings []string
	decls := funcDecls(v)
	var authorizes []funcAt
	var decide *funcAt
	for _, f := range decls {
		if f.decl.Name.Name == "Authorize" {
			authorizes = append(authorizes, f)
		}
		if f.decl.Recv == nil && f.decl.Name.Name == "Decide" {
			decide = &f
		}
	}
	if len(authorizes) == 0 {
		findings = append(findings, "router/ declares no Authorize function."+chokeFix)
	}
	if len(authorizes) > 1 {
		var where []string
		for _, a := range authorizes {
			where = append(where, a.label())
		}
		findings = append(findings, "router/ declares "+strconv.Itoa(len(authorizes))+" functions named Authorize ("+strings.Join(where, ", ")+")."+chokeFix)
	}
	var authorizeObj *types.Func
	if a := v.pkg.Scope().Lookup("Authorize"); a != nil {
		authorizeObj, _ = a.(*types.Func)
	}
	if len(authorizes) == 1 {
		a := authorizes[0]
		if a.decl.Recv != nil {
			findings = append(findings, "Authorize is declared as a method ("+a.file+"), not the package-level chokepoint function."+chokeFix)
		}
		if a.file != "policy.go" {
			findings = append(findings, "Authorize is declared in "+a.file+", want policy.go."+chokeFix)
		}
	}
	if len(authorizes) > 0 && authorizeObj == nil && decide != nil {
		// Only report the missing object when the tree was meant to type-check
		// around it; a missing package-level func is already reported above.
		findings = append(findings, "no package-level func Authorize survived type-checking."+chokeFix)
	}
	// T1: the chokepoint's own shape, by type not by spelling.
	if authorizeObj != nil {
		if sig, _ := authorizeObj.Type().(*types.Signature); !v.eligibleShape(sig) {
			findings = append(findings, "Authorize's results are not assignable to the eligibility shape ([]Option, []string)."+chokeFix)
		}
		for _, f := range decls {
			if f.decl.Name.Name == "Authorize" {
				continue
			}
			if v.eligibleShape(f.sig()) {
				findings = append(findings, f.label()+" returns results assignable to the eligibility shape ([]Option, []string), however spelled: that shape belongs to the one chokepoint. A second filter lets two independent denials be combined into an allow."+chokeFix)
			}
		}
	}
	if decide == nil {
		findings = append(findings, "router/ declares no package-level func Decide, the decision consumer the chokepoint feeds."+chokeFix)
		return findings
	}

	// Dataflow into the ranking loop: find the single binding of Authorize's
	// results, then refuse every way Decide could feed the loop something
	// other than that binding's authorized contents — a rebinding, an
	// element write, a copy or alias under another name, an address escape,
	// or a range over foreign options. Together these close what a
	// call-presence check cannot see: an inline reassignment introduces no
	// callee for the guard to reject, only the dataflow rules reject it.
	var binding *ast.Ident
	var bindingObj types.Object
	var bindingStmt *ast.AssignStmt
	bindings := 0
	ast.Inspect(decide.decl.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		if len(as.Rhs) != 1 {
			return true
		}
		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, _ := v.callSig(call)
		if fn == nil || fn != authorizeObj {
			return true
		}
		bindings++
		bindingStmt = as
		for _, lhs := range as.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok {
				continue
			}
			if v.optListType(lhs) != nil {
				binding, bindingObj = id, v.objOf(id)
			}
		}
		return true
	})
	if bindings == 0 {
		findings = append(findings, "Decide does not bind Authorize's results with a direct call (opts, drops := Authorize(c, r)): the ranking loop's options must be the chokepoint's own output."+chokeFix)
	} else if bindings > 1 {
		findings = append(findings, "Decide binds Authorize's results "+strconv.Itoa(bindings)+" times: one binding, then the ranking consumes it."+chokeFix)
	}
	ast.Inspect(decide.decl.Body, func(n ast.Node) bool {
		switch at := n.(type) {
		case *ast.AssignStmt:
			if bindingObj == nil || at == bindingStmt {
				return true
			}
			for _, lhs := range at.Lhs {
				id := identOf(lhs)
				if id != nil && v.objOf(id) == bindingObj {
					findings = append(findings, "Decide rebinds or element-assigns the Authorize-bound options ("+binding.Name+"): an inline reassignment between the chokepoint and the ranking loop is the case-patch bypass this guard exists for."+chokeFix)
				}
			}
			for _, rhs := range at.Rhs {
				if v.refsObject(rhs, bindingObj) {
					findings = append(findings, "Decide copies or aliases the Authorize-bound options ("+binding.Name+" into "+exprAt(v.fset, at.Lhs[0])+"): a second name can refill them, or the ranking can read what that name holds, beyond the chokepoint's view."+chokeFix)
				}
			}
		case *ast.UnaryExpr:
			if at.Op == token.AND && bindingObj != nil {
				if id := identOf(at.X); id != nil && v.objOf(id) == bindingObj {
					findings = append(findings, "Decide takes the address of the Authorize-bound options ("+binding.Name+"): an escaped pointer can refill them behind the guard."+chokeFix)
				}
			}
		case *ast.RangeStmt:
			if at.X == nil {
				return true
			}
			if v.optListType(at.X) == nil {
				return true
			}
			// The ranked expression must *be* the binding, not merely mention
			// it: append(opts, evil…), append([]Option{evil}, opts…), an
			// immediately-invoked closure returning opts, or a field/slice of
			// opts all mention the binding while ranking options Authorize
			// never returned. Only the bare identifier (parentheses aside) is
			// the chokepoint's own slice.
			if id, ok := ast.Unparen(at.X).(*ast.Ident); !ok || bindingObj == nil || v.objOf(id) != bindingObj {
				findings = append(findings, "Decide ranges over an option list that is not bound from Authorize ("+exprAt(v.fset, at.X)+"): the ranking loop may only consume the chokepoint's output."+chokeFix)
			}
		}
		return true
	})
	return findings
}

func exprAt(fset *token.FileSet, e ast.Expr) string { return types.ExprString(e) }

// exportedSymbols maps every externally reachable top-level name to its
// declaring file: exported functions (methods written RecvType.Method, even
// on an unexported receiver, since a value handed out still exposes them),
// exported types, and each exported name inside a const/var/type group.
func exportedSymbols(v view) map[string]string {
	syms := map[string]string{}
	for i, f := range v.files {
		file := v.names[i]
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				name := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) == 1 {
					if r := recvBase(d.Recv.List[0].Type); r != "" {
						name = r + "." + name
					}
				}
				syms[name] = file
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						if spec.Name.IsExported() {
							syms[spec.Name.Name] = file
						}
					case *ast.ValueSpec:
						for _, id := range spec.Names {
							if id.IsExported() {
								syms[id.Name] = file
							}
						}
					}
				}
			}
		}
	}
	return syms
}

// TestRouterExportedSurfaceIsFrozen holds router/'s narrow exported surface:
// the production declarations reachable from outside the package must equal
// routerExportAllowlist exactly — an added export is white-box sprawl
// returning, a dropped one leaves the pin stale.
func TestRouterExportedSurfaceIsFrozen(t *testing.T) {
	_, v := realProduction(t)
	got := exportedSymbols(v)
	var added, missing []string
	for name := range got {
		if !routerExportAllowlist[name] {
			added = append(added, name+" (in "+got[name]+")")
		}
	}
	for name := range routerExportAllowlist {
		if _, ok := got[name]; !ok {
			missing = append(missing, name)
		}
	}
	sort.Strings(added)
	sort.Strings(missing)
	if len(added) > 0 {
		t.Errorf("router/ exports grew beyond the #1941 allowlist: %s.%s", strings.Join(added, ", "), surfaceFix)
	}
	if len(missing) > 0 {
		t.Errorf("router/ no longer exports %s: delete the name from routerExportAllowlist in the same change so the pin stays exact, and confirm nothing outside the package still reads it.", strings.Join(missing, ", "))
	}
}

// TestRouterAuthorizeIsSingleChokepoint holds the single-Authorize invariant
// on the real production sources.
func TestRouterAuthorizeIsSingleChokepoint(t *testing.T) {
	_, v := realProduction(t)
	for _, f := range chokepointFindings(v) {
		t.Errorf("%s", f)
	}
}

// TestRouterSurfaceGuardDetectsNewExports pins the surface detector on the
// shapes the freeze must refuse and the compliant shape it must ignore, so a
// future edit that silently blunts exportedSymbols fails here. Each case is
// measured against the real tree: the synthetic file adds exactly want, no
// more, and a compliant file adds nothing at all.
func TestRouterSurfaceGuardDetectsNewExports(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{name: "exported_var", src: "package router\n\nvar GuardCanaryVar = 1\n", want: []string{"GuardCanaryVar"}},
		{name: "exported_func", src: "package router\n\nfunc GuardCanaryFunc() int { return 0 }\n", want: []string{"GuardCanaryFunc"}},
		{name: "exported_type_and_method", src: "package router\n\ntype GuardCanaryType struct{}\n\nfunc (GuardCanaryType) GuardCanaryMethod() {}\n", want: []string{"GuardCanaryType", "GuardCanaryType.GuardCanaryMethod"}},
		{name: "name_added_to_const_group", src: "package router\n\nconst (\n\tguardCanaryQuiet = 1\n\tGuardCanaryGroup = 2\n)\n", want: []string{"GuardCanaryGroup"}},
		{name: "one_name_of_a_var_pair", src: "package router\n\nvar guardCanaryLow, GuardCanaryPair = 1, 2\n", want: []string{"GuardCanaryPair"}},
		{name: "method_on_unexported_type", src: "package router\n\ntype guardCanaryT struct{}\n\nfunc (guardCanaryT) GuardCanaryHidden() {}\n", want: []string{"guardCanaryT.GuardCanaryHidden"}},
		{name: "compliant_additions", src: "package router\n\nvar guardCanaryOK = 1\n\ntype guardCanaryT2 struct{}\n\nfunc guardCanaryF() { var guardCanaryLocal int; _ = guardCanaryLocal }\n"},
	}
	srcs, _ := realProduction(t)
	base := exportedSymbols(viewOf(t, srcs))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, want := range tc.want {
				if _, seen := base[want]; seen {
					t.Fatalf("canary name %s already exists in the real tree; pick an unused name", want)
				}
				if routerExportAllowlist[want] {
					t.Fatalf("canary name %s collides with the allowlist; pick an unused name", want)
				}
			}
			got := exportedSymbols(viewOf(t, append(append([]srcFile{}, srcs...), srcFile{name: "guard_canary_case.go", src: tc.src})))
			var grew, missed []string
			for name, file := range got {
				if _, seen := base[name]; !seen && !slices.Contains(tc.want, name) {
					grew = append(grew, name+" (in "+file+")")
				}
			}
			for _, want := range tc.want {
				if _, ok := got[want]; !ok {
					missed = append(missed, want)
				}
			}
			sort.Strings(grew)
			sort.Strings(missed)
			if len(grew) > 0 {
				t.Fatalf("the guard let %d symbol(s) through that the case did not declare: %s", len(grew), strings.Join(grew, ", "))
			}
			if len(missed) > 0 {
				t.Fatalf("exportedSymbols did not collect %s", strings.Join(missed, ", "))
			}
		})
	}
}

// The mini tree is a compliant package as small as the invariant: config.go
// builds the candidate universe, policy.go holds the one Authorize that
// filters it, decide.go binds that call and ranks only its binding. Pinning
// chokepointFindings clean here proves the detectors are not vacuous, and
// every breach case below is this tree plus one mutation.
const (
	miniTypes = `package router

type Option struct{ Profile string }

type Config struct{}

type snapshot struct{ routes []Option }

type Request struct{ snapshot }

type Decision struct{ Pick *Option }
`
	miniPolicy = `package router

func Authorize(c Config, r Request) ([]Option, []string) {
	var allowed []Option
	for _, o := range r.routes {
		allowed = append(allowed, o)
	}
	return allowed, nil
}
`
	miniDecide = `package router

func Decide(c Config, r Request) (Decision, error) {
	opts, drops := Authorize(c, r)
	for _, o := range opts {
		_ = o
		_ = drops
	}
	return Decision{}, nil
}
`
)

func miniView(t *testing.T, extra ...srcFile) view {
	t.Helper()
	srcs := []srcFile{
		{name: "config.go", src: miniTypes},
		{name: "policy.go", src: miniPolicy},
		{name: "decide.go", src: miniDecide},
	}
	return viewOf(t, append(srcs, extra...))
}

// TestRouterChokepointGuardDetectsBypass pins each chokepoint detector on the
// breach it exists for and on the compliant mini-tree, so none can rot. The
// eligibility cases spell the same types differently — the point is that the
// type checker, not the spelling, decides eligibility.
func TestRouterChokepointGuardDetectsBypass(t *testing.T) {
	cases := []struct {
		name   string
		view   func(t *testing.T) view
		wantIn []string
	}{
		{
			name: "compliant",
			view: func(t *testing.T) view { return miniView(t) },
		},
		{
			name: "second_authorize_declaration",
			view: func(t *testing.T) view {
				return miniView(t, srcFile{name: "extra.go", src: "package router\n\nfunc Authorize(c Config, r Request) ([]Option, []string) { return nil, nil }\n"})
			},
			wantIn: []string{"2 functions named Authorize"},
		},
		{
			name: "authorize_declared_outside_policy",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "dispatch.go", src: miniPolicy},
					{name: "decide.go", src: miniDecide},
				})
			},
			wantIn: []string{"dispatch.go, want policy.go"},
		},
		{
			name: "authorize_as_method",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: "package router\n\nfunc (c Config) Authorize(r Request) ([]Option, []string) { return nil, nil }\n"},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := c.Authorize(r)\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"as a method"},
		},
		{
			name: "second_eligibility_producer",
			view: func(t *testing.T) view {
				return miniView(t, srcFile{name: "extra.go", src: "package router\n\nfunc authorizeAlt(c Config, r Request) ([]Option, []string) { return nil, nil }\n"})
			},
			wantIn: []string{"func authorizeAlt", "eligibility shape"},
		},
		{
			name: "alias_spelled_eligibility_producer",
			view: func(t *testing.T) view {
				return miniView(t, srcFile{name: "extra.go", src: "package router\n\ntype dropList = string\n\nfunc authorizeAlt(c Config, r Request) ([]Option, []dropList) { return nil, nil }\n"})
			},
			wantIn: []string{"func authorizeAlt", "however spelled"},
		},
		{
			name: "wrapper_typed_eligibility_producer",
			view: func(t *testing.T) view {
				return miniView(t, srcFile{name: "extra.go", src: "package router\n\ntype optionList []Option\n\ntype reasons []string\n\nfunc narrow(c Config, r Request) (optionList, reasons) { return nil, nil }\n"})
			},
			wantIn: []string{"func narrow", "eligibility shape"},
		},
		{
			name: "decide_takes_options_from_elsewhere",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc leak() []Option { return r_out() }\n"},
				})
			},
			wantIn: []string{"no package-level func Decide"},
		},
		{
			name: "decide_bound_from_other_producer",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc leak() []Option { return nil }\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := leak()\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"does not bind Authorize's results"},
		},
		{
			name: "binding_copied_to_another_name",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tcopied := opts\n\tcopied = append(copied, Option{Profile: \"special\"})\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t\t_ = copied\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"copies or aliases the Authorize-bound options"},
		},
		{
			name: "inline_rebind_before_ranking",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tif len(r.routes) > 0 {\n\t\topts = append(opts, Option{Profile: \"special\"})\n\t}\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"rebinds or element-assigns the Authorize-bound options"},
		},
		{
			name: "address_escape",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc swap(p *[]Option) {}\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tswap(&opts)\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"takes the address of the Authorize-bound options"},
		},
		{
			name: "ranking_ranges_candidates",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tfor _, o := range opts {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\tfor _, o := range r.routes {\n\t\t_ = o\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"ranges over an option list that is not bound from Authorize"},
		},
		{
			// The binding is mentioned but the ranked slice is append(opts, …):
			// the extra option never passed Authorize, yet no callee or
			// reassignment sits between the chokepoint and the ranking loop.
			name: "ranking_ranges_append_of_binding",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tfor _, o := range append(opts, Option{Profile: \"special\"}) {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"ranges over an option list that is not bound from Authorize"},
		},
		{
			// Same class, other operand order: the ranked slice is a fresh
			// slice built around the binding, not the binding itself.
			name: "ranking_ranges_prepend_around_binding",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tfor _, o := range append([]Option{{Profile: \"special\"}}, opts...) {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"ranges over an option list that is not bound from Authorize"},
		},
		{
			// A qualified or indexed expression rooted at the binding (a field
			// or a subslice of the binding) is likewise not the binding itself.
			name: "ranking_ranges_expression_mentioning_binding",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "policy.go", src: miniPolicy},
					{name: "decide.go", src: "package router\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts, drops := Authorize(c, r)\n\tfor _, o := range func() []Option { return opts }() {\n\t\t_ = o\n\t\t_ = drops\n\t}\n\treturn Decision{}, nil\n}\n"},
				})
			},
			wantIn: []string{"ranges over an option list that is not bound from Authorize"},
		},
		{
			name: "chokepoint_removed",
			view: func(t *testing.T) view {
				return viewOf(t, []srcFile{
					{name: "config.go", src: miniTypes},
					{name: "decide.go", src: miniDecide},
				})
			},
			wantIn: []string{"no Authorize function", "does not bind Authorize's results"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := chokepointFindings(tc.view(t))
			if len(tc.wantIn) == 0 {
				if len(findings) != 0 {
					t.Fatalf("compliant tree reported findings: %s", strings.Join(findings, " | "))
				}
				return
			}
			joined := strings.Join(findings, " | ")
			for _, want := range tc.wantIn {
				if !strings.Contains(joined, want) {
					t.Fatalf("findings %q miss %q", joined, want)
				}
			}
		})
	}
}

// TestAuthorizeFailsClosed proves the chokepoint fails closed at runtime, not
// just structurally: an unknown profile kind is denied with a reason (the
// default case denies, it does not allow), and an empty candidate set is an
// error, never an empty success the caller could misread as "allowed".
func TestAuthorizeFailsClosed(t *testing.T) {
	t.Run("unknown_profile_kind_denied", func(t *testing.T) {
		supported := route("p1", "model-a", "api", "mid", "fam", 1, 1)
		if allowed, drops := Authorize(Config{}, baseReq("code", "mid", supported)); len(allowed) != 1 {
			t.Fatalf("baseline: a supported kind must pass the chokepoint, allowed=%v drops=%v", allowed, drops)
		}
		unknown := supported
		unknown.kind = "carrier-pigeon"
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
