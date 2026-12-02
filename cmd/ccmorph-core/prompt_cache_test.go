package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCorePromptCacheDispatch(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_PROMPT_CACHE_CHILD") == "1" {
		os.Args = []string{"ccmorph-core", "prompt-cache", "--store", os.Getenv("CCMORPH_TEST_PROMPT_CACHE_STORE")}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCorePromptCacheDispatch$")
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_PROMPT_CACHE_CHILD=1", "CCMORPH_TEST_PROMPT_CACHE_STORE="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 3 || !strings.Contains(string(out), "Read 0 receipt rows") {
		t.Fatalf("empty store: want exit 3 and row count, got %v: %s", err, out)
	}
}
