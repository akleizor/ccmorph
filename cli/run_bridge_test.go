package cli

// Guards for the GH-1706 extraction: the shared-bridge lifecycle and
// route-guard unit must live in run_bridge.go, under the same package clause
// as run.go, while the pre-existing cli tests keep exercising its behavior
// untouched.

import (
	"go/parser"
	"go/token"
	"testing"
)

// bridgeMovedDecls are the declarations the GH-1706 extraction moved from
// run.go to run_bridge.go. Methods carry their receiver type as a prefix
// because run.go keeps many other launcher methods.
var bridgeMovedDecls = []string{
	"launcher.providerStartRefusal", "validateMeteredSettings",
	"meteredSettingsForbidsEnv", "bridgeRefusal", "acquireBridge",
	"launcher.providerStart", "launcher.stopForeignBridge", "launcher.routeHold",
	"launcher.providerStop", "launcher.logOrNull", "launcher.routeRefusal",
	"launcher.reachGateway",
}

// TestBridgeHelpersLiveInRunBridgeFile guards the GH-1706 move: every
// declaration of the bridge and route-guard unit is declared in
// run_bridge.go and no longer in run.go. Before the move run_bridge.go does
// not exist, so this test fails on the pre-change tree.
func TestBridgeHelpersLiveInRunBridgeFile(t *testing.T) {
	run, _, err := fileTopLevel("run.go")
	if err != nil {
		t.Fatalf("parse run.go: %v", err)
	}
	bridge, _, err := fileTopLevel("run_bridge.go")
	if err != nil {
		t.Fatalf("parse run_bridge.go: %v", err)
	}
	for _, name := range bridgeMovedDecls {
		if !bridge[name] {
			t.Errorf("%s is not declared in run_bridge.go", name)
		}
		if run[name] {
			t.Errorf("%s is still declared in run.go", name)
		}
	}
}

// TestRunBridgeFileSamePackageClause guards that run_bridge.go joins cli's
// package exactly as run.go names it: cli/ holds one package clause, so the
// moved unit stays package-private to cli and reachable from its tests.
func TestRunBridgeFileSamePackageClause(t *testing.T) {
	for _, path := range []string{"run.go", "run_bridge.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if f.Name.Name != "cli" {
			t.Errorf("%s declares package %s, want the clause run.go uses (cli)", path, f.Name.Name)
		}
	}
}

// TestRunBridgeFileDeclaresNoExportedSymbols guards the GH-1706 promise that
// the extraction adds no exported API: every top-level declaration in
// run_bridge.go stays package-private.
func TestRunBridgeFileDeclaresNoExportedSymbols(t *testing.T) {
	_, exported, err := fileTopLevel("run_bridge.go")
	if err != nil {
		t.Fatalf("parse run_bridge.go: %v", err)
	}
	for _, name := range exported {
		t.Errorf("run_bridge.go declares exported symbol %s", name)
	}
}
