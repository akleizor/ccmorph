package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// costLimit matches shim/sidecar.go: a price at or past it is damage, not a
// bill, and is never counted.
const costLimit = (1 << 53) / 100.0

// tokenLimit is the matching bound for a token count: a count at or past it is
// damage, not use, and is never summed.
const tokenLimit = 1 << 53

type receipt struct {
	Complete bool   `json:"complete"`
	Profile  string `json:"profile"`
	// ResponseID and TurnID are the row's identity. They are any, not string,
	// so a row whose id is not a string still decodes and still counts.
	ResponseID any          `json:"response_id"`
	TurnID     any          `json:"turn_id"`
	Timestamp  string       `json:"timestamp"`
	Usage      receiptUsage `json:"usage"`
}

// receiptUsage is what a receipt's usage carries that this view counts: the
// cost a gateway billed (or a list price estimated for it) and the tokens the
// response served, which stay countable when no price was known.
type receiptUsage struct {
	Cost          *float64 `json:"cost"`
	EstimatedCost *float64 `json:"estimated_cost"`
	// Tokens arrive as the shim's whitelisted buckets; a float spelling is as
	// readable as an integer one, so both decode here.
	InputTokens              *float64 `json:"input_tokens"`
	CacheCreationInputTokens *float64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *float64 `json:"cache_read_input_tokens"`
	OutputTokens             *float64 `json:"output_tokens"`
}

// tokens is every token bucket the response carried: the use a profile served,
// visible whether or not any price was known for it. A bucket that is not a
// plain non-negative count below tokenLimit is not use and adds nothing.
func (u receiptUsage) tokens() int64 {
	var n int64
	for _, v := range []*float64{u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens} {
		if v != nil && *v >= 0 && *v < tokenLimit {
			n += int64(*v)
		}
	}
	return n
}

func billable(v *float64) bool {
	return v != nil && !math.IsInf(*v, 0) && !math.IsNaN(*v) && *v >= 0 && *v < costLimit
}

// priceKind is how a receipt's turn was priced.
type priceKind int

const (
	unpriced  priceKind = iota // no billable price in the receipt
	billed                     // the gateway's own cost
	estimated                  // the shim's models.dev list price, never billed
)

// priceOf is the one pricing rule of every reader of a receipt: the billed
// cost when it is billable, else the estimate when that is, else the turn is
// unpriced. quota's month read and share/usage-export both take it from here,
// so a turn is billed, estimated or unpriced the same way in each.
func priceOf(cost, estimate *float64) (float64, priceKind) {
	switch {
	case billable(cost):
		return *cost, billed
	case billable(estimate):
		return *estimate, estimated
	}
	return 0, unpriced
}

