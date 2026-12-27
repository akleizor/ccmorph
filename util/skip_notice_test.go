package util

import "testing"

// GH-1138: the skip line was spelled in cli/menus.go while the router's new
// readers needed the same sentence; the wording lives here now, and every
// surface supplies only the repair its reader knows.
func TestSkipNoticeIsTheOneSkipSentence(t *testing.T) {
	t.Parallel()
	if got, want := SkipNotice("broken", "fix broken.conf, or delete it: ccmorph rm broken"),
		"skipping invalid profile 'broken' — fix broken.conf, or delete it: ccmorph rm broken"; got != want {
		t.Errorf("SkipNotice = %q, want %q", got, want)
	}
	// The repair belongs to the caller: a stem with no private state of its own
	// is spelled for the shell, and the sentence holds it unchanged.
	if got, want := SkipNotice("", "fix .conf, or delete that file: rm -- '/state/.conf'"),
		"skipping invalid profile '' — fix .conf, or delete that file: rm -- '/state/.conf'"; got != want {
		t.Errorf("SkipNotice with the file repair = %q, want %q", got, want)
	}
}
