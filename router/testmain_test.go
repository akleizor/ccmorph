package router

import (
	"os"
	"testing"
)

// TestMain isolates every router test from the user's real ~/.config/ccmorph
// and ~/.local/state/ccmorph directories so a test that forgets XDG_STATE_HOME
// or CCMORPH_STATE_DIR can never overwrite real router state (pools.json,
// quota.json, ledger.jsonl, or router.json).
func TestMain(m *testing.M) {
	cfgDir, err := os.MkdirTemp("", "ccmorph-router-test-cfg-*")
	if err != nil {
		panic(err)
	}
	stateDir, err := os.MkdirTemp("", "ccmorph-router-test-state-*")
	if err != nil {
		_ = os.RemoveAll(cfgDir)
		panic(err)
	}
	_ = os.Setenv("CCMORPH_STATE_DIR", cfgDir)
	_ = os.Setenv("XDG_STATE_HOME", stateDir)
	_ = os.Setenv("CCMORPH_BENCHMARKS_OFF", "1")
	_ = os.Unsetenv("MODEL_WINDOW_PROFILE_CONF")

	code := m.Run()
	_ = os.RemoveAll(cfgDir)
	_ = os.RemoveAll(stateDir)
	os.Exit(code)
}
