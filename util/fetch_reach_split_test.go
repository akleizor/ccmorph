package util

// Guards for the GH-2129 (SLIM-17) split: util/fetch.go owns the HTTP fetch,
// download, transport, listing and model-served helpers with their local
// helpers, while util/reach.go owns the TCP/HTTP reachability probes and their
// local helpers. The guards check exact file ownership and Go signatures; they
// intentionally do not pin private implementation layout beyond that boundary.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"testing"
	"time"
)

// Compile-time pins of the moved and kept Go API signatures.
var (
	_ func(string, string, int) (string, bool)                      = LaunchListing
	_ func(string, string) (string, int, string, bool)              = ModelsAnswerWhy
	_ func(string, string) (string, int, bool)                      = ListingReply
	_ func(string, string, ...string) (string, string)              = ProbeListing
	_ func(string, string, ...string) (string, string, string)      = ProbeListingWhy
	_ func(string) ProbeStatus                                      = ProbeVerdict
	_ func(string) bool                                             = IsLoopbackURL
	_ func(string, string, string, string, string) Served           = ModelServed
	_ func(string, string, string, string, string) Served           = ContextServed
	_ func(string, string, string) Served                           = ServedByListing
	_ func(string, map[string]int64, map[string]string) Served      = ProviderModelServed
	_ func(string, int, string, time.Duration) string               = WhyUnreachable
	_ func() int                                                    = ReachBoundSeconds
	_ func(string, string, string, []string, func()) GatewayVerdict = ReachGatewayStatus
	_ func(string, string, string, []string, func()) Reach          = ReachListing

	_ ProbeStatus = ProbeAccepted
	_ ProbeStatus = ProbeRejected
	_ ProbeStatus = ProbeSilent
	_ ProbeStatus = ProbeOther
	_ Served      = ServedYes
	_ Served      = ServedNo
	_ Served      = ServedUnknown
	_ string      = PrivateNetworkAdvice
	_             = Reach{}
	_             = GatewayVerdict{}
)

var fetchReachSplitFiles = []string{
	"fetch.go",
	"reach.go",
}

// fetchReachSplitGroups is the symbol-to-file ownership map for the
// fetch/reachability boundary GH-2129 asks for.
var fetchReachSplitGroups = []splitGroup{
	{
		file: "fetch.go",
		funcs: []string{
			"LaunchListing", "listingArgs", "modelsListing", "ModelsAnswerWhy", "modelsAnswer",
			"ListingReply", "splitListingReply", "fetchModels",
			"IsLoopbackURL", "isLoopbackURL", "curlArgsFor", "curlCmd", "curlFed", "escCred",
			"curlKeyed", "keyedConfig", "curlBearer", "undisguise",
			"ModelServed", "ContextServed", "ServedByListing", "modelsListingFetch",
			"boundedListingFetch", "probeServed", "tierAnswer", "servedBeforeListing",
			"hasBaseVariant", "ProviderModelServed",
		},
		types:  []string{"Served", "listingFetch", "servedProbe"},
		consts: []string{"ServedYes", "ServedNo", "ServedUnknown"},
		vars:   []string{"refused", "quotedDisguise"},
	},
	{
		file: "reach.go",
		funcs: []string{
			"reachProgressAfter", "reachBound", "reachRetryWindow", "envDuration",
			"ReachBoundSeconds", "ReachGatewayStatus", "reachGatewayStatus", "ReachListing",
			"reachListing", "reachRoute", "hasEnvProxy", "reachDial", "seconds",
			"ProbeListing", "ProbeListingWhy", "probeListing", "splitProbeAnswer", "ProbeVerdict",
			"WhyUnreachable", "whyUnreachable", "whyUnreachableWithin", "connectCause",
			"secondsWaited", "hostPort", "exitOf", "statusLine",
		},
		types: []string{
			"Reach", "GatewayVerdict", "reachProbe", "ProbeStatus", "connectFailure", "httpBlocks",
		},
		consts: []string{
			"reachDefaultBound", "reachWaitDelay", "statusMarker",
			"ProbeAccepted", "ProbeRejected", "ProbeSilent", "ProbeOther",
			"PrivateNetworkAdvice", "causeUnknown", "causeRefused", "causeNoRoute",
		},
		vars: []string{
			"reachStart", "reachStop", "reachProgressTick",
			"afterMillis", "saysNoRoute", "saysRefused", "bytesReceived", "saysNoConnect",
			"failedConnect", "secureFailures", "connectProbe",
		},
	},
}

