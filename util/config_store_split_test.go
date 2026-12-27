package util

// Guards for the GH-2103 (SLIM-14) split: util/store.go is dissolved into
// util/config_store.go, util/config_store_read.go and util/config_store_write.go
// in package util. The guards check exact file ownership and the exported store
// API; they intentionally do not pin private implementation layout beyond the
// #2037 blueprint's file map.

import (
	"go/ast"
	"go/token"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// Compile-time pins of the moved exported Go API and struct fields.
var (
	_ func(StoreArgs, io.Writer) (string, int) = ConfigStore
	_ func(StoreArgs) (StoreRead, error)       = ConfigStoreRead
	_                                          = StoreChange{
		Model: "", Effort: "", Snapshot: "", Type: "", Endpoint: "", Credential: "",
		KeepCredential: false, MonthlyBudget: nil,
	}
	_ = StoreArgs{
		Op: "", Conf: "", Settings: "", Key: "", Shared: "",
		Mapping: nil, Materialize: nil, Change: StoreChange{},
		Live: (*os.File)(nil), Wrote: nil,
	}
)

var configStoreSplitFiles = []string{
	"config_store.go",
	"config_store_read.go",
	"config_store_write.go",
}

type configStoreSplitGroup struct {
	file    string
	funcs   []string
	methods []string
	types   []string
	consts  []string
	vars    []string
}

// configStoreSplitGroups is the exact symbol-to-file map from the plan.
var configStoreSplitGroups = []configStoreSplitGroup{
	{
		file:    "config_store.go",
		funcs:   []string{"content", "sameBytes", "fingerprint", "decodeUTF8", "dictMerge", "objField", "hasSpace", "layerProfileDir", "refuse"},
		methods: []string{"*refusal.Error"},
		types:   []string{"StoreChange", "StoreArgs", "refusal"},
		vars:    []string{"replaceFile", "errConcurrentStoreWrite"},
	},
	{
		file:  "config_store_read.go",
		funcs: []string{"readStoreState", "checkSavedEfforts", "ConfigStoreRead"},
		types: []string{"storeState", "StoreRead"},
	},
	{
		file:  "config_store_write.go",
		funcs: []string{"ConfigStore", "configStoreRun"},
	},
}

type configStoreSplitDecls struct {
	funcs   map[string]*ast.FuncDecl
	methods map[string]*ast.FuncDecl
	types   map[string]bool
	consts  map[string]bool
	vars    map[string]bool
}

// configStoreSplitDeclsOf indexes the top-level declarations of f by name and kind.
func configStoreSplitDeclsOf(f *ast.File) configStoreSplitDecls {
	d := configStoreSplitDecls{
		funcs:   map[string]*ast.FuncDecl{},
		methods: map[string]*ast.FuncDecl{},
		types:   map[string]bool{},
		consts:  map[string]bool{},
		vars:    map[string]bool{},
	}
	for _, decl := range f.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil {
				d.funcs[decl.Name.Name] = decl
				continue
			}
			if len(decl.Recv.List) == 0 {
				continue
			}
			recv := ""
			switch t := decl.Recv.List[0].Type.(type) {
			case *ast.StarExpr:
				if id, ok := t.X.(*ast.Ident); ok {
					recv = "*" + id.Name
				}
			case *ast.Ident:
				recv = t.Name
			}
			if recv != "" {
				d.methods[recv+"."+decl.Name.Name] = decl
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					d.types[spec.Name.Name] = true
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						switch decl.Tok {
						case token.CONST:
							d.consts[name.Name] = true
						case token.VAR:
							d.vars[name.Name] = true
						}
					}
				}
			}
		}
	}
	return d
}

// TestConfigStoreSplitFilesExistAndStoreIsGone witnesses the split SLIM-14
// asks for: the three focused files are part of package util and util/store.go
// has been dissolved completely. Before the split the focused files do not
// exist and util/store.go does, so this test fails on the pre-change tree.
func TestConfigStoreSplitFilesExistAndStoreIsGone(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	for _, name := range configStoreSplitFiles {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("util/%s is missing from disk: %v", name, err)
		}
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	if _, err := os.Lstat("store.go"); err == nil {
		t.Fatal("util/store.go must remain removed after SLIM-14")
	} else if !os.IsNotExist(err) {
		t.Fatalf("lstat util/store.go: %v", err)
	}
}

