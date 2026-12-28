package shim

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/akleizor/ccmorph/util/paths"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
)

// A listed receipt the store moved before its read is the store's own
// relocation: told to Moved, never to Unreadable, and not returned (#583). One
// that is still there and cannot be read is told to Unreadable.
func TestReadUsageReceiptsTellsAMovedReceiptFromAnUnreadableOne(t *testing.T) {
	for _, tc := range []struct {
		where    string
		uncached bool
	}{{"flat", false}, {"day", false}, {"flat", true}, {"day", true}} {
		t.Run(tc.where+"/uncached="+fmt.Sprint(tc.uncached), func(t *testing.T) {
			base := t.TempDir()
			dir := base
			if tc.where == "day" {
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
			bad := filepath.Join(dir, "c.json")
			if err := syscall.Mkfifo(bad, 0o600); err != nil {
				t.Fatal(err)
			}
			gone := filepath.Join(dir, "b.json")
			rowFileRead = func(p string) {
				if p == gone {
					os.Remove(gone) // the move takes the name after its listing, before its read
				}
			}
			t.Cleanup(func() { rowFileRead = nil })
			var moved, unreadable []string
			read := ReadUsageReceipts
			if tc.uncached {
				read = func(base, first, last string, notes ReceiptNotes) (out []UsageReceipt, err error) {
					err = VisitUsageReceiptsUncached(base, first, last, notes, func(r UsageReceipt) error {
						out = append(out, r)
						return nil
					})
					return
				}
			}
			got, err := read(base, "", "9999-12-31", ReceiptNotes{
				Moved:      func(p string) { moved = append(moved, p) },
				Unreadable: func(p string, _ error) { unreadable = append(unreadable, p) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Path != filepath.Join(dir, "a.json") || len(moved) != 1 || moved[0] != gone || len(unreadable) != 1 || unreadable[0] != bad {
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

// Each day is visited before the next is loaded, and a stopped visit never
// loads the remaining history. Successful scans do not memoize archived days.
func TestVisitUsageReceiptsUncachedStreamsDays(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprint(stop), func(t *testing.T) {
			base := t.TempDir()
			for _, day := range []string{"2026-11-14", "2026-11-15"} {
				seedCompactRow(t, base, day, "a.json", `{"response_id":"`+day+`","usage":{"cost":1}}`, 10)
			}
			if _, err := CompactUsage(base, compactNow, 0); err != nil {
				t.Fatal(err)
			}
			seedCompactRow(t, base, "2026-11-14", "b.json", `{"response_id":"live"}`, 20)
			if err := os.WriteFile(filepath.Join(base, "flat.json"), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			// Model a second-day publication interrupted between the index and
			// data renames. Reading that day heals the orphaned index.
			second := filepath.Join(base, "2026-11-15.jsonl")
			if err := os.Remove(second); err != nil {
				t.Fatal(err)
			}
			seedCompactRow(t, base, "2026-11-15", "a.json", `{"response_id":"second"}`, 10)
			oldSettle := paths.ArchiveSettle
			paths.ArchiveSettle = 0
			t.Cleanup(func() { paths.ArchiveSettle = oldSettle })
			var events []string
			stopped := errors.New("stop")
			err := VisitUsageReceiptsUncached(base, "", "9999-12-31", ReceiptNotes{}, func(r UsageReceipt) error {
				if len(events) == 0 {
					if _, err := os.Stat(second + ".idx"); err != nil {
						t.Fatalf("second day read before visiting the first: %v", err)
					}
				}
				rel, _ := filepath.Rel(base, r.Path)
				events = append(events, "visit "+rel)
				if stop {
					return stopped
				}
				return nil
			})
			want := []string{"visit 2026-11-14/a.json"}
			if stop {
				if err != stopped {
					t.Fatalf("error = %v, want stop", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, "visit 2026-11-14/b.json", "visit 2026-11-15/a.json", "visit flat.json")
			}
			if !reflect.DeepEqual(events, want) {
				t.Fatalf("events = %v, want %v", events, want)
			}
			if _, err := os.Stat(second + ".idx"); (stop && err != nil) || (!stop && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("second-day index after stop=%t: %v", stop, err)
			}
			events = nil
			onLoad := func(p string) { events = append(events, "load "+filepath.Base(p)) }
			if rows, err := paths.ReadUsageArchiveObserved(filepath.Join(base, "2026-11-14.jsonl"), onLoad); err != nil || len(rows) != 1 {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			if !reflect.DeepEqual(events, []string{"load 2026-11-14.jsonl"}) {
				t.Fatalf("cached read did not load archive: %v", events)
			}
		})
	}
}
