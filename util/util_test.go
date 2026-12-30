package util

import (
	"strings"
	"testing"
)

func TestNoModelReason(t *testing.T) {
	t.Parallel()
	got := NoModelReason("demo")
	for _, want := range []string{"demo has no saved model", "ccmorph models demo", "ccmorph set demo model <model-id>", "a few short test requests", "may incur a charge"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q does not name %q", got, want)
		}
	}
	for _, never := range []string{"declared", "compatibility check"} {
		if strings.Contains(got, never) {
			t.Fatalf("%q still says %q", got, never)
		}
	}
}
