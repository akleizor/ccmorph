package cli

// Guards and behavior pins for the GH-1742 extraction: the rm/mv helper unit —
// lockKey, afterDashDash, keepHistory and moveBridgeFiles — must live in
// rm_helpers.go, under the same package clause as rm.go, and the focused tests
// here pin what those four helpers do. The guards place no rule on where
// rm.go's other declarations live.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/bridge"
)

// TestLockKeyEscapesAndJoinsProfileNames pins lockKey (GH-915): each name is
// escaped so a comma inside a profile's own name stays part of it — commas
// and backslashes are escaped, every other byte passes through — and the
// names join with commas in the order given. Duplicates are kept: the lock
// takes each name as it is spelled, so the same name twice stays two names.
func TestLockKeyEscapesAndJoinsProfileNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"work"}, "work"},
		{[]string{"a", "b"}, "a,b"},
		{[]string{"a,b"}, `a\,b`},
		{[]string{`a\b`}, `a\\b`},
		{[]string{`a\,b`}, `a\\\,b`},
		{[]string{"x", "x"}, "x,x"},
		{[]string{"b", "a"}, "b,a"},
	} {
		if got := lockKey(tc.in...); got != tc.want {
			t.Errorf("lockKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestAfterDashDashRemovesOnlyALeadingSeparator pins afterDashDash (GH-915):
// a leading "--" is the separator and goes; one anywhere else is an extra
// word the command must still see, so it stays.
func TestAfterDashDashRemovesOnlyALeadingSeparator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"--"}, []string{}},
		{[]string{"--", "work"}, []string{"work"}},
		{[]string{"--", "work", "--"}, []string{"work", "--"}},
		{[]string{"work"}, []string{"work"}},
		{[]string{"work", "--"}, []string{"work", "--"}},
		{[]string{"a", "--", "b"}, []string{"a", "--", "b"}},
	} {
		got := afterDashDash(tc.in)
		if !slices.Equal(got, tc.want) {
			t.Errorf("afterDashDash(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestKeepHistoryMovesFilesIntoNativeHistory pins the keepHistory move itself
// (#466): a nested history tree moves into a native root that does not exist
// yet, contents land intact, nothing regular stays behind, and the answer is
// true; an empty source moves nothing and still answers true. The link matrix
// — when a destination gives way and when a collision keeps the profile — is
// pinned by TestKeepHistoryGivesWayOnlyToALinkToTheSameFile.
func TestKeepHistoryMovesFilesIntoNativeHistory(t *testing.T) {
	t.Parallel()
	t.Run("a nested tree moves into a root that does not exist yet", func(t *testing.T) {
		home := t.TempDir()
		from := filepath.Join(home, "state", "projects")
		to := filepath.Join(home, "native", "projects")
		if err := os.MkdirAll(filepath.Join(from, "p", "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			filepath.Join(from, "p", "s.jsonl"):        "{}\n",
			filepath.Join(from, "p", "sub", "t.jsonl"): "x\n",
		}
		for p, body := range files {
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if !keepHistory(from, to) {
			t.Fatal("keepHistory = false, want true for a tree with nothing in its way")
		}
		for p, body := range files {
			dest := filepath.Join(to, strings.TrimPrefix(p, from+string(filepath.Separator)))
			raw, err := os.ReadFile(dest)
			if err != nil || string(raw) != body {
				t.Errorf("%s did not land at %s: %q, %v", p, dest, raw, err)
			}
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s stayed at the source: %v", p, err)
			}
		}
		if err := filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				t.Errorf("a regular file stayed under the source: %s", p)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an empty root moves nothing and reports true", func(t *testing.T) {
		home := t.TempDir()
		from := filepath.Join(home, "from")
		if err := os.MkdirAll(from, 0o755); err != nil {
			t.Fatal(err)
		}
		if !keepHistory(from, filepath.Join(home, "to")) {
			t.Fatal("keepHistory = false for an empty source, want true")
		}
	})
}

// TestMoveBridgeFilesMovesWithTheProfile pins moveBridgeFiles in a scratch
// root: a profile's bridge state moves with the rename and the shared
// adapter's files go with it for both names; a leftover under the new name
// whose source is gone is removed rather than joined; and a rename that fails
// rolls the moves made before it back, leaving every source file intact.
func TestMoveBridgeFilesMovesWithTheProfile(t *testing.T) {
	t.Parallel()
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(p string) {
		t.Helper()
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be gone: %v", p, err)
		}
	}
	t.Run("bridge state moves and adapter files of both names go", func(t *testing.T) {
		root := t.TempDir()
		src, dst := bridge.BridgeFiles(root, "old"), bridge.BridgeFiles(root, "new")
		for i, p := range src {
			write(p, string(rune('a'+i)))
		}
		oldAdapter := filepath.Join(root, ".old.adapter.k1")
		newAdapter := filepath.Join(root, ".new.adapter.k2")
		write(oldAdapter, "key\n")
		write(newAdapter, "key\n")
		if !moveBridgeFiles(root, "old", "new") {
			t.Fatal("moveBridgeFiles = false, want true when nothing is in the way")
		}
		for i := range src {
			gone(src[i])
			raw, err := os.ReadFile(dst[i])
			if err != nil || string(raw) != string(rune('a'+i)) {
				t.Errorf("bridge file %d did not move: %q, %v", i, raw, err)
			}
		}
		gone(oldAdapter)
		gone(newAdapter)
	})
	t.Run("a leftover under the new name with no source is removed", func(t *testing.T) {
		root := t.TempDir()
		src, dst := bridge.BridgeFiles(root, "old"), bridge.BridgeFiles(root, "new")
		write(dst[1], "stale\n")
		if !moveBridgeFiles(root, "old", "new") {
			t.Fatal("moveBridgeFiles = false, want true when no source exists")
		}
		gone(dst[1])
		for i := range src {
			gone(src[i])
		}
		for _, p := range dst {
			if p != dst[1] {
				gone(p)
			}
		}
	})
	t.Run("a blocked rename rolls the earlier moves back", func(t *testing.T) {
		root := t.TempDir()
		src, dst := bridge.BridgeFiles(root, "old"), bridge.BridgeFiles(root, "new")
		for i, p := range src {
			write(p, string(rune('a'+i)))
		}
		// A directory standing at the second bridge file's destination makes
		// the rename fail the same way on Linux and macOS.
		write(filepath.Join(dst[1], "inner"), "busy\n")
		if moveBridgeFiles(root, "old", "new") {
			t.Fatal("moveBridgeFiles = true, want false when a rename fails")
		}
		for i, p := range src {
			raw, err := os.ReadFile(p)
			if err != nil || string(raw) != string(rune('a'+i)) {
				t.Errorf("source bridge file %d was not kept whole: %q, %v", i, raw, err)
			}
		}
		gone(dst[0])
		raw, err := os.ReadFile(filepath.Join(dst[1], "inner"))
		if err != nil || string(raw) != "busy\n" {
			t.Errorf("the blocking directory must be untouched: %q, %v", raw, err)
		}
	})
}
