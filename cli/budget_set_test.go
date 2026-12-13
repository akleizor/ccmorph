package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/profile"
)

func TestGetSetMonthlyBudgetUSD(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "p1")
	l := storeTestLauncher(t, "p1", "type=token\ntoken=tok_test\nmodel=claude-opus-5-5\n", `{"env":{}}`)

	// Initially unset: get exits 0 with empty stdout.
	out, rc := captureStdout(t, func() int { return l.getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("initial get: rc=%d out=%q", rc, out)
	}

	// Invalid values are refused — including the forms ParseFloat takes that
	// the profile reader's grammar refuses: one stored raw bricks the conf,
	// which no later read loads again (GH-1378). The reader's grammar is not
	// the whole writer's contract either: it spells values float64 rounds to
	// zero or +Inf, which the budget gate reads as no cap, so those are
	// refused as the store's ParseFloat guard refused them. A refusal leaves
	// the conf exactly as it was, and the profile still reads.
	before, err := os.ReadFile(filepath.Join(l.dir, "p1.conf"))
	if err != nil {
		t.Fatal(err)
	}
	underflow := "0." + strings.Repeat("0", 400) + "1"
	overflow := "1" + strings.Repeat("0", 400)
	for _, bad := range []string{"-5", "abc", "NaN", "1e3", "+5", "0x1p-2", underflow, overflow} {
		if rc := l.getSet("set", []string{"p1", "monthly_budget_usd", bad}); rc == 0 {
			t.Fatalf("set %q unexpectedly succeeded", bad)
		}
		after, err := os.ReadFile(filepath.Join(l.dir, "p1.conf"))
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("set %q changed the conf: %q", bad, after)
		}
		if _, err := profile.Read(l.dir, "p1", false, profile.Defaults(), func(string) {}); err != nil {
			t.Fatalf("profile does not read after the refusal of %q: %v", bad, err)
		}
	}

	// Set a valid positive cap.
	out, rc = captureStdout(t, func() int { return l.getSet("set", []string{"p1", "monthly_budget_usd", "500"}) })
	if rc != 0 || strings.TrimSpace(out) != "500" {
		t.Fatalf("set 500: rc=%d out=%q", rc, out)
	}
	delete(l.confReads, "p1")

	// Read back via get and get --json.
	out, rc = captureStdout(t, func() int { return l.getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "500" {
		t.Fatalf("get after set: rc=%d out=%q", rc, out)
	}
	out, rc = captureStdout(t, func() int { return l.getSet("get", []string{"p1", "--json"}) })
	if rc != 0 {
		t.Fatalf("get --json: rc=%d", rc)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal get --json: %v", err)
	}
	if doc["monthly_budget_usd"] != "500" {
		t.Fatalf("get --json monthly_budget_usd = %v, want 500", doc["monthly_budget_usd"])
	}

	// A small but enforceable decimal is still a cap: the numeric check
	// refuses only the values the gate would read as no cap.
	out, rc = captureStdout(t, func() int { return l.getSet("set", []string{"p1", "monthly_budget_usd", "0.07"}) })
	if rc != 0 || strings.TrimSpace(out) != "0.07" {
		t.Fatalf("set 0.07: rc=%d out=%q", rc, out)
	}

	// Clear via 0.
	out, rc = captureStdout(t, func() int { return l.getSet("set", []string{"p1", "monthly_budget_usd", "0"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("clear with 0: rc=%d out=%q", rc, out)
	}
	delete(l.confReads, "p1")
	out, rc = captureStdout(t, func() int { return l.getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("get after clear: rc=%d out=%q", rc, out)
	}
}

// GH-1378's second face: clearing a conf whose saved monthly_budget_usd the
// reader refuses re-saved through ReadForSave, which checked the empty
// replacement against the grammar and answered "must be a positive number"
// about the value being cleared away — leaving the broken conf in place. The
// clear removes the key, so the conf it leaves holds no budget value to
// refuse: it goes through and repairs the file.
func TestSetBudgetClearOnRefusedValue(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "p1")
	l := storeTestLauncher(t, "p1", "type=token\ntoken=abc\nmonthly_budget_usd=1e3", `{"env":{}}`)
	if _, err := profile.Read(l.dir, "p1", false, profile.Defaults(), func(string) {}); err == nil {
		t.Fatal("setup: the reader accepted a value the grammar refuses")
	}
	var rc int
	out := captureStderr(t, func() {
		rc = l.getSet("set", []string{"p1", "monthly_budget_usd", "none"})
	})
	if rc != 0 {
		t.Fatalf("clear of a refused value: rc=%d, said %q", rc, out)
	}
	after, err := os.ReadFile(filepath.Join(l.dir, "p1.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), "monthly_budget_usd") {
		t.Fatalf("the clear left the key behind: %q", after)
	}
	if _, err := profile.Read(l.dir, "p1", false, profile.Defaults(), func(string) {}); err != nil {
		t.Fatalf("profile does not read after the clear: %v", err)
	}
}

// The same clear on a conf that holds a second refused value reports that
// real problem — the conf the save would leave behind still refuses to read —
// instead of the budget line's misleading "must be a positive number".
func TestSetBudgetClearReportsTheRealProblem(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "p1")
	l := storeTestLauncher(t, "p1", "type=token\ntoken=abc\nmonthly_budget_usd=1e3\neffort=banana", `{"env":{}}`)
	var rc int
	out := captureStderr(t, func() {
		rc = l.getSet("set", []string{"p1", "monthly_budget_usd", "off"})
	})
	if rc == 0 {
		t.Fatal("clear over a second refused value unexpectedly succeeded")
	}
	if strings.Contains(out, "monthly_budget_usd must be a positive number") {
		t.Fatalf("the refusal named the budget line, not the real problem: %q", out)
	}
	if !strings.Contains(out, "effort") {
		t.Fatalf("the refusal did not name the saved effort: %q", out)
	}
}
