package util

// Guards for the GH-2112 (SLIM-16) split: util/engine.go, util/picker.go and
// util/diag.go are separated into focused context.go, engine.go, diagnostics.go
// and picker.go files in package util. The guards check exact file ownership
// and the exported API; they intentionally do not pin private implementation
// layout beyond the #2037 blueprint's file map.

import (
	"go/ast"
	"go/token"
	"io"
	"os"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
)

// Compile-time pins of the moved and kept Go API and function signatures.
var (
	_ func(string) (int64, bool)                                        = EngineInt
	_ func(string) bool                                                 = EngineBool
	_ func(string) (int64, bool)                                        = PolicyPct
	_ func(string, []string) (string, bool)                             = EffectivePct
	_ func(float64) string                                              = FormatG
	_ func(string, string, string) string                               = EffectiveACW
	_ func(string) string                                               = ClampACW
	_ func(string, string, []string, bool) ([]string, map[string]int64) = LaunchWindow
	_ func([]string, bool) string                                       = HazardMessage
	_ func(DiagIn) []Record                                             = LaunchDiagnostics
	_ func(HazardIn) ([]string, error)                                  = HazardSet
	_ func(string, []string, string)                                    = WithholdFatal
	_ func(PickerIn, io.Writer) PickerResult                            = ProjectPicker
	_ PickerResult                                                      = PickerDone
	_ PickerResult                                                      = PickerRefused
	_ PickerResult                                                      = PickerUnreached
	_ int                                                               = RCGatewayDown
	_                                                                   = PickerIn{Home: "", Conf: "", Own: "", Tag: "", Profile: "", Layer: "", Launch: "", ModelsJSON: ""}
	_                                                                   = DiagIn{Keys: nil, Paths: nil, Settings: "", ProfileConf: "", Profile: "", EnvPct: "", MaxOut: "", Budget: "", Policy: "", PolicyPct: "", HdrKey: "", Ceiling: "", PctInEnv: false, No1m: false, Hazard: false, Withheld: false}
	_                                                                   = HazardIn{Profile: "", Budget: "", Ceiling: "", Sources: nil, PctRaw: "", RawOut: "", No1m: false, Conf: "", PctInEnv: false}
	_                                                                   = Record{Kind: "", Text: ""}

	_ func(string, string) map[string]int64                                                = walls
	_ func(int64) int64                                                                    = clampN
	_ func(string) string                                                                  = trimJS
	_ func(string) int64                                                                   = capDigits
	_ func(string) (string, bool)                                                          = groupedInt
	_ func(string) (float64, bool)                                                         = enginePct
	_ func(string, int64) int64                                                            = engineReserve
	_ func(int64, *float64) int64                                                          = engineTrigger
	_ func(string) *float64                                                                = pctPtr
	_ func(string) int64                                                                   = digitsInt
	_ func(string) string                                                                  = bareID
	_ func(modelSizing, string) (string, int64, int64, bool)                               = engineModel
	_ func(string) string                                                                  = reverse
	_ func(string, string, string, string, bool, string, func() map[string]int64) []record = invariantRecords
	_ func(HazardIn) ([]string, error)                                                     = hazardRows
	_ func(HazardIn, *ordjson.Obj, func() map[string]int64) ([]string, error)              = hazardRowsWith
	_ func(int64) string                                                                   = kTokens
	_ func(any) ([]any, bool)                                                              = iterItems
	_ func(string, string, string, func(doc *ordjson.Obj) bool) error                      = rewriteJSON
	_ func(*ordjson.Obj) []string                                                          = pickerModels
	_ func([]string) []any                                                                 = toAny
	_ func(string, string) string                                                          = orDefault
	_ func(*ordjson.Obj, string) any                                                       = getKey
	_                                                                                      = record{kind: "", text: ""}
	_                                                                                      = modelSizing{profile: "", walls: nil, budget: 0, window: 0, pct: nil, pinned: 0, no1m: false}
)

