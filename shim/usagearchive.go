package shim

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

type storedUsageRow struct {
	paths.UsageArchiveRow
	file fileID
}

func readUsageDayNotesOnRead(dir string, memoize bool, unreadable func(path string, err error), moved func(path string), onRead func(string)) ([]storedUsageRow, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	rows := map[string]storedUsageRow{}
	for _, entry := range entries {
		if entry.IsDir() || !paths.IsReceiptName(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, file, err := readRowFileWith(path, onRead)
		if err != nil {
			noteRowReadErr(path, err, unreadable, moved)
			continue
		}
		rows[entry.Name()] = storedUsageRow{UsageArchiveRow: paths.UsageArchiveRow{Name: entry.Name(), MTimeNS: file.mtimeNS, Data: data}, file: file}
	}
	archivePath := dir + ".jsonl"
	archived, err := readUsageArchiveWith(archivePath, memoize)
	if err != nil {
		if !indexOverNoContent(archivePath, dir) {
			return nil, err
		}
		archived = nil // the folder holds the day whole; the damaged name is left as it is
	}
	mergeArchivedRows(rows, archived, archivePath)
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]storedUsageRow, 0, len(keys))
	for _, key := range keys {
		out = append(out, rows[key])
	}
	return out, nil
}

// One row this pass cannot read — gone between listing and open, or owned by
// someone else — never stops the day: a hook pass is a reading of what can be
// read. A row still there is told to the caller, which decides whether a total
// can stand without it.
func noteRowReadErr(path string, err error, unreadable func(path string, err error), moved func(path string)) {
	if errors.Is(err, os.ErrNotExist) {
		if moved != nil {
			moved(path)
		}
		return
	}
	if unreadable != nil {
		unreadable(path, err)
	}
}

func mergeArchivedRows(rows map[string]storedUsageRow, archived []paths.UsageArchiveRow, archivePath string) {
	for _, row := range archived {
		key := row.Name
		if live, ok := rows[key]; ok {
			if paths.SameNamedRows(live.Data, row.Data) {
				if live.MTimeNS >= row.MTimeNS {
					continue
				}
			} else {
				key += paths.ArchiveCopySuffix
			}
		}
		rows[key] = storedUsageRow{UsageArchiveRow: row, file: fileID{archive: archivePath}}
	}
}

// indexOverNoContent is a day whose index is there as something a reader cannot
// open (a FIFO under its name) over no content, with the day's folder beside it:
// the first-publication leftover ReadUsageArchive heals when the index is a
// file, here read as the folder alone and never removed, so every reader of the
// store, the export included, answers the day from its folder (#804). The
// compactor reads the pair through ReadUsageArchive itself and names the damage.
func indexOverNoContent(archivePath, dir string) bool {
	if _, err := os.Lstat(archivePath); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if !paths.Lexists(archivePath + ".idx") {
		return false
	}
	return paths.IsDir(dir)
}

