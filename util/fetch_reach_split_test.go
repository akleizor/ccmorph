package util

// Guards for the GH-2129 (SLIM-17) split: util/fetch.go keeps the HTTP listing
// and probe helpers while curl transport, model-served helpers and listing
// disguise helpers live in focused files, and util/reach.go keeps the
// reachability probes while failure naming and HTTP status-block reading live
// in focused files in package util. The guards check exact file ownership and
// Go signatures; they intentionally do not pin private implementation layout
// beyond the #2037 blueprint's file map.

import (
	"go/ast"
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
	"curl_transport.go",
	"model_served.go",
	"reach.go",
	"gateway_failure.go",
	"http_status_blocks.go",
}

// fetchReachSplitGroups is the exact symbol-to-file map from the #2037 blueprint.
var fetchReachSplitGroups = []splitGroup{
	{
		file: "fetch.go",
		funcs: []string{
			"LaunchListing", "listingArgs", "modelsListing", "ModelsAnswerWhy", "modelsAnswer",
			"ListingReply", "splitListingReply", "fetchModels", "ProbeListing", "ProbeListingWhy",
			"probeListing", "splitProbeAnswer", "ProbeVerdict",
		},
		types:  []string{"ProbeStatus"},
		consts: []string{"statusMarker", "ProbeAccepted", "ProbeRejected", "ProbeSilent", "ProbeOther"},
	},
	{
		file: "curl_transport.go",
		funcs: []string{
			"IsLoopbackURL", "isLoopbackURL", "curlArgsFor", "curlCmd", "curlFed", "escCred",
			"curlKeyed", "keyedConfig", "curlBearer",
		},
		vars: []string{"refused"},
	},
	{
		file: "model_served.go",
		funcs: []string{
			"ModelServed", "ContextServed", "ServedByListing", "modelsListingFetch",
			"boundedListingFetch", "probeServed", "tierAnswer", "servedBeforeListing",
			"hasBaseVariant", "ProviderModelServed",
		},
		types:  []string{"Served", "listingFetch", "servedProbe"},
		consts: []string{"ServedYes", "ServedNo", "ServedUnknown"},
	},
	{
		file:  "model_listing.go",
		funcs: []string{"undisguise"},
		vars:  []string{"quotedDisguise"},
	},
	{
		file: "reach.go",
		funcs: []string{
			"reachProgressAfter", "reachBound", "reachRetryWindow", "envDuration",
			"ReachBoundSeconds", "ReachGatewayStatus", "reachGatewayStatus", "ReachListing",
			"reachListing", "reachRoute", "hasEnvProxy", "reachDial", "seconds",
		},
		types:  []string{"Reach", "GatewayVerdict", "reachProbe"},
		consts: []string{"reachDefaultBound", "reachWaitDelay"},
		vars:   []string{"reachStart", "reachStop", "reachProgressTick"},
	},
	{
		file: "gateway_failure.go",
		funcs: []string{
			"WhyUnreachable", "whyUnreachable", "whyUnreachableWithin", "connectCause",
			"secondsWaited", "hostPort", "exitOf",
		},
		types:  []string{"connectFailure"},
		consts: []string{"PrivateNetworkAdvice", "causeUnknown", "causeRefused", "causeNoRoute"},
		vars: []string{
			"afterMillis", "saysNoRoute", "saysRefused", "bytesReceived", "saysNoConnect",
			"failedConnect", "secureFailures", "connectProbe",
		},
	},
	{
		file:  "http_status_blocks.go",
		funcs: []string{"statusLine"},
		types: []string{"httpBlocks"},
	},
}

// TestFetchReachSplitFilesExistAndOwnSymbols witnesses the split GH-2129 asks
// for: each focused file is in package util and owns exactly its blueprint
// symbols, with no declaration left behind in any other production file.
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
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Name.Name != "Write" {
				continue
			}
			if writeOwner != "" {
				t.Errorf("util/%s and util/%s both declare method Write", writeOwner, name)
			}
			writeOwner = name
		}
	}
	if writeOwner != "http_status_blocks.go" {
		t.Errorf("method Write is declared in %q; want util/http_status_blocks.go", writeOwner)
	}
}