var contextSplitFiles = []string{
	"context.go",
	"engine.go",
	"diagnostics.go",
	"picker.go",
}

type contextSplitGroup struct {
	file   string
	funcs  []string
	types  []string
	consts []string
	vars   []string
}

// contextSplitGroups is the exact symbol-to-file map from the #2037 blueprint.
var contextSplitGroups = []contextSplitGroup{
	{
		file: "context.go",
		funcs: []string{
			"walls", "PolicyPct", "EffectivePct", "FormatG", "clampN",
			"EffectiveACW", "ClampACW", "LaunchWindow",
		},
	},
	{
		file: "engine.go",
		funcs: []string{
			"trimJS", "capDigits", "groupedInt", "EngineInt", "EngineBool",
			"enginePct", "engineReserve", "engineTrigger", "pctPtr", "digitsInt",
			"bareID", "engineModel",
		},
		types:  []string{"modelSizing"},
		consts: []string{"intCap"},
		vars:   []string{"jsWS", "expForm", "intHead", "pctHead", "modelOut"},
	},
	{
		file: "diagnostics.go",
		funcs: []string{
			"reverse", "invariantRecords", "LaunchDiagnostics", "hazardRows",
			"hazardRowsWith", "HazardSet", "kTokens", "HazardMessage", "WithholdFatal",
		},
		types: []string{"record", "Record", "DiagIn", "HazardIn"},
		vars:  []string{"disguised"},
	},
	{
		file: "picker.go",
		funcs: []string{
			"iterItems", "rewriteJSON", "ProjectPicker", "pickerModels", "toAny", "orDefault",
		},
		types:  []string{"PickerIn", "PickerResult"},
		consts: []string{"PickerDone", "PickerRefused", "PickerUnreached", "RCGatewayDown"},
	},
}

type contextSplitDecls struct {
	funcs  map[string]*ast.FuncDecl
	types  map[string]bool
	consts map[string]bool
	vars   map[string]bool
}

// contextSplitDeclsOf indexes the top-level declarations of f by name and kind.
func contextSplitDeclsOf(f *ast.File) contextSplitDecls {
	d := contextSplitDecls{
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

// TestContextSplitFilesExistAndDiagIsGone witnesses the separation SLIM-16
// asks for: the four focused files are part of package util and util/diag.go
// has been dissolved. Before the split context.go and diagnostics.go do not
// exist and util/diag.go does, so this test fails on the pre-change tree.
func TestContextSplitFilesExistAndDiagIsGone(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	for _, name := range contextSplitFiles {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("util/%s is missing from disk: %v", name, err)
		}
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	if _, err := os.Lstat("diag.go"); err == nil {
		t.Fatal("util/diag.go must remain removed after SLIM-16")
	} else if !os.IsNotExist(err) {
		t.Fatalf("lstat util/diag.go: %v", err)
	}
	if files["diag.go"] != nil {
		t.Fatal("util/diag.go is still part of package util after SLIM-16")
	}
}

// TestContextSplitOwnsSymbols checks each moved declaration lives in exactly
// its blueprint file and in no other production file of package util.
func TestContextSplitOwnsSymbols(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	decls := map[string]contextSplitDecls{}
	for name, f := range files {
		decls[name] = contextSplitDeclsOf(f)
	}
	for _, group := range contextSplitGroups {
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
	t.Run("getKey shared json helper", func(t *testing.T) {
		mainDecls, ok := decls["main.go"]
		if !ok {
			t.Fatal("util/main.go is not part of package util")
		}
		if mainDecls.funcs["getKey"] == nil {
			t.Error("util/main.go does not declare getKey beside asObj and loadJSON")
		}
		for otherFile, other := range decls {
			if otherFile != "main.go" && other.funcs["getKey"] != nil {
				t.Errorf("util/%s also declares getKey; it belongs only in util/main.go", otherFile)
			}
		}
	})
}
