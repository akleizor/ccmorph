// Command check-codex-task-receipt verifies that the usage store holds a
// receipt a merge gate can join to one ordinary tagged Codex run: schema 1,
// complete, the exact task, attempt and native session, and a positive
// estimate, stamped inside the requested UTC days. It only reads the store
// under its shared lock: it resolves no route, writes nothing and makes no
// request.
//
// A match proves the receipt is joinable. It cannot prove that any gate
// accepted the answer.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	exitFound   = 0
	exitMissing = 1
	exitUsage   = 2
	exitBusy    = 3
)

// query is the one receipt a caller asks after: the task, attempt and native
// session of the run, and the inclusive UTC days its stamp may fall in.
type query struct {
	task, session     string
	attempt           int
	first, last       time.Time
	firstDay, lastDay string
}

// match is the correlation metadata printed for a row that joined. It holds no
// token counts and no prices: a caller reads those from the store's receipt.
type match struct {
	task, session, responseID, timestamp string
	attempt                              int
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errw io.Writer) int {
	q, code := parseQuery(args, errw)
	if q == nil {
		return code
	}
	base := filepath.Join(paths.StateDir(), "usage")
	lock, err := openReadLock(base)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			fmt.Fprintln(errw, "ccmorph: the usage store is busy; try again when the move or compaction has finished")
			return exitBusy
		}
		fmt.Fprintln(errw, "ccmorph: cannot read the usage store: "+err.Error())
		return exitMissing
	}
	if lock != nil {
		defer lock.Close()
	}
	receipts, err := shim.ReadUsageReceipts(base, q.firstDay, q.lastDay, shim.ReceiptNotes{})
	if err != nil {
		fmt.Fprintln(errw, "ccmorph: cannot read the usage store: "+err.Error())
		return exitMissing
	}
	var found []match
	for _, receipt := range receipts {
		if m, ok := matchReceipt(receipt.Raw, q); ok {
			found = append(found, m)
		}
	}
	if len(found) == 0 {
		fmt.Fprintf(out, "no joinable codex receipt for task %s attempt %d session %s in %s..%s\n",
			q.task, q.attempt, q.session, q.firstDay, q.lastDay)
		return exitMissing
	}
	for _, m := range found {
		fmt.Fprintf(out, "receipt task=%s attempt=%d session=%s response_id=%s timestamp=%s\n",
			m.task, m.attempt, m.session, m.responseID, m.timestamp)
	}
	fmt.Fprintln(out, "joinable: the receipt names the exact task and native session; this does not prove any gate accepted the answer.")
	return exitFound
}

