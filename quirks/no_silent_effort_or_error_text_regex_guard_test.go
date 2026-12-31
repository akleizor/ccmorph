package quirks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The only non-test regexp users allowed in quirks, acpbridge, or translator.
// Each one parses a non-error wire/config value (an affinity header name or a
// CLI version banner); request/error prose must be decided by request structure
// and HTTP status, never by a regexp table.
var allowedRegexpDecls = map[string]string{
	"quirks/quirks.go:headerName": "validates the CCMORPH_AFFINITY_HEADER wire header name",
	"quirks/quirks.go:cliVersion": "extracts the Claude CLI version from the User-Agent version banner",
	"quirks/quirks.go:bareSemver": "extracts a bare semantic version from version command output",
}

var guardEffortLevels = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

type guardFile struct {
	Rel  string
	Fset *token.FileSet
	AST  *ast.File
}

type guardFinding struct {
	Pos string
	Msg string
}

func (f guardFinding) String() string { return f.Pos + ": " + f.Msg }

func guardPos(f guardFile, pos token.Pos) string {
	return fmt.Sprintf("%s:%d", f.Rel, f.Fset.Position(pos).Line)
}

func guardRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod above %s", dir)
		}
		dir = parent
	}
}

func guardParsePackage(t *testing.T, root, relDir string) []guardFile {
	t.Helper()
	absDir := filepath.Join(root, filepath.FromSlash(relDir))
	entries, err := os.ReadDir(absDir)
	if err != nil {
		t.Fatal(err)
	}
	var files []guardFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(absDir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, guardFile{Rel: relDir + "/" + name, Fset: fset, AST: f})
	}
	if len(files) == 0 {
		t.Fatalf("%s has no production Go files", relDir)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return files
}

func guardParseSource(t *testing.T, rel, src string) guardFile {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		t.Fatalf("parse synthetic source %s: %v", rel, err)
	}
	return guardFile{Rel: rel, Fset: fset, AST: f}
}

func guardRegexpAliases(f guardFile) (aliases map[string]bool, invalid []token.Pos, imported bool) {
	aliases = make(map[string]bool)
	for _, spec := range f.AST.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !(path == "regexp" || strings.HasPrefix(path, "regexp/")) {
			continue
		}
		imported = true
		if spec.Name == nil {
			aliases["regexp"] = true
			continue
		}
		switch spec.Name.Name {
		case ".", "_":
			invalid = append(invalid, spec.Pos())
		default:
			aliases[spec.Name.Name] = true
		}
	}
	return aliases, invalid, imported
}

func guardHasRegexpRef(node ast.Node, aliases map[string]bool) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && aliases[id.Name] {
			found = true
			return false
		}
		return true
	})
	return found
}

type guardRegexpUse struct {
	Key string
	Pos string
}

func guardRegexpUses(f guardFile) []guardRegexpUse {
	aliases, invalid, imported := guardRegexpAliases(f)
	if !imported {
		return nil
	}
	var uses []guardRegexpUse
	for _, pos := range invalid {
		uses = append(uses, guardRegexpUse{Key: f.Rel + ":<import>", Pos: guardPos(f, pos)})
	}
	for _, decl := range f.AST.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if guardHasRegexpRef(d, aliases) {
				key := d.Name.Name
				if d.Recv != nil {
					key = "method:" + key
				}
				uses = append(uses, guardRegexpUse{Key: f.Rel + ":" + key, Pos: guardPos(f, d.Pos())})
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.ValueSpec:
					if guardHasRegexpRef(s, aliases) {
						names := make([]string, 0, len(s.Names))
						for _, name := range s.Names {
							names = append(names, name.Name)
						}
						uses = append(uses, guardRegexpUse{Key: f.Rel + ":" + strings.Join(names, ","), Pos: guardPos(f, s.Pos())})
					}
				case *ast.TypeSpec:
					if guardHasRegexpRef(s, aliases) {
						uses = append(uses, guardRegexpUse{Key: f.Rel + ":" + s.Name.Name, Pos: guardPos(f, s.Pos())})
					}
				}
			}
		default:
			if guardHasRegexpRef(d, aliases) {
				uses = append(uses, guardRegexpUse{Key: f.Rel + ":<decl>", Pos: guardPos(f, d.Pos())})
			}
		}
	}
	if len(uses) == 0 {
		uses = append(uses, guardRegexpUse{Key: f.Rel + ":<import>", Pos: guardPos(f, f.AST.Pos())})
	}
	return uses
}

