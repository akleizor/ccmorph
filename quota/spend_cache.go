package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
)

// Version 5 binds archived days to the pair and overlay stat identities.
const spendCacheVersion = 5

// Limit auto-compaction on the statusline path (#654).
var (
	autoCompactWait           = 500 * time.Millisecond
	autoCompactMaxFiles       = 2000
	autoCompactMaxBytes int64 = 2 << 20
)

// Use the wall clock for the maintenance deadline, not the accounting clock.
func autoCompact(base string, at time.Time, limit int) (int, error) {
	return shim.CompactUsageWithin(base, at, limit, shim.CompactBudget{
		Deadline: time.Now().Add(autoCompactWait),
		MaxFiles: autoCompactMaxFiles,
		MaxBytes: autoCompactMaxBytes,
	})
}

// Tests of the live-folder cache disable maintenance; archive tests use the real compactor.
var compactUsage = autoCompact

type spendStats struct {
	rowsDecoded int
}

type spendReader struct {
	readArchive func(dayPath string) ([]paths.UsageArchiveRow, error)
	listDir     func(dir string) ([]os.DirEntry, bool)
	readMarks   func(dir string, scan *receiptScan, old map[string]seenFile, readEntry func(string, *receiptScan, int, fileMark) (seenFile, bool)) (map[string]seenFile, []fileMark, bool)
	readFlat    func(usageDir string, read func(string, string, *dayMark) (map[string]seenFile, []fileMark, bool)) (map[string]seenFile, []fileMark, bool)
	checkDays   func(dir string, days []dayMark, scan func(string, scanMode) ([]fileMark, string, bool, bool)) bool
	stats       *spendStats
}

func defaultSpendReader() spendReader {
	return spendReader{
		readArchive: paths.ReadUsageArchive,
		listDir:     dirEntries,
		readMarks:   readIndexedMarks,
		readFlat:    readFlatIndex,
		checkDays:   checkDaysReadable,
	}
}

func readIndexedMarks(dir string, scan *receiptScan, old map[string]seenFile, readEntry func(string, *receiptScan, int, fileMark) (seenFile, bool)) (files map[string]seenFile, marks []fileMark, changed bool) {
	files = make(map[string]seenFile, len(scan.marks))
	marks = scan.marks[:0]
	for i, m := range scan.marks {
		f, kept := old[m.Name]
		if !kept || !seenMatches(f, m) {
			var ok bool
			if f, ok = readEntry(dir, scan, i, m); !ok {
				continue
			}
			changed = true
		}
		files[m.Name] = f
		marks = append(marks, m)
	}
	return files, marks, changed
}

func readFlatIndex(usageDir string, read func(string, string, *dayMark) (map[string]seenFile, []fileMark, bool)) (map[string]seenFile, []fileMark, bool) {
	return read(usageDir, "flat", nil)
}

var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ccmorph quota: "+format+"\n", args...)
}

type monthFlight struct {
	done chan struct{}
	by   map[string]tally
	err  error
}

// Concurrent profiles share a flight; the mutex never guards store I/O.
var tallyMemo struct {
	sync.Mutex
	key      string
	state    *monthMemo
	inflight map[string]*monthFlight
}

func (obs spendReader) countRows(n int) {
	if obs.stats != nil {
		obs.stats.rowsDecoded += n
	}
}

// A live receipt is keyed by size and mtime; an archived row also by content.
type seenFile struct {
	Size    int64     `json:"s"`
	MTime   int64     `json:"m"`
	Content string    `json:"d,omitempty"`
	Row     *spendRow `json:"r"`
}

type cacheHeader struct {
	V int `json:"v"`
}

func (c cacheHeader) version() int { return c.V }
func (cacheHeader) rows() int      { return 0 }

var spendCacheHead = cacheHeader{spendCacheVersion}

// Only a complete closed read may reuse the whole index at the same day mark.
// Flat and open folders always compare individual receipts (#538).
type dayFile struct {
	cacheHeader
	MTime   int64               `json:"mtime,omitempty"`
	Archive string              `json:"archive,omitempty"`
	Valid   bool                `json:"valid,omitempty"`
	Files   map[string]seenFile `json:"files"`
}

func (c dayFile) rows() int { return len(c.Files) }

type dayMark struct {
	Name    string `json:"n"`
	MTime   int64  `json:"m"`
	Archive string `json:"a,omitempty"`
}

type fileMark struct {
	Name    string `json:"n"`
	Size    int64  `json:"s"`
	MTime   int64  `json:"m"`
	Content string `json:"d,omitempty"`
}

