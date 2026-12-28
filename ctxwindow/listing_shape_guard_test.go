package ctxwindow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// dataKeyOwners are the only declarations that may read the "data" key in
// non-test production code. Every entry must still match, so the list cannot
// hide a stale or misspelt exemption.
var dataKeyOwners = map[string]string{
	"ctxwindow/listing.go ListingShape":          "the shared verdict itself",
	"agentproxy/edgebody.go slimResult":          "an image block's base64 data in a Remote Control event upload, not a /v1/models listing",
	"agyadapter/agyadapter.go flattenContent":    "a document content block's text source.data in an Anthropic /v1/messages request, not a /v1/models listing",
	"agyadapter/agyadapter.go attachBase64Media": "an image or document content block's base64 source.data in an Anthropic /v1/messages request, not a /v1/models listing",
	"translator/gemini.go geminiImage":           "base64 source.data of a Messages image block, not a model listing",
	"translator/codec.go imageURL":               "base64 source.data of a Messages image block, not a model listing",
	"translator/codec.go toolResultParts":        "validates base64 source.data inside a Messages tool_result image block, not a model listing",
	"quirks/image.go repairImageBlock":           "an image content block's base64 source.data in an Anthropic /v1/messages request, not a /v1/models listing",
	"quota/balance.go balanceReaders":            "Moonshot's and SiliconFlow's balance replies (balanceField paths), not a /v1/models listing",
	"quota/balance.go openrouterBalance":         "OpenRouter's credits reply, not a /v1/models listing",
	"quota/balance.go zhipuBalance":              "Zhipu's balance reply, not a /v1/models listing",
	"quota/agy.go agyReading":                    "the Antigravity CLI's usage reply (command.data.groups), not a /v1/models listing",
}

var dataWord = regexp.MustCompile(`[.\[\]/"']`)

func foldsToData(s string) bool {
	s = strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, "_", ""), "-", ""))
	return s == "data"
}

func namesDataKey(s string) bool {
	for _, word := range dataWord.Split(s, -1) {
		if foldsToData(word) {
			return true
		}
	}
	return false
}

// isWrite reports whether lit is a map-literal key or the first argument of a
// .Set call: both write the key, they do not read it.
func isWrite(lit *ast.BasicLit, parents map[ast.Node]ast.Node) bool {
	cur := ast.Node(lit)
	for p := parents[cur]; p != nil; cur, p = p, parents[p] {
		if kv, ok := p.(*ast.KeyValueExpr); ok && kv.Key == cur {
			return true
		}
		if call, ok := p.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Set" && len(call.Args) > 0 && call.Args[0] == cur {
				return true
			}
			break
		}
	}
	return false
}

func parentMap(f *ast.File) map[ast.Node]ast.Node {
	parents := map[ast.Node]ast.Node{}
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if len(stack) > 0 {
			parents[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		return true
	})
	return parents
}

type dataKeyRead struct {
	Rel   string
	Line  int
	Owner string
}

func (r dataKeyRead) String() string { return r.Rel + ":" + itoa(r.Line) + " (" + r.Owner + ")" }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestOnlyListingShapeReadsTheDataKey(t *testing.T) {
	t.Parallel()
	root := ".."
	if _, err := os.Stat("go.mod"); err == nil {
		root = "."
	}
	module := "github.com/akleizor/ccmorph"
	seenOwners := map[string]bool{}
	var findings []dataKeyRead
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", ".codegraph", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		// Ignore files outside this module's packages (none expected).
		_ = module
		owners := map[*ast.BasicLit]string{}
		collectOwners(f, "", owners)
		parents := parentMap(f)
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if isWrite(lit, parents) {
				return true
			}
			val := strings.Trim(lit.Value, "`\"")
			if !namesDataKey(val) {
				return true
			}
			owner := owners[lit]
			key := rel + " " + owner
			seenOwners[key] = true
			if _, ok := dataKeyOwners[key]; !ok {
				findings = append(findings, dataKeyRead{Rel: rel, Line: fset.Position(lit.Pos()).Line, Owner: owner})
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Rel != findings[j].Rel {
			return findings[i].Rel < findings[j].Rel
		}
		return findings[i].Line < findings[j].Line
	})
	for _, r := range findings {
		t.Errorf("%s reads the \"data\" key outside ListingShape; route it through ctxwindow.ListingShape or add a justified owner", r)
	}
	for key := range dataKeyOwners {
		if !seenOwners[key] {
			t.Errorf("dataKeyOwners names %q but no such read was found; remove the stale exemption", key)
		}
	}
}

// collectOwners maps each string literal to its enclosing top-level func,
// method, type or value declaration name.
func collectOwners(f *ast.File, _ string, owners map[*ast.BasicLit]string) {
	for _, d := range f.Decls {
		owner := ""
		var node ast.Node
		switch d := d.(type) {
		case *ast.FuncDecl:
			owner = d.Name.Name
			node = d
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					collectLits(s.Type, s.Name.Name, owners)
				case *ast.ValueSpec:
					for _, name := range s.Names {
						for _, v := range s.Values {
							collectLits(v, name.Name, owners)
						}
					}
				}
			}
			continue
		}
		if node != nil {
			collectLits(node, owner, owners)
		}
	}
}

func collectLits(n ast.Node, owner string, owners map[*ast.BasicLit]string) {
	ast.Inspect(n, func(x ast.Node) bool {
		if lit, ok := x.(*ast.BasicLit); ok {
			owners[lit] = owner
		}
		return true
	})
}
