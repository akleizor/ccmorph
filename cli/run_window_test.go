package cli

// Guards for the GH-1696 extraction: the context-state migration and model
// context-window unit must live in run_window.go, while the pre-existing cli
// tests keep exercising its behavior untouched.

import (
	"os"
	"path/filepath"
	"testing"
)

// windowMovedDecls are the declarations the GH-1696 extraction moved from
// run.go to run_window.go. Methods carry their receiver type as a prefix
// because run.go keeps many other launcher methods.
var windowMovedDecls = []string{
	"launcher.migrateState", "launcher.migrateOnce", "launcher.migrateContextState",
	"launcher.legacyContextState", "launcher.migrateContextPaths", "isDarwin",
	"launcher.windowEnv", "launcher.modelWindowJSON", "launcher.modelWindowFields",
	"launcher.launchWindow", "launcher.tierAlias",
}

// TestWindowHelpersLiveInRunWindowFile guards the GH-1696 move: every
// declaration of the migration and model-window unit is declared in
// run_window.go and no longer in run.go. Before the move run_window.go does
// not exist, so this test fails on the pre-change tree.
func TestWindowHelpersLiveInRunWindowFile(t *testing.T) {
	run, _, err := fileTopLevel("run.go")
	if err != nil {
		t.Fatalf("parse run.go: %v", err)
	}
	win, _, err := fileTopLevel("run_window.go")
	if err != nil {
		t.Fatalf("parse run_window.go: %v", err)
	}
	for _, name := range windowMovedDecls {
		if !win[name] {
			t.Errorf("%s is not declared in run_window.go", name)
		}
		if run[name] {
			t.Errorf("%s is still declared in run.go", name)
		}
	}
}

// TestRunWindowFileDeclaresNoExportedSymbols guards the GH-1696 promise that
// the extraction adds no exported API: every top-level declaration in
// run_window.go stays package-private.
func TestRunWindowFileDeclaresNoExportedSymbols(t *testing.T) {
	_, exported, err := fileTopLevel("run_window.go")
	if err != nil {
		t.Fatalf("parse run_window.go: %v", err)
	}
	for _, name := range exported {
		t.Errorf("run_window.go declares exported symbol %s", name)
	}
}

// TestModelWindowFieldsResolvesInProcessWithoutCoreBinary proves modelWindowFields
// resolves model context windows in-process without spawning ccmorph-core and
// drops any ambient CLAUDE_CODE_MAX_CONTEXT_TOKENS pin.
func TestModelWindowFieldsResolvesInProcessWithoutCoreBinary(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "50000")
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	dir := t.TempDir()
	conf := "type=apikey\nbase_url=https://gw.example\nmodel=claude-sonnet-5-5\ncontext_window.claude-sonnet-5-5=1000000\n"
	if err := os.WriteFile(filepath.Join(dir, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{
		dir:         dir,
		libexec:     t.TempDir(), // no ccmorph-core binary present
		profileDirs: t.TempDir(),
	}
	got := l.modelWindowFields("gw", "claude-sonnet-5-5")
	if w := field(got, 1); w != "1000000" {
		t.Fatalf("window field = %q (fields=%q), want 1000000", w, got)
	}
	if send := field(got, 4); send != "claude-sonnet-5-5[1m]" {
		t.Fatalf("send_id field = %q (fields=%q), want claude-sonnet-5-5[1m]", send, got)
	}
	if j := l.modelWindowJSON("gw", "claude-sonnet-5-5"); j == "" || j[0] != '{' {
		t.Fatalf("modelWindowJSON = %q, want JSON object", j)
	}
}

// TestLaunchWindowSinglePassResolvesFieldsAndModelWindows verifies launchWindow
// returns both the 6 launch-window fields and the per-model autoCompactWindow
// map in one pass while respecting the 100k floor and Claude/tier exclusions.
func TestLaunchWindowSinglePassResolvesFieldsAndModelWindows(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "50000")
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	dir := t.TempDir()
	profileDirs := t.TempDir()
	conf := "type=apikey\nbase_url=https://gw.example\n" +
		"context_window.model-a=131072\n" +
		"context_window.model-b=262144\n" +
		"context_window.tiny-m=65536\n" +
		"context_window.claude-sonnet-5-5=1000000\n"
	if err := os.WriteFile(filepath.Join(dir, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	profDir := filepath.Join(profileDirs, "gw")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := `{"availableModels":["model-a","model-b[1m]","tiny-m","claude-sonnet-5-5","sonnet"],"autoCompactWindow":180000}`
	if err := os.WriteFile(filepath.Join(profDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{
		dir:         dir,
		libexec:     t.TempDir(),
		profileDirs: profileDirs,
	}

	fields, mw := l.launchWindow("gw", "model-a", true)
	if w := field(fields, 1); w != "131072" {
		t.Fatalf("launched window = %q (fields=%q), want 131072", w, fields)
	}
	if ceil := field(fields, 5); ceil != "262144" {
		t.Fatalf("route ceiling = %q (fields=%q), want 262144", ceil, fields)
	}
	if saved := field(fields, 6); saved != "180000" {
		t.Fatalf("saved autoCompactWindow = %q (fields=%q), want 180000", saved, fields)
	}
	if mw["model-a"] != 131072 || mw["model-b"] != 262144 {
		t.Fatalf("modelWindows = %v, want model-a=131072 and model-b=262144", mw)
	}
	for _, excluded := range []string{"tiny-m", "claude-sonnet-5-5", "sonnet"} {
		if _, ok := mw[excluded]; ok {
			t.Fatalf("modelWindows unexpectedly included %q: %v", excluded, mw)
		}
	}

	fieldsOnly, mwOff := l.launchWindow("gw", "model-a", false)
	if mwOff != nil {
		t.Fatalf("withModelWindows=false returned non-nil map: %v", mwOff)
	}
	if field(fieldsOnly, 1) != "131072" || field(fieldsOnly, 5) != "262144" || field(fieldsOnly, 6) != "180000" {
		t.Fatalf("withModelWindows=false fields = %q, want 131072 / 262144 / 180000", fieldsOnly)
	}
}
