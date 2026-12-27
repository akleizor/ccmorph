//go:build darwin

package quota

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// aclDenial owns one file's darwin deny-read ACL for one subtest: it is the
// state #2089's mode-bit fast path could not see. chmod +a moves no mode,
// size or mtime — only ctime — so every comparison the quota caches make
// (name, size, mtime) still matches, and access(2) is the only reader that
// learns the receipt can no longer be opened (#2136).
//
// The entry is removed by at most one restore(): once the file's last ACL
// entry is gone its ACL xattr is gone, and a later chmod -a on that file
// fails "No ACL present" — a fixture that cleaned up twice would report its
// own second removal as the regression's failure instead of the verdict
// under test (#2136).
type aclDenial struct {
	t      *testing.T
	entry  string
	path   string
	denied bool
}

func denyReadACL(t *testing.T, path string) *aclDenial {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("a deny ACL cannot bind root; the fixture needs the file's own non-root owner")
	}
	out, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatalf("id -un: %v", err)
	}
	d := &aclDenial{
		t:     t,
		entry: "user:" + strings.TrimSpace(string(out)) + " deny read",
		path:  path,
	}
	if out, err := exec.Command("/bin/chmod", "+a", d.entry, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q %s: %v\n%s", d.entry, path, err, out)
	}
	d.denied = true
	return d
}

// restore removes the entry, fatally failing the test if a present entry
// could not be removed; it is a no-op once removed, so the explicit restore
// a subtest takes before its restore assertion and the deferred cleanup at
// the subtest's end cooperate instead of colliding.
func (d *aclDenial) restore() {
	d.t.Helper()
	if !d.denied {
		return
	}
	d.denied = false
	if out, err := exec.Command("/bin/chmod", "-a", d.entry, d.path).CombinedOutput(); err != nil {
		d.t.Fatalf("chmod -a %q %s: %v\n%s", d.entry, d.path, err, out)
	}
}

// assertInvisibleToCaches proves the fixture's premise: the ACL changed no
// mode, size or mtime, so a reader that trusts the mode bits cannot tell the
// receipt from the readable one it marked a moment ago.
func assertInvisibleToCaches(t *testing.T, before, after os.FileInfo) {
	t.Helper()
	if after.Mode().Perm() != 0o600 || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("ACL fixture premise: mode=%04o size=%d mtime=%v; want the 0600 mode, size %d and mtime %v unchanged — without this the caches' own comparisons would see the ACL and the test proves nothing",
			after.Mode().Perm(), after.Size(), after.ModTime(), before.Size(), before.ModTime())
	}
}