// TestConfigStoreSplitOwnsSymbols checks each moved declaration lives in exactly
// its blueprint file and in no other production file of package util.
func TestConfigStoreSplitOwnsSymbols(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	decls := map[string]configStoreSplitDecls{}
	for name, f := range files {
		decls[name] = configStoreSplitDeclsOf(f)
	}
	for _, group := range configStoreSplitGroups {
		t.Run(group.file, func(t *testing.T) {
			got, ok := decls[group.file]
			if !ok {
				t.Fatalf("util/%s is not part of package util", group.file)
			}
			for _, name := range group.funcs {
				if got.funcs[name] == nil {
					t.Errorf("util/%s does not declare func %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.funcs[name] != nil {
						t.Errorf("util/%s also declares func %s; it belongs only in util/%s", otherFile, name, group.file)
					}
				}
			}
			for _, name := range group.methods {
				if got.methods[name] == nil {
					t.Errorf("util/%s does not declare method %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.methods[name] != nil {
						t.Errorf("util/%s also declares method %s; it belongs only in util/%s", otherFile, name, group.file)
					}
				}
			}
			for _, name := range group.types {
				if !got.types[name] {
					t.Errorf("util/%s does not declare type %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.types[name] {
						t.Errorf("util/%s also declares type %s; it belongs only in util/%s", otherFile, name, group.file)
					}
				}
			}
			for _, name := range group.consts {
				if !got.consts[name] {
					t.Errorf("util/%s does not declare const %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.consts[name] {
						t.Errorf("util/%s also declares const %s; it belongs only in util/%s", otherFile, name, group.file)
					}
				}
			}
			for _, name := range group.vars {
				if !got.vars[name] {
					t.Errorf("util/%s does not declare var %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.vars[name] {
						t.Errorf("util/%s also declares var %s; it belongs only in util/%s", otherFile, name, group.file)
					}
				}
			}
		})
	}
	t.Run("config_store_write.go/write-helpers", func(t *testing.T) {
		src, err := os.ReadFile("config_store_write.go")
		if err != nil {
			t.Fatalf("read util/config_store_write.go: %v", err)
		}
		text := string(src)
		for _, marker := range []string{"stage := func(", "commit := func() error {", "os.CreateTemp"} {
			if !strings.Contains(text, marker) {
				t.Errorf("util/config_store_write.go no longer owns %q", marker)
			}
		}
		for name := range files {
			if name == "config_store_write.go" {
				continue
			}
			other, err := os.ReadFile(name)
			if err == nil && strings.Contains(string(other), "stage := func(") {
				t.Errorf("util/%s also declares the staged write helper; it belongs only in util/config_store_write.go", name)
			}
		}
	})
}

// TestConfigStoreSplitKeepsSignatures pins every moved function's Go signature
// types to its focused file. Before the split each subtest fails because the
// target file does not declare the symbol.
func TestConfigStoreSplitKeepsSignatures(t *testing.T) {
	files, fset := parseUtilPackageForMiscSplit(t)
	decls := map[string]configStoreSplitDecls{}
	for name, f := range files {
		decls[name] = configStoreSplitDeclsOf(f)
	}
	for _, want := range []struct {
		file    string
		name    string
		params  []string
		results []string
	}{
		{"config_store.go", "content", []string{"string"}, []string{"[]byte", "error"}},
		{"config_store.go", "sameBytes", []string{"[]byte", "[]byte"}, []string{"bool"}},
		{"config_store.go", "fingerprint", []string{"...[]byte"}, []string{"string"}},
		{"config_store.go", "decodeUTF8", []string{"[]byte"}, []string{"string", "error"}},
		{"config_store.go", "dictMerge", []string{"*ordjson.Obj", "*ordjson.Obj"}, []string{"*ordjson.Obj"}},
		{"config_store.go", "objField", []string{"*ordjson.Obj", "string", "string"}, []string{"*ordjson.Obj", "error"}},
		{"config_store.go", "hasSpace", []string{"string"}, []string{"bool"}},
		{"config_store.go", "layerProfileDir", []string{"string"}, []string{"string"}},
		{"config_store.go", "refuse", []string{"string", "...any"}, []string{"error"}},
		{"config_store_read.go", "readStoreState", []string{"StoreArgs"}, []string{"*storeState", "error"}},
		{"config_store_read.go", "checkSavedEfforts", []string{"string", "*ordjson.Obj"}, []string{"error"}},
		{"config_store_read.go", "ConfigStoreRead", []string{"StoreArgs"}, []string{"StoreRead", "error"}},
		{"config_store_write.go", "ConfigStore", []string{"StoreArgs", "io.Writer"}, []string{"string", "int"}},
		{"config_store_write.go", "configStoreRun", []string{"StoreArgs", "bool", "io.Writer", "io.Writer"}, []string{"int", "string", "error"}},
	} {
		t.Run(want.name, func(t *testing.T) {
			fileDecls, ok := decls[want.file]
			if !ok {
				t.Fatalf("util/%s is not part of package util", want.file)
			}
			fd := fileDecls.funcs[want.name]
			if fd == nil {
				t.Fatalf("util/%s does not declare %s", want.file, want.name)
			}
			for otherFile, other := range decls {
				if otherFile != want.file && other.funcs[want.name] != nil {
					t.Errorf("util/%s also declares %s; it belongs only in util/%s", otherFile, want.name, want.file)
				}
			}
			gotParams := miscSplitTypeNames(t, fset, fd.Type.Params)
			gotResults := miscSplitTypeNames(t, fset, fd.Type.Results)
			if !slices.Equal(gotParams, want.params) || !slices.Equal(gotResults, want.results) {
				t.Errorf("%s: %s signature types changed: params %v, results %v; want params %v, results %v",
					want.file, want.name, gotParams, gotResults, want.params, want.results)
			}
		})
	}
	t.Run("refusal.Error", func(t *testing.T) {
		fileDecls, ok := decls["config_store.go"]
		if !ok {
			t.Fatal("util/config_store.go is not part of package util")
		}
		fd := fileDecls.methods["*refusal.Error"]
		if fd == nil {
			t.Fatal("util/config_store.go does not declare method *refusal.Error")
		}
		if got := miscSplitTypeNames(t, fset, fd.Type.Results); !slices.Equal(got, []string{"string"}) {
			t.Errorf("*refusal.Error results changed: %v; want [string]", got)
		}
	})
}
