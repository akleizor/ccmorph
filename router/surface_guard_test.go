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
//     function declared in policy.go, with result shape ([]Option, []string);
//     no other function may return that eligibility shape; and Decide must
//     obtain its option lists by calling Authorize, never from another
//     []Option producer (the case-patch bypass: call the chokepoint, then
//     overwrite its result).
//
// The shape is the one adapter/client_factory_test.go and
// util/shared_identity_guard_test.go set: parse, inspect, refuse by node, and
// pin every detector on synthetic breaches and a compliant source so the
// guard cannot rot. Limits it does not model: interface method sets (router
// declares no interfaces today), indirection through closures or variables
// holding a function, and a filtered list that returns under a different
// type name — a breach in a new shape edits this file to pass, which is the
// point: the reviewer sees the boundary move.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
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

// srcFile keeps a parsed file with its declared name: the chokepoint rule
// names policy.go, so the file a declaration sits in is evidence.
type srcFile struct {
	name string
	file *ast.File
}

// parseProductionSources parses every non-test .go file in dir. Test files
// stay out of the freeze on purpose: router's white-box tests are the package
// itself and declare exported fixtures the outside world never sees; the
// invariant guards the shipped surface.
func parseProductionSources(t *testing.T, dir string) []srcFile {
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
		srcs = append(srcs, parseFile(t, n, filepath.Join(dir, n)))
	}
	if len(srcs) == 0 {
		t.Fatalf("no production sources under %s", dir)
	}
	sort.Slice(srcs, func(i, j int) bool { return srcs[i].name < srcs[j].name })
	return srcs
}

func parseFile(t *testing.T, name, path string) srcFile {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return srcFile{name: name, file: f}
}

func parseSrc(t *testing.T, name, src string) srcFile {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		t.Fatalf("parse synthetic %s: %v", name, err)
	}
	return srcFile{name: name, file: f}
}

// funcAt binds a top-level function declaration to the file that declares it.
type funcAt struct {
	file string
	decl *ast.FuncDecl
}

func (f funcAt) label() string {
	if f.decl.Recv != nil {
		return f.decl.Name.Name + " in " + f.file
	}
	return "func " + f.decl.Name.Name + " in " + f.file
}

// resultTexts renders each result type of a declaration as written:
// (Config, error) yields "Config" and "error".
func resultTexts(decl *ast.FuncDecl) []string {
	if decl.Type.Results == nil {
		return nil
	}
	var out []string
	for _, f := range decl.Type.Results.List {
		out = append(out, types.ExprString(f.Type))
	}
	return out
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

// exportedSymbols maps every externally reachable top-level name to its
// declaring file: exported functions (methods written RecvType.Method, even
// on an unexported receiver, since a value handed out still exposes them),
// exported types, and each exported name inside a const/var/type group.
func exportedSymbols(srcs []srcFile) map[string]string {
	syms := map[string]string{}
	for _, s := range srcs {
		for _, d := range s.file.Decls {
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
				syms[name] = s.name
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						if spec.Name.IsExported() {
							syms[spec.Name.Name] = s.name
						}
					case *ast.ValueSpec:
						for _, id := range spec.Names {
							if id.IsExported() {
								syms[id.Name] = s.name
							}
						}
					}
				}
			}
		}
	}
	return syms
}

// chokepointFindings enforces the single-Authorize invariant over srcs:
// one package-level Authorize declared in policy.go with results
// ([]Option, []string); no other function with that eligibility shape; and
// Decide calling Authorize instead of taking option lists from any other
// package-level []Option producer.
func chokepointFindings(srcs []srcFile) []string {
	var findings []string
	var authorizes, sameShape []funcAt
	var decide *funcAt
	optionProducers := map[string]bool{}
	for _, s := range srcs {
		for _, d := range s.file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			at := funcAt{file: s.name, decl: fd}
			results := resultTexts(fd)
			if fd.Recv == nil && slices.Contains(results, "[]Option") {
				optionProducers[fd.Name.Name] = true
			}
			if fd.Name.Name == "Authorize" {
				authorizes = append(authorizes, at)
			}
			if len(results) == 2 && results[0] == "[]Option" && results[1] == "[]string" {
				sameShape = append(sameShape, at)
			}
			if fd.Recv == nil && fd.Name.Name == "Decide" {
				decide = &at
			}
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
	if len(authorizes) == 1 {
		a := authorizes[0]
		if a.decl.Recv != nil {
			findings = append(findings, "Authorize is declared as a method ("+a.file+"), not the package-level chokepoint function."+chokeFix)
		}
		if a.file != "policy.go" {
			findings = append(findings, "Authorize is declared in "+a.file+", want policy.go."+chokeFix)
		}
		results := resultTexts(a.decl)
		if len(results) != 2 || results[0] != "[]Option" || results[1] != "[]string" {
			findings = append(findings, "Authorize returns ["+strings.Join(results, ", ")+"] instead of the eligibility shape ([]Option, []string)."+chokeFix)
		}
		for _, s := range sameShape {
			if s.decl == a.decl {
				continue
			}
			findings = append(findings, s.label()+" returns the eligibility shape ([]Option, []string): that shape belongs to the one chokepoint. A second filter lets two independent denials be combined into an allow."+chokeFix)
		}
	}
	if decide == nil {
		findings = append(findings, "router/ declares no package-level func Decide, the decision consumer the chokepoint feeds."+chokeFix)
	} else {
		callsAuthorize := false
		ast.Inspect(decide.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			if id.Name == "Authorize" {
				callsAuthorize = true
			} else if optionProducers[id.Name] {
				findings = append(findings, "Decide takes an option list from "+id.Name+", not from Authorize."+chokeFix)
			}
			return true
		})
		if !callsAuthorize {
			findings = append(findings, "Decide no longer calls Authorize: inline or imported filtering beside the chokepoint is how case patches returned."+chokeFix)
		}
	}
	return findings
}

