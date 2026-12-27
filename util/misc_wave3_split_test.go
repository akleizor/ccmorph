package util

// Guards for the GH-2061 (SLIM-06) extraction: util/misc.go's owned-file
// readers, transcript I/O/model/permissions/conversation helpers and session
// advice live in six focused files in package util. The guards check exact
// file ownership and Go signatures; they intentionally do not pin private
// implementation layout beyond the #2037 blueprint's file map.

import (
	"go/ast"
	"go/token"
	"os"
	"slices"
	"testing"
)

// Compile-time pins of the moved exported Go API signatures.
var (
	_ func(string, int64, int) ([]byte, bool) = ReadPrivateRegular
	_ func(string) (*os.File, bool)           = OpenTranscript
	_ func(string) ([]byte, bool)             = ReadTranscriptTail
	_ func(string) string                     = TranscriptModel
	_ func(string) (string, bool)             = ResumeModel
	_ func(string) (string, string, bool)     = SessionState
	_ func(string) (string, bool)             = ResumePermissionMode
	_ func(string) bool                       = HasConversation
	_ func(string) string                     = Advise
)

type miscWave3Group struct {
	file   string
	funcs  []string
	consts []string
	vars   []string
}

// miscWave3Groups is the exact symbol-to-file map from the #2037 blueprint.
var miscWave3Groups = []miscWave3Group{
	{
		file:  "owned_file.go",
		funcs: []string{"ReadPrivateRegular", "readOwnedRegular", "openOwnedRegular", "readRegular"},
	},
	{
		file:   "transcript_io.go",
		funcs:  []string{"transcript", "openTranscript", "OpenTranscript", "readTranscriptTail", "ReadTranscriptTail", "scanTranscriptTail"},
		consts: []string{"transcriptTailBytes"},
	},
	{
		file:   "transcript_model.go",
		funcs:  []string{"notSidechain", "transcriptModelOf", "TranscriptModel", "ResumeModel", "SessionState"},
		consts: []string{"SyntheticModel"},
		vars:   []string{"commandArgs"},
	},
	{
		file:  "transcript_permissions.go",
		funcs: []string{"transcriptPermissionModeOf", "ResumePermissionMode"},
	},
	{
		file:  "transcript_conversation.go",
		funcs: []string{"HasConversation"},
	},
	{
		file:  "session_advice.go",
		funcs: []string{"Advise"},
	},
	{
		file:  "adapter_proc.go",
		funcs: []string{"execIndex", "runningAdapter", "adapterSession", "adapterChildren", "listenerOf"},
		vars:  []string{"pythonName"},
	},
	{
		file: "model_listing.go",
		funcs: []string{
			"modelsCountDoc", "listing", "DeniedForChat", "chatModel", "ModelsFilteredJSON",
			"pyStr", "GwModels", "gwModelsDoc", "modelInListing", "modelInListingDoc",
			"modelIDShape", "ServedRefusal", "servedRefusalDoc",
		},
	},
	{
		file:  "model_prefs.go",
		funcs: []string{"EffortRows", "SavedProviderModels"},
	},
}

type miscWave3FileDecls struct {
	funcs  map[string]*ast.FuncDecl
	consts map[string]bool
	vars   map[string]bool
}

