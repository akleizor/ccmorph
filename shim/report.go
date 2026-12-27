package shim

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// recordOutcome appends one task outcome beside the usage rows; the join key is
// the task id.
func recordOutcome(task, result string) {
	if !util.ValidTaskTag(task) || !slices.Contains(outcomes, result) {
		die(fmt.Sprintf("usage: %s outcome <task> %s", os.Args[0], strings.Join(outcomes, "|")))
	}
	dir := paths.StateDir()
	os.MkdirAll(filepath.Dir(dir), 0o777)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		die(err.Error())
	}
	row := `{"task":` + string(jsonStr(task)) + `,"outcome":"` + result + `","timestamp":"` + utcStamp(time.Now().UTC()) + `"}` + "\n"
	f, err := os.OpenFile(filepath.Join(dir, "outcomes.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		die(err.Error())
	}
	defer f.Close()
	f.WriteString(row)
}

var isoLayouts = []string{
	"2006-01-02T15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04", "2006-01-02",
}

// parseTime is datetime.fromisoformat; a time with no zone is UTC.
func parseTime(v string) (time.Time, bool) {
	for _, l := range isoLayouts {
		if t, err := time.Parse(l, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// modelID is the row's model for the report's by-model column: the served id
// without its window marker — the one strip, modelid.TrimWindowMarker, every
// surface that names a model gives it, in either marker case (#539).
func modelID(raw string) string { return modelid.TrimWindowMarker(raw) }

type taskVerdict struct {
	outcome string
	when    time.Time
}

// rowsListed is the moment between the report's listing of the flat rows and
// its opens of them. A variable so a test can stand where a concurrent move
// does — link a flat row into its day folder, then remove the flat name —
// and watch the report still count it (#537).
var rowsListed = func() {}

// flatRowsRead is the moment between the report's reads of the flat rows and
// its listing of the day folders' contents. A variable so a test can stand
// where a concurrent move does — a row already read under its flat name,
// linked into its day folder, the flat name then removed — and watch the
// report count it once, not twice (#537).
var flatRowsRead = func() {}

// report is the spend window and verdict cohort; accepted costs span the whole
// task. Its read writes nothing, and after it the flat rows of a pre-shard
// store are moved into their day folders — a relocation, never a change to a
// row's numbers.
func report(days float64) {
	base := paths.StateDir()
	now := time.Now().UTC()
	usage := func() { die(fmt.Sprintf("usage: %s report [--days N]", os.Args[0])) }
	if !(days > 0) || days > 739000 {
		usage()
	}
	since := now.Add(-time.Duration(days * 24 * float64(time.Hour)))
	total, unknown := 0.0, 0
	estimatedTotal, estimatedRows := 0.0, 0
	byModel := map[string]float64{}
	type order struct {
		attempt int
		when    time.Time
	}
	final := map[string]order{}
	taskCost := map[string]float64{}
	unpriced := map[string]bool{}
	// The outcomes are read first: they name the tasks this window reports on,
	// and a task's cost is whole-task — its usage before the window counts, so
	// its row read has no lower bound. A run with no verdict in its window
	// opens only the day folders its window touches; one with a verdict reads
	// every folder, plus any rows still flat at the top level. The row's own
	// timestamp still decides the window.
	history := map[string][]taskVerdict{} // last valid row in file order is the verdict
	var taskOrder []string
	if data, err := os.ReadFile(filepath.Join(base, "outcomes.jsonl")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			d := parseDoc([]byte(line))
			if d == nil {
				continue
			}
			task, ok1 := d.str("task")
			outcome, ok2 := d.str("outcome")
			ts, ok3 := d.str("timestamp")
			when, ok4 := parseTime(ts)
			if !ok1 || !ok2 || !ok3 || !ok4 || !util.ValidTaskTag(task) || !slices.Contains(outcomes, outcome) || when.After(now) {
				continue
			}
			if _, seen := history[task]; !seen {
				taskOrder = append(taskOrder, task)
			}
			history[task] = append(history[task], taskVerdict{outcome, when})
		}
	}
	var tasks []string
	for _, t := range taskOrder {
		if h := history[t]; !h[len(h)-1].when.Before(since) {
			tasks = append(tasks, t)
		}
	}
	lo := since
	if len(tasks) > 0 {
		lo = time.Time{} // a task's earlier usage has no lower bound
	}
	usageDir := filepath.Join(base, "usage")
	counted := map[string]bool{}
	readRow := func(data []byte, file fileID) {
		d := parseDoc(data)
		if d == nil {
			d = parseDoc(paths.NonFiniteToNull(data))
		}
		if d == nil {
			return
		}
		ts, ok := d.str("timestamp")
		if !ok {
			return
		}
		when, ok := parseTime(ts)
		us, hasUsage := d.last("usage")
		if !ok || !hasUsage || d.b[us.Start] != '{' || when.After(now) {
			return
		}
		attempt := 1
		if sp, ok := d.last("attempt"); ok {
			n, err := strconv.Atoi(string(d.b[sp.Start:sp.End]))
			if err != nil || n < 1 {
				return
			}
			attempt = n
		}
		// A row read under two names — a flat copy and its day folder's, left
		// by a move that stopped halfway, or held by both of this read's two
		// listings while a move relocates it — is one response: count it once
		// (#298, #537).
		key := rowIdentity(d, ts, file)
		if counted[key] {
			return
		}
		counted[key] = true
		var cost *float64
		for _, kvp := range bucketsOf(d.b, us, true) {
			if kvp.key == "cost" {
				f, _ := strconv.ParseFloat(string(kvp.raw), 64)
				cost = &f
			}
		}
		// The shim's own models.dev list price, when the upstream billed none: a
		// separate number under a separate key, never billed spend.
		var estimate *float64
		if cost == nil {
			if ms, _ := Object(d.b, us.Start); ms != nil {
				if sp, ok := lastMember(ms, "estimated_cost"); ok {
					if f, fin := finiteNumber(d.b[sp.Start:sp.End]); fin && f >= 0 && f < costLimit {
						estimate = &f
					}
				}
			}
		}
		if t, ok := d.str("task"); ok && util.ValidTaskTag(t) {
			// Whole-task accounting is independent of the spend window. Equal
			// attempts are ordered by response time, never response-hash filenames.
			if o, seen := final[t]; !seen || attempt > o.attempt || (attempt == o.attempt && when.After(o.when)) {
				final[t] = order{attempt, when}
			}
			if sp, ok := d.last("complete"); cost == nil || !ok || string(d.b[sp.Start:sp.End]) != "true" {
				unpriced[t] = true
			}
			if cost != nil {
				taskCost[t] += *cost
			}
		}
		if when.Before(since) {
			return
		}
		if cost == nil {
			if estimate != nil {
				estimatedTotal += *estimate
				estimatedRows++
				return
			}
			unknown++
			return
		}
		// New rows record the actual outbound model. Older rows only recorded
		// response_model; requested_model is never evidence of a served identity.
		model := ""
		if m, ok := d.str("served_model"); ok {
			model = modelID(m)
		}
		if model == "" {
			if m, ok := d.str("response_model"); ok {
				model = modelID(m)
			}
		}
		if model == "" {
			model = "(unknown)"
		}
		total += *cost
		byModel[model] += *cost
	}
	// The flat rows are listed and read before any day folder's contents are
	// listed, and the order is the point: a move relocating a row links its
	// day-folder name first and removes the flat name only after, so whichever
	// moment between the two reads the move lands in, one of the reads holds
	// the row — the quota reader's ordering (quota/spend.go). One listing of
	// both stores cannot promise that: it opens a flat name a concurrent move
	// has already removed — a day name created only after the listing — and
	// the row reaches no total at all (#537).
	lock, err := paths.TryUsageStoreReadLock(usageDir)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		die("usage store busy; retry report after compaction or relocation finishes")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		die("usage report: " + err.Error())
	}
	if lock != nil {
		defer lock.Close()
	}
	// A receipt still there that this run cannot read is collected, and the
	// report still reads every other row and day; a receipt that vanished
	// between listing and read is the store's own relocation, skipped (#537).
	var unreadable []string
	noteUnreadable := func(path string, err error) {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		unreadable = append(unreadable, path+": "+err.Error())
	}
	flat := flatRowFiles(usageDir)
	rowsListed()
	// The flat rows are read first (the move's ordering above) but counted
	// last: a response the store holds under both names counts by its day
	// folder's copy, the copy quota's month read and share/usage-export count,
	// so the three readers give one total whatever else this run skips (#654).
	type flatRow struct {
		data []byte
		file fileID
	}
	var flatRows []flatRow
	for _, path := range flat {
		data, file, err := readRowFile(path)
		if err == nil {
			flatRows = append(flatRows, flatRow{data, file})
		} else if !errors.Is(err, os.ErrNotExist) {
			noteUnreadable(path, err)
		}
	}
	flatRowsRead()
	for _, name := range paths.DayNames(usageDir, lo.UTC().Format(paths.DayLayout), now.Format(paths.DayLayout)) {
		rows, err := readUsageDayNotingUncached(filepath.Join(usageDir, name), noteUnreadable)
		if err != nil {
			// A day this run cannot read whole is named on stderr and skipped,
			// the pre-#537 behavior: the store's own writers leave windows
			// (yesterday's twin retires unlocked, a Stop hook crosses UTC
			// midnight), and a report is never a gate on what cannot be read.
			fmt.Fprintln(os.Stderr, "usage report: skipping day", name+":", err)
			continue
		}
		for _, row := range rows {
			readRow(row.Data, row.file)
		}
	}
	for _, row := range flatRows {
		readRow(row.data, row.file)
	}
	if lock != nil {
		lock.Close() // moveFlatRows takes the exclusive lock itself.
	}
	// A receipt still there that this run cannot read is skipped and the
	// report goes on, the reading every build before #537 gave (#654): each
	// name is told on stderr and the totals below say how many receipts they
	// leave out, so the total never looks whole (INTENT 8). quota and
	// share/usage-export skip and name the same receipt and answer the same
	// total of the rest.
	for _, u := range unreadable {
		fmt.Fprintln(os.Stderr, "usage report: skipped", u)
	}

	// The window is read and the totals are in: put the flat rows this
	// pre-shard store still holds into their day folders, so the next read
	// pays only its window. This run's numbers came from the rows as they
	// were; the move relocates them, it never changes one.
	moveFlatRows()

	pct := func(part, whole int) string {
		if whole == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.1f%%", 100.0*float64(part)/float64(whole))
	}
	fmt.Printf("ccmorph routing report, last %s day(s)\n", util.FormatG(days))
	fmt.Printf("total spend $%.2f\n", total)
	fmt.Printf("unknown spend %d rows (no cost reported, not estimated)\n", unknown)
	if len(unreadable) > 0 {
		fmt.Printf("not readable %d receipt(s), skipped: cost unknown; check their permissions\n", len(unreadable))
	}
	fmt.Printf("estimated spend $%.2f over %d rows (models.dev list price, not billed)\n", estimatedTotal, estimatedRows)
	fmt.Println("spend by served model")
	models := make([]string, 0, len(byModel))
	for m := range byModel {
		models = append(models, m)
	}
	sort.SliceStable(models, func(i, j int) bool { return byModel[models[i]] > byModel[models[j]] })
	for _, m := range models {
		label := m
		if !printable(m) {
			label = string(jsonStr(m))
		}
		fmt.Printf("  %s  $%.2f\n", label, byModel[m])
	}
	fmt.Println("\ntasks with outcomes")
	if len(tasks) == 0 {
		return
	}
	var accepted, first, esc []string
	for _, t := range tasks {
		h := history[t]
		if h[len(h)-1].outcome == "accepted" {
			accepted = append(accepted, t)
		}
		for _, v := range h {
			if v.outcome == "escalated" {
				esc = append(esc, t)
				break
			}
		}
	}
	known := len(accepted) > 0
	spend := 0.0
	for _, t := range accepted {
		if _, ok := taskCost[t]; !ok || unpriced[t] {
			known = false
		}
		spend += taskCost[t]
		allAccepted := true
		for _, v := range history[t] {
			allAccepted = allAccepted && v.outcome == "accepted"
		}
		if o, ok := final[t]; ok && o.attempt == 1 && allAccepted {
			first = append(first, t)
		}
	}
	perTask := "n/a"
	if known {
		perTask = fmt.Sprintf("$%.2f", spend/float64(len(accepted)))
	}
	fmt.Printf("  accepted %d  %s/task  first-pass %s  escalated %s\n",
		len(accepted), perTask, pct(len(first), len(tasks)), pct(len(esc), len(tasks)))
}

// moveSettle is how new a flat row may be and still be skipped by the move. A
// writer of the build before the shards rewrites a row inside its live stream,
// under the flat name this move would free, and no stream outlives the stall
// timeout; an hour is past every one, and a skipped row stays flat for a later
// report, which readers read.
const moveSettle = time.Hour

// MoveFlatRowsAsync starts the pre-shard move and closed-day compaction in the
// background. Every adapter start finishes both, so a stock install never waits
// on a manual report or usage-compact: 776k flat rows or uncompacted high-volume
// day folders left in place made each quota read open every file and saturated
// the SSD (2026-11-12). Both starts — the shim run as its own executable and the
// adapter serving it in-process — call it, and moveLock / .compact.lock
// serialize their runs (#513).
func MoveFlatRowsAsync() {
	go func() {
		moveFlatRows()
		CompactUsageBackground()
	}()
}

// moveNoopMemo retains only identities, never archive receipt bytes. Missing or
// unsettled archives cannot prove a no-op and are never remembered.
type moveNoopMemo struct {
	flatDigest [32]byte
	dayStamps  map[string]paths.ArchiveStamp
}

var moveNoopMemos = struct {
	sync.Mutex
	byBase map[string]moveNoopMemo
}{byBase: map[string]moveNoopMemo{}}

// moveFlatRows is the one-time move of a pre-shard store: each flat row goes
// into the day folder of its mtime, so a windowed read stops opening it. The
// mtime, not the row's own stamp, picks the folder — the move reads no
// receipt — and no row's writer lets its file sit before its stamp's day, so
// the folder stays a safe lower bound for a windowed read. A name already
// taken in that folder (a recycled id whose other row was sharded first) is
// another row's: the flat one stays, a reader always reads the top level too,
// and never a row is destroyed. The claim is the sidecar's own — a hardlink
// under a free name — so a filesystem without hardlinks keeps its rows flat
// and still read. One report moves the store at a time: a run that finds the
// move lock held leaves the move to its holder, so a run finishing an earlier
// claim never meets the one rolling that claim back. Safe to run again, and it
// finishes what an earlier run left:
// a day-folder name that is a second name for the flat file is that run's
// claim, so the flat name goes, and a remove that fails takes the claim back,
// so no row is read from both stores (#298).
func moveFlatRows() {
	base := filepath.Clean(usageBase())
	lock, ok := moveLock(base)
	if !ok {
		return // another report is moving this store; it leaves every row in one place
	}
	defer lock.Close()
	// A failed or changed pass must not leave an earlier proof reusable.
	moveNoopMemos.Lock()
	memo, memoOK := moveNoopMemos.byBase[base]
	delete(moveNoopMemos.byBase, base)
	moveNoopMemos.Unlock()
	now := time.Now()
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type flatEntry struct{ name, dir string }
	var flats []flatEntry
	digest := sha256.New()
	dayStamps := map[string]paths.ArchiveStamp{}
	hadErr, movedAny, allColliding, settled := false, false, true, true
	for _, e := range entries { // ReadDir supplies the digest's sorted name order.
		if e.IsDir() || !paths.IsReceiptName(e.Name()) {
			continue // a day folder, AppleDouble sidecar, or the atomic writer's in-flight tmp
		}
		info, err := e.Info()
		if err != nil {
			hadErr = true
			continue
		}
		if now.Sub(info.ModTime()) < moveSettle {
			continue // a writer before the shards may still rewrite it
		}
		stamp, ok := paths.UsageFileStamp(info)
		if !ok {
			settled = false // no trustworthy inode/ctime identity for memo reuse
		}
		fmt.Fprintf(digest, "%q:%d:%d:%d:%d\n", e.Name(), info.Size(), info.ModTime().UnixNano(), stamp.Ino, stamp.CTime)
		dir := filepath.Join(base, info.ModTime().UTC().Format(paths.DayLayout))
		flats = append(flats, flatEntry{e.Name(), dir})
		dayStamps[dir] = paths.ArchiveStamp{}
	}
	if len(flats) == 0 {
		return
	}
	var flatDigest [32]byte
	copy(flatDigest[:], digest.Sum(nil))
	unchanged := memoOK && !hadErr && settled && memo.flatDigest == flatDigest && len(memo.dayStamps) == len(dayStamps)
	for dir := range dayStamps {
		stamp, ok := paths.UsageArchiveStamp(dir + ".jsonl")
		dayStamps[dir] = stamp
		if !ok || time.Since(time.Unix(0, max(stamp.Data.CTime, stamp.Meta.CTime))) < paths.ArchiveSettle {
			settled = false
		}
		previous, recorded := memo.dayStamps[dir]
		unchanged = unchanged && ok && recorded && previous == stamp
	}
	if unchanged && settled {
		moveNoopMemos.Lock()
		moveNoopMemos.byBase[base] = memo
		moveNoopMemos.Unlock()
		return
	}
	archiveNames := map[string]map[string]bool{}
	for _, e := range flats {
		dir := e.dir
		names, checked := archiveNames[dir]
		if !checked {
			rows, err := paths.ReadUsageArchiveUncached(dir + ".jsonl")
			if err != nil {
				hadErr = true
				continue
			}
			if after, ok := paths.UsageArchiveStamp(dir + ".jsonl"); !ok || after != dayStamps[dir] {
				settled = false
			}
			names = map[string]bool{}
			for _, row := range rows {
				names[row.Name] = true
			}
			archiveNames[dir] = names
		}
		if names[e.name] {
			continue
		} // Archived filenames remain occupied, even by equal no-id bytes.
		allColliding = false
		if err := os.MkdirAll(dir, 0o700); err != nil {
			hadErr = true
			continue
		}
		from := filepath.Join(base, e.name)
		to := filepath.Join(dir, e.name)
		if err := link(from, to); err != nil {
			// A taken name is this very row only when it is a second name for
			// the flat file: an earlier move linked it and stopped before its
			// remove. Any other file there is another row's; the flat one stays.
			if !errors.Is(err, fs.ErrExist) || !paths.SameInode(from, to) {
				hadErr = true
				continue
			}
		}
		movedAny = true
		if err := remove(from); err != nil && !errors.Is(err, fs.ErrNotExist) {
			hadErr = true
			// The flat name would not go: take the day name back, so the row is
			// read from one place until a later run can finish the move — only
			// while the flat name still holds this very file, never a row's
			// last name.
			if paths.SameInode(from, to) {
				remove(to)
			}
		}
	}
	if !movedAny && !hadErr && allColliding && settled {
		moveNoopMemos.Lock()
		moveNoopMemos.byBase[base] = moveNoopMemo{flatDigest: flatDigest, dayStamps: dayStamps}
		moveNoopMemos.Unlock()
	}
}

// moveLock is the exclusive lock the move holds for its whole run. Two reports
// can run at once, and a rollback that ran beside another run's remove could
// take a row's last name; serialized, the move's steps are the only writer of
// these names. The kernel drops the lock when its process exits, so a report
// killed mid-move leaves no lock behind (#298).
func tryLockFile(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func moveLock(base string) (*os.File, bool) {
	f, err := tryLockFile(filepath.Join(base, ".move.lock"), true)
	return f, err == nil
}

// flatRowFiles is the rows a pre-shard build (or a move that could not
// rename) left at the top level of the store: the move leaves a flat row in
// place when its mtime day's folder already holds another row under its
// name, and a filesystem without hardlinks keeps every row flat, so a reader
// always reads the top level too. Anything else at the top level — a day
// folder, the atomic writer's in-flight tmp — is not a row. The rows come
// back in name order: ReadDir's order is name order, and this listing passes
// it on as it found it (#546).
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

// fileID is the file a row's bytes were read from. The move's two names for
// one row — its flat name and its day folder's — are hardlinks and share it;
// two row files never do, whatever bytes they hold.
type fileID struct {
	dev, ino uint64
	archive  string
	line     int
	mtimeNS  int64
}

// rowFileRead observes every row file a read opens; a test arms it to bound
// what one Stop pass reads (#654). It is nil in production.
var rowFileRead func(path string)

// readRowFile is a row file's bytes and the file they came from, read through
// one open so the two cannot name different files.
// A name that is not a regular file is refused without waiting on its open
// (paths.OpenRegular, #654).
func readRowFile(path string) ([]byte, fileID, error) {
	if rowFileRead != nil {
		rowFileRead(path)
	}
	f, info, err := paths.OpenRegular(path)
	if err != nil {
		return nil, fileID{}, err
	}
	defer f.Close()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fileID{}, errors.New("no file identity")
	}
	data, err := io.ReadAll(f)
	return data, fileID{dev: uint64(st.Dev), ino: uint64(st.Ino), mtimeNS: info.ModTime().UnixNano()}, err
}

// rowIdentity is the response a row records: its id, its stamp as written and,
// when it has one, its turn. It is the identity share/usage-export dedupes on,
// so a response the store holds under two names counts once (#298). A row with
// no usable id — the writers record one, but the store accepts a row without —
// is named by the file it was read from: the move's two names are hardlinks to
// one file, so they count once, while two row files that hold the same bytes
// stay two rows (the report suite writes such twins). The quota reader's
// content key (#536) fits the quota reader, not this one. The id key itself is
// util.ResponseKey's, the one spelling this writer and every reader build (#539).
func rowIdentity(d *doc, ts string, file fileID) string {
	if id, ok := d.str("response_id"); ok && id != "" {
		turn, _ := d.str("turn_id")
		return util.ResponseKey(id, ts, turn)
	}
	// The prefix keeps the name out of the id keys' namespace.
	if file.archive != "" {
		return "archive\x00" + file.archive + "\x00" + strconv.Itoa(file.line)
	}
	return "file\x00" + strconv.FormatUint(file.dev, 10) + "\x00" + strconv.FormatUint(file.ino, 10)
}