// TestRouterExportedSurfaceIsFrozen holds router/'s narrow exported surface:
// the production declarations reachable from outside the package must equal
// routerExportAllowlist exactly — an added export is white-box sprawl
// returning, a dropped one leaves the pin stale.
func TestRouterExportedSurfaceIsFrozen(t *testing.T) {
	got := exportedSymbols(parseProductionSources(t, "."))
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
	for _, f := range chokepointFindings(parseProductionSources(t, ".")) {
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
	base := exportedSymbols(parseProductionSources(t, "."))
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
			got := exportedSymbols(append(parseProductionSources(t, "."), parseSrc(t, "guard_canary_case.go", tc.src)))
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

// miniPolicy and miniDecide are a compliant mini-tree: the one Authorize in
// policy.go, and a Decide that gets its options through it. Pinning
// chokepointFindings clean here proves the detector is not vacuous, and every
// breach case below is this tree plus one mutation.
const (
	miniPolicy = `package router

func Authorize(c Config, r Request) ([]Option, []string) { return nil, nil }
`
	miniDecide = `package router

func Decide(c Config, r Request) (Decision, error) {
	opts, drops := Authorize(c, r)
	_, _ = opts, drops
	return Decision{}, nil
}
`
)

func miniChokepoint(t *testing.T, extra ...srcFile) []srcFile {
	t.Helper()
	srcs := []srcFile{parseSrc(t, "policy.go", miniPolicy), parseSrc(t, "decide.go", miniDecide)}
	return append(srcs, extra...)
}

// TestRouterChokepointGuardDetectsBypass pins each chokepoint detector on the
// breach it exists for and on the compliant mini-tree, so none can rot.
func TestRouterChokepointGuardDetectsBypass(t *testing.T) {
	cases := []struct {
		name   string
		srcs   func(t *testing.T) []srcFile
		wantIn []string
	}{
		{
			name: "compliant",
			srcs: func(t *testing.T) []srcFile { return miniChokepoint(t) },
		},
		{
			name: "second_authorize_declaration",
			srcs: func(t *testing.T) []srcFile {
				return miniChokepoint(t, parseSrc(t, "extra.go", "package router\n\nfunc Authorize(c Config, r Request) ([]Option, []string) { return nil, nil }\n"))
			},
			wantIn: []string{"2 functions named Authorize"},
		},
		{
			name: "authorize_declared_outside_policy",
			srcs: func(t *testing.T) []srcFile {
				return []srcFile{parseSrc(t, "dispatch.go", "package router\n\nfunc Authorize(c Config, r Request) ([]Option, []string) { return nil, nil }\n")}
			},
			wantIn: []string{"dispatch.go, want policy.go", "no package-level func Decide"},
		},
		{
			name: "authorize_as_method",
			srcs: func(t *testing.T) []srcFile {
				return []srcFile{parseSrc(t, "policy.go", "package router\n\nfunc (c Config) Authorize() ([]Option, []string) { return nil, nil }\n"), parseSrc(t, "decide.go", miniDecide)}
			},
			wantIn: []string{"as a method"},
		},
		{
			name: "second_eligibility_producer",
			srcs: func(t *testing.T) []srcFile {
				return miniChokepoint(t, parseSrc(t, "extra.go", "package router\n\nfunc authorizeAlt(c Config, r Request) ([]Option, []string) { return nil, nil }\n"))
			},
			wantIn: []string{"func authorizeAlt", "eligibility shape"},
		},
		{
			name: "decide_takes_options_from_elsewhere",
			srcs: func(t *testing.T) []srcFile {
				return []srcFile{parseSrc(t, "policy.go", miniPolicy), parseSrc(t, "decide.go", "package router\n\nfunc leak() []Option { return nil }\n\nfunc Decide(c Config, r Request) (Decision, error) {\n\topts := leak()\n\t_ = opts\n\treturn Decision{}, nil\n}\n")}
			},
			wantIn: []string{"from leak, not from Authorize", "no longer calls Authorize"},
		},
		{
			name: "chokepoint_removed",
			srcs: func(t *testing.T) []srcFile {
				return []srcFile{parseSrc(t, "decide.go", miniDecide)}
			},
			wantIn: []string{"no Authorize function"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := chokepointFindings(tc.srcs(t))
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
