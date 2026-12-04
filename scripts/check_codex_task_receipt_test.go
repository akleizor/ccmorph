package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// storeRoot is an isolated state root whose usage store exists.
func storeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ccmorph", "usage"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// receiptRow is one stored receipt; mutate changes a copy of the fixture.
func rowFixture(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	row := map[string]any{
		"schema": 1, "profile": "codex", "response_id": "resp_fixture",
		"task": "issue-1205", "session": "native-session-1", "attempt": 2,
		"complete": true, "timestamp": "2026-11-05T10:00:00+00:00",
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 25, "estimated_cost": 0.00069},
	}
	if mutate != nil {
		mutate(row)
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeDay(t *testing.T, root, day, name string, data []byte) {
	t.Helper()
	dir := filepath.Join(root, "ccmorph", "usage", day)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeArchive publishes one archived day: the rows' bytes and the hash-bound
// index ReadUsageArchive verifies.
func writeArchive(t *testing.T, root, day, name string, data []byte) {
	t.Helper()
	base := filepath.Join(root, "ccmorph", "usage")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	blob := append(append([]byte{}, data...), '\n')
	sum := sha256.Sum256(blob)
	meta, err := json.Marshal(map[string]any{
		"v": 1, "sha256": hex.EncodeToString(sum[:]),
		"files": []map[string]any{{"name": name, "mtime_ns": 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, day+".jsonl"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, day+".jsonl.idx"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
}

func baseArgs() []string {
	return []string{"--task", "issue-1205", "--session", "native-session-1", "--attempt", "2",
		"--from", "2026-11-05", "--to", "2026-11-05"}
}

func runCheck(t *testing.T, root string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", root)
	var out, errw bytes.Buffer
	code := run(args, &out, &errw)
	return code, out.String(), errw.String()
}

func TestCheckCodexTaskReceiptFindsADayRow(t *testing.T) {
	root := storeRoot(t)
	writeDay(t, root, "2026-11-05", "row.json", rowFixture(t, nil))
	code, out, errw := runCheck(t, root, baseArgs()...)
	if code != exitFound {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errw)
	}
	for _, want := range []string{"task=issue-1205", "attempt=2", "session=native-session-1",
		"response_id=resp_fixture", "timestamp=2026-11-05T10:00:00+00:00", "joinable",
		"does not prove any gate accepted the answer"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout %q does not name %q", out, want)
		}
	}
	// Only correlation metadata: never the receipt's numbers or its JSON.
	for _, unwanted := range []string{"estimated_cost", "input_tokens", `"usage"`, `"schema"`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("stdout %q carries the receipt's body (%q)", out, unwanted)
		}
	}
}

func TestCheckCodexTaskReceiptFindsAnArchivedDayRow(t *testing.T) {
	root := storeRoot(t)
	writeArchive(t, root, "2026-11-05", "row.json", rowFixture(t, nil))
	code, out, errw := runCheck(t, root, baseArgs()...)
	if code != exitFound || !strings.Contains(out, "response_id=resp_fixture") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errw)
	}
}

func TestCheckCodexTaskReceiptFindsTheCurrentDay(t *testing.T) {
	root := storeRoot(t)
	now := time.Now().UTC()
	day := now.Format(paths.DayLayout)
	row := rowFixture(t, func(r map[string]any) {
		r["timestamp"] = now.Format("2006-01-02T15:04:05+00:00")
	})
	writeDay(t, root, day, "row.json", row)
	code, out, errw := runCheck(t, root,
		"--task", "issue-1205", "--session", "native-session-1", "--attempt", "2",
		"--from", day, "--to", day)
	if code != exitFound || !strings.Contains(out, "joinable") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errw)
	}
}

func TestCheckCodexTaskReceiptFindsAnOvernightRow(t *testing.T) {
	for _, tc := range []struct {
		name, day, stamp string
	}{
		{"the first day's last minute", "2026-11-05", "2026-11-05T23:59:59+00:00"},
		{"the second day's first minute", "2026-11-06", "2026-11-06T00:00:01+00:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := storeRoot(t)
			row := rowFixture(t, func(r map[string]any) { r["timestamp"] = tc.stamp })
			writeDay(t, root, tc.day, "row.json", row)
			code, out, errw := runCheck(t, root,
				"--task", "issue-1205", "--session", "native-session-1", "--attempt", "2",
				"--from", "2026-11-05", "--to", "2026-11-06")
			if code != exitFound || !strings.Contains(out, "joinable") {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errw)
			}
		})
	}
}

