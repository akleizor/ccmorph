// Command check-screener-receipt is the live verifier for GH-1201: the one
// check run against the next ordinary scheduled Codex screener after the
// producer fix is deployed, on the host that runs the gate. It is not
// installed and reads nothing but the shared usage store under a shared lock;
// it never writes a receipt and never waits:
//
//	go run ./scripts/check-screener-receipt.go --event "$SCREENER_EVENT_JSON"
//
// The event file is sanitized metadata about that one invocation, filled by
// the operator from the harness's landing and spend-decision records (the same
// records that print the exit-12 "spend unknown" refusal when a receipt is
// absent): the final Claude session, the profile, the exact response IDs the
// turn served, the launch window in UTC (a screener that ran overnight gives
// start and end on different days), the originating ticket and attempt where
// the harness has them, and the unchanged spend decision with the response IDs
// it says it read and when it decided, plus the review verdict. No credentials
// and no transcript content belong in it, and this program prints only
// metadata.
//
// What it proves, against paths.StateDir()/usage with the store's shared read
// lock and shim.ReadUsageReceipts over the event's UTC day window: a schema-1,
// complete receipt for every response ID of the event's exact session and
// profile, stamped inside the launch window, with positive tokens and a
// positive estimate (a token row without a price is not spend known, and a
// stale row outside the window never stands in for this run). The ticket's
// relationship follows the store: a row that carries a task tag must match the
// event's ticket; a row that carries none is bound outside the row, and that
// join is reported, never invented. Contemporaneous association is the gate's
// own claim checked against the store: the decision must have consumed every
// event response ID, after the rows' stamps, and accepted; a trace that cannot
// show this is reported unverified, never synthesized.
//
// Exit 0 only when every response is accounted and the association is proven;
// 1 on missing, ambiguous, mismatched, stale or unverified evidence; 2 on an
// unusable event file; 3 when the store is busy or cannot be read at all.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
)

type spendDecision struct {
	Accepted            bool     `json:"accepted"`
	ConsumedResponseIDs []string `json:"consumed_response_ids"`
	DecisionUTC         string   `json:"decision_utc"`
}

type event struct {
	Session       string        `json:"session"`
	Profile       string        `json:"profile"`
	Responses     []string      `json:"responses"`
	Start         string        `json:"start"`
	End           string        `json:"end"`
	Ticket        string        `json:"ticket"`
	Attempt       int           `json:"attempt"`
	SpendDecision spendDecision `json:"spend_decision"`
	ReviewVerdict string        `json:"review_verdict"`

	start, end, decided time.Time
}

// receipt is the part of one store row the join reads. task is a pointer so a
// row that carries no tag is told from one that carries the empty string.
type receipt struct {
	Schema     int     `json:"schema"`
	ResponseID string  `json:"response_id"`
	Profile    string  `json:"profile"`
	Session    string  `json:"session"`
	Task       *string `json:"task"`
	Attempt    int     `json:"attempt"`
	Timestamp  string  `json:"timestamp"`
	Complete   bool    `json:"complete"`
	Usage      struct {
		InputTokens   int      `json:"input_tokens"`
		OutputTokens  int      `json:"output_tokens"`
		EstimatedCost *float64 `json:"estimated_cost"`
	} `json:"usage"`

	path string
	when time.Time
}

func loadEvent(path string) (*event, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var e event
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("event is not valid JSON: %w", err)
	}
	if e.Session == "" || e.Profile == "" || e.ReviewVerdict == "" || len(e.Responses) == 0 {
		return nil, fmt.Errorf("event needs session, profile, review_verdict and a non-empty responses list")
	}
	seen := map[string]bool{}
	for _, id := range e.Responses {
		if id == "" || seen[id] {
			return nil, fmt.Errorf("event responses must be non-empty and distinct")
		}
		seen[id] = true
	}
	for _, s := range []struct {
		name string
		out  *time.Time
	}{{e.Start, &e.start}, {e.End, &e.end}, {e.SpendDecision.DecisionUTC, &e.decided}} {
		t, err := time.Parse(time.RFC3339, s.name)
		if err != nil {
			return nil, fmt.Errorf("event timestamp: %w", err)
		}
		*s.out = t.UTC()
	}
	if e.start.After(e.end) {
		return nil, fmt.Errorf("event start is after end")
	}
	return &e, nil
}

