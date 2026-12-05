package shim

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

// A listed receipt the store moved before its read is the store's own
// relocation: told to Moved, never to Unreadable, and not returned (#583). One
// that is still there and cannot be read is told to Unreadable.
func TestReadUsageReceiptsTellsAMovedReceiptFromAnUnreadableOne(t *testing.T) {
	for _, where := range []string{"flat", "day"} {
		t.Run(where, func(t *testing.T) {
			base := t.TempDir()
			dir := base
			if where == "day" {
				dir = filepath.Join(base, "2026-10-16")
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a.json", "b.json"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"schema":1}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gone := filepath.Join(dir, "b.json")
			rowFileRead = func(p string) {
				if p == gone {
					os.Remove(gone) // the move takes the name after its listing, before its read
				}
			}
			t.Cleanup(func() { rowFileRead = nil })
			var moved, unreadable []string
			got, err := ReadUsageReceipts(base, "", "9999-12-31", ReceiptNotes{
				Moved:      func(p string) { moved = append(moved, p) },
				Unreadable: func(p string, _ error) { unreadable = append(unreadable, p) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Path != filepath.Join(dir, "a.json") || len(moved) != 1 || moved[0] != gone || len(unreadable) != 0 {
				t.Fatalf("got %v, moved %v, unreadable %v", got, moved, unreadable)
			}
		})
	}
}

// Receipts come back with the path they were read from: day folders first in
// day order, the flat top level last.
func TestReadUsageReceiptsNamesPathsInTheCountingOrder(t *testing.T) {
	base := t.TempDir()
	for _, p := range []string{"flat.json", "2026-10-16/b.json", "2026-10-15/a.json"} {
		path := filepath.Join(base, p)
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadUsageReceipts(base, "2026-10-16", "9999-12-31", ReceiptNotes{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range got {
		rel, _ := filepath.Rel(base, r.Path)
		names = append(names, rel)
	}
	want := []string{"2026-10-16/b.json", "flat.json"}
	if !sort.StringsAreSorted(names) || len(names) != 2 || names[0] != want[0] || names[1] != want[1] {
		t.Fatalf("names = %v, want %v", names, want)
	}
}

// A day whose index is a FIFO over no content, beside its folder, is read from
// the folder by every reader and the damaged name is left where it is (#804).
func TestReadUsageReceiptsReadsADayWhoseIndexIsAFIFOFromItsFolder(t *testing.T) {
	base := t.TempDir()
	day := filepath.Join(base, "2026-10-16")
	os.MkdirAll(day, 0o700)
	if err := os.WriteFile(filepath.Join(day, "a.json"), []byte(`{"schema":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fifo := day + ".jsonl.idx"
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	got, err := ReadUsageReceipts(base, "", "9999-12-31", ReceiptNotes{})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, err %v", got, err)
	}
	if info, err := os.Lstat(fifo); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the damaged name was not left whole: %v", err)
	}
}

// A receipt the store folded into a day's archive is named by the archive, the
// line it sits on there and the name its file had; a live row by its own file.
// It is the name a reader gives a receipt it cannot read (#1214). The archived
// copy an overlay forces to stand beside the live row of another identity is
// keyed under the store's distinguishing suffix, but the label keeps the name
// the receipt was written under — the suffix is the merge's, not the row's — and
// a day the compactor already folded away, with no folder left to read, is
// labelled from its archive the same way.
func TestReadUsageReceiptsLabelsWhereEachRowWasReadFrom(t *testing.T) {
	base := t.TempDir()
	day := filepath.Join(base, "2026-10-16")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(day, "a.json"), []byte(`{"row":"live-a"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "flat.json"), []byte(`{"row":"flat"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := []paths.UsageArchiveRow{
		{Name: "a.json", MTimeNS: 1, Data: []byte(`{"row":"archived-a"}`)},
		{Name: "b.json", MTimeNS: 1, Data: []byte(`{"row":"archived-b"}`)},
	}
	if err := writeUsageArchiveWithPrevious(filepath.Join(base, "2026-10-16.jsonl"), rows, nil); err != nil {
		t.Fatal(err)
	}
	labels := func() []string {
		t.Helper()
		got, err := ReadUsageReceipts(base, "2026-10-16", "9999-12-31", ReceiptNotes{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range got {
			rel, _ := filepath.Rel(base, r.Label())
			out = append(out, rel)
		}
		return out
	}
	if got := labels(); !slices.Equal(got, []string{
		"2026-10-16/a.json",
		"2026-10-16.jsonl:1:a.json",
		"2026-10-16.jsonl:2:b.json",
		"flat.json",
	}) {
		t.Fatalf("the store's rows are labelled %v", got)
	}
	// The folder is gone: its archive answers the day whole, and each row keeps
	// the line it sits on.
	if err := os.RemoveAll(day); err != nil {
		t.Fatal(err)
	}
	if got := labels(); !slices.Equal(got, []string{
		"2026-10-16.jsonl:1:a.json",
		"2026-10-16.jsonl:2:b.json",
		"flat.json",
	}) {
		t.Fatalf("a folded day without its folder is labelled %v", got)
	}
	// A folder that lists its archive but cannot be searched answers from the
	// archive alone, named the same way.
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(day, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(day, 0o700) })
	if os.Geteuid() == 0 {
		t.Log("running as root: every folder is searchable, so this branch reads the folder")
		return
	}
	if got := labels(); !slices.Equal(got, []string{
		"2026-10-16.jsonl:1:a.json",
		"2026-10-16.jsonl:2:b.json",
		"flat.json",
	}) {
		t.Fatalf("a day read through its archive alone is labelled %v", got)
	}
}