func TestCheckCodexTaskReceiptRejectsWhatCannotJoin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"another task", func(r map[string]any) { r["task"] = "issue-other" }},
		{"a missing task", func(r map[string]any) { delete(r, "task") }},
		{"a null task", func(r map[string]any) { r["task"] = nil }},
		{"another session", func(r map[string]any) { r["session"] = "other-session" }},
		{"a missing session", func(r map[string]any) { delete(r, "session") }},
		{"another attempt", func(r map[string]any) { r["attempt"] = 3 }},
		{"a missing attempt", func(r map[string]any) { delete(r, "attempt") }},
		{"an incomplete row", func(r map[string]any) { r["complete"] = false }},
		{"an unpriced row", func(r map[string]any) { delete(r["usage"].(map[string]any), "estimated_cost") }},
		{"a zero estimate", func(r map[string]any) { r["usage"].(map[string]any)["estimated_cost"] = 0 }},
		{"a string estimate", func(r map[string]any) { r["usage"].(map[string]any)["estimated_cost"] = "0.1" }},
		{"a missing usage", func(r map[string]any) { delete(r, "usage") }},
		{"another schema", func(r map[string]any) { r["schema"] = 2 }},
		{"another profile", func(r map[string]any) { r["profile"] = "sub" }},
		{"an empty response id", func(r map[string]any) { r["response_id"] = "" }},
		{"a stamp before the window", func(r map[string]any) { r["timestamp"] = "2026-11-04T23:59:59+00:00" }},
		{"a stamp after the window", func(r map[string]any) { r["timestamp"] = "2026-11-06T00:00:01+00:00" }},
		{"an unparsable stamp", func(r map[string]any) { r["timestamp"] = "yesterday" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := storeRoot(t)
			writeDay(t, root, "2026-11-05", "row.json", rowFixture(t, tc.mutate))
			code, out, errw := runCheck(t, root, baseArgs()...)
			if code != exitMissing || !strings.Contains(out, "no joinable") {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errw)
			}
		})
	}
}

// The check must read the store without writing to it: not even the shared
// lock file may be created. The plan's proof command runs against a state a
// person or another tool owns, and publishing anything -- a lock included --
// makes the check a writer.
func TestCheckCodexTaskReceiptLeavesTheStoreUntouched(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed bool
		want int
	}{
		{"an empty store", false, exitMissing},
		{"a store holding the receipt", true, exitFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := storeRoot(t)
			if tc.seed {
				writeDay(t, root, "2026-11-05", "row.json", rowFixture(t, nil))
			}
			base := filepath.Join(root, "ccmorph", "usage")
			before := snapshotStore(t, base)
			code, _, errw := runCheck(t, root, baseArgs()...)
			if code != tc.want {
				t.Fatalf("code %d, want %d; stderr %q", code, tc.want, errw)
			}
			after := snapshotStore(t, base)
			if !slices.Equal(before, after) {
				t.Fatalf("the check wrote to the store:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// snapshotStore names every entry under dir with its size, mode and mtime: a
// read leaves all three alone, a created lock or rewritten row moves one.
func snapshotStore(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		out = append(out, path+" "+info.Mode().String()+" "+strconv.FormatInt(info.Size(), 10)+
			" "+strconv.FormatInt(info.ModTime().UnixNano(), 10))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestCheckCodexTaskReceiptRefusesABusyStore(t *testing.T) {
	root := storeRoot(t)
	base := filepath.Join(root, "ccmorph", "usage")
	f, err := os.OpenFile(filepath.Join(base, ".move.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	code, _, errw := runCheck(t, root, baseArgs()...)
	if code != exitBusy || !strings.Contains(errw, "busy") {
		t.Fatalf("code %d, stderr %q", code, errw)
	}
}

func TestCheckCodexTaskReceiptNamesAnUnreadableStore(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ccmorph"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ccmorph", "usage"), []byte("not a store"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errw := runCheck(t, root, baseArgs()...)
	if code != exitMissing || !strings.Contains(errw, "cannot read the usage store") {
		t.Fatalf("code %d, stderr %q", code, errw)
	}
}

func TestCheckCodexTaskReceiptRefusesBadArguments(t *testing.T) {
	root := storeRoot(t)
	valid := baseArgs()
	argsWithout := func(flag string) []string {
		var out []string
		for i := 0; i < len(valid); i += 2 {
			if valid[i] != flag {
				out = append(out, valid[i], valid[i+1])
			}
		}
		return out
	}
	replace := func(flag, value string) []string {
		out := append([]string{}, valid...)
		for i := 0; i < len(out); i += 2 {
			if out[i] == flag {
				out[i+1] = value
			}
		}
		return out
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no task", argsWithout("--task")},
		{"no session", argsWithout("--session")},
		{"no attempt", argsWithout("--attempt")},
		{"no from", argsWithout("--from")},
		{"no to", argsWithout("--to")},
		{"an invalid task", replace("--task", "a/b")},
		{"an invalid session", replace("--session", "a b")},
		{"a non-numeric attempt", replace("--attempt", "x")},
		{"a zero attempt", replace("--attempt", "0")},
		{"an out-of-range attempt", replace("--attempt", "1000")},
		{"a malformed from day", replace("--from", "2026-13-01")},
		{"a malformed to day", replace("--to", "11/05/2026")},
		{"to before from", replace("--to", "2026-11-04")},
		{"more than two days", replace("--to", "2026-11-07")},
		{"an extra operand", append(append([]string{}, valid...), "extra")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errw := runCheck(t, root, tc.args...)
			if code != exitUsage || errw == "" {
				t.Fatalf("code %d, stderr %q", code, errw)
			}
		})
	}
}

func TestCheckCodexTaskReceiptAcceptsTwoAdjacentDays(t *testing.T) {
	root := storeRoot(t)
	code, _, errw := runCheck(t, root,
		"--task", "issue-1205", "--session", "native-session-1", "--attempt", "2",
		"--from", "2026-11-05", "--to", "2026-11-06")
	// No receipt in the store is a missing row, not a usage error: the window
	// itself was accepted.
	if code != exitMissing {
		t.Fatalf("code %d, stderr %q", code, errw)
	}
}
