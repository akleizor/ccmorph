package shim

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// recordOutcome appends one task outcome beside the usage rows; the join key is
// the task id.
func recordOutcome(task, result string) error {
	if !wire.ValidTaskTag(task) || !slices.Contains(outcomes, result) {
		return fmt.Errorf("usage: %s outcome <task> %s", os.Args[0], strings.Join(outcomes, "|"))
	}
	dir := paths.StateDir()
	os.MkdirAll(filepath.Dir(dir), 0o777)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	row := `{"task":` + string(jsonStr(task)) + `,"outcome":"` + result + `","timestamp":"` + utcStamp(time.Now().UTC()) + `"}` + "\n"
	f, err := os.OpenFile(filepath.Join(dir, "outcomes.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	f.WriteString(row)
	return nil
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

type reportOrder struct {
	attempt int
	when    time.Time
}

type reportTotals struct {
	since          time.Time
	now            time.Time
	total          float64
	unknown        int
	estimatedTotal float64
	estimatedRows  int
	byModel        map[string]float64
	final          map[string]reportOrder
	taskCost       map[string]float64
	unpriced       map[string]bool
	counted        map[string]bool
}

func newReportTotals(since, now time.Time) *reportTotals {
	return &reportTotals{
		since:    since,
		now:      now,
		byModel:  map[string]float64{},
		final:    map[string]reportOrder{},
		taskCost: map[string]float64{},
		unpriced: map[string]bool{},
		counted:  map[string]bool{},
	}
}

// report is the spend window and verdict cohort; accepted costs span the whole
// task. Its read writes nothing; after reading its rows it runs closed-day
// compaction, which moves rows into their archive, never changes one.
func report(days float64) error {
	base := paths.StateDir()
	now := time.Now().UTC()
	if !(days > 0) || days > 739000 {
		return fmt.Errorf("usage: %s report [--days N]", os.Args[0])
	}
	since := now.Add(-time.Duration(days * 24 * float64(time.Hour)))
	// The outcomes are read first: they name the tasks this window reports on,
	// and a task's cost is whole-task — its usage before the window counts, so
	// its row read has no lower bound. A run with no verdict in its window
	// opens only the day folders its window touches; one with a verdict reads
	// every folder, plus any rows still flat at the top level. The row's own
	// timestamp still decides the window.
	history, tasks := readOutcomeHistory(base, now, since)
	lo := since
	if len(tasks) > 0 {
		lo = time.Time{} // a task's earlier usage has no lower bound
	}
	rt := newReportTotals(since, now)
	unreadable, err := readReportStore(filepath.Join(base, "usage"), lo, now, rt.readRow)
	if err != nil {
		return err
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

	// The window is read and the totals are in: compact any closed day folders
	// so the next read pays only its window. This run's numbers came from the
	// rows as they were; compaction relocates them, it never changes one.
	CompactUsageBackground()

	printSpendSummary(days, rt, len(unreadable))
	printTaskOutcomes(tasks, history, rt)
	return nil
}

func readOutcomeHistory(base string, now, since time.Time) (map[string][]taskVerdict, []string) {
	history := map[string][]taskVerdict{} // last valid row in file order is the verdict
	var taskOrder []string
	if data, err := os.ReadFile(filepath.Join(base, "outcomes.jsonl")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			task, outcome, when, ok := parseOutcomeLine(line, now)
			if !ok {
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
	return history, tasks
}

func parseOutcomeLine(line string, now time.Time) (string, string, time.Time, bool) {
	d := parseDoc([]byte(line))
	if d == nil {
		return "", "", time.Time{}, false
	}
	task, ok1 := d.str("task")
	outcome, ok2 := d.str("outcome")
	ts, ok3 := d.str("timestamp")
	when, ok4 := parseTime(ts)
	if !ok1 || !ok2 || !ok3 || !ok4 || !wire.ValidTaskTag(task) || !slices.Contains(outcomes, outcome) || when.After(now) {
		return "", "", time.Time{}, false
	}
	return task, outcome, when, true
}

func (rt *reportTotals) readRow(data []byte, file fileID) {
	d, ts, when, us, attempt, ok := parseReportRow(data, rt.now)
	if !ok {
		return
	}
	// A row read under two names — a flat copy and its day folder's, left
	// by a move that stopped halfway, or held by both of this read's two
	// listings while a move relocates it — is one response: count it once
	// (#298, #537).
	key := rowIdentity(d, ts, file)
	if rt.counted[key] {
		return
	}
	rt.counted[key] = true
	cost, estimate := extractRowCost(d, us)
	rt.recordTaskCost(d, attempt, when, cost)
	if when.Before(rt.since) {
		return
	}
	rt.recordSpend(d, cost, estimate)
}

func parseReportRow(data []byte, now time.Time) (*doc, string, time.Time, Span, int, bool) {
	d := parseDoc(data)
	if d == nil {
		d = parseDoc(paths.NonFiniteToNull(data))
	}
	if d == nil {
		return nil, "", time.Time{}, Span{}, 0, false
	}
	ts, ok := d.str("timestamp")
	if !ok {
		return nil, "", time.Time{}, Span{}, 0, false
	}
	when, ok := parseTime(ts)
	us, hasUsage := d.last("usage")
	if !ok || !hasUsage || d.b[us.Start] != '{' || when.After(now) {
		return nil, "", time.Time{}, Span{}, 0, false
	}
	attempt := 1
	if sp, ok := d.last("attempt"); ok {
		n, err := strconv.Atoi(string(d.b[sp.Start:sp.End]))
		if err != nil || n < 1 {
			return nil, "", time.Time{}, Span{}, 0, false
		}
		attempt = n
	}
	return d, ts, when, us, attempt, true
}

func extractRowCost(d *doc, us Span) (*float64, *float64) {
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
	return cost, estimate
}

func (rt *reportTotals) recordTaskCost(d *doc, attempt int, when time.Time, cost *float64) {
	t, ok := d.str("task")
	if !ok || !wire.ValidTaskTag(t) {
		return
	}
	// Whole-task accounting is independent of the spend window. Equal
	// attempts are ordered by response time, never response-hash filenames.
	if o, seen := rt.final[t]; !seen || attempt > o.attempt || (attempt == o.attempt && when.After(o.when)) {
		rt.final[t] = reportOrder{attempt, when}
	}
	if sp, ok := d.last("complete"); cost == nil || !ok || string(d.b[sp.Start:sp.End]) != "true" {
		rt.unpriced[t] = true
	}
	if cost != nil {
		rt.taskCost[t] += *cost
	}
}

func (rt *reportTotals) recordSpend(d *doc, cost, estimate *float64) {
	if cost == nil {
		if estimate != nil {
			rt.estimatedTotal += *estimate
			rt.estimatedRows++
			return
		}
		rt.unknown++
		return
	}
	rt.total += *cost
	rt.byModel[rowServedModel(d)] += *cost
}

// rowServedModel returns the actual outbound model recorded on the row. Older
// rows only recorded response_model; requested_model is never evidence of a
// served identity.
func rowServedModel(d *doc) string {
	if m, ok := d.str("served_model"); ok {
		if model := modelID(m); model != "" {
			return model
		}
	}
	if m, ok := d.str("response_model"); ok {
		if model := modelID(m); model != "" {
			return model
		}
	}
	return "(unknown)"
}

func readReportStore(usageDir string, lo, now time.Time, readRow func([]byte, fileID)) ([]string, error) {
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
		return nil, errors.New("usage store busy; retry report after compaction or relocation finishes")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("usage report: %w", err)
	}
	if lock != nil {
		defer lock.Close() // CompactUsageBackground takes the store lock itself.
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
	return unreadable, nil
}

func formatPct(part, whole int) string {
	if whole == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", 100.0*float64(part)/float64(whole))
}

func printSpendSummary(days float64, rt *reportTotals, unreadableCount int) {
	fmt.Printf("ccmorph routing report, last %s day(s)\n", wire.FormatG(days))
	fmt.Printf("total spend $%.2f\n", rt.total)
	fmt.Printf("unknown spend %d rows (no cost reported, not estimated)\n", rt.unknown)
	if unreadableCount > 0 {
		fmt.Printf("not readable %d receipt(s), skipped: cost unknown; check their permissions\n", unreadableCount)
	}
	fmt.Printf("estimated spend $%.2f over %d rows (models.dev list price, not billed)\n", rt.estimatedTotal, rt.estimatedRows)
	fmt.Println("spend by served model")
	models := make([]string, 0, len(rt.byModel))
	for m := range rt.byModel {
		models = append(models, m)
	}
	sort.SliceStable(models, func(i, j int) bool { return rt.byModel[models[i]] > rt.byModel[models[j]] })
	for _, m := range models {
		label := m
		if !printable(m) {
			label = string(jsonStr(m))
		}
		fmt.Printf("  %s  $%.2f\n", label, rt.byModel[m])
	}
}

func printTaskOutcomes(tasks []string, history map[string][]taskVerdict, rt *reportTotals) {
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
		if hasOutcome(h, "escalated") {
			esc = append(esc, t)
		}
	}
	known := len(accepted) > 0
	spend := 0.0
	for _, t := range accepted {
		if _, ok := rt.taskCost[t]; !ok || rt.unpriced[t] {
			known = false
		}
		spend += rt.taskCost[t]
		if o, ok := rt.final[t]; ok && o.attempt == 1 && allOutcomesAccepted(history[t]) {
			first = append(first, t)
		}
	}
	perTask := "n/a"
	if known {
		perTask = fmt.Sprintf("$%.2f", spend/float64(len(accepted)))
	}
	fmt.Printf("  accepted %d  %s/task  first-pass %s  escalated %s\n",
		len(accepted), perTask, formatPct(len(first), len(tasks)), formatPct(len(esc), len(tasks)))
}

func hasOutcome(h []taskVerdict, want string) bool {
	for _, v := range h {
		if v.outcome == want {
			return true
		}
	}
	return false
}

func allOutcomesAccepted(h []taskVerdict) bool {
	for _, v := range h {
		if v.outcome != "accepted" {
			return false
		}
	}
	return true
}

// MoveFlatRowsAsync starts closed-day compaction in the background. Every
// adapter start finishes it, so a stock install never waits on a manual report
// or usage-compact: uncompacted high-volume day folders left in place made each
// quota read open every file and saturated the SSD (2026-11-12). Both starts —
// the shim run as its own executable and the adapter serving it in-process —
// call it, and .compact.lock serializes their runs (#513).
func MoveFlatRowsAsync() {
	go CompactUsageBackground()
}

// tryLockFile takes an exclusive, non-blocking flock on path. The kernel drops
// the lock when its process exits, so a crashed holder leaves no lock behind.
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
		return wire.ResponseKey(id, ts, turn)
	}
	// The prefix keeps the name out of the id keys' namespace.
	if file.archive != "" {
		return "archive\x00" + file.archive + "\x00" + strconv.Itoa(file.line)
	}
	return "file\x00" + strconv.FormatUint(file.dev, 10) + "\x00" + strconv.FormatUint(file.ino, 10)
}