func scanRegexpGuarded(files []guardFile, allowed map[string]string) []guardFinding {
	var findings []guardFinding
	seen := make(map[string]bool)
	for _, f := range files {
		for _, use := range guardRegexpUses(f) {
			seen[use.Key] = true
			if _, ok := allowed[use.Key]; ok {
				continue
			}
			findings = append(findings, guardFinding{
				Pos: use.Pos,
				Msg: fmt.Sprintf("%s uses regexp outside the pinned non-error wire parsers; %s must decide request/error input by structure or HTTP status, not a regexp table", strings.TrimPrefix(use.Key, f.Rel+":"), f.Rel),
			})
		}
	}
	var stale []string
	for key := range allowed {
		if !seen[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	for _, key := range stale {
		rel := strings.SplitN(key, ":", 2)[0]
		findings = append(findings, guardFinding{
			Pos: rel + ":1",
			Msg: fmt.Sprintf("pinned regexp boundary %q is stale; remove it or restore the declaration", key),
		})
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Pos == findings[j].Pos {
			return findings[i].Msg < findings[j].Msg
		}
		return findings[i].Pos < findings[j].Pos
	})
	return findings
}

func guardNormalizeName(s string) string {
	s = strings.ToLower(s)
	return strings.NewReplacer("_", "", "-", "").Replace(s)
}

func guardMentionsEffort(s string) bool {
	normalized := guardNormalizeName(s)
	return strings.Contains(normalized, "effort") || strings.Contains(normalized, "outputconfig")
}

func scanQuirksEffort(f guardFile) []guardFinding {
	var findings []guardFinding
	ast.Inspect(f.AST, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if guardMentionsEffort(x.Name) {
				findings = append(findings, guardFinding{
					Pos: guardPos(f, x.Pos()),
					Msg: fmt.Sprintf("quirks must not touch effort or output_config (identifier %q); an unsupported effort must fail loudly, never be rewritten from error prose", x.Name),
				})
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil && guardMentionsEffort(s) {
					findings = append(findings, guardFinding{
						Pos: guardPos(f, x.Pos()),
						Msg: fmt.Sprintf("quirks must not touch effort or output_config (string %q); an unsupported effort must fail loudly, never be rewritten from error prose", s),
					})
				}
			}
		}
		return true
	})
	return findings
}

func guardIsErrorType(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "error"
}

func guardEffortLevel(e ast.Expr) (string, bool) {
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.X
			continue
		}
		break
	}
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	low := strings.ToLower(s)
	return low, guardEffortLevels[low]
}

func guardCollectLevels(node ast.Node) []string {
	seen := make(map[string]bool)
	var levels []string
	ast.Inspect(node, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		low := strings.ToLower(s)
		if guardEffortLevels[low] && !seen[low] {
			seen[low] = true
			levels = append(levels, low)
		}
		return true
	})
	return levels
}

func guardEmittedLevels(node ast.Node) []string {
	seen := make(map[string]bool)
	var levels []string
	add := func(e ast.Expr) {
		if level, ok := guardEffortLevel(e); ok && !seen[level] {
			seen[level] = true
			levels = append(levels, level)
		}
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, rhs := range x.Rhs {
				add(rhs)
			}
		case *ast.ReturnStmt:
			for _, result := range x.Results {
				add(result)
			}
		case *ast.ValueSpec:
			for _, value := range x.Values {
				add(value)
			}
		}
		return true
	})
	return levels
}

func guardHasErrorSignal(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.Ident:
			if strings.Contains(strings.ToLower(x.Name), "err") {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "Errorf" || x.Sel.Name == "New" {
				found = true
				return false
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil {
					low := strings.ToLower(s)
					if strings.Contains(low, "unsupported") || strings.Contains(low, "invalid") || strings.Contains(low, "unknown") {
						found = true
						return false
					}
				}
			}
		}
		return true
	})
	return found
}

func guardCallName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