// TaskSpendUSD sums complete, priced receipts across profiles and all retained
// days. Read under the same shared lock as export, without refreshing prices.
func TaskSpendUSD(task string) (float64, error) {
	if !util.ValidTaskTag(task) {
		return 0, errors.New("invalid task tag: use 1-64 letters, digits, dots, underscores or hyphens")
	}
	var unreadable bool
	seen := make(map[string]bool)
	taskNeedle := []byte(task)
	unicodeEscape := []byte(`\u`)
	// Add decimal amounts before rounding once: ten $0.10 turns exhaust $1.
	var total, amount big.Rat
	err := visitExportReceipts(filepath.Join(paths.StateDir(), "usage"), time.Time{}, shim.ReceiptNotes{
		Unreadable: func(string, error) { unreadable = true },
	}, func(item shim.UsageReceipt) error {
		// ValidTaskTag restricts task to ASCII [A-Za-z0-9._-], so a receipt
		// whose raw bytes contain neither task nor a JSON \u escape cannot
		// match tagged.Task == task.
		if !bytes.Contains(item.Raw, taskNeedle) && !bytes.Contains(item.Raw, unicodeEscape) {
			return nil
		}
		var tagged struct {
			receipt
			Task string `json:"task"`
		}
		if json.Unmarshal(paths.NonFiniteToNull(item.Raw), &tagged) != nil || tagged.Task != task {
			return nil
		}
		row := tagged.receipt.spendRow()
		if row == nil || !row.Priced || seen[row.Key] {
			return nil
		}
		seen[row.Key] = true
		amount.SetString(strconv.FormatFloat(row.Cost, 'g', -1, 64))
		total.Add(&total, &amount)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if unreadable {
		return 0, errUsageStoreUnreadable
	}
	usd, _ := total.Float64()
	return usd, nil
}

func readMonthTallies() (map[string]tally, error) {
	dir := filepath.Join(paths.StateDir(), "usage")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}
	tallies, err := monthTallies(dir, now())
	var gaps *unreadableReceipts
	if err != nil && !errors.As(err, &gaps) {
		return nil, err
	}
	return tallies, nil
}

// MonthSpends returns every profile's billed or estimated spend in the current
// local calendar month in one pass over the usage store and cache.
func MonthSpends() (map[string]float64, error) {
	tallies, err := readMonthTallies()
	if err != nil || len(tallies) == 0 {
		return nil, err
	}
	out := make(map[string]float64, len(tallies))
	for name, t := range tallies {
		out[name] = t.MonthUSD
	}
	return out, nil
}

// MonthSpendUSD is one profile's billed or estimated spend in the current local
// calendar month, read from the same usage store and cache as `ccmorph quota`.
func MonthSpendUSD(name string) (float64, error) {
	tallies, err := readMonthTallies()
	if err != nil {
		return 0, err
	}
	return tallies[name].MonthUSD, nil
}

// spendEntry reports partial receipts with their error, never a healthy zero.
func spendEntry(name, budgetRaw string) Entry {
	e := Entry{Profile: name, Kind: "gateway", Windows: []Window{}}
	s := &Spend{}
	var budget *float64
	if v, err := strconv.ParseFloat(budgetRaw, 64); err == nil && v > 0 && !math.IsInf(v, 0) {
		budget = &v
		s.BudgetUSD = budget
		e.Kind = "budget"
	}
	e.Spend = s

	today := now()
	dir := filepath.Join(paths.StateDir(), "usage")
	tallies, err := monthTallies(dir, today)
	var gaps *unreadableReceipts
	if errors.As(err, &gaps) {
		e.Error = err.Error()
		s.UnreadableReceipts = len(gaps.paths)
	} else if err != nil {
		e.Spend = nil
		if errors.Is(err, paths.ErrUsageStoreBusy) {
			e.Error = "usage store busy — retry after compaction finishes"
		} else {
			e.Error = err.Error()
		}
		return e
	}
	// Only an absent store means no receipts yet (#1033).
	if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
		s.NoReceiptsYet = true
	}
	t := tallies[name]
	s.TodayUSD, s.MonthUSD, s.Estimated = t.TodayUSD, t.MonthUSD, t.Estimated
	s.TodayTurns, s.MonthTurns, s.UnpricedTurns = t.TodayTurns, t.MonthTurns, t.UnpricedTurns
	s.TodayTokens, s.MonthTokens = t.TodayTokens, t.MonthTokens
	if budget != nil {
		resets := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, time.Local).Unix()
		win := Window{ID: "month", Label: "month", ResetsAt: &resets}
		// A wholly unpriced month has no share, not zero share (#795).
		if !s.AllUnpriced() {
			used := s.MonthUSD / *budget
			win.Used = &used
		}
		e.Windows = []Window{win}
	}
	return e
}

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

var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ccmorph quota: "+format+"\n", args...)
}

// tally is the counts one profile's receipts add up to.
type tally struct {
	TodayUSD, MonthUSD                    float64
	Estimated                             bool
	TodayTurns, MonthTurns, UnpricedTurns int
	TodayTokens, MonthTokens              int64
}

// A receipt contributes only when complete and timestamped. Whole-second
// timestamps suffice because the accounting edges are local midnights.
type spendRow struct {
	Profile   string  `json:"p"`
	When      int64   `json:"w"`
	Key       string  `json:"k,omitempty"`
	Tokens    int64   `json:"n,omitempty"`
	Cost      float64 `json:"c,omitempty"`
	Priced    bool    `json:"pr,omitempty"`
	Estimated bool    `json:"e,omitempty"`
}

