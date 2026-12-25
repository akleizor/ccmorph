package router

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestTheLedgerLockHelperHoldsTheLockForTheParent is not a test in the parent:
// the test binary re-runs it as a helper process that takes ledger.lock and
// holds it until the parent closes its stdin.
func TestTheLedgerLockHelperHoldsTheLockForTheParent(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_LEDGER_LOCK") != "1" {
		return
	}
	f, err := os.OpenFile(os.Getenv("CCMORPH_TEST_LEDGER_LOCK_PATH"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		os.Exit(1)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, "locked")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// holdLock starts the helper above and returns once it holds ledger.lock; the
// caller's cleanup closes stdin, which lets the helper exit and release it.
func holdLock(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTheLedgerLockHelperHoldsTheLockForTheParent$")
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_LEDGER_LOCK=1",
		"CCMORPH_TEST_LEDGER_LOCK_PATH="+filepath.Join(routerDir(), "ledger.lock"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("the helper did not take the lock: %q, %v", line, err)
	}
}

func TestASpentBudgetRefusesTheLedgerWriteEvenWhenTheLockIsFree(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() { armLock(time.Time{}) })
	armLock(time.Now().Add(-time.Millisecond))
	ran := false
	if withLock(func() { ran = true }) || ran {
		t.Fatal("kind 16: a spent budget still ran the write under a free lock — checking the budget only when the nonblocking flock fails lets the work outlive the caller's deadline; fix: poll LOCK_EX|LOCK_NB against the same absolute deadline, recheck the budget after every attempt, and refuse even a free lock once it is spent")
	}
	ledgerAppend(Row{"id": "late"})
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("kind 16: a spent budget wrote %d ledger row(s) — the write ran after the deadline the caller stopped waiting at; fix: recheck the absolute deadline before writing and refuse instead of writing past it", len(rows))
	}
}

func TestAHookPathLedgerWriteReturnsWithinTheHooksBudgetWhileAnotherProcessHoldsTheLock(t *testing.T) {
	hookEnv(t, true)
	quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.9}) // a same-profile pick, so the hook reserves
	old := hookBudget
	// PreToolUse's Request.Deadline (16 s in a real hook), kept short for the
	// suite — and kept 100 ms OVER the 500 ms wait this bound exists to catch.
	// A 500 ms sleep inside withLock's loop, placed before its deadline check,
	// ends exactly where a 500 ms budget expires: it waits away its own bound
	// and stays invisible to any bound, the 25 ms one this test replaces
	// included. 100 ms higher, the mutation sleep that straddles the deadline
	// wakes 2×500−600 = 400 ms past it, and the bound sees that.
	hookBudget = 600 * time.Millisecond
	t.Cleanup(func() { hookBudget = old })
	holdLock(t)

	// The allowance over the budget is measured under this run's load, not
	// assumed. The 25 ms it used to grant — "one 10 ms poll plus a scheduler
	// wake-up" — went red under gate load when a single wake-up late from the
	// sleep in withLock passed it while the write was being refused at its
	// deadline exactly as designed (#903). A refusal is owed three measured
	// things: the hook's own reads before its budget clock starts (timed
	// below with the same calls the hook makes, and never its ledger path —
	// timing a whole hook call would forgive the very waits this bound must
	// catch), the budget as this run charges it (the sleep below is of the
	// budget's length, started with the write, so it wakes at the instant the
	// write's last poll wakes and is late exactly as late as the scheduler is
	// right now — a single late wake-up cannot outrun an allowance taken from
	// one), and one more poll. A write that waits any real fraction longer
	// than its budget — the refused implementations waited seconds — lands
	// past the sum however late it is woken, and fails.
	p0 := time.Now()
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	_ = SessionProfile()
	preamble := time.Since(p0)

	returned := make(chan time.Duration, 1)
	wake := time.Now()
	go func() {
		start := time.Now()
		var out bytes.Buffer
		PreToolUse(strings.NewReader(agentCall), &out)
		returned <- time.Since(start)
	}()
	time.Sleep(hookBudget)
	bound := preamble + time.Since(wake) + lockPoll
	var waited time.Duration
	select {
	case waited = <-returned:
	case <-time.After(bound + 10*hookBudget): // only a write that never returns at all lands here
		t.Fatalf("kind 16: a held ledger.lock never released the hook: still inside PreToolUse %v after its budget started (budget %v, bound %v) — a blocking flock waits past the hook's deadline, so the work outlives the caller that stopped waiting; fix: poll LOCK_EX|LOCK_NB inside the route's budget and refuse the write rather than park", time.Since(wake), hookBudget, bound)
	}
	if waited > bound {
		t.Fatalf("kind 16: a held ledger.lock kept the hook past its %v budget (returned after %v, bound %v) — a blocking flock outlives the hook's deadline; fix: poll LOCK_EX|LOCK_NB against the same absolute deadline, recheck it after every attempt, and refuse rather than wait past it", hookBudget, waited, bound)
	}
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("kind 16: a refused write left %d ledger row(s) — a spent budget must not write; fix: recheck the absolute deadline before writing and refuse instead of running the write unprotected", len(rows))
	}
}

func TestALockThatCannotBeOpenedRefusesTheWriteInsteadOfRunningItUnlocked(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(routerDir(), "ledger.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	ran := false
	if withLock(func() { ran = true }) {
		t.Fatal("kind 16: withLock answered success without taking a lock — a lock file that cannot be opened must refuse the write, not run it unprotected past the caller's deadline; fix: treat an unopenable ledger.lock as the same refusal as an expired budget")
	}
	if ran {
		t.Fatal("kind 16: withLock ran its write unlocked — the blocking lock could not be taken safely, so the work escaped the deadline that was supposed to bound it; fix: refuse the write when the lock cannot be acquired inside the absolute deadline")
	}
}

func TestFindAndUpdateLedgerRowHandlesPlainSubstringAndEscapedIDs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ledgerAppend(Row{"id": "other-1", "brief": "mentions job-42 in prose"})
	ledgerAppend(Row{"id": "job-42", "profile": "gw", "model": "m1"})
	ledgerAppend(Row{"id": `esc<a&b>"1`, "profile": "gw", "model": "m2"})

	got := findLedgerRow("job-42")
	if got == nil || got["id"] != "job-42" || got["model"] != "m1" {
		t.Fatalf("findLedgerRow(job-42) = %v, want id=job-42 model=m1", got)
	}
	if !ledgerUpdate("job-42", Row{"outcome": "completed", "exit_code": 0}) {
		t.Fatal("ledgerUpdate(job-42) returned false")
	}
	if esc := findLedgerRow(`esc<a&b>"1`); esc == nil || esc["model"] != "m2" {
		t.Fatalf("findLedgerRow(escaped) = %v, want model=m2", esc)
	}
	if !ledgerUpdate(`esc<a&b>"1`, Row{"outcome": "completed"}) {
		t.Fatal("ledgerUpdate(escaped) returned false")
	}
	rows := readRows(ledgerPath())
	if len(rows) != 3 || rows[0]["outcome"] != nil || rows[1]["outcome"] != "completed" || rows[2]["outcome"] != "completed" {
		t.Fatalf("unexpected ledger rows after updates: %v", rows)
	}
}

func TestMaintainRouterStateCleansOrphanBenchmarkTempFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(routerDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(routerDir(), ".benchmarks-stale")
	fresh := filepath.Join(routerDir(), ".benchmarks-fresh")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-2 * orphanTempAge)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	maintainRouterState()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale .benchmarks-* temp file must be removed, stat err = %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh .benchmarks-* temp file must be kept, stat err = %v", err)
	}
}
