package util

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestParseAgyModelsReadsTabRows(t *testing.T) {
	out := "Listing models...\ngemini-4-carbon-low\tGemini 4 Carbon (Low)\n\nno separator here\nbad id\tSkipped\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"
	got := ParseAgyModels([]byte(out))
	if len(got) != 2 {
		t.Fatalf("models = %+v, want 2 rows", got)
	}
	if got[0].ID != "gemini-4-carbon-low" || got[0].Name != "Gemini 4 Carbon (Low)" {
		t.Fatalf("row 0 = %+v", got[0])
	}
	if got[1].ID != "claude-opus-5-5-high" || got[1].Name != "Claude Opus 5.5 (High)" {
		t.Fatalf("row 1 = %+v", got[1])
	}
}

func TestStripAgyEffortSuffixAndProviderModelServedBare(t *testing.T) {
	if base, ok := StripAgyEffortSuffix("gemini-4-neon-xhigh"); !ok || base != "gemini-4-neon" {
		t.Fatalf("StripAgyEffortSuffix(gemini-4-neon-xhigh) = %q, %v", base, ok)
	}
	if _, ok := StripAgyEffortSuffix("gemini-pro-orchestrator"); ok {
		t.Fatalf("StripAgyEffortSuffix(gemini-pro-orchestrator) = true, want false")
	}
	if got := StripAgyEffortLabel("Gemini 4 Neon (XHigh)"); got != "Gemini 4 Neon" {
		t.Fatalf("StripAgyEffortLabel = %q, want Gemini 4 Neon", got)
	}

	discovered := map[string]int64{"gemini-4-neon-high": 1000000}
	misses := map[string]string{"claude-sonnet-5-5-low": "no size"}
	for _, want := range []string{"gemini-4-neon", "claude-sonnet-5-5", "gemini-4-neon-high"} {
		if got := ProviderModelServed(want, discovered, misses); got != ServedYes {
			t.Fatalf("ProviderModelServed(%q) = %v, want ServedYes", want, got)
		}
	}
	if got := ProviderModelServed("unknown-model", discovered, misses); got != ServedNo {
		t.Fatalf("ProviderModelServed(unknown-model) = %v, want ServedNo", got)
	}
}

func TestAgyOutputReapsProcessGroupOnCancelAndPreservesStderr(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := filepath.Join(dir, "fake-agy")
	body := `#!/bin/sh
if [ "$1" = "fail" ]; then
  echo "detailed stderr message" >&2
  exit 7
fi
sleep 60 &
echo $! > "` + pidFile + `"
wait
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Exit error preserves stderr on *exec.ExitError.
	_, err := AgyOutput(context.Background(), script, "fail")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || !strings.Contains(string(ee.Stderr), "detailed stderr message") {
		t.Fatalf("expected ExitError with stderr, got err=%v", err)
	}

	// 2. Context cancellation kills the entire process group including grandchild.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, runErr := AgyOutput(ctx, script, "hang")
		done <- runErr
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rerr := os.ReadFile(pidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("grandchild never started")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected cancellation error")
	}
	if proc.Probe(childPID) != proc.Gone {
		t.Fatalf("grandchild pid %d survived AgyOutput cancellation", childPID)
	}
}