func guardLoopRetriesEffort(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil && strings.Contains(s, "session/set_config_option") {
					found = true
					return false
				}
			}
		case *ast.CallExpr:
			if guardCallName(x) == "setEffort" {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func scanEffortRewrites(f guardFile) []guardFinding {
	var findings []guardFinding
	add := func(pos token.Pos, format string, args ...any) {
		findings = append(findings, guardFinding{Pos: guardPos(f, pos), Msg: fmt.Sprintf(format, args...)})
	}

	ast.Inspect(f.AST, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if ok && strings.Contains(strings.ToLower(id.Name), "clamp") {
			add(id.Pos(), "identifier %q encodes effort clamping; forward the requested effort verbatim and report an unsupported effort", id.Name)
		}
		return true
	})

	for _, decl := range f.AST.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		hasEffortName := guardMentionsEffort(fn.Name.Name)
		effortParams := make(map[string]bool)
		if fn.Type.Params != nil {
			for _, field := range fn.Type.Params.List {
				paramEffort := false
				for _, id := range field.Names {
					if guardMentionsEffort(id.Name) {
						effortParams[id.Name] = true
						paramEffort = true
					}
				}
				if guardIsErrorType(field.Type) && (hasEffortName || paramEffort) {
					add(field.Pos(), "function %q branches on an error while handling effort; an unsupported effort must fail loudly, never be classified from error prose", fn.Name.Name)
				}
			}
		}
		if hasEffortName {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				switch pkg.Name {
				case "strings":
					switch sel.Sel.Name {
					case "Contains", "ContainsAny", "ContainsRune", "HasPrefix", "HasSuffix", "EqualFold", "Count", "Index", "IndexAny", "LastIndex", "Replace", "ReplaceAll", "Map", "Fields", "Split", "Join":
						add(call.Pos(), "function %q matches or edits error prose with strings.%s while handling effort; decide by request structure or fail loudly", fn.Name.Name, sel.Sel.Name)
					}
				case "slices":
					switch sel.Sel.Name {
					case "Contains", "Index", "IndexFunc":
						add(call.Pos(), "function %q searches an effort ladder with slices.%s; forward the requested effort verbatim", fn.Name.Name, sel.Sel.Name)
					}
				}
				return true
			})
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, lhs := range assign.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && effortParams[id.Name] {
					add(assign.Pos(), "assignment rewrites effort parameter %q; the requested effort must be forwarded verbatim", id.Name)
				}
			}
			return true
		})
	}

	ast.Inspect(f.AST, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel.Name == "Efforts" {
				add(x.Pos(), "reads an effort ladder (%s.Efforts); the requested effort must be forwarded verbatim", selBaseName(x.X))
			}
		case *ast.CallExpr:
			if name := guardCallName(x); name == "Efforts" {
				if _, ok := x.Fun.(*ast.SelectorExpr); !ok {
					add(x.Pos(), "reads an effort ladder (%s()); the requested effort must be forwarded verbatim", name)
				}
			}
		case *ast.CompositeLit:
			scanEffortComposite(f, x, &findings)
		case *ast.ForStmt:
			if guardLoopRetriesEffort(x.Body) {
				add(x.Pos(), "loop retries session/set_config_option or setEffort; the requested effort must be sent once verbatim, never downgraded through a ladder")
			}
		case *ast.RangeStmt:
			if guardLoopRetriesEffort(x.Body) {
				add(x.Pos(), "loop retries session/set_config_option or setEffort; the requested effort must be sent once verbatim, never downgraded through a ladder")
			}
		case *ast.SwitchStmt:
			scanEffortSwitch(f, x, &findings)
		case *ast.IfStmt:
			condLevels := guardCollectLevels(x.Cond)
			if len(condLevels) == 0 {
				return true
			}
			for _, branch := range []ast.Node{x.Body, x.Else} {
				if branch == nil {
					continue
				}
				for _, emitted := range guardEmittedLevels(branch) {
					for _, cond := range condLevels {
						if emitted != cond {
							add(branch.Pos(), "if remaps effort level %q to %q; an effort value must never be silently rewritten", cond, emitted)
						}
					}
				}
			}
		}
		return true
	})

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Pos == findings[j].Pos {
			return findings[i].Msg < findings[j].Msg
		}
		return findings[i].Pos < findings[j].Pos
	})
	return findings
}

func selBaseName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return "profile"
}

