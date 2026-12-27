package shim

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestMoveFlatRowsNoopMemo(t *testing.T) {
	for _, change := range []string{"add flat", "rewrite flat", "replace flat", "rewrite archive", "unsettled archive"} {
		t.Run(change, func(t *testing.T) {
			base := stateHome(t)
			if err := os.MkdirAll(base, 0o700); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UTC().AddDate(0, 0, -3)
			day := filepath.Join(base, stamp.Format(paths.DayLayout))
			archive := day + ".jsonl"
			flat := filepath.Join(base, "a.json")
			oldSettle, oldLoaded := paths.ArchiveSettle, paths.UsageArchiveLoaded
			paths.ArchiveSettle = 0
			t.Cleanup(func() {
				paths.ArchiveSettle, paths.UsageArchiveLoaded = oldSettle, oldLoaded
				moveNoopMemos.Lock()
				delete(moveNoopMemos.byBase, filepath.Clean(base))
				moveNoopMemos.Unlock()
			})
			writeFlat := func(path, raw string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			writeArchive := func(raw string) {
				t.Helper()
				if err := writeUsageArchiveWithPrevious(archive, []paths.UsageArchiveRow{{
					Name: "a.json", MTimeNS: stamp.UnixNano(), Data: []byte(raw),
				}}, nil); err != nil {
					t.Fatal(err)
				}
			}
			writeFlat(flat, `{"v":1}`)
			writeArchive(`{"v":2}`)
			if change == "unsettled archive" {
				paths.ArchiveSettle = time.Hour
			}
			loads := 0
			paths.UsageArchiveLoaded = func(string) { loads++ }
			moveFlatRows()
			if loads != 1 {
				t.Fatalf("first pass loaded %d archives, want 1", loads)
			}
			if data, err := os.ReadFile(flat); err != nil || string(data) != `{"v":1}` {
				t.Fatalf("collision changed: %s %v", data, err)
			}
			if change == "unsettled archive" {
				// Making the archive eligible now must still require a read:
				// the first, unsettled pass must not have stored a proof.
				paths.ArchiveSettle = 0
			}
			loads = 0
			moveFlatRows()
			want := 0
			if change == "unsettled archive" {
				want = 1
			}
			if loads != want {
				t.Fatalf("unchanged pass loaded %d archives, want %d", loads, want)
			}
			switch change {
			case "unsettled archive":
				paths.ArchiveSettle = time.Hour
			case "add flat":
				writeFlat(filepath.Join(base, "b.json"), `{"v":3}`)
			case "rewrite flat":
				// Same size and restored mtime: ctime must invalidate the memo.
				writeFlat(flat, `{"v":4}`)
			case "replace flat":
				other := filepath.Join(base, "replacement.tmp")
				writeFlat(other, `{"v":5}`)
				if err := os.Rename(other, flat); err != nil {
					t.Fatal(err)
				}
			case "rewrite archive":
				writeArchive(`{"v":6}`)
			}
			loads = 0
			moveFlatRows()
			if loads < 1 {
				t.Fatal("changed or unsettled store skipped archive verification")
			}
			if _, err := os.Stat(flat); err != nil {
				t.Fatalf("colliding flat receipt removed: %v", err)
			}
			if change == "add flat" {
				if _, err := os.Stat(filepath.Join(base, "b.json")); !os.IsNotExist(err) {
					t.Fatalf("new flat receipt not moved: %v", err)
				}
				if data, err := os.ReadFile(filepath.Join(day, "b.json")); err != nil || string(data) != `{"v":3}` {
					t.Fatalf("moved receipt changed: %s %v", data, err)
				}
			}
		})
	}
}
