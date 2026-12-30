package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	for _, bad := range []string{"1e3", "+5", "1_0", "0.0", "-1", "NaN", "Inf", "", "abc"} {
		if rc := l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", bad}); rc == 0 {
			t.Fatalf("set %q unexpectedly succeeded", bad)
		}
	}

	// Set plain positive decimals. The final value feeds the readback checks.
	for _, valid := range []string{"5", "12.50", "0.25"} {
		out, rc = captureStdout(t, func() int { return l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", valid}) })
		if rc != 0 || strings.TrimSpace(out) != valid {
			t.Fatalf("set %q: rc=%d out=%q", valid, rc, out)
		}
	}

	// Read back via get and get --json.
	out, rc = captureStdout(t, func() int { return l.verbs().getSet("get", []string{"p1", "monthly_budget_usd"}) })
	if rc != 0 || strings.TrimSpace(out) != "0.25" {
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
	if doc["monthly_budget_usd"] != "0.25" {
		t.Fatalf("get --json monthly_budget_usd = %v, want 0.25", doc["monthly_budget_usd"])
	}

	// Literal 0 clears the cap; it is not persisted as an amount.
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

func TestSetRepairsOnlyTheInvalidMonthlyBudget(t *testing.T) {
	t.Setenv("CCMORPH_CONTEXT_LOCKED", "p1")
	for _, tc := range []struct {
		name, extra string
		wantRC      int
	}{
		{"budget", "", 0},
		{"unrelated error", "effort=invalid\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := "type=sub\nemail=fixture@example.test\nmonthly_budget_usd=1e3\n" + tc.extra
			l := storeTestLauncher(t, "p1", conf, `{"env":{}}`)
			path := filepath.Join(l.dir, "p1.conf")
			if rc := l.verbs().getSet("set", []string{"p1", "monthly_budget_usd", "12.50"}); rc != tc.wantRC {
				t.Fatalf("set: rc=%d, want %d", rc, tc.wantRC)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRC == 0 && !strings.Contains(string(got), "monthly_budget_usd=12.50\n") {
				t.Fatalf("budget was not repaired: %s", got)
			}
			if tc.wantRC != 0 && string(got) != conf {
				t.Fatalf("refused set changed the profile: %s", got)
			}
		})
	}
}