func scanEffortComposite(f guardFile, lit *ast.CompositeLit, findings *[]guardFinding) {
	if _, ok := lit.Type.(*ast.ArrayType); ok {
		seen := make(map[string]bool)
		var levels []string
		for _, elt := range lit.Elts {
			if level, ok := guardEffortLevel(elt); ok && !seen[level] {
				seen[level] = true
				levels = append(levels, level)
			}
		}
		if len(levels) >= 2 {
			*findings = append(*findings, guardFinding{
				Pos: guardPos(f, lit.Pos()),
				Msg: fmt.Sprintf("effort ladder table %v; effort levels must not be listed to pick or rank a replacement", levels),
			})
		}
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		from, okFrom := guardEffortLevel(kv.Key)
		to, okTo := guardEffortLevel(kv.Value)
		if okFrom && okTo && from != to {
			*findings = append(*findings, guardFinding{
				Pos: guardPos(f, kv.Pos()),
				Msg: fmt.Sprintf("effort level remap %q -> %q; an effort value must never be silently rewritten", from, to),
			})
		}
	}
}

func scanEffortSwitch(f guardFile, sw *ast.SwitchStmt, findings *[]guardFinding) {
	add := func(pos token.Pos, format string, args ...any) {
		*findings = append(*findings, guardFinding{Pos: guardPos(f, pos), Msg: fmt.Sprintf(format, args...)})
	}
	hasLevelCase := false
	for _, stmt := range sw.Body.List {
		clause, ok := stmt.(*ast.CaseClause)
		if !ok || clause.List == nil {
			continue
		}
		var caseLevels []string
		for _, expr := range clause.List {
			caseLevels = append(caseLevels, guardCollectLevels(expr)...)
		}
		if len(caseLevels) == 0 {
			continue
		}
		hasLevelCase = true
		for _, emitted := range guardEmittedLevels(&ast.BlockStmt{List: clause.Body}) {
			for _, cond := range caseLevels {
				if emitted != cond {
					add(clause.Pos(), "switch remaps effort level %q to %q; an effort value must never be silently rewritten", cond, emitted)
				}
			}
		}
	}
	if !hasLevelCase {
		return
	}
	for _, stmt := range sw.Body.List {
		clause, ok := stmt.(*ast.CaseClause)
		if !ok || clause.List != nil {
			continue
		}
		if !guardHasErrorSignal(&ast.BlockStmt{List: clause.Body}) {
			add(clause.Pos(), "switch over effort levels has a silent default; an unsupported effort must fail with an error, never be replaced")
		}
	}
}

func TestNoErrorTextRegexpOutsidePinnedWireParsers(t *testing.T) {
	root := guardRepoRoot(t)
	var files []guardFile
	for _, dir := range []string{"quirks", "acpbridge", "translator"} {
		files = append(files, guardParsePackage(t, root, dir)...)
	}
	if findings := scanRegexpGuarded(files, allowedRegexpDecls); len(findings) > 0 {
		var b strings.Builder
		for _, finding := range findings {
			b.WriteString("\n  " + finding.String())
		}
		t.Fatalf("regexp boundary guard failed:%s", b.String())
	}
}

func TestNoSilentEffortRewriteInTranslatorOrACP(t *testing.T) {
	root := guardRepoRoot(t)
	for _, dir := range []string{"translator", "acpbridge"} {
		for _, f := range guardParsePackage(t, root, dir) {
			if findings := scanEffortRewrites(f); len(findings) > 0 {
				var b strings.Builder
				for _, finding := range findings {
					b.WriteString("\n  " + finding.String())
				}
				t.Fatalf("%s contains a silent effort rewrite:%s", f.Rel, b.String())
			}
		}
	}
	for _, f := range guardParsePackage(t, root, "quirks") {
		if findings := scanQuirksEffort(f); len(findings) > 0 {
			var b strings.Builder
			for _, finding := range findings {
				b.WriteString("\n  " + finding.String())
			}
			t.Fatalf("%s makes quirks touch effort/output_config:%s", f.Rel, b.String())
		}
	}
}