// usageRowsNamedWith is readUsageDayNotesOnRead limited to the given names: under each, the
// live file and the archived row, merged by the store's one rule
// (readUsageDayNotesOnRead), in name order. A lookup that names its rows pays for
// those rows, never for the day. Merging the whole day — every archived row,
// and every live file read from disk — once per lookup, several lookups for
// each row a Stop pass writes, made a long transcript stamped on an archived
// day hold the store's exclusive lock for minutes on a busy store (#654). The
// archived twin a live row of another identity keeps beside it carries
// paths.ArchiveCopySuffix, which no response's name ends in, so it is never
// one of the names asked for. The error is readUsageDayNotesOnRead's: a folder this run
// cannot search, or an archive that does not verify.
func usageRowsNamedWith(dir string, names []string, onRead func(string)) ([]storedUsageRow, error) {
	if err := searchable(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	archivePath := dir + ".jsonl"
	archived, err := paths.ReadUsageArchive(archivePath)
	if err != nil {
		return nil, err
	}
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	var out []storedUsageRow
	for i, name := range sorted {
		if i > 0 && sorted[i-1] == name {
			continue
		}
		var row *storedUsageRow
		// Skip unreadable rows, as the day reader does.
		if data, file, err := readRowFileWith(filepath.Join(dir, name), onRead); err == nil {
			row = &storedUsageRow{UsageArchiveRow: paths.UsageArchiveRow{Name: name, MTimeNS: file.mtimeNS, Data: data}, file: file}
		}
		// The archive's names are strictly ordered (ReadUsageArchive verifies it).
		at := sort.Search(len(archived), func(i int) bool { return archived[i].Name >= name })
		if at < len(archived) && archived[at].Name == name {
			kept := storedUsageRow{UsageArchiveRow: archived[at], file: fileID{archive: archivePath}}
			if row == nil || (paths.SameNamedRows(row.Data, kept.Data) && row.MTimeNS < kept.MTimeNS) {
				row = &kept
			}
		}
		if row != nil {
			out = append(out, *row)
		}
	}
	return out, nil
}

func scanTopMember(data []byte, i int) (key string, vs, ve, next int, ok bool) {
	if data[i] != '"' {
		return "", 0, 0, 0, false
	}
	ke := paths.ScanJSONString(data, i)
	if ke >= len(data) || data[ke-1] != '"' {
		return "", 0, 0, 0, false
	}
	key = Unquote(data[i:ke])
	i = skipWS(data, ke)
	if i >= len(data) || data[i] != ':' {
		return "", 0, 0, 0, false
	}
	vs = skipWS(data, i+1)
	if vs >= len(data) {
		return "", 0, 0, 0, false
	}
	ve = scanValue(data, vs)
	if ve <= vs || ve >= len(data) {
		return "", 0, 0, 0, false
	}
	return key, vs, ve, skipWS(data, ve), true
}

// namesResponse is the archive scan's cheap filter: the row's top-level
// response_id member decodes to this id. The writer JSON-escapes non-ASCII
// ids, so raw bytes cannot carry the decoded identity; scan the top-level
// members and decode the last response_id value the way parseDoc/d.str do. A
// #633 spill is found by its name; a spill a build before it wrote is found by
// the id the row carries, and sameResponse still decides whether the row is
// this response.
func namesResponse(data []byte, responseID string) bool {
	i := skipWS(data, 0)
	if i >= len(data) || data[i] != '{' {
		return false
	}
	i = skipWS(data, i+1)
	id := ""
	found := false
	for i < len(data) && data[i] != '}' {
		key, vs, ve, next, ok := scanTopMember(data, i)
		if !ok {
			return false
		}
		if key == "response_id" {
			id, found = memberString(data, vs, ve)
		}
		if i, ok = nextObjectMember(data, next); !ok {
			return false
		}
	}
	return found && id == responseID
}

func memberString(data []byte, vs, ve int) (string, bool) {
	if data[vs] == '"' && data[ve-1] == '"' {
		return Unquote(data[vs:ve]), true
	}
	return "", false
}

func nextObjectMember(data []byte, i int) (int, bool) {
	if i < len(data) && data[i] == ',' {
		i = skipWS(data, i+1)
		return i, i < len(data) && data[i] != '}'
	}
	return i, i < len(data) && data[i] == '}'
}

// usageRowsFor reads only the names one response can own, plus relay spills.
// Live days keep their one-file lookup; only a day with an archive pays its scan.
func usageRowsFor(dir, responseID, turnID string, allSpills bool) ([]storedUsageRow, error) {
	return usageRowsForWith(dir, responseID, turnID, allSpills, nil)
}

func usageRowsForWith(dir, responseID, turnID string, allSpills bool, onRead func(string)) ([]storedUsageRow, error) {
	if hasUsageArchive(dir) {
		return usageRowsArchivedWith(dir, responseID, turnID, allSpills, onRead)
	}
	primary, spills := rowNames(dir, responseID, turnID)
	if allSpills {
		name := rowFileName(responseID)
		spills = spillsIn(dir, strings.TrimSuffix(name, ".json")+".", name)
	}
	var rows []storedUsageRow
	for _, path := range append([]string{primary}, spills...) {
		data, err := paths.ReadRegularFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, storedUsageRow{UsageArchiveRow: paths.UsageArchiveRow{Name: filepath.Base(path), Data: data}})
	}
	return rows, nil
}

func hasUsageArchive(dir string) bool {
	if !paths.IsDayName(filepath.Base(dir)) {
		return false
	}
	_, dataErr := os.Stat(dir + ".jsonl")
	_, metaErr := os.Stat(dir + ".jsonl.idx")
	return !errors.Is(dataErr, os.ErrNotExist) || !errors.Is(metaErr, os.ErrNotExist)
}

