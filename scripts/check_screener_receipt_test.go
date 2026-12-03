package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

// The fixtures spell the event the way the live check gets it: sanitized
// metadata of one ordinary scheduled screener, filled from the harness's
// spend-decision and landing records — final session, ticket and attempt
// where the harness has them, the exact response IDs, the UTC launch window
// (one case crosses midnight), and the decision with the IDs it consumed.
const (
	session  = "screener-session-fixture"
	profile  = "codex"
	respA    = "msg_alpha"
	respB    = "msg_beta"
	startUTC = "2026-12-04T03:00:00Z"
	endUTC   = "2026-12-04T03:20:00Z"
	stampUTC = "2026-12-04T03:10:00Z"
	decided  = "2026-12-04T03:21:00Z"
)

func rowJSON(t *testing.T, id string, mutate func(map[string]any)) []byte {
	t.Helper()
	row := map[string]any{
		"schema": 1, "response_id": id, "profile": profile, "session": session,
		"task": nil, "attempt": 1, "timestamp": stampUTC, "complete": true,
		"usage": map[string]any{"input_tokens": 11, "output_tokens": 7,
			"cache_read_input_tokens": 0, "estimated_cost": 0.00069},
	}
	if mutate != nil {
		mutate(row)
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newBase(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "ccmorph", "usage")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	return base
}

// putRow stores one row flat, in the named day folder, or in a compacted day's
// archive pair with its folder left unlistable — the three shapes the window
// reader answers from.
func putRow(t *testing.T, base, where, name string, data []byte) {
	t.Helper()
	switch where {
	case "flat":
		if err := os.WriteFile(filepath.Join(base, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	case "day":
		dir := filepath.Join(base, "2026-12-04")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	case "archive":
		dir := filepath.Join(base, "2026-12-04")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Append one row to the day's generation and re-publish the pair. The
		// reader is picky: lines and index entries must be in the same,
		// name-ascending order, and the index hashes the exact bytes.
		archive := dir + ".jsonl"
		body := mustReadOrEmpty(t, archive)
		body = append(body, append(append([]byte{}, data...), '\n')...)
		if err := os.WriteFile(archive, body, 0o600); err != nil {
			t.Fatal(err)
		}
		names := append(archiveNames(t, archive+".idx"), name)
		sort.Strings(names)
		sum := sha256.Sum256(body)
		zero := int64(0)
		entries := make([]map[string]any, 0, len(names))
		for _, n := range names {
			entries = append(entries, map[string]any{"name": n, "mtime_ns": zero})
		}
		idx, err := json.Marshal(map[string]any{"v": 1,
			"sha256": hex.EncodeToString(sum[:]), "files": entries})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive+".idx", idx, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o400); err != nil { // listed no more: the archive answers the day
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown fixture shape %q", where)
	}
}

func mustReadOrEmpty(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return data
}

func archiveNames(t *testing.T, idxPath string) []string {
	t.Helper()
	raw := mustReadOrEmpty(t, idxPath)
	if len(raw) == 0 {
		return nil
	}
	var idx struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &idx); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(idx.Files))
	for _, f := range idx.Files {
		names = append(names, f.Name)
	}
	return names
}

func newEvent(mutate func(*event)) *event {
	e := &event{
		Session: session, Profile: profile, Responses: []string{respA, respB},
		Start: startUTC, End: endUTC, Ticket: "1201", Attempt: 1,
		SpendDecision: spendDecision{Accepted: true,
			ConsumedResponseIDs: []string{respA, respB}, DecisionUTC: decided},
		ReviewVerdict: "pass",
	}
	if mutate != nil {
		mutate(e)
	}
	return e
}

// parse stamps are the same instant as the fixtures' strings; loadEvent needs
// the parsed fields check compares, so tests load through the same path main
// does: a temp file.
func run(t *testing.T, e *event, base string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "event.json")
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadEvent(path)
	if err != nil {
		t.Fatalf("event must load: %v", err)
	}
	var out bytes.Buffer
	code := check(loaded, base, &out)
	return code, out.String()
}

