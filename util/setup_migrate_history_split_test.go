package util

// Guards for the GH-2111 (SLIM-15) split: util/setup.go, util/migrate.go and
// util/history.go are dissolved into focused files in package util. The guards
// check exact file ownership and the exported setup API; they intentionally do
// not pin private implementation layout beyond the #2037 blueprint's file map.

import (
	"go/ast"
	"go/token"
	"os"
	"slices"
	"testing"
)

// Compile-time pins of the moved exported Go API signatures.
var (
	_ func(string, string) bool                                     = ProfileOK
	_ func(string, string, string, func(string), func(string)) bool = SetupProfile
	_ func(string, string, string, func(string), func(string)) bool = SetupProfileWithoutLive
	_ func(string, string)                                          = ReleaseLive
	_ func(string, string) *os.File                                 = LiveFile
	_ func(string, string) error                                    = RemoveLive
	_ func(string, string, func(string)) (*os.File, error)          = HoldLive
)

var setupSplitFiles = []string{
	"profile_setup.go",
	"profile_links.go",
	"profile_live_lock.go",
}

var migrateSplitFiles = []string{
	"shared_store_migration.go",
	"verified_copy.go",
	"migration_paths.go",
}

var historySplitFiles = []string{
	"history_merge.go",
	"history_lock.go",
	"history_records.go",
}

type splitDecls struct {
	funcs  map[string]*ast.FuncDecl
	types  map[string]bool
	consts map[string]bool
	vars   map[string]bool
}