func dayOf(t time.Time) string { return t.Format(paths.DayLayout) }

// check is the whole verdict given the event and the store base; main binds it
// to the live store, tests bind it to fixtures.
func check(e *event, base string, out io.Writer) int {
	lock, err := paths.TryUsageStoreReadLock(base)
	if err != nil {
		fmt.Fprintf(out, "FAIL: usage store busy or unreadable: %v\n", err)
		return 3
	}
	defer lock.Close()
	var unreadable []string
	raws, err := shim.ReadUsageReceipts(base, dayOf(e.start), dayOf(e.end), shim.ReceiptNotes{
		Unreadable: func(p string, _ error) { unreadable = append(unreadable, p) },
	})
	if err != nil {
		fmt.Fprintf(out, "FAIL: usage window cannot be read: %v\n", err)
		return 3
	}
	byResponse := map[string][]*receipt{}
	for _, r := range raws {
		var row receipt
		if json.Unmarshal(r.Raw, &row) != nil {
			unreadable = append(unreadable, r.Path) // a row that will not parse is damage, not a miss
			continue
		}
		if row.Session != e.Session {
			continue // another session's row never stands in, and is not a finding here
		}
		row.path = r.Path
		if t, err := time.Parse(time.RFC3339, row.Timestamp); err == nil {
			row.when = t.UTC()
		}
		byResponse[row.ResponseID] = append(byResponse[row.ResponseID], &row)
	}

	fmt.Fprintf(out, "event: session=%s profile=%s ticket=%q attempt=%d responses=%d window=%s..%s\n",
		e.Session, e.Profile, e.Ticket, e.Attempt, len(e.Responses), dayOf(e.start), dayOf(e.end))
	problems := []string{}
	for _, p := range unreadable {
		problems = append(problems, fmt.Sprintf("unreadable receipt %s", p))
	}
	known := map[string]bool{}
	for _, id := range e.Responses {
		known[id] = true
	}
	accepted := 0
	for _, id := range e.Responses {
		rows := byResponse[id]
		if len(rows) == 0 {
			problems = append(problems, fmt.Sprintf("missing: no receipt names %s for this session", id))
			continue
		}
		var good *receipt
		ambiguous := false
		for _, row := range rows {
			why := okRow(e, row)
			if len(why) > 0 {
				problems = append(problems, fmt.Sprintf("%s: %s (%s)", why[0], id, row.path))
				continue
			}
			if good == nil {
				good = row
				continue
			}
			if sameRow(good, row) {
				fmt.Fprintf(out, "note: %s is held twice (day folder and flat name); counted once\n", id)
				continue
			}
			ambiguous = true
			problems = append(problems, fmt.Sprintf("ambiguous: %s has disagreeing rows at %s and %s",
				id, good.path, row.path))
		}
		if good != nil && !ambiguous {
			accepted++
			binding := "ticket bound outside the row (joined by exact session and response)"
			if good.Task != nil {
				binding = fmt.Sprintf("row task=%q attempt=%d", *good.Task, good.Attempt)
			}
			fmt.Fprintf(out, "receipt: %s estimate=%.6f %s\n", id, *good.Usage.EstimatedCost, binding)
		}
	}
	for id := range byResponse {
		if !known[id] {
			problems = append(problems, fmt.Sprintf("ambiguous: %s names this session but is not in the event's responses", id))
		}
	}

	consumed := map[string]bool{}
	for _, id := range e.SpendDecision.ConsumedResponseIDs {
		consumed[id] = true
	}
	switch {
	case !e.SpendDecision.Accepted:
		problems = append(problems, "unverified: the spend decision did not accept this review")
	case !e.decided.After(e.start):
		problems = append(problems, "unverified: the spend decision predates the launch window")
	}
	for _, id := range e.Responses {
		if rows := byResponse[id]; len(rows) > 0 && !consumed[id] {
			problems = append(problems, fmt.Sprintf("unverified: the spend decision consumed no claim about %s", id))
		}
	}
	for _, id := range e.Responses {
		for _, row := range byResponse[id] {
			if !row.when.IsZero() && row.when.After(e.decided) {
				problems = append(problems, fmt.Sprintf("unverified: %s is stamped after the spend decision", id))
			}
		}
	}

	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(out, "FAIL: %s\n", p)
		}
		fmt.Fprintf(out, "verdict: NOT PROVEN (review=%s)\n", e.ReviewVerdict)
		return 1
	}
	if accepted != len(e.Responses) {
		fmt.Fprintf(out, "FAIL: %d of %d responses accounted\n", accepted, len(e.Responses))
		return 1
	}
	fmt.Fprintf(out, "association: proven — the spend decision consumed all %d response IDs (%s) and accepted\n",
		len(e.Responses), e.SpendDecision.DecisionUTC)
	fmt.Fprintf(out, "OK: every response of the event's session has a complete priceable receipt before the accepted decision (review=%s)\n",
		e.ReviewVerdict)
	return 0
}