// miscWave3DeclsOf indexes the top-level declarations of f by name and kind.
func miscWave3DeclsOf(f *ast.File) miscWave3FileDecls {
	d := miscWave3FileDecls{
		funcs:  map[string]*ast.FuncDecl{},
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
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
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
	return d
}

// TestMiscWave3SplitMovesSymbolsIntoFocusedFiles witnesses the extraction
// #2061 asks for: each focused file exists in package util and owns exactly
// its blueprint symbols, while util/misc.go declares none of them. Before the
// split the focused files do not exist, so every subtest fails on the
// pre-change tree.
func TestMiscWave3SplitMovesSymbolsIntoFocusedFiles(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	decls := map[string]miscWave3FileDecls{}
	for name, f := range files {
		decls[name] = miscWave3DeclsOf(f)
	}
	if _, exists := decls["misc.go"]; exists {
		t.Fatal("util/misc.go must remain removed after SLIM-07")
	}
	for _, group := range miscWave3Groups {
		t.Run(group.file, func(t *testing.T) {
			if _, ok := decls[group.file]; !ok {
				t.Fatalf("util/%s is not part of package util", group.file)
			}
			got := decls[group.file]
			for _, name := range group.funcs {
				if got.funcs[name] == nil {
					t.Errorf("util/%s does not declare %s", group.file, name)
				}
				for otherFile, other := range decls {
					if otherFile != group.file && other.funcs[name] != nil {
						t.Errorf("util/%s also declares %s; it belongs only in util/%s", otherFile, name, group.file)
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

// TestMiscWave3SplitKeepsSignatures pins every moved function's Go signature
// types and the moved constant/variable declarations to their focused files,
// with no compatibility wrapper left behind. Before the split each subtest
// fails because the target file does not declare the symbol.
func TestMiscWave3SplitKeepsSignatures(t *testing.T) {
	files, fset := parseUtilPackageForMiscSplit(t)
	decls := map[string]miscWave3FileDecls{}
	for name, f := range files {
		decls[name] = miscWave3DeclsOf(f)
	}
	for _, want := range []struct {
		file    string
		name    string
		params  []string
		results []string
	}{
		{"owned_file.go", "ReadPrivateRegular", []string{"string", "int64", "int"}, []string{"[]byte", "bool"}},
		{"owned_file.go", "readOwnedRegular", []string{"string", "int64", "int"}, []string{"[]byte", "bool"}},
		{"owned_file.go", "openOwnedRegular", []string{"string", "int", "bool"}, []string{"*os.File", "int64", "bool"}},
		{"owned_file.go", "readRegular", []string{"string", "int64", "int", "bool"}, []string{"[]byte", "bool"}},
		{"transcript_io.go", "transcript", []string{"string"}, []string{"[]*ordjson.Obj", "bool"}},
		{"transcript_io.go", "openTranscript", []string{"string"}, []string{"*os.File", "string", "int64", "bool"}},
		{"transcript_io.go", "OpenTranscript", []string{"string"}, []string{"*os.File", "bool"}},
		{"transcript_io.go", "readTranscriptTail", []string{"string"}, []string{"[]byte", "string", "bool", "bool"}},
		{"transcript_io.go", "ReadTranscriptTail", []string{"string"}, []string{"[]byte", "bool"}},
		{"transcript_io.go", "scanTranscriptTail", []string{"[]byte", "func(*ordjson.Obj) (string, bool)"}, []string{"string", "bool"}},
		{"transcript_model.go", "notSidechain", []string{"*ordjson.Obj"}, []string{"bool"}},
		{"transcript_model.go", "transcriptModelOf", []string{"*ordjson.Obj"}, []string{"string", "bool"}},
		{"transcript_model.go", "TranscriptModel", []string{"string"}, []string{"string"}},
		{"transcript_model.go", "ResumeModel", []string{"string"}, []string{"string", "bool"}},
		{"transcript_model.go", "SessionState", []string{"string"}, []string{"string", "string", "bool"}},
		{"transcript_permissions.go", "transcriptPermissionModeOf", []string{"*ordjson.Obj"}, []string{"string", "bool"}},
		{"transcript_permissions.go", "ResumePermissionMode", []string{"string"}, []string{"string", "bool"}},
		{"transcript_conversation.go", "HasConversation", []string{"string"}, []string{"bool"}},
		{"session_advice.go", "Advise", []string{"string"}, []string{"string"}},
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
			if misc, ok := decls["misc.go"]; ok && misc.funcs[want.name] != nil {
				t.Errorf("util/misc.go still declares %s; no compatibility wrapper may remain", want.name)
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
	for _, want := range []struct {
		file string
		name string
		kind string
	}{
		{"transcript_model.go", "SyntheticModel", "const"},
		{"transcript_io.go", "transcriptTailBytes", "const"},
		{"transcript_model.go", "commandArgs", "var"},
	} {
		t.Run(want.name, func(t *testing.T) {
			fileDecls, ok := decls[want.file]
			if !ok {
				t.Fatalf("util/%s is not part of package util", want.file)
			}
			var declared map[string]bool
			switch want.kind {
			case "const":
				declared = fileDecls.consts
			case "var":
				declared = fileDecls.vars
			default:
				t.Fatalf("unknown declaration kind %q", want.kind)
			}
			if !declared[want.name] {
				t.Fatalf("util/%s does not declare %s %s", want.file, want.kind, want.name)
			}
			for otherFile, other := range decls {
				if otherFile == want.file {
					continue
				}
				// The symbol must not remain in util/misc.go or appear in any
				// other production file under either declaration kind.
				if other.consts[want.name] || other.vars[want.name] {
					t.Errorf("util/%s also declares %s; it belongs only in util/%s", otherFile, want.name, want.file)
				}
			}
		})
	}
}