// TestFetchReachSplitKeepsSignatures pins every moved and kept function's Go
// signature types to its focused file. Before the split each subtest fails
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
		{"fetch.go", "ProbeListing", []string{"string", "string", "...string"}, []string{"string", "string"}},
		{"fetch.go", "ProbeListingWhy", []string{"string", "string", "...string"}, []string{"string", "string", "string"}},
		{"fetch.go", "probeListing", []string{"string", "string", "bool", "[]string"}, []string{"string", "string", "string"}},
		{"fetch.go", "splitProbeAnswer", []string{"string", "error"}, []string{"string", "string"}},
		{"fetch.go", "ProbeVerdict", []string{"string"}, []string{"ProbeStatus"}},
		{"curl_transport.go", "IsLoopbackURL", []string{"string"}, []string{"bool"}},
		{"curl_transport.go", "isLoopbackURL", []string{"string"}, []string{"bool"}},
		{"curl_transport.go", "curlArgsFor", []string{"[]string"}, []string{"[]string"}},
		{"curl_transport.go", "curlCmd", []string{"string", "[]string"}, []string{"*exec.Cmd"}},
		{"curl_transport.go", "curlFed", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"curl_transport.go", "escCred", []string{"string"}, []string{"string"}},
		{"curl_transport.go", "curlKeyed", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"curl_transport.go", "keyedConfig", []string{"string"}, []string{"string"}},
		{"curl_transport.go", "curlBearer", []string{"string", "[]string", "io.Writer"}, []string{"string", "error"}},
		{"model_served.go", "ModelServed", []string{"string", "string", "string", "string", "string"}, []string{"Served"}},
		{"model_served.go", "ContextServed", []string{"string", "string", "string", "string", "string"}, []string{"Served"}},
		{"model_served.go", "ServedByListing", []string{"string", "string", "string"}, []string{"Served"}},
		{"model_served.go", "modelsListingFetch", []string{"string", "string"}, []string{"string", "bool"}},
		{"model_served.go", "boundedListingFetch", []string{"string", "string"}, []string{"string", "bool"}},
		{"model_served.go", "probeServed", []string{"string", "string", "string", "string", "string", "listingFetch"}, []string{"servedProbe"}},
		{"model_served.go", "tierAnswer", []string{"string"}, []string{"string", "Served", "bool"}},
		{"model_served.go", "servedBeforeListing", []string{"string", "string", "string"}, []string{"string", "Served", "bool"}},
		{"model_served.go", "hasBaseVariant", []string{"map[string]V", "string"}, []string{"bool"}},
		{"model_served.go", "ProviderModelServed", []string{"string", "map[string]int64", "map[string]string"}, []string{"Served"}},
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
		{"gateway_failure.go", "WhyUnreachable", []string{"string", "int", "string", "time.Duration"}, []string{"string"}},
		{"gateway_failure.go", "whyUnreachable", []string{"string", "int", "string", "time.Duration", "bool"}, []string{"string"}},
		{"gateway_failure.go", "whyUnreachableWithin", []string{"string", "int", "string", "time.Duration", "bool", "time.Duration"}, []string{"string"}},
		{"gateway_failure.go", "connectCause", []string{"string", "string", "string", "bool"}, []string{"connectFailure"}},
		{"gateway_failure.go", "secondsWaited", []string{"string", "time.Duration"}, []string{"int"}},
		{"gateway_failure.go", "hostPort", []string{"string"}, []string{"string", "string"}},
		{"gateway_failure.go", "exitOf", []string{"error"}, []string{"int"}},
		{"http_status_blocks.go", "statusLine", []string{"[]byte"}, []string{"int"}},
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
		f := files["http_status_blocks.go"]
		if f == nil {
			t.Fatal("util/http_status_blocks.go is not part of package util")
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Name.Name != "Write" {
				continue
			}
			gotParams := miscSplitTypeNames(t, fset, fd.Type.Params)
			gotResults := miscSplitTypeNames(t, fset, fd.Type.Results)
			if !slices.Equal(gotParams, []string{"[]byte"}) || !slices.Equal(gotResults, []string{"int", "error"}) {
				t.Errorf("http_status_blocks.go: Write signature types changed: params %v, results %v; want params [ []byte ], results [ int error ]",
					gotParams, gotResults)
			}
			return
		}
		t.Fatal("util/http_status_blocks.go does not declare method Write")
	})
}
