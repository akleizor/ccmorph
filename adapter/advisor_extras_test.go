package adapter

import "testing"

func TestAdapterExtrasForwardsKeepAdvisorWhenOptedIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unset defaults to stripping", map[string]string{}, ""},
		{"disable=1 keeps stripping", map[string]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "1"}, ""},
		{"disable=true keeps stripping", map[string]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "true"}, ""},
		{"disable=0 opts into wire passthrough", map[string]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0"}, "1"},
		{"disable=false opts into wire passthrough", map[string]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "false"}, "1"},
		{"explicit CCMORPH_KEEP_ADVISOR=0 wins", map[string]string{"CLAUDE_CODE_DISABLE_ADVISOR_TOOL": "0", "CCMORPH_KEEP_ADVISOR": "0"}, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := adapterExtras(tc.env)["CCMORPH_KEEP_ADVISOR"]
			if got != tc.want {
				t.Fatalf("adapterExtras(%v)[CCMORPH_KEEP_ADVISOR] = %q, want %q", tc.env, got, tc.want)
			}
		})
	}
}
