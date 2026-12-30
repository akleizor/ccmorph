package agymodel

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestParseAgyModelsReadsTabRows(t *testing.T) {
	t.Parallel()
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

func TestStripAgyEffortSuffix(t *testing.T) {
	t.Parallel()
	if base, ok := StripAgyEffortSuffix("gemini-4-neon-xhigh"); !ok || base != "gemini-4-neon" {
		t.Fatalf("StripAgyEffortSuffix(gemini-4-neon-xhigh) = %q, %v", base, ok)
	}
	if _, ok := StripAgyEffortSuffix("gemini-pro-orchestrator"); ok {
		t.Fatalf("StripAgyEffortSuffix(gemini-pro-orchestrator) = true, want false")
	}
	if got := StripAgyEffortLabel("Gemini 4 Neon (XHigh)"); got != "Gemini 4 Neon" {
		t.Fatalf("StripAgyEffortLabel = %q, want Gemini 4 Neon", got)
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
sleep 60 >/dev/null 2>&1 &
if [ "$1" = "success" ]; then
  echo $$
  exit 0
fi
echo $! > "` + pidFile + `"
wait
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("normal-exit-audit-19-defect-3", func(t *testing.T) {
		out, err := AgyOutput(t.Context(), script, "success")
		if err != nil {
			t.Fatal(err)
		}
		pgid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil || pgid <= 1 {
			t.Fatalf("invalid fake agy process group %q: %v", out, err)
		}
		// DrainGroup sends SIGKILL before returning, but the OS may reap later.
		if !proc.WaitGroupGone(pgid, time.Second) {
			proc.DrainGroup(pgid, 0)
			t.Fatalf("fake agy's process group %d survived normal exit", pgid)
		}
	})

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

func TestAgyOutputBoundsWaitWithDetachedPipeHolder(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "detached.pid")
	script := filepath.Join(dir, "fake-agy")
	body := `#!/bin/sh
python3 -I -c '
import pathlib, subprocess, sys
child = subprocess.Popen(["/bin/sleep", "15"], stdin=subprocess.DEVNULL, start_new_session=True)
pathlib.Path(sys.argv[1]).write_text(str(child.pid))
' "$1" || exit 1
exec /bin/sleep 15
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(string(raw)); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := AgyOutput(ctx, script, pidFile)
	elapsed := time.Since(start)
	if _, statErr := os.Stat(pidFile); statErr != nil {
		t.Fatalf("detached child did not start: %v (AgyOutput: %v)", statErr, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || elapsed >= 3*time.Second {
		t.Fatalf("AgyOutput returned %v after %s; want deadline exceeded in under 3s", err, elapsed)
	}
}

func TestAgyChildEnvFilterCredentialsAndClaudeState(t *testing.T) {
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
	for _, k := range profile.BackendEnv() {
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
		profile.BackendEnv()...,
	) {
		if _, exists := child[banned]; exists {
			t.Errorf("AgyChildEnv leaked %s", banned)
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

func TestAgyModelsAndIsAgyEffort(t *testing.T) {
	t.Parallel()
	if !IsAgyEffort("none") || !IsAgyEffort("high") {
		t.Fatal("IsAgyEffort rejected valid effort levels")
	}
	if IsAgyEffort("turbo") || IsAgyEffort("") {
		t.Fatal("IsAgyEffort accepted unknown level")
	}
	if got := StripAgyEffortLabel("Gemini 4 Neon"); got != "Gemini 4 Neon" {
		t.Fatalf("StripAgyEffortLabel plain = %q", got)
	}
	if _, ok := AgyEffortVariantBase(AgyModel{ID: "plain-model", Name: "Plain"}, nil); ok {
		t.Fatal("AgyEffortVariantBase matched model with no effort suffix")
	}

	dir := t.TempDir()
	okBin := filepath.Join(dir, "agy-ok")
	if err := os.WriteFile(okBin, []byte("#!/bin/sh\necho 'Header'\necho 'm-1\tModel One'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	models, err := AgyModels(context.Background(), okBin)
	if err != nil || len(models) != 1 || models[0].ID != "m-1" {
		t.Fatalf("AgyModels ok = (%+v, %v)", models, err)
	}

	failBin := filepath.Join(dir, "agy-fail")
	if err := os.WriteFile(failBin, []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := AgyModels(context.Background(), failBin); err == nil {
		t.Fatal("AgyModels should return error on failing binary")
	}
	if _, err := AgyOutput(context.Background(), filepath.Join(dir, "missing-bin")); err == nil {
		t.Fatal("AgyOutput should return error on missing binary")
	}
}
