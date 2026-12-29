package quota

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

// accessRead and accessSearch are access(2)'s R_OK and X_OK, the same on darwin
// and linux; package syscall names neither.
const (
	accessRead   = 0x4
	accessSearch = 0x1
)

// Access checks do not open a receipt, and relocation is not a permission failure.
func canRead(path string, mode uint32) bool {
	err := syscall.Access(path, mode)
	return err == nil || errors.Is(err, fs.ErrNotExist)
}

// receiptReadable is every scan of the receipt store's one permission
// verdict: whether this process may read this listed receipt now, asked of
// the OS. The mode bits are never proof — darwin can deny read to the very
// owner a 0600 mode still promises (a deny ACL), an ACL change moves no size
// or mtime the caches compare, and #2089's owner-read fast path therefore let
// a scan certify a receipt its next open had to refuse (#2136). A name that
// is gone reads as readable, the way canRead treats absence: a move owns a
// vanished name.
func receiptReadable(dir, name string) bool {
	return canRead(filepath.Join(dir, name), accessRead)
}

// A missing dir is empty; a dir we cannot list or search is unreadable.
func dirEntries(dir string) ([]os.DirEntry, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errors.Is(err, fs.ErrNotExist)
	}
	if !canRead(dir, accessRead|accessSearch) {
		return nil, false
	}
	return entries, true
}

type scanMode uint8

const (
	markReceipts scanMode = iota
	fingerprintOverlay
	checkReadability
)

// scanReceipts classifies an unlistable folder separately from unreadable
// receipts. A name lost to relocation is neither (#552). A folder-only closed
// day needs only access checks; an archive overlay also needs file identity
// so a replacement preserving size and mtime still invalidates it (#635).
func scanReceipts(dir string, mode scanMode) (marks []fileMark, fingerprint string, partial, ok bool) {
	return defaultSpendReader().scanReceipts(dir, mode)
}