// TestFetchReachSplitFilesExistAndOwnSymbols witnesses the split GH-2129 asks
// for: util/fetch.go owns the HTTP fetch/download helpers and util/reach.go
// owns the TCP/HTTP reachability probes, each with its local helpers, with no
// declaration left behind in the wrong file.
func TestFetchReachSplitFilesExistAndOwnSymbols(t *testing.T) {
	files, _ := parseUtilPackageForMiscSplit(t)
	for _, name := range fetchReachSplitFiles {
		if _, err := os.Lstat(name); err != nil {
			t.Errorf("util/%s is missing from disk: %v", name, err)
		}
		if files[name] == nil {
			t.Errorf("%s is not part of package util", name)
		}
	}
	decls := map[string]splitDecls{}
	for name, f := range files {
		decls[name] = splitDeclsOf(f)
	}
	for _, group := range fetchReachSplitGroups {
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
	writeOwner := ""
	for name, f := range files {
		if fetchReachHTTPBlocksWrite(f) == nil {
			continue
		}
		if writeOwner != "" {
			t.Errorf("util/%s and util/%s both declare (*httpBlocks).Write", writeOwner, name)
		}
		writeOwner = name
	}
	if writeOwner != "reach.go" {
		t.Errorf("method (*httpBlocks).Write is declared in %q; want util/reach.go", writeOwner)
	}
}

// fetchReachHTTPBlocksWrite returns the (*httpBlocks).Write method in f, and
// nothing for any other receiver's Write method.
func fetchReachHTTPBlocksWrite(f *ast.File) *ast.FuncDecl {
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || len(fd.Recv.List) == 0 || fd.Name.Name != "Write" {
			continue
		}
		star, ok := fd.Recv.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		recv, ok := star.X.(*ast.Ident)
		if ok && recv.Name == "httpBlocks" {
			return fd
		}
	}
	return nil
}

// TestFetchReachSplitWriteGuardIsReceiverScoped proves the ownership guard only
// watches (*httpBlocks).Write and does not restrict unrelated Write methods.
func TestFetchReachSplitWriteGuardIsReceiverScoped(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "synthetic.go", `package util
type other struct{}
func (o *other) Write(p []byte) (int, error) { return len(p), nil }
type httpBlocks struct{}
func (h *httpBlocks) Write(p []byte) (int, error) { return len(p), nil }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd := fetchReachHTTPBlocksWrite(f)
	if fd == nil {
		t.Fatal("guard did not find (*httpBlocks).Write")
	}
	got := fd.Recv.List[0].Type.(*ast.StarExpr).X.(*ast.Ident).Name
	if got != "httpBlocks" {
		t.Fatalf("guard matched receiver %q; want httpBlocks", got)
	}
	onlyOther, err := parser.ParseFile(fset, "only_other.go", `package util
type other struct{}
func (o *other) Write(p []byte) (int, error) { return len(p), nil }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fetchReachHTTPBlocksWrite(onlyOther) != nil {
		t.Fatal("guard matched a Write method on a receiver other than *httpBlocks")
	}
}

