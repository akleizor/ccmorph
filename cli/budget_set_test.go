package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGetSetMonthlyBudgetUSD(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "p1")
	l := storeTestLauncher(t, "p1", "type=token\ntoken=tok_test\nmodel=claude-opus-5-5\n", `{"env":{}}`)

	// Initially unset: get exits 0 with empty stdout.
	out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("initial get: rc=%d out=%q", rc, out)
	}

	// Invalid values are refused.
	for _, bad := range []string{"-5", "abc", "NaN"} {
		if rc := l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", bad}); rc == 0 {
			t.Fatalf("set %q unexpectedly succeeded", bad)
		}
	}

	// Set a valid positive cap.
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", "500"}) })
	if rc != 0 || strings.TrimSpace(out) != "500" {
		t.Fatalf("set 500: rc=%d out=%q", rc, out)
	}
	delete(l.cache.confReads, "p1")

	// Read back via get and get --json.
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "500" {
		t.Fatalf("get after set: rc=%d out=%q", rc, out)
	}
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("get", []string{"p1", "--json"}) })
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

	// Clear via 0.
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", "0"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("clear with 0: rc=%d out=%q", rc, out)
	}
	delete(l.cache.confReads, "p1")
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("get after clear: rc=%d out=%q", rc, out)
	}
}