func usageRowsArchivedWith(dir, responseID, turnID string, allSpills bool, onRead func(string)) ([]storedUsageRow, error) {
	primary, spills := rowNames(dir, responseID, turnID)
	primaryBase := filepath.Base(primary)
	if !allSpills {
		names := []string{primaryBase}
		for _, spill := range spills {
			names = append(names, filepath.Base(spill))
		}
		return usageRowsNamedWith(dir, names, onRead)
	}
	rows, err := readUsageDayNotesOnRead(dir, true, nil, nil, onRead)
	if err != nil {
		return nil, err
	}
	// A spill a build before #633 wrote is still under the joined key's hash
	// inside the archive, and the relay's turn is not the reader's to name. The
	// day is read whole either way, so the row is found by the response id it
	// carries (sameResponse decides).
	prefix := strings.TrimSuffix(primaryBase, ".json") + "."
	var out []storedUsageRow
	for _, row := range rows {
		if row.Name == primaryBase || strings.HasPrefix(row.Name, prefix) || namesResponse(row.Data, responseID) {
			out = append(out, row)
		}
	}
	return out, nil
}

// historicalSpillRows reads receipts in an unarchived folder under names no
// current writer derives — a build before #633 spilled under the joined key's
// hash — keeping those whose top-level response_id decodes to responseID. An
// archived day was already read whole and matched by content in usageRowsFor.
// seen skips the names that scan already read; sameResponse still decides
// whether a row is this response.
func historicalSpillRows(dir, responseID string, seen map[string]bool) []storedUsageRow {
	if paths.IsDayName(filepath.Base(dir)) {
		_, dataErr := os.Stat(dir + ".jsonl")
		_, metaErr := os.Stat(dir + ".jsonl.idx")
		if !errors.Is(dataErr, os.ErrNotExist) || !errors.Is(metaErr, os.ErrNotExist) {
			return nil
		}
	}
	names, ok := dirNames[dir]
	if !ok {
		if names, ok = refreshNames(dir); !ok {
			return nil
		}
	}
	var rows []storedUsageRow
	for _, name := range names {
		if !paths.IsReceiptName(name) || seen[name] {
			continue
		}
		data, err := paths.ReadRegularFile(filepath.Join(dir, name))
		if err != nil || !namesResponse(data, responseID) {
			continue
		}
		rows = append(rows, storedUsageRow{UsageArchiveRow: paths.UsageArchiveRow{Name: name, Data: data}})
	}
	return rows
}

// UsageReceipt is one stored receipt: the path it was read from and its bytes.
type UsageReceipt struct {
	Path string
	Raw  []byte
}

// ReceiptNotes are the two things a read of the store tells its caller about
// a receipt it does not return. Either may be nil.
type ReceiptNotes struct {
	// Unreadable is a receipt still there that could not be read.
	Unreadable func(path string, err error)
	// Moved is a listed receipt gone before its read: the store's own
	// relocation, not damage (#583).
	Moved func(path string)
}

// ReadUsageWindow is every receipt the store holds in its flat top level and in
// the UTC days [first, last]: the flat
// receipts first, then each day's live folder merged with its archive by the
// store's one merge rule. The rows come back day folders first
// and flat last, the order quota's month read counts them in, so a response
// held under both names counts by its day folder's copy in every reader. A receipt still there that cannot be
// read is passed to unreadable and skipped; a name gone between its listing and
// its read is the store's own relocation, skipped without a word. The error is
// a surface the window cannot be read without: the store's listing, a day
// folder that cannot be listed and searched — unless its hash-verified archive
// answers the day alone — or an archive
// that does not verify. quota answers from it when its cached read could not
// see every receipt (#654). The caller holds the store's shared lock.
func ReadUsageWindow(base, first, last string, unreadable func(path string, err error)) ([][]byte, error) {
	receipts, err := ReadUsageReceipts(base, first, last, ReceiptNotes{Unreadable: unreadable})
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(receipts))
	for i, r := range receipts {
		out[i] = r.Raw
	}
	return out, nil
}