// TestFetchReachSplitKeepsSignatures pins every moved and kept function's Go
// signature types to its owning file. Before the split each subtest fails
// because the target file does not declare the symbol.
func TestFetchReachSplitKeepsSignatures(t *testing.T) {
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
		{"fetch.go", "LaunchListing", []string{"string", "string", "int"}, []string{"string", "bool"}},
		{"fetch.go", "listingArgs", []string{"string", "...string"}, []string{"[]string"}},
		{"fetch.go", "modelsListing", []string{"string", "string", "io.Writer"}, []string{"string", "bool"}},
		{"fetch.go", "ModelsAnswerWhy", []string{"string", "string"}, []string{"string", "int", "string", "bool"}},
		{"fetch.go", "modelsAnswer", []string{"string", "string", "bool"}, []string{"string", "int", "string", "bool"}},
		{"fetch.go", "ListingReply", []string{"string", "string"}, []string{"string", "int", "bool"}},
		{"fetch.go", "splitListingReply", []string{"string"}, []string{"string", "string"}},
		{"fetch.go", "fetchModels", []string{"string", "io.Writer", "...string"}, []string{"string", "bool"}},
		{"fetch.go", "IsLoopbackURL", []string{"string"}, []string{"bool"}},
		{"fetch.go", "isLoopbackURL", []string{"string"}, []string{"bool"}},
		{"fetch.go", "curlArgsFor", []string{"[]string"}, []string{"[]string"}},
		{"fetch.go", "curlCmd", []string{"string", "[]string"}, []string{"*exec.Cmd"}},
		{"fetch.go", "curlFed", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"fetch.go", "escCred", []string{"string"}, []string{"string"}},
		{"fetch.go", "curlKeyed", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"fetch.go", "keyedConfig", []string{"string"}, []string{"string"}},
		{"fetch.go", "curlBearer", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"fetch.go", "ModelServed", []string{"string", "string", "string", "string", "string"}, []string{"Served"}},
		{"fetch.go", "ContextServed", []string{"string", "string", "string", "string", "string"}, []string{"Served"}},
		{"fetch.go", "ServedByListing", []string{"string", "string", "string"}, []string{"Served"}},
		{"fetch.go", "modelsListingFetch", []string{"string", "string"}, []string{"string", "bool"}},
		{"fetch.go", "boundedListingFetch", []string{"string", "string"}, []string{"string", "bool"}},
		{"fetch.go", "probeServed", []string{"string", "string", "string", "string", "string", "listingFetch"}, []string{"servedProbe"}},
		{"fetch.go", "tierAnswer", []string{"string"}, []string{"string", "Served", "bool"}},
		{"fetch.go", "servedBeforeListing", []string{"string", "string", "string"}, []string{"string", "Served", "bool"}},
		{"fetch.go", "hasBaseVariant", []string{"map[string]V", "string"}, []string{"bool"}},
		{"fetch.go", "ProviderModelServed", []string{"string", "map[string]int64", "map[string]string"}, []string{"Served"}},
		{"reach.go", "ProbeListing", []string{"string", "string", "...string"}, []string{"string", "string"}},
		{"reach.go", "ProbeListingWhy", []string{"string", "string", "...string"}, []string{"string", "string", "string"}},
		{"reach.go", "probeListing", []string{"string", "string", "bool", "[]string"}, []string{"string", "string", "string"}},
		{"reach.go", "splitProbeAnswer", []string{"string", "error"}, []string{"string", "string"}},
		{"reach.go", "ProbeVerdict", []string{"string"}, []string{"ProbeStatus"}},
		{"reach.go", "WhyUnreachable", []string{"string", "int", "string", "time.Duration"}, []string{"string"}},
		{"reach.go", "whyUnreachable", []string{"string", "int", "string", "time.Duration", "bool"}, []string{"string"}},
		{"reach.go", "whyUnreachableWithin", []string{"string", "int", "string", "time.Duration", "bool", "time.Duration"}, []string{"string"}},
		{"reach.go", "connectCause", []string{"string", "string", "string", "bool"}, []string{"connectFailure"}},
		{"reach.go", "secondsWaited", []string{"string", "time.Duration"}, []string{"int"}},
		{"reach.go", "hostPort", []string{"string"}, []string{"string", "string"}},
		{"reach.go", "exitOf", []string{"error"}, []string{"int"}},
		{"reach.go", "reachProgressAfter", nil, []string{"time.Duration"}},
		{"reach.go", "reachBound", nil, []string{"time.Duration"}},
		{"reach.go", "reachRetryWindow", []string{"time.Duration", "time.Duration"}, []string{"time.Duration"}},
		{"reach.go", "envDuration", []string{"string", "float64"}, []string{"time.Duration"}},
		{"reach.go", "ReachBoundSeconds", nil, []string{"int"}},
		{"reach.go", "ReachGatewayStatus", []string{"string", "string", "string", "[]string", "func()"}, []string{"GatewayVerdict"}},
		{"reach.go", "reachGatewayStatus", []string{"string", "string", "string", "[]string", "func()", "func() time.Time"}, []string{"GatewayVerdict"}},
		{"reach.go", "ReachListing", []string{"string", "string", "string", "[]string", "func()"}, []string{"Reach"}},
		{"reach.go", "reachListing", []string{"string", "string", "string", "[]string", "func()", "func() time.Time"}, []string{"Reach"}},
		{"reach.go", "reachRoute", []string{"string", "string", "string", "[]string", "func()", "func() time.Time", "bool"}, []string{"Reach", "int"}},
		{"reach.go", "hasEnvProxy", []string{"[]string"}, []string{"bool"}},
		{"reach.go", "reachDial", []string{"reachProbe", "time.Duration", "time.Duration", "bool", "func()"}, []string{"Reach", "int", "time.Duration"}},
		{"reach.go", "seconds", []string{"time.Duration"}, []string{"string"}},
		{"reach.go", "statusLine", []string{"[]byte"}, []string{"int"}},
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
	t.Run("httpBlocks.Write", func(t *testing.T) {
		f := files["reach.go"]
		if f == nil {
			t.Fatal("util/reach.go is not part of package util")
		}
		fd := fetchReachHTTPBlocksWrite(f)
		if fd == nil {
			t.Fatal("util/reach.go does not declare (*httpBlocks).Write")
		}
		gotParams := miscSplitTypeNames(t, fset, fd.Type.Params)
		gotResults := miscSplitTypeNames(t, fset, fd.Type.Results)
		if !slices.Equal(gotParams, []string{"[]byte"}) || !slices.Equal(gotResults, []string{"int", "error"}) {
			t.Errorf("reach.go: (*httpBlocks).Write signature types changed: params %v, results %v; want params [ []byte ], results [ int error ]",
				gotParams, gotResults)
		}
	})
}
