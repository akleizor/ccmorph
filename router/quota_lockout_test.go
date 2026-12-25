package router

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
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

// GH-1786: a fresh live sweep between two transient subscription 429s must not
// erase the quota backoff record's streak. Escalation is measured on the same
// profile after the first cooldown expires.
func TestSubscription429BackoffSurvivesFreshSweepAndEscalates(t *testing.T) {
	setupAgyProfile(t)
	now := time.Now()
	usage := testAgyUsage(t, testAgyGroup{
		name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
		weeklyUsed: 0.35, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
	})
	installFakeAgySweep(t, usage)
	// Seed the cached reading the refusal path consults.
	Profiles(Config{}, true, false, nil)

	d := quotaRefusalDecision("agy", "claude-sonnet-5-5-medium")
	reserve("job-sweep-backoff-1", d, "fix the bug", nil)
	complete(Config{}, "job-sweep-backoff-1", "", "quota")
	first := readUnavailable("agy")
	if first.Until <= nowSec() || first.Streak != 1 {
		t.Fatalf("first no-spent 429 record = %+v, want active 15m backoff with streak 1", first)
	}

	// A fresh sweep showing every covering window below spent still arrives
	// between the two failed probes.
	Profiles(Config{}, true, false, nil)
	kept := readUnavailable("agy")
	if kept.Until <= nowSec() || kept.Streak != 1 {
		t.Fatalf("fresh live sweep erased transient quota backoff: %+v (want active streak 1 so the next 429 escalates)", kept)
	}

	// Model the first 15m cooldown expiring without sleeping.
	kept.Until = nowSec() - 1
	if err := writeJSON(unavailablePath("agy"), kept); err != nil {
		t.Fatal(err)
	}
	reserve("job-sweep-backoff-2", d, "fix the bug", nil)
	complete(Config{}, "job-sweep-backoff-2", "", "quota")
	second := readUnavailable("agy")
	want := nowSec() + backoffDuration(2)
	if second.Streak != 2 || second.Until < want-5 || second.Until > want+60 {
		t.Fatalf("second no-spent 429 after fresh sweep = %+v, want streak 2 escalating to 1h near %v", second, want)
	}
}

