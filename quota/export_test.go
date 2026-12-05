package quota

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

func exportReceiptJSON(id, stamp string, usage string) string {
	return `{"schema":1,"response_id":"` + id + `","response_model":"claude-opus-5-5","timestamp":"` + stamp +
		`","profile":"ledger","complete":true,"usage":` + usage + `}`
}

func exportOnce(t *testing.T, store, output string) (exportStats, error) {
	t.Helper()
	t.Setenv("TZ", "UTC")
	return runExport(store, output, time.Time{})
}

// The export counts and prices a turn the way quota's month read does: the
// same identity spelling, the same pricing rule. A response the store holds
// twice is one turn in both.
func TestExportCountsAResponseTheWayQuotaDoes(t *testing.T) {
	tmp := t.TempDir()
	store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
	row := exportReceiptJSON("r1", "2026-10-16T01:00:00Z", `{"input_tokens":5,"cost":1.5}`)
	writeSpendFixture(t, filepath.Join(store, "2026-10-16", "a.json"), row)
	writeSpendFixture(t, filepath.Join(store, "b.json"), row) // the same response under a flat name

	stats, err := exportOnce(t, store, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Rows != 1 || stats.GatewayRows != 1 || stats.USD != 1.5 {
		t.Fatalf("stats = %+v", stats)
	}
	// quota's key for the row is the first half of the export's requestId.
	q := decodeRow([]byte(row))
	sum := sha256.Sum256([]byte(util.ResponseKey("r1", "2026-10-16T01:00:00Z", "")))
	if q == nil || q.Key != hex.EncodeToString(sum[:16]) || q.Cost != 1.5 || q.Estimated {
		t.Fatalf("quota row = %+v", q)
	}
	day, err := os.ReadFile(filepath.Join(out, "projects", "ledger", "2026-10-16.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct{ RequestID string }
	if err := json.Unmarshal(day, &rec); err != nil || rec.RequestID != hex.EncodeToString(sum[:]) {
		t.Fatalf("record = %s (%v)", day, err)
	}
}

func TestExportKeepsFirstTurnCopyAndNamesEveryDamagedFile(t *testing.T) {
	const day = "2026-10-16"
	const bad = day + "/a.json: skipped, damaged cost: cost is not a number"
	const negative = "b.json: skipped, damaged cost: cost is negative"
	for _, tc := range []struct {
		name, first, second string
		good                bool
		rows, unpriced      int
		usd                 float64
		warnings            []string
	}{
		{"damaged first alone", `"oops"`, `4`, false, 0, 1, 0, []string{bad}},
		{"damaged first beside a good turn", `"oops"`, `4`, true, 1, 1, 3, []string{bad}},
		{"priced first", `2`, `-1`, false, 1, 0, 2, []string{negative}},
		{"two damaged copies", `"oops"`, `-1`, true, 1, 1, 3, []string{bad, negative}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useClock(t, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
			tmp := t.TempDir()
			t.Setenv("HOME", tmp)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
			t.Setenv("XDG_STATE_HOME", tmp)
			t.Setenv("CCMORPH_STATE_DIR", "")
			store, out := filepath.Join(tmp, "ccmorph", "usage"), filepath.Join(tmp, "out")
			stamp := day + "T01:00:00Z"
			writeSpendFixture(t, filepath.Join(store, day, "a.json"), exportReceiptJSON("r1", stamp, `{"input_tokens":5,"cost":`+tc.first+`}`))
			writeSpendFixture(t, filepath.Join(store, "b.json"), exportReceiptJSON("r1", stamp, `{"input_tokens":5,"cost":`+tc.second+`}`))
			if tc.good {
				writeSpendFixture(t, filepath.Join(store, day, "c.json"), exportReceiptJSON("r2", stamp, `{"input_tokens":5,"cost":3}`))
			}

			stats, err := exportOnce(t, store, out)
			if err != nil || stats.Rows != tc.rows || stats.GatewayRows != tc.rows || stats.Unpriced != tc.unpriced || stats.USD != tc.usd {
				t.Fatalf("export counts = %+v, err = %v", stats, err)
			}
			if got, want := strings.Join(stats.Diagnostics, "\n"), strings.Join(tc.warnings, "\n"); got != want {
				t.Fatalf("diagnostics = %q, want %q", got, want)
			}
			if tc.rows == 0 {
				var stdout, stderr bytes.Buffer
				if rc := ExportMain([]string{"--source", store, "--output", out}, &stdout, &stderr); rc != 1 {
					t.Fatalf("damage-only export returned %d: %s\n%s", rc, &stdout, &stderr)
				}
				if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("a failed no-write run left an output directory: %v", err)
				}
			}
			tallyMemo.key = ""
			s := spendEntry("ledger", "").Spend
			if s == nil || s.MonthTurns != tc.rows+tc.unpriced || s.UnpricedTurns != tc.unpriced || s.MonthUSD != tc.usd {
				t.Fatalf("quota spend = %+v; export counts = %+v", s, stats)
			}
		})
	}
}

// One pricing rule: a damaged billed cost falls through to a billable estimate
// in quota and in the export alike; a price that is there and unusable, with no
// other to fall to, is unpriced; no price at all is left for ccusage.
func TestExportPricesATurnByQuotasRule(t *testing.T) {
	for _, tc := range []struct {
		name, usage                  string
		gateway, estimate, list, bad int
	}{
		{"billed", `{"cost":2}`, 1, 0, 0, 0},
		{"estimated", `{"estimated_cost":0.5}`, 0, 1, 0, 0},
		{"billed over estimated", `{"cost":2,"estimated_cost":0.5}`, 1, 0, 0, 0},
		{"damaged cost, billable estimate", `{"cost":-1,"estimated_cost":0.5}`, 0, 1, 0, 0},
		{"damaged cost alone", `{"cost":"12.50"}`, 0, 0, 0, 1},
		{"damaged estimate alone", `{"estimated_cost":1e14}`, 0, 0, 0, 1},
		{"no price", `{"input_tokens":3}`, 0, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			store := filepath.Join(tmp, "usage")
			writeSpendFixture(t, filepath.Join(store, "a.json"), exportReceiptJSON("r", "2026-10-16T01:00:00Z", tc.usage))
			stats, err := exportOnce(t, store, filepath.Join(tmp, "out"))
			if err != nil {
				t.Fatal(err)
			}
			if stats.GatewayRows != tc.gateway || stats.EstimatedRows != tc.estimate || stats.ListRows != tc.list || stats.Unpriced != tc.bad {
				t.Fatalf("stats = %+v", stats)
			}
			// One parse, one pricing rule: quota reads every case here, and
			// prices the row exactly as the export classifies it (#1214 —
			// the damaged rows used to slip past this check as nil).
			q := decodeRow([]byte(exportReceiptJSON("r", "2026-10-16T01:00:00Z", tc.usage)))
			if q == nil {
				t.Fatalf("quota read no row where the export counted %+v", stats)
			}
			if q.Priced != (tc.gateway+tc.estimate == 1) || q.Estimated != (tc.estimate == 1) {
				t.Fatalf("quota priced %+v, export %+v", q, stats)
			}
		})
	}
}

// A bare NaN token is a damaged price, counted unpriced, never left for ccusage.
func TestExportCountsANonFiniteCostUnpriced(t *testing.T) {
	tmp := t.TempDir()
	store := filepath.Join(tmp, "usage")
	writeSpendFixture(t, filepath.Join(store, "a.json"), exportReceiptJSON("r", "2026-10-16T01:00:00Z", `{"cost":NaN}`))
	stats, err := exportOnce(t, store, filepath.Join(tmp, "out"))
	if err != nil || stats.Unpriced != 1 || stats.Rows != 0 {
		t.Fatalf("stats = %+v, err = %v", stats, err)
	}
}

// A row the shared parse refuses is named with its fixed reason, counted apart
// from every other skip, and left: it neither stops the store's export nor
// passes silently (#1214). The valid turn publishes with its exact cost.
func TestExportSkipsAndNamesAMalformedReceipt(t *testing.T) {
	tmp := t.TempDir()
	store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
	writeSpendFixture(t, filepath.Join(store, "2026-10-16", "a.json"),
		exportReceiptJSON("a", "2026-10-16T01:00:00Z", `{"cost":2}`))
	writeSpendFixture(t, filepath.Join(store, "2026-10-16", "b.json"),
		`{"response_id":"b","response_model":"claude-opus-5-5","timestamp":"2026-10-16T02:00:00Z","complete":true,"usage":{"cost":7}}`)

	stats, err := exportOnce(t, store, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Rows != 1 || stats.Malformed != 1 || stats.Damage != "" {
		t.Fatalf("stats = %+v", stats)
	}
	want := "2026-10-16/b.json: skipped, malformed receipt: schema is missing"
	if len(stats.Diagnostics) != 1 || stats.Diagnostics[0] != want {
		t.Fatalf("diagnostics = %q, want [%s]", stats.Diagnostics, want)
	}
	body, err := os.ReadFile(filepath.Join(out, "projects", "ledger", "2026-10-16.jsonl"))
	if err != nil || strings.Count(string(body), "\n") != 1 || !strings.Contains(string(body), `"costUSD":2`) {
		t.Fatalf("published day = %s (%v)", body, err)
	}
}

// Damage alone leaves nothing exportable: the run names the damage, fails, and
// writes nothing — the destination of a fresh run stays absent, and a prior
// export (see the usage-export suite) keeps its day files and config whole.
func TestExportDamageAloneWritesNothing(t *testing.T) {
	tmp := t.TempDir()
	store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
	writeSpendFixture(t, filepath.Join(store, "a.json"),
		`{"response_id":"a","timestamp":"2026-10-16T01:00:00Z","complete":true,"usage":{}}`)

	stats, err := exportOnce(t, store, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Rows != 0 || stats.Damage != "damage left no turn to export (1 malformed receipt)" {
		t.Fatalf("stats = %+v", stats)
	}
	for _, path := range []string{out + "/ccusage.json", out + "/projects"} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a failed no-write run left %s behind (%v)", path, err)
		}
	}
}

// A turn the store carries with no usable response id is still a turn: both
// names one move left behind are one record, keyed by the row's own accounting
// hashed to the width the export has always written, and the record verifies
// with its real model, source, cost and use (#536, #1214).
func TestExportCountsAnIdlessTurnByItsOwnAccounting(t *testing.T) {
	tmp := t.TempDir()
	store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
	row := `{"schema":1,"response_model":"claude-opus-5-5","timestamp":"2026-10-16T01:00:00Z",` +
		`"profile":"ledger","complete":true,"usage":{"input_tokens":5,"cost":1.5}}`
	writeSpendFixture(t, filepath.Join(store, "2026-10-16", "a.json"), row)
	writeSpendFixture(t, filepath.Join(store, "b.json"), row) // the same turn under a flat name

	stats, err := exportOnce(t, store, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Rows != 1 || stats.GatewayRows != 1 || stats.USD != 1.5 {
		t.Fatalf("stats = %+v", stats)
	}
	body, err := os.ReadFile(filepath.Join(out, "projects", "ledger", "2026-10-16.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		RequestID string        `json:"requestId"`
		Message   exportMessage `json:"message"`
		Meta      exportMeta    `json:"ccmorph"`
		CostUSD   *float64      `json:"costUSD"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &rec); err != nil {
		t.Fatalf("record = %s (%v)", body, err)
	}
	if rec.Message.Model != "claude-opus-5-5" || rec.Meta.CostSource != "gateway" ||
		rec.CostUSD == nil || *rec.CostUSD != 1.5 || rec.Message.Usage.Input != "5" {
		t.Fatalf("record = %+v", rec)
	}
	if len(rec.RequestID) != 64 {
		t.Fatalf("requestId = %q, want a 64-hex key", rec.RequestID)
	}
	p := parseReceipt([]byte(row))
	if p.Reason != "" || p.Incomplete {
		t.Fatalf("the shared parse refused its own fixture: %q", p.Reason)
	}
	if sum := sha256.Sum256([]byte(p.key())); rec.RequestID != hex.EncodeToString(sum[:]) {
		t.Fatalf("requestId = %q, want %x", rec.RequestID, sum)
	}
}

// The bound a cost is refused at is quota's, which is the shim writer's.
func TestExportCostLimitIsTheWritersLimit(t *testing.T) {
	if costLimit != float64(1<<53)/100 {
		t.Fatalf("costLimit = %v", costLimit)
	}
}

// A day another run wrote between this run's listing of its own days and its
// reconciliation is that run's snapshot, never removed; a day it removed first
// is already the wanted state and the run still finishes (#246).
func TestExportNeverUndoesAnotherRunsDay(t *testing.T) {
	for _, overlap := range []string{"rewritten", "removed"} {
		t.Run(overlap, func(t *testing.T) {
			tmp := t.TempDir()
			store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
			writeSpendFixture(t, filepath.Join(store, "a.json"), exportReceiptJSON("a", "2026-10-15T01:00:00Z", `{"cost":1}`))
			stale := filepath.Join(out, "projects", "ccmorph-ledger", "2026-10-16.jsonl")
			writeSpendFixture(t, stale, "previous export\n")
			old := time.Date(2026, 10, 17, 3, 0, 0, 0, time.UTC)
			if err := os.Chtimes(stale, old, old); err != nil {
				t.Fatal(err)
			}
			raced := 0
			exportHook = func(step string) {
				if step != "listed" || raced > 0 {
					return
				}
				raced++
				if overlap == "removed" {
					os.Remove(stale)
					return
				}
				os.WriteFile(stale, []byte("the other run's export\n"), 0o600)
				later := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
				os.Chtimes(stale, later, later)
			}
			t.Cleanup(func() { exportHook = nil })

			stats, err := exportOnce(t, store, out)
			if err != nil || raced != 1 || stats.Rows != 1 {
				t.Fatalf("stats = %+v, err = %v, raced = %d", stats, err, raced)
			}
			got, rerr := os.ReadFile(stale)
			if overlap == "rewritten" && string(got) != "the other run's export\n" {
				t.Fatalf("the other run's day was undone: %q (%v)", got, rerr)
			}
			if overlap == "removed" && !errors.Is(rerr, fs.ErrNotExist) {
				t.Fatalf("the removed day is back: %q", got)
			}
			if _, err := os.Stat(filepath.Join(out, "ccusage.json")); err != nil {
				t.Fatal("the run did not finish: ", err)
			}
		})
	}
}

// Whatever file a run finds missing or unreadable, the last word names the path
// and what is wrong with it, never an errno spelling (#647).
func TestExportTellsAnOSErrorPlainly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&fs.PathError{Op: "open", Path: "/s/2026-10-16", Err: syscall.ENOENT}, "/s/2026-10-16 is missing"},
		{&fs.PathError{Op: "open", Path: "/s/2026-10-16", Err: syscall.EACCES}, "/s/2026-10-16: Permission denied"},
		{&os.LinkError{Op: "rename", Old: "/o/.usage-1", New: "/o/ccusage.json", Err: syscall.EISDIR},
			"/o/.usage-1 -> /o/ccusage.json: Is a directory"},
	} {
		if got := exportPlain(tc.err); got != tc.want || strings.Contains(got, "errno") {
			t.Errorf("exportPlain = %q, want %q", got, tc.want)
		}
	}
}

func TestExportMainRefusals(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for _, tc := range []struct {
		name string
		args []string
		code int
		err  string
	}{
		{"no output", nil, 2, "--output"},
		{"bad date", []string{"--output", t.TempDir(), "--since", "2026111"}, 1, "YYYYMMDD"},
		{"missing source", []string{"--output", t.TempDir(), "--source", "/nonexistent-usage-store"}, 1, "no receipts folder at /nonexistent-usage-store"},
	} {
		var out, errb bytes.Buffer
		if code := ExportMain(tc.args, &out, &errb); code != tc.code || !strings.Contains(errb.String(), tc.err) {
			t.Errorf("%s: code %d, stderr %q", tc.name, code, errb.String())
		}
	}
	var out bytes.Buffer
	if code := ExportMain([]string{"--help"}, &out, &bytes.Buffer{}); code != 0 || !strings.Contains(out.String(), "CLAUDE_CONFIG_DIR=ROOT ccusage claude daily") {
		t.Errorf("help: code %d", code)
	}
}