// Both aggregate caches are scoped to the same store and closed-day snapshot.
type monthWindow struct {
	cacheHeader
	Dir   string    `json:"dir"`
	Month int64     `json:"month"`
	Days  []dayMark `json:"days"`
}

func (c monthWindow) matches(dir string, month int64, days []dayMark) bool {
	return c.Dir == dir && c.Month == month && slices.Equal(c.Days, days)
}

// The memo additionally covers open and flat receipts and the local today edge.
type monthMemo struct {
	monthWindow
	Today int64                 `json:"today"`
	Open  map[string][]fileMark `json:"open"`
	Flat  []fileMark            `json:"flat"`
	Tally map[string]tally      `json:"tally"`
}

// The base keeps the closed days' tallies and their sorted dedupe identities.
type monthBase struct {
	monthWindow
	By   map[string]tally `json:"by"`
	Keys string           `json:"keys"`
}

func spendCacheDir() string           { return filepath.Join(cacheDir(), "spend") }
func dayCachePath(name string) string { return filepath.Join(spendCacheDir(), name+".json") }
func flatCachePath() string           { return dayCachePath("flat") }
func monthMemoPath() string           { return dayCachePath("month") }
func monthBasePath() string           { return dayCachePath("base") }

type spendCache interface {
	rows() int
	version() int
}

// Fast-reject unknown versions before decoding their receipt bodies. Writers
// put v first; older or hand-written files may put it after another field.
func cacheVersion(b []byte) (int, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return 0, false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return 0, false
		}
		if key == "v" {
			var v int
			err := dec.Decode(&v)
			return v, err == nil
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return 0, false
		}
	}
	return 0, false // no version: not a file this reader's writer produced
}

// Check the decoded version too: duplicate and case-folded keys can override
// the first lowercase v that allowed the cache through the peek (#581).
func loadCache[T spendCache](obs spendReader, path string) T {
	var zero, c T
	b, err := os.ReadFile(path)
	if err != nil {
		return zero
	}
	if v, ok := cacheVersion(b); !ok || v != spendCacheVersion {
		return zero
	}
	if json.Unmarshal(b, &c) != nil || c.version() != spendCacheVersion {
		return zero
	}
	obs.countRows(c.rows())
	return c
}

func (obs spendReader) loadDayFile(name string) dayFile {
	return loadCache[dayFile](obs, dayCachePath(name))
}

func (obs spendReader) loadFlat() map[string]seenFile {
	return loadCache[dayFile](obs, flatCachePath()).Files
}

func indexedDayMark(dir string, day bool, closed *dayMark) dayMark {
	if closed != nil {
		return *closed
	}
	var state dayMark
	if day {
		if info, err := os.Stat(dir); err == nil {
			state.MTime = info.ModTime().UnixNano()
		}
	}
	return state
}

func (obs spendReader) loadIndexedCache(name string, day bool) dayFile {
	if day {
		return obs.loadDayFile(name)
	}
	return dayFile{Files: obs.loadFlat()}
}

func seenMatches(f seenFile, m fileMark) bool {
	return f.Size == m.Size && f.MTime == m.MTime && f.Content == m.Content
}

func (obs spendReader) readIndexedEntry(dir string, scan *receiptScan, i int, m fileMark) (seenFile, bool) {
	var raw []byte
	if scan.archived != nil {
		raw = scan.archived[i].Data
	} else {
		var err error
		raw, err = paths.ReadRegularFile(filepath.Join(dir, m.Name))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				scan.partial = true
			}
			return seenFile{}, false // retry unreadable names and never remember a vanished one
		}
	}
	return seenFile{Size: m.Size, MTime: m.MTime, Content: m.Content, Row: obs.decodeRow(raw)}, true
}

func dayCacheDirty(closed *dayMark, changed, partial bool, c dayFile, files map[string]seenFile, state dayMark) bool {
	return closed != nil || changed || partial || c.Files == nil ||
		len(files) != len(c.Files) || c.MTime != state.MTime || c.Valid
}

// readIndexed is the one incremental read for flat, open and closed folders.
// A closed hit needs the independently checked day mark, not just file marks.
func (obs spendReader) readIndexed(dir, name string, closed *dayMark) (files map[string]seenFile, marks []fileMark, complete bool) {
	day := name != "flat"
	state := indexedDayMark(dir, day, closed)
	c := obs.loadIndexedCache(name, day)
	if closed != nil && c.Valid && c.Files != nil && c.MTime == state.MTime && c.Archive == state.Archive {
		return c.Files, nil, true
	}
	old := c.Files
	scan := obs.scanSource(dir, day)
	if !scan.ok {
		return nil, nil, false
	}
	files, marks, changed := obs.readMarks(dir, &scan, old, obs.readIndexedEntry)
	if dayCacheDirty(closed, changed, scan.partial, c, files, state) {
		writeAtomic(dayCachePath(name), dayFile{cacheHeader: spendCacheHead, MTime: state.MTime,
			Archive: state.Archive, Valid: closed != nil && !scan.partial, Files: files})
	}
	return files, marks, !scan.partial
}