// ReadUsageReceipts is ReadUsageWindow with each receipt's path, and with the
// receipts that moved mid-read told to notes.Moved. share/usage-export reads
// the store through it, using the same walk as quota.
func ReadUsageReceipts(base, first, last string, notes ReceiptNotes) ([]UsageReceipt, error) {
	var out []UsageReceipt
	err := VisitUsageReceipts(base, first, last, notes, func(row UsageReceipt) error {
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VisitUsageReceipts reads flat receipts first, then visits each merged day and
// finally the flat receipts, in ReadUsageReceipts counting order. The caller
// holds the store's shared lock. A visitor error stops the scan immediately.
func VisitUsageReceipts(base, first, last string, notes ReceiptNotes, visit func(UsageReceipt) error) error {
	return visitUsageReceipts(base, first, last, notes, true, visit)
}

// VisitUsageReceiptsUncached visits the same receipts without retaining archived
// days in the process cache. Only one merged day's rows are held at a time.
func VisitUsageReceiptsUncached(base, first, last string, notes ReceiptNotes, visit func(UsageReceipt) error) error {
	return visitUsageReceipts(base, first, last, notes, false, visit)
}

func readUsageArchiveWith(path string, memoize bool) ([]paths.UsageArchiveRow, error) {
	if !memoize {
		return paths.ReadUsageArchiveUncached(path)
	}
	return paths.ReadUsageArchive(path)
}

func visitUsageReceipts(base, first, last string, notes ReceiptNotes, memoize bool, visit func(UsageReceipt) error) error {
	return visitUsageReceiptsWith(base, first, last, notes, memoize, nil, visit)
}

func visitUsageReceiptsWith(base, first, last string, notes ReceiptNotes, memoize bool, onRead func(string), visit func(UsageReceipt) error) error {
	unreadable := notes.Unreadable
	if unreadable == nil {
		unreadable = func(string, error) {}
	}
	if err := searchable(base); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	flat := readFlatReceiptsWith(base, notes.Moved, unreadable, onRead)
	for _, name := range paths.DayNames(base, first, last) {
		if err := visitDayReceiptsWith(filepath.Join(base, name), memoize, unreadable, notes.Moved, onRead, visit); err != nil {
			return err
		}
	}
	for _, row := range flat {
		if err := visit(row); err != nil {
			return err
		}
	}
	return nil
}

// flatRowFiles is the rows a pre-shard build left at the top level of the
// store, so a reader always reads the top level too. Anything else at the top
// level — a day folder, the atomic writer's in-flight tmp — is not a row. The
// rows come back in name order: ReadDir's order is name order, and this
// listing passes it on as it found it (#546).
func flatRowFiles(base string) []string {
	entries, _ := os.ReadDir(base)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && paths.IsReceiptName(e.Name()) {
			out = append(out, filepath.Join(base, e.Name()))
		}
	}
	return out
}

type fileID struct {
	archive string
	mtimeNS int64
}

// readRowFileWith reads bytes and modification time through one regular-file open.
func readRowFileWith(path string, onRead func(path string)) ([]byte, fileID, error) {
	if onRead != nil {
		onRead(path)
	}
	f, info, err := paths.OpenRegular(path)
	if err != nil {
		return nil, fileID{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return data, fileID{mtimeNS: info.ModTime().UnixNano()}, err
}

func readFlatReceiptsWith(base string, moved func(string), unreadable func(string, error), onRead func(string)) []UsageReceipt {
	var flat []UsageReceipt
	for _, path := range flatRowFiles(base) {
		data, _, err := readRowFileWith(path, onRead)
		if err != nil {
			noteRowReadErr(path, err, unreadable, moved)
			continue
		}
		flat = append(flat, UsageReceipt{path, data})
	}
	return flat
}

func visitDayReceiptsWith(dir string, memoize bool, unreadable func(string, error), moved func(string), onRead func(string), visit func(UsageReceipt) error) error {
	if err := searchable(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		archived, aerr := readUsageArchiveWith(dir+".jsonl", memoize)
		if aerr != nil || archived == nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		for _, row := range archived {
			if err := visit(UsageReceipt{filepath.Join(dir, row.Name), row.Data}); err != nil {
				return err
			}
		}
		return nil
	}
	rows, err := readUsageDayNotesOnRead(dir, memoize, unreadable, moved, onRead)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := visit(UsageReceipt{filepath.Join(dir, row.Name), row.Data}); err != nil {
			return err
		}
	}
	return nil
}

// searchable is whether dir can be listed and the names it lists reached: a
// folder that lists but cannot be searched (mode 0400) names receipts no read
// can reach, which is the folder's damage, not one receipt's (#545).
func searchable(dir string) error {
	if err := syscall.Access(dir, 0x4|0x1); err != nil { // R_OK|X_OK
		return &os.PathError{Op: "access", Path: dir, Err: err} // named, so a caller can tell the person which folder
	}
	return nil
}