// GH-1786: a live reply that returns only one registered pool group still
// confirms every covering window for that pool; the pool lockout must clear,
// while a sibling with no fresh covering window keeps its lockout.
func TestFreshLiveQuotaSweepClearsPartialSplitPoolLockout(t *testing.T) {
	setupAgyProfile(t)
	now := time.Now()
	full := testAgyUsage(t,
		testAgyGroup{name: "Gemini Models", description: "Models within this group: Gemini 4 Carbon",
			weeklyUsed: 0.2, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
		testAgyGroup{name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
			weeklyUsed: 0.35, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
	)
	installFakeAgySweep(t, full)
	Profiles(Config{}, true, false, nil)
	if got := registeredPoolsFrom(loadPoolRegistry(), "agy"); len(got) != 2 {
		t.Fatalf("full sweep registered %d pools, want 2", len(got))
	}

	partial := testAgyUsage(t, testAgyGroup{
		name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
		weeklyUsed: 0.35, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
	})
	installFakeAgySweep(t, partial)
	until := nowSec() + 7*86400
	writeUnavailableRecordForTest(t, "agy:claude", until, 1, "quota")
	writeUnavailableRecordForTest(t, "agy:gemini", until, 1, "quota")

	Profiles(Config{}, true, false, nil)
	if got := unavailableUntil("agy:claude"); got != 0 {
		t.Fatalf("partial live sweep with Claude windows below 1 left agy:claude lockout active until %v", got)
	}
	if got := unavailableUntil("agy:gemini"); got != until {
		t.Fatalf("partial live sweep without Gemini windows changed agy:gemini lockout from %v to %v, want kept", until, got)
	}

	// The same partial reply with Claude's weekly window spent must keep the
	// Claude lockout until its reset.
	spent := testAgyUsage(t, testAgyGroup{
		name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
		weeklyUsed: 1, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
	})
	installFakeAgySweep(t, spent)
	writeUnavailableRecordForTest(t, "agy:claude", until, 1, "quota")
	Profiles(Config{}, true, false, nil)
	if got := unavailableUntil("agy:claude"); got != until {
		t.Fatalf("partial live sweep with spent Claude window changed agy:claude lockout from %v to %v, want kept", until, got)
	}
}

// GH-1786: quota lockout cleanup is for subscription quota readings only:
// non-subscription classes and local budget spend headroom cannot prove a
// gateway balance or subscription quota recovered.
func TestFreshLiveSweepDoesNotClearNonSubscriptionOrLocalSpendOnlyLockouts(t *testing.T) {
	t.Run("non-subscription profile keeps quota backoff", func(t *testing.T) {
		setupAgyProfile(t)
		now := time.Now()
		usage := testAgyUsage(t, testAgyGroup{
			name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
			weeklyUsed: 0.2, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour),
		})
		installFakeAgySweep(t, usage)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy", until, 1, "quota")

		Profiles(Config{Profiles: map[string]ProfileConfig{"agy": {Class: "free"}}}, true, false, nil)
		if got := unavailableUntil("agy"); got != until {
			t.Fatalf("fresh sweep cleared non-subscription quota backoff from %v to %v, want kept", until, got)
		}
	})

	t.Run("non-subscription split pool override keeps pool lockout", func(t *testing.T) {
		setupAgyProfile(t)
		now := time.Now()
		full := testAgyUsage(t,
			testAgyGroup{name: "Gemini Models", description: "Models within this group: Gemini 4 Carbon",
				weeklyUsed: 0.2, fiveUsed: 0.1, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
			testAgyGroup{name: "Claude and GPT models", description: "Models within this group: Claude Sonnet 5.5",
				weeklyUsed: 0.35, fiveUsed: 0.15, weeklyReset: now.Add(7 * 24 * time.Hour), fiveReset: now.Add(2 * time.Hour)},
		)
		installFakeAgySweep(t, full)
		Profiles(Config{}, true, false, nil)
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "agy:claude", until, 1, "quota")
		c := Config{Profiles: map[string]ProfileConfig{"agy:claude": {Class: "free"}}}
		Profiles(c, true, false, nil)
		if got := unavailableUntil("agy:claude"); got != until {
			t.Fatalf("fresh sweep cleared non-subscription split pool lockout from %v to %v, want kept", until, got)
		}
	})

	t.Run("budget local spend headroom keeps lockout", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("CCMORPH_STATE_DIR", root)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
		conf := "type=apikey\nmodel=sonnet\nmonthly_budget_usd=20\n"
		if err := os.WriteFile(filepath.Join(root, "b.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		old := QuotaInput
		QuotaInput = func(names []string) string {
			if slicesContains(names, "b") {
				return "b\tgateway\t\t20\t\n"
			}
			return ""
		}
		t.Cleanup(func() { QuotaInput = old })
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "b", until, 1, "quota")

		Profiles(Config{}, true, false, nil)
		if got := unavailableUntil("b"); got != until {
			t.Fatalf("local budget spend headroom cleared budget lockout from %v to %v, want kept", until, got)
		}
	})

	t.Run("subscription local spend alias with no quota windows keeps lockout", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("CCMORPH_STATE_DIR", root)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
		conf := "type=sub\nmodel=sonnet\nmonthly_budget_usd=20\n"
		if err := os.WriteFile(filepath.Join(root, "sub.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		old := QuotaInput
		QuotaInput = func(names []string) string {
			if slicesContains(names, "sub") {
				return "sub\tgateway\t\t20\t\n"
			}
			return ""
		}
		t.Cleanup(func() { QuotaInput = old })
		until := nowSec() + 7*86400
		writeUnavailableRecordForTest(t, "sub", until, 1, "quota")

		Profiles(Config{}, true, false, nil)
		if got := unavailableUntil("sub"); got != until {
			t.Fatalf("local spend-only entry cleared subscription lockout from %v to %v, want kept", until, got)
		}
	})
}

func slicesContains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// holdQuotaLock starts the store lock helper and returns a release function;
// the caller can overwrite an unavailable record while lockQuotaLockout would
// otherwise check-then-delete it.
func holdQuotaLock(t *testing.T) func() {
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
	var once bool
	release := func() {
		if once {
			return
		}
		once = true
		_ = stdin.Close()
		_ = cmd.Wait()
	}
	t.Cleanup(release)
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("the helper did not take the lock: %q, %v", line, err)
	}
	return release
}

// GH-1786: a fresh sweep's conditional lockout clear must remove only the
// record it checked. A concurrent auth refusal or a newer spent-window lockout
// replacing the old clearable record while the sweep waits for the lock must
// survive.
func TestQuotaLockoutClearIsAtomicWithConcurrentWrite(t *testing.T) {
	cases := []struct {
		name     string
		reason   string
		untilOff float64
	}{
		{name: "concurrent auth refusal", reason: "auth", untilOff: 7 * 86400},
		{name: "newer spent-window lockout", reason: quotaLockoutReason, untilOff: 5 * 3600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CCMORPH_STATE_DIR", root)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
			now := nowSec()
			writeUnavailableRecordForTest(t, "sub", now+7*86400, 1, "") // clearable legacy lockout

			release := holdQuotaLock(t)
			started := make(chan struct{})
			done := make(chan struct{})
			go func() {
				close(started)
				clearQuotaLockout("sub", nowSec())
				close(done)
			}()
			<-started
			// Let clearQuotaLockout check the clearable record and block on the
			// held ledger lock, then replace it with a newer record written
			// while the lock is held.
			time.Sleep(150 * time.Millisecond)
			until := now + tc.untilOff
			if err := writeJSON(unavailablePath("sub"), unavailableRecord{
				Key: "sub", Until: until, Streak: 1, Reason: tc.reason,
			}); err != nil {
				t.Fatal(err)
			}
			release()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("clearQuotaLockout did not finish after the lock was released")
			}
			rec := readUnavailable("sub")
			if rec.Reason != tc.reason || rec.Until != until {
				t.Fatalf("clearQuotaLockout deleted or changed a concurrent %s record: %+v", tc.name, rec)
			}
		})
	}
}