// keyID is a compact, 128-bit response identity.
type keyID [16]byte

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func parseKey(s string) (keyID, bool) {
	var k keyID
	if len(s) != 32 {
		return k, false
	}
	if _, err := hex.Decode(k[:], []byte(s)); err != nil {
		return k, false
	}
	return k, true
}

// A closed base looks up identities in a sorted, packed index.
type keyIndex []keyID

// Use the same ordering to write and search the compact dedupe index (#546).
func compareKeys(a, b keyID) int { return bytes.Compare(a[:], b[:]) }

func (ix keyIndex) has(k keyID) bool {
	_, ok := slices.BinarySearchFunc(ix, k, compareKeys)
	return ok
}

func encodeKeyIndex(seen map[keyID]struct{}) string {
	keys := slices.SortedFunc(maps.Keys(seen), compareKeys)
	b := make([]byte, 0, len(keys)*len(keyID{}))
	for _, k := range keys {
		b = append(b, k[:]...)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func decodeKeyIndex(s string) keyIndex {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	ix := make(keyIndex, 0, len(b)/len(keyID{}))
	for len(b) >= len(keyID{}) {
		var k keyID
		copy(k[:], b[:len(k)])
		ix = append(ix, k)
		b = b[len(k):]
	}
	return ix
}

func decodeRow(raw []byte) *spendRow {
	countRows(1)
	var r receipt
	// A Python NaN or Infinity unprices a turn rather than dropping it (#654).
	if json.Unmarshal(paths.NonFiniteToNull(raw), &r) != nil {
		return nil
	}
	return r.spendRow()
}

func (r *receipt) spendRow() *spendRow {
	if !r.Complete {
		return nil
	}
	ts, err := time.Parse(time.RFC3339, r.Timestamp)
	if err != nil {
		return nil
	}
	out := &spendRow{Profile: r.Profile, When: ts.Unix(), Tokens: r.Usage.tokens()}
	// Deduplicate copies across store surfaces, even without a response ID.
	if id, ok := r.ResponseID.(string); ok && id != "" {
		turn, _ := r.TurnID.(string)
		out.Key = hashKey(util.ResponseKey(id, r.Timestamp, turn))
	} else {
		out.Key = hashKey(r.contentKey())
	}
	if cost, kind := priceOf(r.Usage.Cost, r.Usage.EstimatedCost); kind != unpriced {
		out.Cost, out.Priced, out.Estimated = cost, true, kind == estimated
	}
	return out
}

// Canonical decoded fields preserve distinctions between otherwise ID-less rows.
func (r *receipt) contentKey() string {
	b, _ := json.Marshal(r) // a decoded receipt is plain JSON values: no error
	sum := sha256.Sum256(b)
	return "row\x00" + hex.EncodeToString(sum[:])
}

func addRow(r *spendRow, todayUnix int64, out map[string]tally) {
	t := out[r.Profile]
	todayTurn := r.When >= todayUnix
	t.MonthTurns++
	t.MonthTokens += r.Tokens
	if todayTurn {
		t.TodayTurns++
		t.TodayTokens += r.Tokens
	}
	if r.Priced {
		t.Estimated = t.Estimated || r.Estimated
		t.MonthUSD += r.Cost
		if todayTurn {
			t.TodayUSD += r.Cost
		}
	} else {
		// No price was known for this turn: its cost is unknown, not zero.
		t.UnpricedTurns++
	}
	out[r.Profile] = t
}

// mergeRows adds this month's rows to out, each response once: one a closed day
// already counted (base) or one seen earlier in this merge adds nothing. The
// rows arrive day folders first and the flat store last, so a copy left under
// both names counts where the day folder holds it (#298, #514).
func mergeRows(rows []*spendRow, monthUnix, todayUnix int64, base keyIndex, seen map[keyID]struct{}, out map[string]tally) {
	for _, r := range rows {
		if r == nil || r.When < monthUnix {
			continue
		}
		if k, ok := parseKey(r.Key); ok {
			if base.has(k) {
				continue
			}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
		}
		addRow(r, todayUnix, out)
	}
}

var errUsageStoreUnreadable = errors.New("usage store not readable — cost unknown; check permissions")

// Individual gaps are reported alongside the readable subtotal (#654).
type unreadableReceipts struct{ paths []string }

func (u *unreadableReceipts) Error() string {
	n := len(u.paths)
	more := ""
	if n > 1 {
		more = fmt.Sprintf(" and %d more", n-1)
	}
	return fmt.Sprintf("usage store not readable — %d %s skipped, cost unknown; check permissions: %s%s",
		n, plural(int64(n), "receipt"), u.paths[0], more)
}

// Defer to the report reader to name gaps and never cache its partial result.
func receiptGapMonth(usageDir, first, last string, monthUnix, todayUnix int64) (out map[string]tally, skipped []string, ok bool) {
	raw, err := shim.ReadUsageWindow(usageDir, first, last, func(path string, _ error) {
		skipped = append(skipped, path)
	})
	if err != nil {
		return nil, nil, false
	}
	rows := make([]*spendRow, 0, len(raw))
	for _, data := range raw {
		rows = append(rows, decodeRow(data))
	}
	out = map[string]tally{}
	mergeRows(rows, monthUnix, todayUnix, nil, map[keyID]struct{}{}, out)
	return out, skipped, true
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

// Test hooks for relocation timing and cache-hit work.
var (
	beforeFlat     func()           // after the memo probe, before reading the flat rows
	receiptsListed func(dir string) // before any receipt stat
	receiptsMarked func(dir string) // after the marks, before any receipt read
	rowsDecoded    func(n int)      // counts raw and cached receipt rows
	daysSwept      func()           // counts closed-day readability passes
	archiveReads   func()           // counts archive generations loaded from disk
)

func countRows(n int) {
	if rowsDecoded != nil {
		rowsDecoded(n)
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
func oldOpenPath(name string) string  { return filepath.Join(spendCacheDir(), name+".open.json") }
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
func loadCache[T spendCache](path string) T {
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
	countRows(c.rows())
	return c
}

func loadDayFile(name string) dayFile {
	return loadCache[dayFile](dayCachePath(name))
}

func loadFlat() map[string]seenFile {
	return loadCache[dayFile](flatCachePath()).Files
}

// Pre-#538 .open.json rows stored raw timestamps and identities.
type legacyRow struct {
	Profile   string  `json:"p"`
	Stamp     string  `json:"t"`
	Key       string  `json:"k,omitempty"`
	Tokens    int64   `json:"n,omitempty"`
	Cost      float64 `json:"c,omitempty"`
	Priced    bool    `json:"pr,omitempty"`
	Estimated bool    `json:"e,omitempty"`
}

func (r *legacyRow) row() *spendRow {
	if r == nil {
		return nil
	}
	ts, err := time.Parse(time.RFC3339, r.Stamp)
	if err != nil {
		return nil
	}
	out := &spendRow{Profile: r.Profile, When: ts.Unix(), Tokens: r.Tokens,
		Cost: r.Cost, Priced: r.Priced, Estimated: r.Estimated}
	if r.Key != "" {
		out.Key = hashKey(r.Key)
	}
	return out
}

const legacyCacheV = 1 // Older entries can be trusted only if they have an ID key.

type legacyFile struct {
	V     int        `json:"v"`
	Size  int64      `json:"s"`
	MTime int64      `json:"m"`
	Row   *legacyRow `json:"r"`
}

func legacyDayFiles(name string) map[string]seenFile {
	b, err := os.ReadFile(oldOpenPath(name))
	if err != nil {
		return nil
	}
	var old map[string]legacyFile
	if json.Unmarshal(b, &old) != nil {
		return nil
	}
	countRows(len(old))
	out := make(map[string]seenFile, len(old))
	for n, f := range old {
		if f.Row == nil || (f.V != legacyCacheV && (f.V != 0 || f.Row.Key == "")) {
			continue // missing row or identity may need to be reread
		}
		out[n] = seenFile{Size: f.Size, MTime: f.MTime, Row: f.Row.row()}
	}
	return out
}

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
	entries, ok := dirEntries(dir)
	if !ok || entries == nil {
		if ok && mode == fingerprintOverlay {
			fingerprint = hashKey("null")
		}
		return nil, fingerprint, false, ok
	}
	var stamps []string
	if mode == markReceipts {
		if receiptsListed != nil {
			receiptsListed(dir)
		}
		marks = make([]fileMark, 0, len(entries))
	} else if mode == fingerprintOverlay {
		stamps = make([]string, 0, len(entries))
	}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !paths.IsReceiptName(n) {
			continue
		}
		if mode == checkReadability {
			if !receiptReadable(dir, n) {
				return nil, "", true, true
			}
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

func receiptMarks(dir string) ([]fileMark, bool, bool) {
	marks, _, partial, ok := scanReceipts(dir, markReceipts)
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

func scanSource(dir string, day bool) receiptScan {
	var archived []paths.UsageArchiveRow
	if day {
		var err error
		archived, err = paths.ReadUsageArchive(dir + ".jsonl")
		if err != nil {
			return receiptScan{}
		}
	}
	marks, partial, ok := receiptMarks(dir)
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

// readIndexed is the one incremental read for flat, open and closed folders.
// A closed hit needs the independently checked day mark, not just file marks.
func readIndexed(dir, name string, closed *dayMark) (files map[string]seenFile, marks []fileMark, complete bool) {
	day := name != "flat"
	var state dayMark
	if closed != nil {
		state = *closed
	} else if day {
		if info, err := os.Stat(dir); err == nil {
			state.MTime = info.ModTime().UnixNano()
		}
	}
	var c dayFile
	if day {
		c = loadDayFile(name)
	} else {
		c.Files = loadFlat()
	}
	if closed != nil && c.Valid && c.Files != nil && c.MTime == state.MTime && c.Archive == state.Archive {
		return c.Files, nil, true
	}

	old := c.Files
	if day && old == nil {
		old = legacyDayFiles(name)
	}
	scan := scanSource(dir, day)
	if !scan.ok {
		return nil, nil, false
	}
	if scan.archived == nil && receiptsMarked != nil {
		receiptsMarked(dir)
	}
	files = make(map[string]seenFile, len(scan.marks))
	marks = scan.marks[:0]
	changed := false
	for i, m := range scan.marks {
		f, kept := old[m.Name]
		if !kept || f.Size != m.Size || f.MTime != m.MTime || f.Content != m.Content {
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
					continue // retry unreadable names and never remember a vanished one
				}
			}
			f = seenFile{Size: m.Size, MTime: m.MTime, Content: m.Content, Row: decodeRow(raw)}
			changed = true
		}
		files[m.Name] = f
		marks = append(marks, m)
	}
	if closed != nil || changed || scan.partial || c.Files == nil || len(files) != len(old) || c.MTime != state.MTime || c.Valid {
		writeAtomic(dayCachePath(name), dayFile{cacheHeader: spendCacheHead, MTime: state.MTime,
			Archive: state.Archive, Valid: closed != nil && !scan.partial, Files: files})
	}
	if day {
		os.Remove(oldOpenPath(name))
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
func daysReadable(dir string, days []dayMark) bool {
	if daysSwept != nil {
		daysSwept()
	}
	for _, d := range days {
		day := filepath.Join(dir, d.Name)
		_, archived := paths.UsageArchiveStamp(day + ".jsonl")
		mode := checkReadability
		if archived {
			mode = markReceipts
		}
		_, _, partial, listed := scanReceipts(day, mode)
		if partial || (!listed && !archived) {
			return false
		}
	}
	return true
}

func openMarks(usageDir string, names []string) (map[string][]fileMark, bool) {
	out := make(map[string][]fileMark, len(names))
	for _, name := range names {
		scan := scanSource(filepath.Join(usageDir, name), true)
		if !scan.ok || scan.partial || scan.marks == nil {
			return nil, false
		}
		out[name] = scan.marks
	}
	return out, true
}

func sameFileMarks(a, b []fileMark) bool { return slices.Equal(a, b) }

func (m *monthMemo) matches(dir string, month, today int64, days []dayMark, open map[string][]fileMark, flat []fileMark) bool {
	return m.monthWindow.matches(dir, month, days) && m.Today == today && m.Tally != nil &&
		maps.EqualFunc(m.Open, open, sameFileMarks) && sameFileMarks(m.Flat, flat)
}

// A base can answer without reading day indexes, but may only be written
// after all three surfaces (closed, open and flat) were read whole (#545).
func closedBase(dir string, days []dayMark, listed, readOK bool, month, today int64) (monthBase, bool) {
	if listed {
		if c := loadCache[monthBase](monthBasePath()); c.By != nil && c.matches(dir, month, days) {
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
		files, _, ok := readIndexed(day, d.Name, &mark)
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
func monthTallies(usageDir string, today time.Time) (map[string]tally, error) {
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
	by, err := monthRead(key, maintain, usageDir, today, monthStart, todayStart)
	tallyMemo.Lock()
	f.by, f.err = by, err
	delete(tallyMemo.inflight, key)
	close(f.done)
	tallyMemo.Unlock()
	return by, err
}

func monthRead(key string, maintain bool, usageDir string, today, monthStart, todayStart time.Time) (map[string]tally, error) {
	if archiveReads != nil {
		loaded := paths.UsageArchiveLoaded
		paths.UsageArchiveLoaded = func(string) { archiveReads() }
		defer func() { paths.UsageArchiveLoaded = loaded }()
	}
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

	// Probe without decoding rows; sweep closed-day permissions only on a hit.
	flat := scanSource(usageDir, false)
	days, openNames, daysOK := dayMarks(usageDir, first, last, openFrom)
	openState, openOK := openMarks(usageDir, openNames)
	tallyMemo.Lock()
	cachedKey, cached := tallyMemo.key, tallyMemo.state
	tallyMemo.Unlock()
	if flat.ok && !flat.partial && flat.marks != nil && openOK && daysOK {
		if cachedKey == key && cached != nil &&
			cached.matches(usageDir, monthUnix, todayUnix, days, openState, flat.marks) &&
			daysReadable(usageDir, days) {
			return cached.Tally, nil
		}
		if m := loadCache[monthMemo](monthMemoPath()); m.matches(usageDir, monthUnix, todayUnix, days, openState, flat.marks) &&
			daysReadable(usageDir, days) {
			sweepSpendCache(first, last)
			rememberMonth(key, &m)
			return m.Tally, nil
		}
	}

	// Read flat first, then relist days: relocation links the day name before
	// dropping the flat name, so at least one read sees the receipt (#538).
	if beforeFlat != nil {
		beforeFlat()
	}
	flatFiles, flatState, flatOK := readIndexed(usageDir, "flat", nil)
	days, openNames, daysOK = dayMarks(usageDir, first, last, openFrom)
	daysOK = daysReadable(usageDir, days) && daysOK
	var openRows []*spendRow
	openState = make(map[string][]fileMark, len(openNames))
	openRead := true
	for _, name := range openNames {
		files, marks, ok := readIndexed(filepath.Join(usageDir, name), name, nil)
		openRows = append(openRows, rowsOf(files)...)
		openState[name] = marks
		openRead = openRead && ok
	}
	closed, complete := closedBase(usageDir, days, daysOK, flatOK && openRead, monthUnix, todayUnix)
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
		if by, skipped, ok := receiptGapMonth(usageDir, first, last, monthUnix, todayUnix); ok {
			if len(skipped) > 0 {
				return by, &unreadableReceipts{paths: skipped}
			}
			return by, nil
		}
		return out, errUsageStoreUnreadable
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
