package util

import (
	"bytes"
	"io"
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

// SLIM-03: `util profile-read` and `util profile-env` left with the zsh launch
// that read them (SLIM-02). The words answer like any other unknown verb:
// usage on stderr, exit 2, stdout silent — even in a v0.4.3 launcher's
// 5-operand form (#137).
func TestLegacyProfileVerbsAnswerUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, verb := range []string{"profile-read", "profile-env"} {
		if verbs[verb] != nil {
			t.Errorf("util still dispatches %q", verb)
		}
		for _, args := range [][]string{
			{verb, dir, "gone", "0", "PL", "ML"},
			{verb, dir, "gone", "0"},
			{verb, dir, "gone"},
		} {
			var out, errw bytes.Buffer
			if got := MainWithVerbs(args, nil, &out, &errw, nil); got != 2 {
				t.Errorf("%v = %d, want 2", args, got)
			}
			if !strings.HasPrefix(errw.String(), "usage: ccmorph-core util") {
				t.Errorf("%v answered stderr %q, want the usage line", args, errw.String())
			}
			if out.Len() != 0 {
				t.Errorf("%v wrote %q to stdout, want nothing", args, out.String())
			}
		}
	}
}

// TestRetiredInstallerUtilVerbsAreRejected ensures the shell-era installer
// verbs removed in SLIM-13 stay off the `util` dispatch table now that the
// installer calls Go helpers in-process.
func TestRetiredInstallerUtilVerbsAreRejected(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"normalize-plugin-index", "compinit-runs", "fpath-bound"} {
		if got := MainWithVerbs([]string{verb}, nil, io.Discard, io.Discard, nil); got != 2 {
			t.Errorf("MainWithVerbs(%q) = %d, want 2 (retired verb)", verb, got)
		}
	}
}