// The positive case in each store shape: every response of the event's exact
// session accounted, the decision's consumed IDs closing the loop.
func TestCheckScreenerReceiptAcceptsEachStoreShape(t *testing.T) {
	for _, where := range []string{"flat", "day", "archive"} {
		t.Run(where, func(t *testing.T) {
			base := newBase(t)
			putRow(t, base, where, "a.json", rowJSON(t, respA, nil))
			putRow(t, base, where, "b.json", rowJSON(t, respB, nil))
			code, out := run(t, newEvent(nil), base)
			if code != 0 {
				t.Fatalf("want 0, got %d:\n%s", code, out)
			}
			for _, want := range []string{"association: proven", "OK:"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

// The overnight screener: its window spans two UTC days and both day folders
// are read.
func TestCheckScreenerReceiptReadsOvernightWindows(t *testing.T) {
	base := newBase(t)
	// respA served before midnight, respB after — stamps inside the window.
	dirA := filepath.Join(base, "2026-12-03")
	dirB := filepath.Join(base, "2026-12-04")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before := rowJSON(t, respA, func(r map[string]any) { r["timestamp"] = "2026-12-03T23:55:00Z" })
	after := rowJSON(t, respB, func(r map[string]any) { r["timestamp"] = "2026-12-04T00:05:00Z" })
	if err := os.WriteFile(filepath.Join(dirA, "a.json"), before, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.json"), after, 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEvent(func(e *event) {
		e.Start, e.End = "2026-12-03T23:50:00Z", "2026-12-04T00:20:00Z"
		e.SpendDecision.DecisionUTC = "2026-12-04T00:21:00Z"
	})
	code, out := run(t, e, base)
	if code != 0 {
		t.Fatalf("overnight window must account both days, got %d:\n%s", code, out)
	}
}

// A row of another session, an incomplete row, an unpriceable row and a stale
// row never stand in for the run; each still fails closed.
func TestCheckScreenerReceiptRefusesStandIns(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(map[string]any)
		contains string
	}{
		{"other session", func(r map[string]any) { r["session"] = "99999999-0000-0000-0000-000000000000" }, "missing"},
		{"incomplete", func(r map[string]any) { r["complete"] = false }, "incomplete"},
		{"unpriceable", func(r map[string]any) {
			r["usage"] = map[string]any{"input_tokens": 11, "output_tokens": 7}
		}, "unpriceable"},
		{"stale", func(r map[string]any) { r["timestamp"] = "2026-12-03T10:00:00Z" }, "stale"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newBase(t)
			// respA only ever has the bad row; respB is fine, so the failure
			// names one specific gap rather than an empty store.
			putRow(t, base, "day", "a.json", rowJSON(t, respA, tc.mutate))
			putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
			code, out := run(t, newEvent(nil), base)
			if code != 1 || !strings.Contains(out, tc.contains) {
				t.Fatalf("want refusal naming %q, got %d:\n%s", tc.contains, code, out)
			}
		})
	}
}

// The ticket binds where the row carries it: a row task that contradicts the
// event's ticket is a mismatch, and a row that carries none is reported as
// bound outside the row, not invented.
func TestCheckScreenerReceiptTicketBinding(t *testing.T) {
	t.Run("contradicts", func(t *testing.T) {
		base := newBase(t)
		putRow(t, base, "day", "a.json", rowJSON(t, respA, func(r map[string]any) { r["task"] = "1201" }))
		putRow(t, base, "day", "b.json", rowJSON(t, respB, func(r map[string]any) { r["task"] = "9999" }))
		code, out := run(t, newEvent(nil), base)
		if code != 1 || !strings.Contains(out, "contradicts the event ticket") {
			t.Fatalf("want ticket mismatch, got %d:\n%s", code, out)
		}
	})
	t.Run("outside row", func(t *testing.T) {
		base := newBase(t)
		putRow(t, base, "day", "a.json", rowJSON(t, respA, nil))
		putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
		code, out := run(t, newEvent(nil), base)
		if code != 0 || !strings.Contains(out, "joined by exact session") {
			t.Fatalf("want outside-row binding accepted, got %d:\n%s", code, out)
		}
	})
}

// Without the decision's own claim to have consumed these response IDs the
// association is unverified — reported, never synthesized.
func TestCheckScreenerReceiptReportsUnverifiedAssociation(t *testing.T) {
	base := newBase(t)
	putRow(t, base, "day", "a.json", rowJSON(t, respA, nil))
	putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
	e := newEvent(func(e *event) { e.SpendDecision.ConsumedResponseIDs = nil })
	code, out := run(t, e, base)
	if code != 1 || !strings.Contains(out, "unverified") {
		t.Fatalf("want unverified association, got %d:\n%s", code, out)
	}
	e = newEvent(func(e *event) { e.SpendDecision.Accepted = false })
	code, out = run(t, e, base)
	if code != 1 || !strings.Contains(out, "did not accept") {
		t.Fatalf("want refusal of an unaccepted decision, got %d:\n%s", code, out)
	}
}

// The store's own duplicate — one response under its day folder and its flat
// name — counts once, not twice and not ambiguous.
func TestCheckScreenerReceiptCountsAStoreDuplicateOnce(t *testing.T) {
	base := newBase(t)
	a := rowJSON(t, respA, nil)
	putRow(t, base, "day", "a.json", a)
	putRow(t, base, "flat", "a.json", a)
	putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
	code, out := run(t, newEvent(nil), base)
	if code != 0 || !strings.Contains(out, "counted once") {
		t.Fatalf("want duplicate noted and accepted, got %d:\n%s", code, out)
	}
}

// A busy store answers busy, and a response the event never named that shares
// the session makes the join ambiguous — neither waits, and neither passes.
func TestCheckScreenerReceiptBusyAndAmbiguous(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		base := newBase(t)
		putRow(t, base, "day", "a.json", rowJSON(t, respA, nil))
		putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
		lock, err := paths.UsageStoreLock(base, true)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		code, out := run(t, newEvent(nil), base)
		if code != 3 || !strings.Contains(out, "busy") {
			t.Fatalf("want busy refusal, got %d:\n%s", code, out)
		}
	})
	t.Run("ambiguous extra response", func(t *testing.T) {
		base := newBase(t)
		putRow(t, base, "day", "a.json", rowJSON(t, respA, nil))
		putRow(t, base, "day", "b.json", rowJSON(t, respB, nil))
		putRow(t, base, "day", "c.json", rowJSON(t, "msg_extra", nil))
		code, out := run(t, newEvent(nil), base)
		if code != 1 || !strings.Contains(out, "ambiguous") {
			t.Fatalf("want ambiguity over the extra response, got %d:\n%s", code, out)
		}
	})
}

// An unusable event file is a usage error, never a silent pass.
func TestCheckScreenerReceiptRejectsBadEvents(t *testing.T) {
	dir := t.TempDir()
	bad := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadEvent(p); err == nil {
			t.Errorf("%s must not load", name)
		}
	}
	bad("empty.json", `{"session":"","profile":"p","responses":["x"],"review_verdict":"pass","start":"`+startUTC+`","end":"`+endUTC+`"}`)
	bad("noid.json", `{"session":"s","profile":"p","responses":[],"review_verdict":"pass","start":"`+startUTC+`","end":"`+endUTC+`"}`)
	bad("dup.json", `{"session":"s","profile":"p","responses":["x","x"],"review_verdict":"pass","start":"`+startUTC+`","end":"`+endUTC+`"}`)
	bad("clock.json", fmt.Sprintf(`{"session":"s","profile":"p","responses":["x"],"review_verdict":"pass","start":%q,"end":%q}`, endUTC, startUTC))
	bad("broken.json", `{`)
}
