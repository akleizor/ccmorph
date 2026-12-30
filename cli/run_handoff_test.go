package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// An in-process run must not publish or consume its private launch handoff.
func TestRunVerbInProcessKeepsPrivateHandoffOutOfEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", "0")
	t.Setenv("CCMORPH_REMAINING_BUDGET_MICRO_USD", "invalid")
	t.Setenv("CCMORPH_MAX_ATTEMPT_MICRO_USD", "1")
	keys := []string{"_CCMORPH_DIR", "_CCMORPH_LIB_DIR", "_CCMORPH_LIBEXEC_DIR", "_CCMORPH_PROFILE_DIRS", "_CCMORPH_CONTEXT_POLICY", "_CCMORPH_LOG", "_CCMORPH_LAUNCHER_PID", "_CCMORPH_NOTICE", "_CCMORPH_LAUNCH_PROFILE", "_CCMORPH_NATIVE_ARGS", "_CCMORPH_INTERACTIVE"}
	for _, key := range keys {
		t.Setenv(key, "caller-value")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, coreBin(libexec)); err != nil {
		t.Fatal(err)
	}
	env := &runtimeEnv{dir: t.TempDir(), profileDirs: t.TempDir(), libexec: libexec, launcherPID: os.Getpid()}
	if err := os.WriteFile(filepath.Join(env.dir, "fixture.conf"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.profiles = profileStore{env: env, cache: &cacheState{}}
	launch := newLaunchController(env)
	// The invalid budget refuses before any child or paid request can start.
	if rc := launch.runVerb([]string{"fixture"}); rc != 1 {
		t.Fatalf("runVerb rc=%d, want budget refusal", rc)
	}
	for _, key := range keys {
		if got := os.Getenv(key); got != "caller-value" {
			t.Errorf("%s=%q; private handoff changed caller environment", key, got)
		}
	}
}