func rowsOf(files map[string]seenFile) []*spendRow {
	rows := make([]*spendRow, 0, len(files))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		rows = append(rows, files[name].Row)
	}
	return rows
}

func sameFileMarks(a, b []fileMark) bool { return slices.Equal(a, b) }

func (m *monthMemo) matches(dir string, month, today int64, days []dayMark, open map[string][]fileMark, flat []fileMark) bool {
	return m.monthWindow.matches(dir, month, days) && m.Today == today && m.Tally != nil &&
		maps.EqualFunc(m.Open, open, sameFileMarks) && sameFileMarks(m.Flat, flat)
}

// A base can answer without reading day indexes, but may only be written
// after all three surfaces (closed, open and flat) were read whole (#545).
func (obs spendReader) closedBase(dir string, days []dayMark, listed, readOK bool, month, today int64) (monthBase, bool) {
	if listed {
		if c := loadCache[monthBase](obs, monthBasePath()); c.By != nil && c.matches(dir, month, days) {
			return c, readOK
		}
	}
	c := monthBase{monthWindow: monthWindow{cacheHeader: spendCacheHead, Dir: dir, Month: month, Days: make([]dayMark, 0, len(days))}, By: map[string]tally{}}
	seen := map[keyID]struct{}{}
	complete := listed && readOK
	for _, d := range days {
		day := filepath.Join(dir, d.Name)
		mark, ok := dayState(day, d.Name)
		c.Days = append(c.Days, mark)
		if !ok {
			complete = false
			continue
		}
		files, _, ok := obs.readIndexed(day, d.Name, &mark)
		complete = complete && ok
		mergeRows(rowsOf(files), month, today, nil, seen, c.By)
	}
	c.Keys = encodeKeyIndex(seen)
	if complete {
		writeAtomic(monthBasePath(), c)
	}
	return c, complete
}

// Keep only current-window day indexes and the aggregate/flat caches.
func sweepSpendCache(first, last string) {
	entries, err := os.ReadDir(spendCacheDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() {
			continue
		}
		day, jsonFile := strings.CutSuffix(n, ".json")
		if strings.HasSuffix(n, ".open.json") || (jsonFile && paths.IsDayName(day) && (day < first || day > last)) {
			os.Remove(filepath.Join(spendCacheDir(), n))
		}
	}
}

// Share one read per store and local accounting window across concurrent profiles.
func (obs spendReader) monthTallies(usageDir string, today time.Time) (map[string]tally, error) {
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.Local)
	todayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.Local)
	key := usageDir + "\x00" + monthStart.String() + "\x00" + todayStart.String()
	tallyMemo.Lock()
	if f := tallyMemo.inflight[key]; f != nil {
		tallyMemo.Unlock()
		<-f.done
		return f.by, f.err
	}
	f := &monthFlight{done: make(chan struct{})}
	if tallyMemo.inflight == nil {
		tallyMemo.inflight = map[string]*monthFlight{}
	}
	tallyMemo.inflight[key] = f
	maintain := tallyMemo.key != key
	tallyMemo.Unlock()
	by, err := obs.monthRead(key, maintain, usageDir, today, monthStart, todayStart)
	tallyMemo.Lock()
	f.by, f.err = by, err
	delete(tallyMemo.inflight, key)
	close(f.done)
	tallyMemo.Unlock()
	return by, err
}

// probeMonthMemo checks in-memory and on-disk month memos without decoding rows;
// closed-day permissions are swept only on a hit.
func (obs spendReader) probeMonthMemo(key, usageDir, first, last, openFrom string, monthUnix, todayUnix int64) (map[string]tally, bool) {
	flat := obs.scanSource(usageDir, false)
	days, openNames, daysOK := dayMarks(usageDir, first, last, openFrom)
	openState, openOK := obs.openMarks(usageDir, openNames)
	if !flat.ok || flat.partial || flat.marks == nil || !openOK || !daysOK {
		return nil, false
	}
	tallyMemo.Lock()
	cachedKey, cached := tallyMemo.key, tallyMemo.state
	tallyMemo.Unlock()
	if cachedKey == key && cached != nil &&
		cached.matches(usageDir, monthUnix, todayUnix, days, openState, flat.marks) &&
		obs.daysReadable(usageDir, days) {
		return cached.Tally, true
	}
	if m := loadCache[monthMemo](obs, monthMemoPath()); m.matches(usageDir, monthUnix, todayUnix, days, openState, flat.marks) &&
		obs.daysReadable(usageDir, days) {
		sweepSpendCache(first, last)
		rememberMonth(key, &m)
		return m.Tally, true
	}
	return nil, false
}

