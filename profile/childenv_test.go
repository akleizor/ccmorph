package profile

import (
	"slices"
	"testing"
)

func TestChildEnvReservedKeys(t *testing.T) {
	env := []string{"HOME=/home", "DEMO_OPTION=yes", "ANTHROPIC_API_KEY=x", "CLAUDECODE=x", "CLAUDE_CODE_SIMPLE=x", "AGENT_DISPATCH_JOB=x", "CCMORPH_OTHER=x", "SECRET=x"}
	got := ChildEnv(env, []string{"CLAUDECODE"}, []string{"DEMO_", "ANTHROPIC_", "CLAUDE_", "AGENT_"})
	if !slices.Equal(got, env[:2]) {
		t.Fatalf("unexpected child environment: %q", got)
	}
}