// okRow is why this row may not account for spend, empty when it may: the
// store's own schema and completeness, this profile, a stamp inside the
// launch window, a real token count, a positive estimate (never a fabricated
// zero), and a ticket tag that cannot contradict the event's own.
func okRow(e *event, row *receipt) []string {
	var why []string
	add := func(s string) { why = append(why, s) }
	if row.Schema != 1 || !row.Complete {
		add("incomplete")
	}
	if row.Profile != e.Profile {
		add(fmt.Sprintf("wrong profile %q", row.Profile))
	}
	if row.when.IsZero() {
		add("unstamped")
	} else if row.when.Before(e.start) || row.when.After(e.end) {
		add("stale: stamped outside the launch window")
	}
	if row.Usage.InputTokens <= 0 || row.Usage.OutputTokens <= 0 {
		add("no positive token count")
	}
	if row.Usage.EstimatedCost == nil || *row.Usage.EstimatedCost <= 0 {
		add("unpriceable: no positive estimate")
	}
	if e.Ticket != "" && row.Task != nil && *row.Task != e.Ticket {
		add(fmt.Sprintf("row task %q contradicts the event ticket", *row.Task))
	}
	if e.Attempt > 0 && row.Attempt > 0 && row.Attempt != e.Attempt {
		add(fmt.Sprintf("row attempt %d contradicts the event attempt", row.Attempt))
	}
	return why
}

// sameRow tells the store's one duplicate — the same response held under its
// day folder and its flat name — from two rows that disagree about it.
func sameRow(a, b *receipt) bool {
	if a.Profile != b.Profile || a.Timestamp != b.Timestamp ||
		a.Complete != b.Complete || a.Attempt != b.Attempt ||
		a.Usage.InputTokens != b.Usage.InputTokens || a.Usage.OutputTokens != b.Usage.OutputTokens {
		return false
	}
	if (a.Task == nil) != (b.Task == nil) || (a.Task != nil && *a.Task != *b.Task) {
		return false
	}
	ae, be := -1.0, -1.0
	if a.Usage.EstimatedCost != nil {
		ae = *a.Usage.EstimatedCost
	}
	if b.Usage.EstimatedCost != nil {
		be = *b.Usage.EstimatedCost
	}
	return ae == be
}

func main() {
	eventPath := flag.String("event", "", "path to the sanitized event JSON of one ordinary scheduled screener")
	flag.Parse()
	if *eventPath == "" {
		fmt.Fprintln(os.Stderr, "usage: check-screener-receipt --event <path>")
		os.Exit(2)
	}
	e, err := loadEvent(*eventPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "event: %v\n", err)
		os.Exit(2)
	}
	os.Exit(check(e, filepath.Join(paths.StateDir(), "usage"), os.Stdout))
}
