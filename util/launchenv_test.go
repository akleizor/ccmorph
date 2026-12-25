package util

import (
	"strings"
	"testing"
)

func TestTagValidatorsAreTheOnesTheShimAsks(t *testing.T) {
	t.Parallel()
	// The launcher and the gateway shim share these two rules (#638): a tag one
	// side writes the other must accept, and a tag one side refuses is refused by
	// both. The boundaries are where the two spellings could drift.
	for _, task := range []string{"issue-42", "fix-1", "a.b_c", strings.Repeat("a", 64)} {
		if !ValidTaskTag(task) {
			t.Errorf("ValidTaskTag(%q) = false, want true", task)
		}
	}
	for _, task := range []string{"", "a b", "a/b", "x\n", strings.Repeat("a", 65)} {
		if ValidTaskTag(task) {
			t.Errorf("ValidTaskTag(%q) = true, want false", task)
		}
	}
	for _, attempt := range []string{"0", "1", "42", "999"} {
		if !ValidAttemptTag(attempt) {
			t.Errorf("ValidAttemptTag(%q) = false, want true", attempt)
		}
	}
	// The shape admits 0 and the shim's own 1..999 range check is separate; the
	// validator only owns the shape the launcher also applies.
	for _, attempt := range []string{"", "1000", "-1", "1a"} {
		if ValidAttemptTag(attempt) {
			t.Errorf("ValidAttemptTag(%q) = true, want false", attempt)
		}
	}
}

func TestLaunchEnvRoutesThroughTheLocalHop(t *testing.T) {
	t.Parallel()
	// Bridge: base and key replaced, or added when the profile had none.
	if got := strings.Join(LaunchEnv([]string{"ANTHROPIC_BASE_URL=https://x", "FOO=1"}, "9", "k", false, "", "t", "", ""), "|"); got != "ANTHROPIC_BASE_URL=http://127.0.0.1:9|FOO=1|ANTHROPIC_API_KEY=k" {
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