func (obs spendReader) readOpenDays(usageDir string, openNames []string) ([]*spendRow, map[string][]fileMark, bool) {
	var openRows []*spendRow
	openState := make(map[string][]fileMark, len(openNames))
	openRead := true
	for _, name := range openNames {
		files, marks, ok := obs.readIndexed(filepath.Join(usageDir, name), name, nil)
		openRows = append(openRows, rowsOf(files)...)
		openState[name] = marks
		openRead = openRead && ok
	}
	return openRows, openState, openRead
}

func (obs spendReader) finishIncompleteMonth(usageDir, first, last string, monthUnix, todayUnix int64, fallback map[string]tally) (map[string]tally, error) {
	if by, skipped, ok := obs.receiptGapMonth(usageDir, first, last, monthUnix, todayUnix); ok {
		if len(skipped) > 0 {
			return by, &unreadableReceipts{paths: skipped}
		}
		return by, nil
	}
	return fallback, errUsageStoreUnreadable
}

func (obs spendReader) monthRead(key string, maintain bool, usageDir string, today, monthStart, todayStart time.Time) (map[string]tally, error) {
	if maintain {
		_, cerr := compactUsage(usageDir, today, 1)
		for _, e := range shim.CompactFailures(cerr) {
			logf("usage maintenance: %v", e) // one line per day passed over (#654)
		}
	}
	// Do not leave the statusline waiting behind an exclusive compaction.
	lock, err := paths.UsageStoreLockWithin(usageDir, false, paths.UsageLockWait)
	if errors.Is(err, paths.ErrUsageStoreBusy) {
		return nil, err
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, errUsageStoreUnreadable
	}
	if lock != nil {
		defer lock.Close()
	}
	first, last := monthStart.UTC().Format(paths.DayLayout), today.UTC().Format(paths.DayLayout)
	// Use the compactor's UTC boundary, including on backward clock steps.
	openFrom := paths.UsageOpenFrom(today)
	monthUnix, todayUnix := monthStart.Unix(), todayStart.Unix()

	if hit, ok := obs.probeMonthMemo(key, usageDir, first, last, openFrom, monthUnix, todayUnix); ok {
		return hit, nil
	}

	// Read flat first, then relist days: relocation links the day name before
	// dropping the flat name, so at least one read sees the receipt (#538).
	flatFiles, flatState, flatOK := obs.readFlat(usageDir, obs.readIndexed)
	days, openNames, daysOK := dayMarks(usageDir, first, last, openFrom)
	daysOK = obs.daysReadable(usageDir, days) && daysOK
	openRows, openState, openRead := obs.readOpenDays(usageDir, openNames)
	closed, complete := obs.closedBase(usageDir, days, daysOK, flatOK && openRead, monthUnix, todayUnix)
	out := maps.Clone(closed.By)
	seen := map[keyID]struct{}{}
	base := decodeKeyIndex(closed.Keys)
	mergeRows(openRows, monthUnix, todayUnix, base, seen, out)
	mergeRows(rowsOf(flatFiles), monthUnix, todayUnix, base, seen, out)

	memo := &monthMemo{monthWindow: closed.monthWindow, Today: todayUnix, Open: openState, Flat: flatState, Tally: out}
	if complete {
		writeAtomic(monthMemoPath(), memo)
	} else {
		memo = nil
	}
	rememberMonth(key, memo)
	sweepSpendCache(first, last)
	if !complete {
		return obs.finishIncompleteMonth(usageDir, first, last, monthUnix, todayUnix, out)
	}
	return out, nil
}

func rememberMonth(key string, memo *monthMemo) {
	tallyMemo.Lock()
	tallyMemo.key, tallyMemo.state = key, memo
	tallyMemo.Unlock()
}

// writeAtomic replaces path with v's JSON, or leaves it as it was.
func writeAtomic(path string, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		// Keep the temp's own mode; do not chmod after writing.
		_ = paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".tmp-*", Data: b, NoChmod: true, Mkdir: 0o700})
	}
}