// TestSpendReadDenyACL is the #2136 darwin regression: an owner-owned 0600
// receipt the OS refuses while its mode bits still promise read. The day
// scan, the overlay readability scan and the warm month memo must all take
// the OS verdict; none may answer the cached totals of a receipt this run
// cannot open, and removing the ACL must restore the whole store.
func TestSpendReadDenyACL(t *testing.T) {
	t.Run("day scan", func(t *testing.T) {
		dir := t.TempDir()
		const name = "receipt.json"
		receipt := filepath.Join(dir, name)
		if err := os.WriteFile(receipt, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		marks, partial, ok := receiptMarks(dir)
		if !ok || partial || len(marks) != 1 {
			t.Fatalf("fixture: receiptMarks = (%+v, partial %v, ok %v); want one mark", marks, partial, ok)
		}
		d := denyReadACL(t, receipt)
		defer d.restore()
		after, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		assertInvisibleToCaches(t, before, after)
		marks, partial, _ = receiptMarks(dir)
		if !partial || len(marks) != 0 {
			t.Fatalf("receiptMarks over a receipt denied by ACL: marks=%+v partial=%v; want the receipt left out with partial=true. cause: the 0600 owner mode the listing statted still promises read while the darwin deny ACL has taken it away, and the mode-bit fast path answered the scan before the OS was asked. fix: every scan consults access(2), the one permission verdict that cannot be bypassed (#2136)", marks, partial)
		}
		d.restore()
		marks, partial, ok = receiptMarks(dir)
		if !ok || partial || !sameFileMarks(marks, []fileMark{{Name: name, Size: before.Size(), MTime: before.ModTime().UnixNano()}}) {
			t.Fatalf("receiptMarks after removing the ACL: marks=%+v partial=%v ok=%v; want the mark restored whole", marks, partial, ok)
		}
	})
	t.Run("overlay scan", func(t *testing.T) {
		dir := t.TempDir()
		receipt := filepath.Join(dir, "receipt.json")
		if err := os.WriteFile(receipt, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, partial, ok := scanReceipts(dir, fingerprintOverlay); !ok || partial {
			t.Fatalf("fixture: overlay scan = partial %v, ok %v; want whole", partial, ok)
		}
		d := denyReadACL(t, receipt)
		defer d.restore()
		after, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		assertInvisibleToCaches(t, before, after)
		_, _, partial, _ := scanReceipts(dir, fingerprintOverlay)
		if !partial {
			t.Fatalf("overlay scan over a receipt denied by ACL: partial=false; want the overlay scan to report the receipt this run cannot see. cause: the overlay fingerprint compared name, size and mtime and took the receipt's owner mode as proof of read, which a darwin deny ACL contradicts without moving any of them. fix: the overlay scan shares the one OS permission verdict the day scan takes, so no scan can bypass access(2) (#2136)")
		}
		d.restore()
		if _, _, partial, ok := scanReceipts(dir, fingerprintOverlay); !ok || partial {
			t.Fatalf("overlay scan after removing the ACL: partial=%v ok=%v; want the folder answered whole again", partial, ok)
		}
	})
	t.Run("warm memo", func(t *testing.T) {
		useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
		home, state := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", state)
		day := filepath.Join(state, "ccmorph", "usage", "2026-10-20")
		if err := os.MkdirAll(day, 0o700); err != nil {
			t.Fatal(err)
		}
		receipt := filepath.Join(day, "receipt.json")
		if err := os.WriteFile(receipt, kind42Receipt(`"response_id":"r1",`, "2026-10-20T09:00:00Z"), 0o600); err != nil {
			t.Fatal(err)
		}
		const wantUSD = 1.5
		e := spendEntry("gw", "")
		if e.Error != "" || e.Spend == nil || e.Spend.MonthUSD != wantUSD || e.Spend.MonthTurns != 1 {
			t.Fatalf("primed read: error=%q spend=%+v; want the receipt's $%.2f month answered once", e.Error, e.Spend, wantUSD)
		}
		before, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		d := denyReadACL(t, receipt)
		defer d.restore()
		after, err := os.Stat(receipt)
		if err != nil {
			t.Fatal(err)
		}
		assertInvisibleToCaches(t, before, after)
		e = spendEntry("gw", "")
		if e.Error == "" || !strings.Contains(e.Error, "usage store not readable") ||
			(e.Spend != nil && e.Spend.MonthUSD == wantUSD && e.Spend.UnreadableReceipts == 0) {
			t.Fatalf("read over the memo warmed before a deny ACL landed: error=%q spend=%+v; want the unreadable-store result, not the cached $%.2f month. cause: the memo compares name, size and mtime, an ACL change moves none of them, and the scans certified the receipt from its 0600 owner mode instead of asking the OS. fix: the day and overlay scans take the one access(2) verdict, so the memo check sees a store it cannot read and refuses (#2136)", e.Error, e.Spend, wantUSD)
		}
		d.restore()
		e = spendEntry("gw", "")
		if e.Error != "" || e.Spend == nil || e.Spend.MonthUSD != wantUSD || e.Spend.UnreadableReceipts != 0 {
			t.Fatalf("read after removing the ACL: error=%q spend=%+v; want the $%.2f month answered whole again", e.Error, e.Spend, wantUSD)
		}
	})
}