// GH-1786: a newer spent-window write that preserves the streak and the later
// deadline equals the checked record in Key, Until, Streak and Reason. The
// sweep's locked compare must still see it as a different write.
func TestQuotaLockoutClearKeepsIdenticalValuedReplacementWrite(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	now := nowSec()
	until := now + 7*86400
	if err := os.MkdirAll(filepath.Join(routerDir(), "unavailable"), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := unavailableRecord{Key: "sub", Until: until, Streak: 1, Reason: quotaLockoutReason}
	if err := writeUnavailable(rec); err != nil {
		t.Fatal(err)
	}
	checked := readUnavailable("sub")

	release := holdQuotaLock(t)
	done := make(chan struct{})
	go func() {
		clearQuotaLockout("sub", nowSec())
		close(done)
	}()
	time.Sleep(150 * time.Millisecond)
	if err := writeUnavailable(rec); err != nil {
		t.Fatal(err)
	}
	replacement := readUnavailable("sub")
	if replacement.Rev == checked.Rev {
		t.Fatalf("two writes share one identity: %q", checked.Rev)
	}
	release()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("clearQuotaLockout did not finish after the lock was released")
	}
	if got := readUnavailable("sub"); got != replacement {
		t.Fatalf("clearQuotaLockout deleted a newer write with identical values: %+v, want %+v", got, replacement)
	}
}
