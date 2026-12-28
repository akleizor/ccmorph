package wire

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

// The engine's env boolean: ECMAScript trim (U+FEFF included, NEL not), then 1/true/yes/on.
func TestEngineBoolReadsLikeTheEngine(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"1", "true", "yes", "on", "TRUE", "On", " on ", "yes ", "\ufeffon", "\ufeff1"} {
		if !EngineBool(v) {
			t.Errorf("%q must read as true", v)
		}
	}
	for _, v := range []string{"off", "no", "false", "0", "2", "onx", "", "\ufeffoff", "\u3080on", "\u0085on"} {
		if EngineBool(v) {
			t.Errorf("%q must read as false", v)
		}
	}
}

func TestResponseKeyAndFormatG(t *testing.T) {
	t.Parallel()
	if got := ResponseKey("r1", "2026-10-16T01:00:00Z", ""); got != "r1\x002026-10-16T01:00:00Z" {
		t.Errorf("ResponseKey without turn = %q", got)
	}
	if got := ResponseKey("r1", "2026-10-16T01:00:00Z", "2"); got != "r1\x002026-10-16T01:00:00Z\x002" {
		t.Errorf("ResponseKey with turn = %q", got)
	}
	if got := FormatG(7.5); got != "7.5" {
		t.Errorf("FormatG(7.5) = %q, want 7.5", got)
	}
}
