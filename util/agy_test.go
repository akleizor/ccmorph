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

	"github.com/akleizor/ccmorph/profile"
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

func TestAgyEffortVariantBaseRejectsStandaloneMaxModel(t *testing.T) {
	catalogue := []AgyModel{
		{ID: "model-standalone-max", Name: "Model Standalone Max"},
		{ID: "model-labeled-max", Name: "Model Labeled (Max)"},
		{ID: "model-pair-low", Name: "Model Pair Low"},
		{ID: "model-pair-high", Name: "Model Pair High"},
	}
	counts := AgyEffortBaseCounts(catalogue)
	if base, ok := AgyEffortVariantBase(catalogue[0], counts); ok {
		t.Fatalf("standalone -max model falsely treated as effort variant: base=%q", base)
	}
	if base, ok := AgyEffortVariantBase(catalogue[1], counts); !ok || base != "model-labeled" {
		t.Fatalf("labeled (Max) model = (%q, %v), want (model-labeled, true)", base, ok)
	}
	if base, ok := AgyEffortVariantBase(catalogue[2], counts); !ok || base != "model-pair" {
		t.Fatalf("multi-variant pair = (%q, %v), want (model-pair, true)", base, ok)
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

func TestAgyChildEnvAndServeEnvFilterCredentialsAndClaudeState(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/tmp/home",
		"TMPDIR=/tmp/t",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"HTTPS_PROXY=http://127.0.0.1:8888",
		"NO_PROXY=localhost",
		"NODE_EXTRA_CA_CERTS=/tmp/ca.pem",
		"XDG_CONFIG_HOME=/tmp/xdg",
		"AGY_CUSTOM=1",
		"ANTIGRAVITY_FLAG=yes",
		"CCMORPH_STATE_DIR=/tmp/state",
		"CCMORPH_LIB_DIR=/tmp/lib",
		"CCMORPH_AGY_SYSTEM_PROMPT=append",
		"CCMORPH_AGY_KEY=leaked-key",
		"CCMORPH_OTHER=nope",
		"CLAUDECODE=1",
		"CLAUDE_CODE_SIMPLE=1",
		"AGENT_DISPATCH_JOB=job-1",
		"STRIPE_TOKEN=sk_live_nope",
	}
	for _, k := range profile.BackendEnv {
		parent = append(parent, k+"=sensitive-"+k)
	}

	toMap := func(env []string) map[string]string {
		m := make(map[string]string, len(env))
		for _, e := range env {
			k, v, ok := strings.Cut(e, "=")
			if ok {
				m[k] = v
			}
		}
		return m
	}

	child := toMap(AgyChildEnv(parent))
	for _, want := range []string{
		"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL",
		"HTTPS_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS",
		"XDG_CONFIG_HOME", "AGY_CUSTOM", "ANTIGRAVITY_FLAG",
	} {
		if child[want] == "" {
			t.Errorf("AgyChildEnv dropped required key %s", want)
		}
	}
	for _, banned := range append(
		[]string{
			"CCMORPH_STATE_DIR", "CCMORPH_LIB_DIR", "CCMORPH_AGY_SYSTEM_PROMPT",
			"CCMORPH_AGY_KEY", "CCMORPH_OTHER",
			"CLAUDECODE", "CLAUDE_CODE_SIMPLE", "AGENT_DISPATCH_JOB", "STRIPE_TOKEN",
		},
		profile.BackendEnv...,
	) {
		if _, exists := child[banned]; exists {
			t.Errorf("AgyChildEnv leaked %s", banned)
		}
	}

	serve := toMap(AgyServeEnv(parent, "fresh-bridge-key"))
	if serve["CCMORPH_AGY_KEY"] != "fresh-bridge-key" {
		t.Errorf("AgyServeEnv CCMORPH_AGY_KEY = %q, want fresh-bridge-key", serve["CCMORPH_AGY_KEY"])
	}
	for _, want := range []string{"CCMORPH_STATE_DIR", "CCMORPH_LIB_DIR", "CCMORPH_AGY_SYSTEM_PROMPT", "PATH", "HOME"} {
		if serve[want] == "" {
			t.Errorf("AgyServeEnv dropped %s", want)
		}
	}
	for _, banned := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "CLAUDECODE", "CLAUDE_CODE_SIMPLE", "CCMORPH_OTHER", "AGENT_DISPATCH_JOB", "STRIPE_TOKEN"} {
		if _, exists := serve[banned]; exists {
			t.Errorf("AgyServeEnv leaked %s", banned)
		}
	}

	// Prove AgyOutput passes the filtered environment to the real child process.
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CCMORPH_AGY_KEY", "bridge-key-should-not-leak")
	dir := t.TempDir()
	script := filepath.Join(dir, "print-env")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nenv\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := AgyOutput(context.Background(), script)
	if err != nil {
		t.Fatalf("AgyOutput: %v", err)
	}
	got := string(out)
	for _, leaked := range []string{"sk-should-not-leak", "CLAUDECODE=", "bridge-key-should-not-leak"} {
		if strings.Contains(got, leaked) {
			t.Errorf("AgyOutput subprocess inherited %q", leaked)
		}
	}
}