// splitDeclsOf indexes the top-level declarations of f by name and kind.
func splitDeclsOf(f *ast.File) splitDecls {
	d := splitDecls{
		funcs:  map[string]*ast.FuncDecl{},
		types:  map[string]bool{},
		consts: map[string]bool{},
		vars:   map[string]bool{},
	}
	for _, decl := range f.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil {
				d.funcs[decl.Name.Name] = decl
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

type splitGroup struct {
	file   string
	funcs  []string
	types  []string
	consts []string
	vars   []string
}

// splitGroups is the exact symbol-to-file map from the #2037 blueprint.
var splitGroups = []splitGroup{
	{
		file: "profile_setup.go",
		funcs: []string{
			"ProfileOK", "SetupProfile", "SetupProfileWithoutLive", "setupProfile", "setupSerialize",
		},
	},
	{
		file:  "profile_links.go",
		funcs: []string{"resolved", "ensureSymlink", "linkTargetIs", "linkResolvesTo"},
		vars:  []string{"sharedDirs", "sharedFiles", "mergeable", "historyShares"},
	},
	{
		file: "profile_live_lock.go",
		funcs: []string{
			"ReleaseLive", "LiveFile", "RemoveLive", "liveRemovalGuardPath", "guardLiveRemoval",
			"HoldLive", "liveSessions", "pidsText",
		},
		vars: []string{"liveMu", "liveFDs", "liveEx", "liveAfterOpen", "liveBeforeLinkRemove"},
	},
	{
		file: "shared_store_migration.go",
		funcs: []string{
			"migrateProjects", "atWalk", "stillUnchanged", "pruneEmpty", "mergeParks",
		},
		types: []string{"walked"},
	},
	{
		file:  "verified_copy.go",
		funcs: []string{"copyVerified", "sameContent", "fileHash"},
		vars:  []string{"linkFile"},
	},
	{
		file: "migration_paths.go",
		funcs: []string{
			"namesNothing", "clearDanglingParents", "linkGivesWay", "physDir", "physPrefix",
			"zshH", "zshT",
		},
		vars: []string{"statTarget"},
	},
	{
		file:  "history_merge.go",
		funcs: []string{"mergeHistory"},
		vars:  []string{"historyReadHook"},
	},
	{
		file:  "history_lock.go",
		funcs: []string{"historyLock"},
	},
	{
		file:  "history_records.go",
		funcs: []string{"readHistory", "historyTime"},
	},
}

// TestSetupMigrateHistorySplitFilesExistAndOriginalsAreGone witnesses the split
// GH-2111 asks for: each focused file is in package util and the three broad
// originals are gone. Before the split the focused files do not exist, so this
// test fails on the pre-change tree.
func TestSetupMigrateHistorySplitFilesExistAndOriginalsAreGone(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	for _, name := range slices.Concat(setupSplitFiles, migrateSplitFiles, historySplitFiles) {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("util/%s is missing from disk: %v", name, err)
		}
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	for _, name := range []string{"setup.go", "migrate.go", "history.go"} {
		if _, err := os.Lstat(name); err == nil {
			t.Errorf("util/%s must remain removed after SLIM-15", name)
		} else if !os.IsNotExist(err) {
			t.Fatalf("lstat util/%s: %v", name, err)
		}
	}
}

// TestSetupMigrateHistorySplitOwnsSymbols checks each moved declaration lives
// in exactly its blueprint file and in no other production file of package util.
func TestSetupMigrateHistorySplitOwnsSymbols(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	decls := map[string]splitDecls{}
	for name, f := range files {
		decls[name] = splitDeclsOf(f)
	}
	for _, group := range splitGroups {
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
}

// TestSetupMigrateHistorySplitKeepsSignatures pins every moved function's Go
// signature types to its focused file. Before the split each subtest fails
// because the target file does not declare the symbol.
func TestSetupMigrateHistorySplitKeepsSignatures(t *testing.T) {
	files, fset := parseUtilPackageForMiscSplit(t)
	decls := map[string]splitDecls{}
	for name, f := range files {
		decls[name] = splitDeclsOf(f)
	}
	for _, want := range []struct {
		file    string
		name    string
		params  []string
		results []string
	}{
		{"profile_setup.go", "ProfileOK", []string{"string", "string"}, []string{"bool"}},
		{"profile_setup.go", "SetupProfile", []string{"string", "string", "string", "func(string)", "func(string)"}, []string{"bool"}},
		{"profile_setup.go", "SetupProfileWithoutLive", []string{"string", "string", "string", "func(string)", "func(string)"}, []string{"bool"}},
		{"profile_setup.go", "setupProfile", []string{"string", "string", "string", "bool", "func(string)", "func(string)"}, []string{"bool"}},
		{"profile_setup.go", "setupSerialize", []string{"string", "string"}, []string{"func()", "bool"}},
		{"profile_links.go", "resolved", []string{"string"}, []string{"string"}},
		{"profile_links.go", "ensureSymlink", []string{"string", "string"}, []string{"bool"}},
		{"profile_links.go", "linkTargetIs", []string{"string", "string"}, []string{"bool"}},
		{"profile_links.go", "linkResolvesTo", []string{"string", "string"}, []string{"bool"}},
		{"profile_live_lock.go", "ReleaseLive", []string{"string", "string"}, nil},
		{"profile_live_lock.go", "LiveFile", []string{"string", "string"}, []string{"*os.File"}},
		{"profile_live_lock.go", "RemoveLive", []string{"string", "string"}, []string{"error"}},
		{"profile_live_lock.go", "liveRemovalGuardPath", []string{"string"}, []string{"string"}},
		{"profile_live_lock.go", "guardLiveRemoval", []string{"string"}, []string{"func()", "error"}},
		{"profile_live_lock.go", "HoldLive", []string{"string", "string", "func(string)"}, []string{"*os.File", "error"}},
		{"profile_live_lock.go", "liveSessions", []string{"string"}, []string{"[]int"}},
		{"profile_live_lock.go", "pidsText", []string{"[]int"}, []string{"[]string"}},
		{"shared_store_migration.go", "migrateProjects", []string{"string", "string", "func(string)"}, []string{"bool"}},
		{"shared_store_migration.go", "atWalk", []string{"string", "os.FileInfo"}, []string{"walked"}},
		{"shared_store_migration.go", "stillUnchanged", []string{"walked"}, []string{"bool"}},
		{"shared_store_migration.go", "pruneEmpty", []string{"string"}, []string{"bool"}},
		{"shared_store_migration.go", "mergeParks", []string{"string", "string", "func(string)"}, nil},
		{"verified_copy.go", "copyVerified", []string{"string", "string"}, []string{"error"}},
		{"verified_copy.go", "sameContent", []string{"string", "string"}, []string{"bool"}},
		{"verified_copy.go", "fileHash", []string{"string"}, []string{"[sha256.Size]byte", "error"}},
		{"migration_paths.go", "namesNothing", []string{"error"}, []string{"bool"}},
		{"migration_paths.go", "clearDanglingParents", []string{"string", "string"}, nil},
		{"migration_paths.go", "linkGivesWay", []string{"string", "string"}, []string{"bool"}},
		{"migration_paths.go", "physDir", []string{"string"}, []string{"string", "bool"}},
		{"migration_paths.go", "physPrefix", []string{"string"}, []string{"string", "bool"}},
		{"migration_paths.go", "zshH", []string{"string"}, []string{"string"}},
		{"migration_paths.go", "zshT", []string{"string"}, []string{"string"}},
		{"history_merge.go", "mergeHistory", []string{"string", "string"}, []string{"bool"}},
		{"history_lock.go", "historyLock", []string{"string"}, []string{"func()", "bool"}},
		{"history_records.go", "readHistory", []string{"string"}, []string{"[]string", "bool"}},
		{"history_records.go", "historyTime", []string{"string"}, []string{"int64", "bool"}},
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
}