// openReadLock takes the usage store's shared lock without ever creating the
// lock file. This checker must leave the store byte for byte as it found it, so
// a missing .move.lock is read as no store and no holder -- never as an
// invitation to publish one. An existing lock that another process holds
// exclusively answers EWOULDBLOCK, which the caller reports as the busy store.
func openReadLock(base string) (*os.File, error) {
	f, err := os.Open(filepath.Join(base, ".move.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
			// A lock this process cannot open must not hide a readable store,
			// the same choice the shared readers make; no write is attempted.
			return nil, nil
		}
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func parseQuery(args []string, errw io.Writer) (*query, int) {
	fs := flag.NewFlagSet("check-codex-task-receipt", flag.ContinueOnError)
	fs.SetOutput(errw)
	task := fs.String("task", "", "the originating task tag (required)")
	session := fs.String("session", "", "the run's final native session id (required)")
	attempt := fs.String("attempt", "", "the attempt number 1..999 (required)")
	from := fs.String("from", "", "the first UTC day, YYYY-MM-DD (required, inclusive)")
	to := fs.String("to", "", "the last UTC day, YYYY-MM-DD (required, inclusive, at most the next day)")
	if err := fs.Parse(args); err != nil {
		return nil, exitUsage
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(errw, "ccmorph: unexpected argument %q\n", fs.Arg(0))
		return nil, exitUsage
	}
	if *task == "" || *session == "" || *attempt == "" || *from == "" || *to == "" {
		fmt.Fprintln(errw, "ccmorph: --task, --session, --attempt, --from and --to are required")
		return nil, exitUsage
	}
	if !util.ValidTaskTag(*task) {
		fmt.Fprintf(errw, "ccmorph: --task is not a task tag ([A-Za-z0-9._-]{1,64}): %q\n", *task)
		return nil, exitUsage
	}
	if !util.ValidTaskTag(*session) {
		fmt.Fprintf(errw, "ccmorph: --session is not a session id ([A-Za-z0-9._-]{1,64}): %q\n", *session)
		return nil, exitUsage
	}
	n := util.ParseAttemptTag(*attempt)
	if n == 0 {
		fmt.Fprintf(errw, "ccmorph: --attempt must be a number 1..999: %q\n", *attempt)
		return nil, exitUsage
	}
	first, err := time.Parse(paths.DayLayout, *from)
	if err != nil {
		fmt.Fprintf(errw, "ccmorph: --from is not a UTC day (YYYY-MM-DD): %q\n", *from)
		return nil, exitUsage
	}
	last, err := time.Parse(paths.DayLayout, *to)
	if err != nil {
		fmt.Fprintf(errw, "ccmorph: --to is not a UTC day (YYYY-MM-DD): %q\n", *to)
		return nil, exitUsage
	}
	if last.Before(first) {
		fmt.Fprintf(errw, "ccmorph: --to %s is before --from %s\n", *to, *from)
		return nil, exitUsage
	}
	if last.Sub(first) > 24*time.Hour {
		fmt.Fprintf(errw, "ccmorph: --from %s and --to %s span more than two adjacent UTC days\n", *from, *to)
		return nil, exitUsage
	}
	return &query{task: *task, session: *session, attempt: n,
		first: first, last: last, firstDay: *from, lastDay: *to}, exitFound
}

// receiptRow is the part of a stored receipt this check reads. Task, Session
// and Attempt are pointers so absence and null both fail an exact join.
type receiptRow struct {
	Schema     int            `json:"schema"`
	Profile    string         `json:"profile"`
	ResponseID string         `json:"response_id"`
	Task       *string        `json:"task"`
	Session    *string        `json:"session"`
	Attempt    *int           `json:"attempt"`
	Complete   bool           `json:"complete"`
	Timestamp  string         `json:"timestamp"`
	Usage      map[string]any `json:"usage"`
}

// matchReceipt reports whether raw is the one row the query asks for: a
// schema-1 complete Codex receipt joining the exact task, attempt and session,
// with a response id and a positive estimated cost, stamped in the window.
func matchReceipt(raw []byte, q *query) (match, bool) {
	var row receiptRow
	if json.Unmarshal(raw, &row) != nil {
		return match{}, false
	}
	if row.Schema != 1 || row.Profile != "codex" || !row.Complete || row.ResponseID == "" {
		return match{}, false
	}
	if row.Task == nil || *row.Task != q.task || row.Session == nil || *row.Session != q.session {
		return match{}, false
	}
	if row.Attempt == nil || *row.Attempt != q.attempt {
		return match{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, row.Timestamp)
	if err != nil || ts.Before(q.first) || !ts.Before(q.last.Add(24*time.Hour)) {
		return match{}, false
	}
	if !positiveCost(row.Usage["estimated_cost"]) {
		return match{}, false
	}
	return match{task: *row.Task, attempt: *row.Attempt, session: *row.Session,
		responseID: row.ResponseID, timestamp: row.Timestamp}, true
}

// positiveCost is true for a finite price above zero. The stored estimate is a
// JSON number; anything else — absent, null, a string, zero — is not a priced
// receipt.
func positiveCost(v any) bool {
	n, ok := v.(float64)
	return ok && n > 0
}
