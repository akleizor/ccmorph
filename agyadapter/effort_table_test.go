package agyadapter

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

// missingEffortACPSpellings names every level in levels that the ACP path has
// no thought_level spelling for. A value in this set would be dropped from a
// multimodal turn instead of reaching the session or refusing by name.
func missingEffortACPSpellings(levels []string) (missing []string) {
	for _, level := range levels {
		if _, ok := effortACPSpellings[level]; !ok {
			missing = append(missing, level)
		}
	}
	return missing
}

// TestEffortTableCoversEveryResolvedLevel is the gate for a seventh effort
// value: resolveEffort reads "none" plus profile.Efforts (the repo's one
// effort table, through util.IsAgyEffort), and every value it can return must
// have an ACP thought_level spelling. A level missing from effortACPSpellings
// fails here naming it; without that, a value the adapter cannot express would
// run at agy's session default in silence. The same check then proves the
// level reaches session/set_config_option on the wire.
func TestEffortTableCoversEveryResolvedLevel(t *testing.T) {
	levels := slices.Concat([]string{"none"}, profile.Efforts)
	for _, level := range levels {
		if got := resolveEffort("claude-sonnet-5-5", messagesRequest{
			OutputConfig: &outputConfig{Effort: level},
		}); got != level {
			t.Errorf("resolveEffort(%q) = %q, want %q: the shared effort table and resolveEffort disagree", level, got, level)
		}
	}
	if missing := missingEffortACPSpellings(levels); len(missing) > 0 {
		t.Errorf("effort %s has no ACP thought_level spelling; add it to effortACPSpellings (or make runAgyACP refuse it by name): multimodal turns would drop it silently",
			strings.Join(missing, ", "))
	}
	// A seventh value added to the shared table but not to the ACP path must
	// fail this same check by name.
	if missing := missingEffortACPSpellings([]string{"seventh"}); !slices.Equal(missing, []string{"seventh"}) {
		t.Fatalf("a level missing from the ACP table reported as %v, want [seventh]", missing)
	}
	media := []mediaAttachment{{kind: "image", mediaType: "image/png", payload: "iVBORw0KGgo="}}
	for _, level := range levels {
		agy, logPath := fakeACPAgy(t)
		if _, err := runAgyACP(context.Background(), agy, agyOpts{
			effort: level, workDir: t.TempDir(),
		}, "Inspect", media, nil); err != nil {
			t.Fatalf("runAgyACP with effort %q: %v", level, err)
		}
		if log := readACPlog(t, logPath); !strings.Contains(log, `"value":"`+effortACPSpellings[level]+`"`) {
			t.Fatalf("effort %q did not reach the ACP session as %q; log:\n%s", level, effortACPSpellings[level], log)
		}
	}
}
