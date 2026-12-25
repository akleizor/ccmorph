package router

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/quota"
)

func writeUnavailableRecordForTest(t *testing.T, key string, until float64, streak int, reason string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(routerDir(), "unavailable"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(unavailablePath(key), unavailableRecord{
		Key: key, Until: until, Streak: streak, Reason: reason,
	}); err != nil {
		t.Fatal(err)
	}
}

func setupSubscriptionQuotaForResponses(t *testing.T, weeklyUsed, fiveUsed float64) (now float64, weeklyReset, fiveReset int64) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	if err := os.WriteFile(filepath.Join(root, "sub.conf"), []byte("type=sub\nmodel=sonnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = nowSec()
	weeklyReset = int64(now) + 7*86400
	fiveReset = int64(now) + 2*3600
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snapshot{
		ReadAt: now,
		Entries: []quota.Entry{{
			Profile: "sub",
			Kind:    "claude",
			Windows: []quota.Window{
				{ID: "7d", Used: &weeklyUsed, ResetsAt: &weeklyReset},
				{ID: "5h", Used: &fiveUsed, ResetsAt: &fiveReset},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return now, weeklyReset, fiveReset
}

func quotaRefusalDecision(profile, model string) Decision {
	return Decision{
		Task: Task{Domain: "code", Tier: "mid", Source: "given"},
		Pick: &Option{Profile: profile, Model: model, Family: "claude", Effort: "medium"},
	}
}

// GH-1786: a live 429 with a higher 7d percentage than 5h (or any partial
// covering windows) must not lock the subscription out until the 7d reset.
// Without a spent covering window the pause is an escalating backoff bounded
// well inside the 5h reset; a spent window still waits for its exact reset.
func TestSubscription429WithoutSpentWindowDoesNotLockOutUntilWeeklyReset(t *testing.T) {
	t.Run("no spent window does not consume the weekly reset", func(t *testing.T) {
		now, weeklyReset, fiveReset := setupSubscriptionQuotaForResponses(t, 0.35, 0.15)
		d := quotaRefusalDecision("sub", "sonnet")
		reserve("job-no-spent", d, "fix the bug", nil)
		hint := complete(Config{}, "job-no-spent", "", "quota")
		until := unavailableUntil("sub")
		if until <= now {
			t.Fatalf("quota refusal left no active pause (until=%v now=%v)", until, now)
		}
		if until >= float64(weeklyReset)-1 {
			t.Fatalf("quota refusal paused sub until %v (7d reset %d), want bounded by soonest/5h reset or escalating backoff; hint=%q",
				until, weeklyReset, hint)
		}
		if until > now+modelBackoff+60 {
			t.Fatalf("quota refusal paused sub until %v, want escalating backoff near %v (5h reset %d, 7d reset %d); hint=%q",
				until, now+modelBackoff, fiveReset, weeklyReset, hint)
		}
		if !strings.Contains(hint, "sub") {
			t.Fatalf("complete hint = %q, want it to name the refused profile", hint)
		}
	})

	t.Run("repeated no spent 429 escalates across expired backoff", func(t *testing.T) {
		now, weeklyReset, _ := setupSubscriptionQuotaForResponses(t, 0.35, 0.15)
		writeUnavailableRecordForTest(t, "sub", now-10, 1, "quota")
		d := quotaRefusalDecision("sub", "sonnet")
		reserve("job-escalate", d, "fix the bug", nil)
		complete(Config{}, "job-escalate", "", "quota")
		until := unavailableUntil("sub")
		if until < now+backoffDuration(2)-5 || until > now+backoffDuration(2)+60 {
			t.Fatalf("repeated no-spent 429 paused until %v, want escalated 1h backoff near %v (7d reset %d)",
				until, now+backoffDuration(2), weeklyReset)
		}
	})
}

func fakeAgyCLI(t *testing.T, usage, models string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\nif [ \"$1\" = models ]; then\ncat <<'AGY_MODELS'\n" + models +
		"AGY_MODELS\nexit 0\nfi\ncat <<'AGY_USAGE'\n" + usage + "\nAGY_USAGE\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

type testAgyGroup struct {
	name, description string
	weeklyUsed        float64
	fiveUsed          float64
	weeklyReset       time.Time
	fiveReset         time.Time
}

func testAgyUsage(t *testing.T, groups ...testAgyGroup) string {
	t.Helper()
	type bucket struct {
		Name              string  `json:"name"`
		Window            string  `json:"window"`
		RemainingFraction float64 `json:"remaining_fraction"`
		ResetTime         string  `json:"reset_time"`
	}
	type group struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Buckets     []bucket `json:"buckets"`
	}
	reply := struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []group `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}{Status: "SUCCESS"}
	reply.Command.Name = "usage"
	for _, g := range groups {
		reply.Command.Data.Groups = append(reply.Command.Data.Groups, group{
			Name:        g.name,
			Description: g.description,
			Buckets: []bucket{
				{Name: "Weekly Limit Remaining", Window: "weekly", RemainingFraction: 1 - g.weeklyUsed,
					ResetTime: g.weeklyReset.UTC().Format(time.RFC3339)},
				{Name: "Five Hour Limit Remaining", Window: "5h", RemainingFraction: 1 - g.fiveUsed,
					ResetTime: g.fiveReset.UTC().Format(time.RFC3339)},
			},
		})
	}
	b, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setupAgyProfile(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	conf := "type=provider\nprovider=agy\nmodel=claude-sonnet-5-5\n"
	if err := os.WriteFile(filepath.Join(root, "agy.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
}

const routerTestAgyModels = "gemini-4-carbon-high\tGemini 4 Carbon (High)\n" +
	"claude-sonnet-5-5-medium\tClaude Sonnet 5.5 (Medium)\n"

func installFakeAgySweep(t *testing.T, usage string) {
	t.Helper()
	path := fakeAgyCLI(t, usage, routerTestAgyModels)
	old := QuotaInput
	QuotaInput = func(names []string) string {
		for _, n := range names {
			if n == "agy" {
				return "agy\tagy\t" + path + "\t\n"
			}
		}
		return ""
	}
	t.Cleanup(func() { QuotaInput = old })
}

func quotaLockoutActive(key string, now float64) bool { return unavailableUntil(key) > now }

// GH-1786: a fresh live sweep that shows every covering window below 100% must
// lift a stale quota lockout (the old 7d lockout has no reason on disk), while
// a spent window, an errored read, or a reading with no attributable covering
// window keeps the lockout.
func TestFreshLiveQuotaSweepClearsStaleQuotaLockout(t *testing.T) {
	t.Run("legacy empty reason and quota split pool lockouts clear when all windows are below 1", func(t *testing.T) {
		setupAgyProfile(t)
		now := time.Now()
		usage := testAgyUsage(t,
			testAgyGroup{name: "Gemini Models", description: "Models within this group: Gemini 4 Carbon",
				weeklyUsed: 0.2, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
			testAgyGroup{name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
				weeklyUsed: 0.35, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
		)
		installFakeAgySweep(t, usage)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy", until, 1, "")             // legacy lockout from markUnavailable
		writeUnavailableRecordForTest(t, "agy:claude", until, 1, "quota") // split-pool quota lockout
		writeUnavailableRecordForTest(t, "agy:gemini", until, 1, "")      // legacy split-pool lockout

		Profiles(Config{}, true, false, nil)
		nowAfter := nowSec()
		for _, key := range []string{"agy", "agy:claude", "agy:gemini"} {
			if quotaLockoutActive(key, nowAfter) {
				t.Fatalf("fresh live sweep left quota lockout active for %s until %v (now %v)", key, unavailableUntil(key), nowAfter)
			}
		}
	})

	t.Run("spent covering window keeps lockout", func(t *testing.T) {
		setupAgyProfile(t)
		now := time.Now()
		usage := testAgyUsage(t, testAgyGroup{
			name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
			weeklyUsed: 1, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
		})
		installFakeAgySweep(t, usage)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy", until, 1, "quota")

		Profiles(Config{}, true, false, nil)
		if got := unavailableUntil("agy"); got != until {
			t.Fatalf("fresh sweep with spent 7d window changed lockout from %v to %v, want it kept", until, got)
		}
	})

	t.Run("errored live read keeps lockout", func(t *testing.T) {
		setupAgyProfile(t)
		installFakeAgySweep(t, `{"status":"ERROR","error":"usage unavailable"}`)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy", until, 1, "quota")

		Profiles(Config{}, true, false, nil)
		if got := unavailableUntil("agy"); got != until {
			t.Fatalf("errored live sweep changed lockout from %v to %v, want it kept", until, got)
		}
	})

	t.Run("display only reading with no covering window keeps lockout", func(t *testing.T) {
		setupAgyProfile(t)
		now := time.Now()
		usage := testAgyUsage(t, testAgyGroup{
			name: "Unknown Models", description: "Models within this group: Unknown Model",
			weeklyUsed: 0.2, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
		})
		installFakeAgySweep(t, usage)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy", until, 1, "quota")

		Profiles(Config{}, true, false, nil)
		if got := unavailableUntil("agy"); got != until {
			t.Fatalf("display-only live sweep changed lockout from %v to %v, want it kept", until, got)
		}
	})
}
