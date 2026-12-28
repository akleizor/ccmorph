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

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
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
	sum := sha256.Sum256([]byte(wire.ResponseKey("r1", "2026-10-16T01:00:00Z", "")))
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

// The instance records the export writes carry the receipt's per-response
// token buckets, cache reads included: the export is the in-tree reader of
// whether a turn's warm prefix was actually re-read, not just what it cost.
func TestExportCarriesCacheReadIntoTheInstance(t *testing.T) {
	tmp := t.TempDir()
	store, out := filepath.Join(tmp, "usage"), filepath.Join(tmp, "out")
	row := exportReceiptJSON("r1", "2026-10-16T01:00:00Z",
		`{"input_tokens":5,"cache_creation_input_tokens":3,"cache_read_input_tokens":1200,"output_tokens":9,"cost":1.5}`)
	writeSpendFixture(t, filepath.Join(store, "2026-10-16", "a.json"), row)
	if _, err := exportOnce(t, store, out); err != nil {
		t.Fatal(err)
	}
	day, err := os.ReadFile(filepath.Join(out, "projects", "ledger", "2026-10-16.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rec exportRecord
	if err := json.Unmarshal(day, &rec); err != nil {
		t.Fatal(err)
	}
	if got := rec.Message.Usage.CacheRead.String(); got != "1200" {
		t.Fatalf("the exported instance records cache_read %s, want 1200: %s", got, day)
	}
}

func TestTaskSpendUSDPrefilterMatchesExactTaskOnly(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	store := filepath.Join(state, "ccmorph", "usage", "2026-10-16")
	// Matching compact receipt, duplicate response_id, pretty-printed receipt,
	// unicode-escaped task tag, partial superstring ("rebuild"), unrelated task
	// whose response_id embeds "build", and non-finite non-cost field.
	rows := map[string]string{
		"match-compact.json": `{"schema":1,"response_id":"r1","response_model":"claude-opus-5-5","timestamp":"2026-10-16T01:00:00Z","profile":"p","complete":true,"task":"build","usage":{"input_tokens":5,"cost":0.25}}`,
		"match-dup.json":     `{"schema":1,"response_id":"r1","response_model":"claude-opus-5-5","timestamp":"2026-10-16T01:00:00Z","profile":"p","complete":true,"task":"build","usage":{"input_tokens":5,"cost":0.25}}`,
		"match-pretty.json":  `{"schema":1,"response_id":"r2","response_model":"claude-opus-5-5","timestamp":"2026-10-16T02:00:00Z","profile":"p","complete":true,"task": "build","extra":NaN,"usage":{"input_tokens":5,"cost":0.50}}`,
		"match-unicode.json": `{"schema":1,"response_id":"r3","response_model":"claude-opus-5-5","timestamp":"2026-10-16T03:00:00Z","profile":"p","complete":true,"task":"\u0062uild","usage":{"input_tokens":5,"cost":0.10}}`,
		"other-super.json":   `{"schema":1,"response_id":"r4","response_model":"claude-opus-5-5","timestamp":"2026-10-16T04:00:00Z","profile":"p","complete":true,"task":"rebuild","usage":{"input_tokens":5,"cost":9.00}}`,
		"other-needle.json":  `{"schema":1,"response_id":"task-build-id","response_model":"claude-opus-5-5","timestamp":"2026-10-16T05:00:00Z","profile":"p","complete":true,"task":"other","usage":{"input_tokens":5,"cost":8.00}}`,
		"unrelated.json":     `{"schema":1,"response_id":"r6","response_model":"claude-opus-5-5","timestamp":"2026-10-16T06:00:00Z","profile":"p","complete":true,"usage":{"input_tokens":5,"cost":7.00}}`,
	}
	for name, body := range rows {
		writeSpendFixture(t, filepath.Join(store, name), body)
	}
	got, err := TaskSpendUSD("build")
	if err != nil {
		t.Fatalf("TaskSpendUSD: %v", err)
	}
	if got != 0.85 {
		t.Fatalf("TaskSpendUSD(build) = %v, want 0.85", got)
	}
}

func TestTaskSpendUSDPreservesUsageStoreBusySentinel(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	store := filepath.Join(state, "ccmorph", "usage")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := paths.UsageStoreLockWithin(store, true, 10*time.Second)
	if err != nil {
		t.Fatalf("acquire exclusive store lock: %v", err)
	}
	defer lock.Close()

	prevWait := exportLockWait
	exportLockWait = 5 * time.Millisecond
	t.Cleanup(func() { exportLockWait = prevWait })

	_, err = TaskSpendUSD("build")
	if !errors.Is(err, paths.ErrUsageStoreBusy) {
		t.Fatalf("TaskSpendUSD error = %v, want errors.Is(paths.ErrUsageStoreBusy)", err)
	}
	var ef *exportFault
	if !errors.As(err, &ef) || !strings.Contains(ef.Error(), "usage store busy") {
		t.Fatalf("TaskSpendUSD error must retain exportFault message, got %v", err)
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
			// quota prices the same receipt the same way, when it can read it.
			if q := decodeRow([]byte(exportReceiptJSON("r", "2026-10-16T01:00:00Z", tc.usage))); q != nil {
				if q.Priced != (tc.gateway+tc.estimate == 1) || q.Estimated != (tc.estimate == 1) {
					t.Fatalf("quota priced %+v, export %+v", q, stats)
				}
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

// Full-history consumers agree across archives, live rows and flat duplicates,
// without leaving any historical archive in the process memo.
func TestFullHistoryConsumersDoNotMemoizeArchives(t *testing.T) {
	for _, consumer := range []string{"task spend", "export"} {
		t.Run(consumer, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			store := filepath.Join(paths.StateDir(), "usage")
			row := func(id, day, cost string) string {
				return strings.Replace(exportReceiptJSON(id, day+"T01:00:00Z", `{"cost":`+cost+`}`), `"schema":1`, `"schema":1,"task":"build"`, 1)
			}
			a := row("a", "2026-10-15", "0.1")
			b := row("b", "2026-10-16", "0.2")
			archives := []string{
				writeSpendArchive(t, store, "2026-10-15", map[string]string{"a.json": a}),
				writeSpendArchive(t, store, "2026-10-16", map[string]string{"b.json": b}),
			}
			writeSpendFixture(t, filepath.Join(store, "2026-10-16", "c.json"), row("c", "2026-10-16", "0.3"))
			writeSpendFixture(t, filepath.Join(store, "flat.json"), row("d", "2026-10-17", "0.4"))
			writeSpendFixture(t, filepath.Join(store, "duplicate.json"), a)
			oldSettle, oldLoaded := paths.ArchiveSettle, paths.UsageArchiveLoaded
			paths.ArchiveSettle = 0
			loads := map[string]int{}
			paths.UsageArchiveLoaded = func(p string) { loads[p]++ }
			t.Cleanup(func() { paths.ArchiveSettle, paths.UsageArchiveLoaded = oldSettle, oldLoaded })
			if consumer == "task spend" {
				got, err := TaskSpendUSD("build")
				if err != nil || got != 1 {
					t.Fatalf("TaskSpendUSD = %v, %v; want 1", got, err)
				}
			} else {
				out := filepath.Join(state, "out")
				stats, err := exportOnce(t, store, out)
				if err != nil || stats.Rows != 4 || stats.GatewayRows != 4 || stats.USD != 1 {
					t.Fatalf("stats=%+v err=%v", stats, err)
				}
				var records []exportRecord
				files, err := filepath.Glob(filepath.Join(out, "projects", "ledger", "*.jsonl"))
				if err != nil || len(files) != 3 {
					t.Fatalf("files=%v err=%v", files, err)
				}
				for _, file := range files {
					data, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
						var rec exportRecord
						if err := json.Unmarshal(line, &rec); err != nil {
							t.Fatal(err)
						}
						records = append(records, rec)
					}
				}
				if len(records) != 4 {
					t.Fatalf("records = %+v", records)
				}
				for i, want := range []float64{0.1, 0.2, 0.3, 0.4} {
					if records[i].CostUSD == nil || *records[i].CostUSD != want || records[i].SessionID != "build" {
						t.Fatalf("record %d = %+v", i, records[i])
					}
				}
			}
			for _, archive := range archives {
				if loads[archive] != 1 {
					t.Fatalf("initial loads[%s] = %d", archive, loads[archive])
				}
				if rows, err := paths.ReadUsageArchive(archive); err != nil || len(rows) != 1 {
					t.Fatalf("rows=%v err=%v", rows, err)
				}
				if loads[archive] != 2 {
					t.Fatalf("cached read reused scan's memo for %s: loads=%d", archive, loads[archive])
				}
			}
		})
	}
}
