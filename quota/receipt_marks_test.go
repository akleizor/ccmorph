package quota

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestReceiptMarksReadability(t *testing.T) {
	for _, tc := range []struct {
		name    string
		symlink bool
		mode    os.FileMode
		partial bool
	}{
		{name: "owner read", mode: 0o400},
		{name: "chmod without mtime change #545", partial: true},
		{name: "symlink to unreadable target #545", symlink: true, partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.partial && os.Geteuid() == 0 {
				t.Skip("mode 0000 does not reliably deny read access to root")
			}
			dir := t.TempDir()
			const name = "receipt.json"
			receipt := filepath.Join(dir, name)
			target := receipt
			if tc.symlink {
				target = filepath.Join(dir, "target") // not itself a receipt
			}
			if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.symlink {
				if err := os.Symlink(target, receipt); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, tc.mode); err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if !after.ModTime().Equal(before.ModTime()) || after.Mode().Perm() != tc.mode {
				t.Fatalf("chmod fixture: mtime=%v (before %v), mode=%04o (want %04o)", after.ModTime(), before.ModTime(), after.Mode().Perm(), tc.mode)
			}
			var want []fileMark
			if !tc.partial {
				want = []fileMark{{Name: name, Size: before.Size(), MTime: before.ModTime().UnixNano()}}
			}
			marks, partial, ok := receiptMarks(dir)
			if !ok || partial != tc.partial || !sameFileMarks(marks, want) {
				t.Fatalf("receiptMarks = (%+v, %v, %v); want (%+v, %v, true)", marks, partial, ok, want, tc.partial)
			}
		})
	}
}

func BenchmarkReceiptMarks(b *testing.B) {
	dir := b.TempDir()
	const receipts = 2000
	for i := range receipts {
		path := filepath.Join(dir, fmt.Sprintf("receipt-%04d.json", i))
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		marks, partial, ok := receiptMarks(dir)
		if !ok || partial || len(marks) != receipts {
			b.Fatalf("receiptMarks = (%d marks, %v, %v); want (%d marks, false, true)", len(marks), partial, ok, receipts)
		}
	}
}