func (obs spendReader) scanReceipts(dir string, mode scanMode) (marks []fileMark, fingerprint string, partial, ok bool) {
	entries, ok := obs.listDir(dir)
	if !ok {
		return nil, "", false, false
	}
	if entries == nil {
		if mode == fingerprintOverlay {
			fingerprint = hashKey("null")
		}
		return nil, fingerprint, false, true
	}
	var stamps []string
	switch mode {
	case checkReadability:
		return nil, "", !allReceiptsReadable(dir, entries), true
	case markReceipts:
		marks = make([]fileMark, 0, len(entries))
	case fingerprintOverlay:
		stamps = make([]string, 0, len(entries))
	}
	for _, e := range entries {
		n := e.Name()
		if !isReceiptEntry(e) {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !receiptReadable(dir, n) {
			partial = true
			continue
		}
		size, mtime := info.Size(), info.ModTime().UnixNano()
		if mode == fingerprintOverlay {
			stamp, _ := paths.UsageFileStamp(info)
			stamps = append(stamps, fmt.Sprintf("%s\x00%d\x00%d\x00%x\x00%x\x00%d", n, size, mtime, stamp.Dev, stamp.Ino, stamp.CTime))
		} else {
			marks = append(marks, fileMark{Name: n, Size: size, MTime: mtime})
		}
	}
	if mode == fingerprintOverlay {
		fingerprint = hashKey(strings.Join(stamps, "\n"))
	}
	return marks, fingerprint, partial, true
}

func isReceiptEntry(e os.DirEntry) bool {
	return !e.IsDir() && paths.IsReceiptName(e.Name())
}

func allReceiptsReadable(dir string, entries []os.DirEntry) bool {
	for _, e := range entries {
		if isReceiptEntry(e) && !receiptReadable(dir, e.Name()) {
			return false
		}
	}
	return true
}

func (obs spendReader) receiptMarks(dir string) ([]fileMark, bool, bool) {
	marks, _, partial, ok := obs.scanReceipts(dir, markReceipts)
	return marks, partial, ok
}

// A scan has sorted marks for both cache validation and indexing. Archived
// marks carry the verified merged bytes at the same positions; live marks
// leave bytes on disk until an index miss. Missing folders have nil marks.
type receiptScan struct {
	marks       []fileMark
	archived    []paths.UsageArchiveRow
	partial, ok bool
}

func (obs spendReader) scanSource(dir string, day bool) receiptScan {
	var archived []paths.UsageArchiveRow
	if day {
		var err error
		archived, err = obs.readArchive(dir + ".jsonl")
		if err != nil {
			return receiptScan{}
		}
	}
	marks, partial, ok := obs.receiptMarks(dir)
	if archived == nil {
		return receiptScan{marks: marks, partial: partial, ok: ok}
	}
	// An unlistable leftover folder does not prevent the archive answering,
	// but a partially readable overlay may hide a newer receipt (#654).
	if partial {
		return receiptScan{}
	}
	if len(marks) != 0 {
		var err error
		archived, err = mergeOverlay(archived, dir, marks)
		if err != nil {
			return receiptScan{}
		}
	}
	marks = make([]fileMark, len(archived))
	for i, r := range archived {
		marks[i] = fileMark{Name: r.Name, Size: int64(len(r.Data)), MTime: r.MTimeNS, Content: hashKey(string(r.Data))}
	}
	return receiptScan{marks: marks, archived: archived, ok: true}
}

func mergeOverlay(archived []paths.UsageArchiveRow, dir string, marks []fileMark) ([]paths.UsageArchiveRow, error) {
	rows := make(map[string]paths.UsageArchiveRow, len(archived)+len(marks))
	for _, r := range archived {
		rows[r.Name] = r
	}
	for _, m := range marks {
		data, err := paths.ReadRegularFile(filepath.Join(dir, m.Name))
		if err != nil {
			return nil, err
		}
		if old, kept := rows[m.Name]; kept {
			if !paths.SameNamedRows(old.Data, data) {
				old.Name = m.Name + paths.ArchiveCopySuffix // conflicting identities keep both turns
				rows[old.Name] = old
			} else if old.MTimeNS > m.MTime {
				continue
			}
		}
		rows[m.Name] = paths.UsageArchiveRow{Name: m.Name, MTimeNS: m.MTime, Data: data}
	}
	out := make([]paths.UsageArchiveRow, 0, len(rows))
	for _, name := range slices.Sorted(maps.Keys(rows)) {
		out = append(out, rows[name])
	}
	return out, nil
}

// Stat before reading so a link arriving during the read invalidates the
// next pass. An archive generation binds both files and its live overlay.
func dayState(dir, name string) (dayMark, bool) {
	mark := dayMark{Name: name}
	info, err := os.Stat(dir)
	if info != nil {
		mark.MTime = info.ModTime().UnixNano()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return mark, false
	}
	stamp, archived := paths.UsageArchiveStamp(dir + ".jsonl")
	if !archived {
		return mark, info != nil
	}
	_, fingerprint, partial, listed := scanReceipts(dir, fingerprintOverlay)
	if !listed {
		fingerprint = "unlisted"
	}
	mark.Archive = stamp.String() + "+" + fingerprint
	return mark, !partial
}

// Include idx-only days so an incomplete publication is not absence.
func dayMarks(usageDir, first, last, openFrom string) ([]dayMark, []string, bool) {
	entries, ok := dirEntries(usageDir)
	names := map[string]struct{}{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() {
			var archive bool
			name, archive = strings.CutSuffix(strings.TrimSuffix(name, ".idx"), ".jsonl")
			if !archive {
				continue
			}
		}
		if name >= first && name <= last && paths.IsDayName(name) {
			names[name] = struct{}{}
		}
	}
	var days []dayMark
	var open []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if name >= openFrom {
			open = append(open, name)
			continue
		}
		mark, readable := dayState(filepath.Join(usageDir, name), name)
		days = append(days, mark)
		ok = ok && readable
	}
	return days, open, ok
}

// Permissions can change without moving a folder's mtime (#545). Sweep only
// once on the ordinary hit or rebuild, after sampling the marks it vouches for.
func checkDaysReadable(dir string, days []dayMark, scan func(string, scanMode) ([]fileMark, string, bool, bool)) bool {
	for _, d := range days {
		day := filepath.Join(dir, d.Name)
		_, archived := paths.UsageArchiveStamp(day + ".jsonl")
		mode := checkReadability
		if archived {
			mode = markReceipts
		}
		_, _, partial, listed := scan(day, mode)
		if partial || (!listed && !archived) {
			return false
		}
	}
	return true
}

func (obs spendReader) daysReadable(dir string, days []dayMark) bool {
	return obs.checkDays(dir, days, obs.scanReceipts)
}

func (obs spendReader) openMarks(usageDir string, names []string) (map[string][]fileMark, bool) {
	out := make(map[string][]fileMark, len(names))
	for _, name := range names {
		scan := obs.scanSource(filepath.Join(usageDir, name), true)
		if !scan.ok || scan.partial || scan.marks == nil {
			return nil, false
		}
		out[name] = scan.marks
	}
	return out, true
}