func TestRegexpGuardDetectsSyntheticViolation(t *testing.T) {
	cases := []struct {
		name    string
		rel     string
		src     string
		allowed map[string]string
		want    string
	}{
		{
			name:    "unpinned regexp in error classifier",
			rel:     "acpbridge/server.go",
			src:     "package acpbridge\nimport \"regexp\"\nvar rateLimitRe = regexp.MustCompile(`429`)\n",
			allowed: allowedRegexpDecls,
			want:    "uses regexp outside the pinned",
		},
		{
			name:    "aliased regexp import",
			rel:     "translator/server.go",
			src:     "package translator\nimport r \"regexp\"\nvar urlRe = r.MustCompile(`://`)\n",
			allowed: allowedRegexpDecls,
			want:    "uses regexp outside the pinned",
		},
		{
			name:    "dot regexp import",
			rel:     "acpbridge/server.go",
			src:     "package acpbridge\nimport . \"regexp\"\nvar re = MustCompile(`429`)\n",
			allowed: allowedRegexpDecls,
			want:    "uses regexp outside the pinned",
		},
		{
			name:    "new regexp declaration in pinned file",
			rel:     "quirks/quirks.go",
			src:     "package quirks\nimport \"regexp\"\nvar headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)\nvar extra = regexp.MustCompile(`effort`)\n",
			allowed: map[string]string{"quirks/quirks.go:headerName": "pinned"},
			want:    "extra uses regexp outside the pinned",
		},
		{
			name:    "stale pinned boundary",
			rel:     "quirks/quirks.go",
			src:     "package quirks\nfunc noRegexp() {}\n",
			allowed: map[string]string{"quirks/quirks.go:headerName": "pinned"},
			want:    "is stale",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := guardParseSource(t, tc.rel, tc.src)
			findings := scanRegexpGuarded([]guardFile{f}, tc.allowed)
			if len(findings) == 0 {
				t.Fatalf("guard accepted synthetic violation %q; wanted %q", tc.name, tc.want)
			}
			var joined strings.Builder
			for _, finding := range findings {
				joined.WriteString(finding.String() + "\n")
			}
			if !strings.Contains(joined.String(), tc.want) {
				t.Fatalf("findings = %s, want %q", joined.String(), tc.want)
			}
		})
	}
	t.Run("pinned non-error wire parser passes", func(t *testing.T) {
		f := guardParseSource(t, "quirks/quirks.go", "package quirks\nimport \"regexp\"\nvar headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)\n")
		if findings := scanRegexpGuarded([]guardFile{f}, map[string]string{"quirks/quirks.go:headerName": "pinned"}); len(findings) > 0 {
			t.Fatalf("guard rejected pinned wire parser: %v", findings)
		}
	})
}

