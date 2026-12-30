package ops

import (
	"strings"
	"testing"
)

func TestLaunchEnvRoutesThroughTheLocalHop(t *testing.T) {
	t.Parallel()
	// Bridge: base and key replaced (deduplicating prior copies), or added when the profile had none.
	if got := strings.Join(LaunchEnv([]string{"ANTHROPIC_BASE_URL=https://old", "FOO=1", "ANTHROPIC_BASE_URL=https://x"}, "9", "k", false, "", "t", "", ""), "|"); got != "FOO=1|ANTHROPIC_BASE_URL=http://127.0.0.1:9|ANTHROPIC_API_KEY=k" {
		t.Errorf("bridge: %s", got)
	}
	// Adapter: base redirected, never added; valid tags become one header value.
	got := LaunchEnv([]string{"ANTHROPIC_BASE_URL=https://x"}, "", "", true, "7", "fix-1", "2", "")
	if got[0] != "ANTHROPIC_BASE_URL=http://127.0.0.1:7" || got[1] != "ANTHROPIC_CUSTOM_HEADERS=x-ccmorph-task: fix-1\nx-ccmorph-attempt: 2" {
		t.Errorf("adapter: %q", got)
	}
	// The launcher's own session id rides along as the parent tag; a bad shape is dropped.
	if got := LaunchEnv(nil, "", "", true, "7", "", "", "test-parent-1"); got[0] != "ANTHROPIC_CUSTOM_HEADERS=x-ccmorph-parent: test-parent-1" {
		t.Errorf("parent: %q", got)
	}
	if got := LaunchEnv(nil, "", "", true, "7", "", "", "a b/c"); len(got) != 0 {
		t.Errorf("bad parent: %q", got)
	}
	// Bad shapes are dropped, and a native adapter answer (no port) keeps the base.
	if got := LaunchEnv([]string{"ANTHROPIC_BASE_URL=https://x"}, "", "", true, "", "bad tag", "1234", ""); len(got) != 1 || got[0] != "ANTHROPIC_BASE_URL=https://x" {
		t.Errorf("drop: %q", got)
	}
}