func TestEffortGuardDetectsSyntheticViolation(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		src  string
		want string
	}{
		{
			name: "effort clamp cache",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\ntype acpClient struct { effortClamp map[string]string }\n",
			want: "clamp",
		},
		{
			name: "error-prose effort gate",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\nimport \"strings\"\nfunc isEffortUnsupportedError(effort string, err error) bool { return strings.Contains(strings.ToLower(err.Error()), \"not offered\") }\n",
			want: "branches on an error while handling effort",
		},
		{
			name: "strings Contains in effort helper",
			rel:  "translator/gemini.go",
			src:  "package translator\nimport \"strings\"\nfunc effortFromError(effort string) bool { return strings.Contains(effort, \"high\") }\n",
			want: "strings.Contains",
		},
		{
			name: "retry ladder loop",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\nfunc (c *acpClient) setEffort(effort string) error { for _, cand := range cands { c.call(ctx, \"session/set_config_option\", cand) }; return nil }\n",
			want: "session/set_config_option",
		},
		{
			name: "rewrites effort parameter",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\nfunc forward(effort string) string { effort = \"low\"; return effort }\n",
			want: "rewrites effort parameter",
		},
		{
			name: "reads profile effort ladder",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\nfunc effortCandidates() []string { return profile.Efforts() }\n",
			want: "Efforts",
		},
		{
			name: "slice ladder table",
			rel:  "acpbridge/transport.go",
			src:  "package acpbridge\nvar efforts = []string{\"low\", \"medium\", \"high\", \"xhigh\", \"max\"}\n",
			want: "ladder",
		},
		{
			name: "map remap",
			rel:  "translator/gemini.go",
			src:  "package translator\nvar remap = map[string]string{\"max\": \"xhigh\"}\n",
			want: "remap",
		},
		{
			name: "switch remap",
			rel:  "translator/gemini.go",
			src:  "package translator\nimport \"strings\"\nfunc mapLevel(e string) string { switch strings.ToLower(e) { case \"max\": return \"xhigh\" }; return e }\n",
			want: "switch remaps effort level",
		},
		{
			name: "if remap",
			rel:  "translator/gemini.go",
			src:  "package translator\nfunc mapLevel() string { level := \"XHIGH\"; if level == \"XHIGH\" { level = \"HIGH\" }; return level }\n",
			want: "if remaps effort level",
		},
		{
			name: "silent switch default",
			rel:  "translator/gemini.go",
			src:  "package translator\nimport \"strings\"\nfunc gemini25Budget(e string) int { switch strings.ToLower(e) { case \"low\": return 4096; default: return 16384 } }\n",
			want: "silent default",
		},
		{
			name: "quirks touches output_config",
			rel:  "quirks/quirks.go",
			src:  "package quirks\nfunc resendWithoutThinking(request, _ []byte) []byte { return rewriteEffort(request, \"output_config\") }\n",
			want: "quirks must not touch effort or output_config",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := guardParseSource(t, tc.rel, tc.src)
			var findings []guardFinding
			if strings.HasPrefix(tc.rel, "quirks/") {
				findings = scanQuirksEffort(f)
			} else {
				findings = scanEffortRewrites(f)
			}
			if len(findings) == 0 {
				t.Fatalf("guard accepted synthetic violation %q; wanted %q", tc.name, tc.want)
			}
			var joined strings.Builder
			for _, finding := range findings {
				joined.WriteString(finding.String() + "\n")
			}
			if !strings.Contains(joined.String(), tc.want) {
				t.Fatalf("findings = %s, want %q", joined.String(), tc.want)
			}
		})
	}

	compliant := []struct {
		name string
		rel  string
		src  string
	}{
		{
			name: "gemini25 budget with explicit error",
			rel:  "translator/gemini.go",
			src:  "package translator\nimport (\"fmt\"; \"strings\")\nfunc gemini25Budget(model, e string) (int, error) { switch strings.ToLower(e) { case \"low\": return 4096, nil; case \"medium\": return 8192, nil; case \"high\": return 16384, nil; default: return 0, fmt.Errorf(\"unsupported effort %q for Gemini model %q\", e, model) } }\n",
		},
		{
			name: "level validation switch",
			rel:  "acpbridge/backend.go",
			src:  "package acpbridge\nfunc isEffort(effort string) bool { switch effort { case \"none\", \"minimal\", \"low\", \"medium\", \"high\", \"xhigh\", \"max\": return true }; return false }\n",
		},
		{
			name: "budget-derived level",
			rel:  "translator/codec.go",
			src:  "package translator\nfunc effort(in object) string { switch n := num(in[\"thinking\"][\"budget_tokens\"]); { case n > 32768: return \"xhigh\"; default: return \"medium\" } }\n",
		},
		{
			name: "tool choice mode",
			rel:  "translator/gemini.go",
			src:  "package translator\nfunc build(in object) object { cfg := object{\"mode\": \"AUTO\"}; switch in[\"tool_choice\"][\"type\"] { case \"none\": cfg[\"mode\"] = \"NONE\" }; return cfg }\n",
		},
		{
			name: "explicit effort forwarded",
			rel:  "acpbridge/prompt.go",
			src:  "package acpbridge\nimport \"strings\"\nfunc resolveEffort(req messagesRequest, fixedEffortModel bool, isEffort func(string) bool) string { if req.OutputConfig != nil { if e := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort)); isEffort(e) { return e } }; return \"\" }\n",
		},
		{
			name: "validated tool choice with error default",
			rel:  "acpbridge/tools.go",
			src:  "package acpbridge\nimport \"fmt\"\nfunc resolve(choice *toolChoice) error { switch choice.Type { case \"\", \"auto\", \"none\", \"any\", \"tool\": default: return fmt.Errorf(\"unsupported tool_choice type %q\", choice.Type) }; return nil }\n",
		},
	}
	for _, tc := range compliant {
		t.Run("compliant/"+tc.name, func(t *testing.T) {
			f := guardParseSource(t, tc.rel, tc.src)
			if findings := scanEffortRewrites(f); len(findings) > 0 {
				t.Fatalf("guard rejected compliant source %q: %v", tc.name, findings)
			}
		})
	}
}
