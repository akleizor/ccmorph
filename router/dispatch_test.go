package router

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// dispatchEnv is an isolated router with two profiles of two families: "sub"
// is a Claude subscription reading ahead of its pace, "gw" a gateway that
// costs nothing, so an unpinned dispatch picks family gpt. A fake `ccmorph`
// on PATH answers every worker run at once, so no test launches a session.
func dispatchEnv(t *testing.T) {
	t.Helper()
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(WorkerEnv, "")
	// A dispatch started from a budgeted session inherits its task and cap, and
	// dispatchPolicy rejects a positive budget with no valid task before it reads
	// any flag: pin both, or the suite only passes from a home that launches unbudgeted.
	t.Setenv("CCMORPH_TASK", "")
	t.Setenv("CCMORPH_BUDGET_USD", "")
	for _, a := range []string{"OPUS", "SONNET", "HAIKU"} {
		t.Setenv(modelid.TierEnvKey(a), "")
	}
	for name, conf := range map[string]string{
		"sub": "type=sub\n",
		"gw":  "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gpt-6-terra\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(filepath.Join(root, "router.json"),
		Config{Profiles: map[string]ProfileConfig{"gw": {Class: "free"}}}); err != nil {
		t.Fatal(err)
	}
	quotaSnapshot(t, map[string]float64{"sub": 0.9})
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ccmorph"), []byte("#!/bin/sh\necho delegated-answer\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func lastLedgerRow(t *testing.T) Row {
	t.Helper()
	rows := readRows(ledgerPath())
	if len(rows) == 0 {
		t.Fatal("the ledger holds no row")
	}
	return rows[len(rows)-1]
}

// The three dispatch flags the parser already honored: the pinned family is
// the ledgered family, a family none serves fails cleanly, and --refresh
// forces one live quota read where a fresh snapshot answers on its own.
func TestDispatchHonorsFamilyAndRefresh(t *testing.T) {
	dispatchEnv(t)
	calls := 0
	QuotaInput = func(names []string) string { calls++; return "" }
	t.Cleanup(func() { QuotaInput = nil })

	dispatch := func(args ...string) int {
		t.Helper()
		var out, errb bytes.Buffer
		code := Main(append([]string{"dispatch", "--domain", "code", "--tier", "mid"}, args...), strings.NewReader(""), &out, &errb)
		if code == 0 && strings.HasPrefix(out.String(), "Error: ") {
			t.Fatalf("answer %q while exit said ok", out.String())
		}
		return code
	}

	// The default route takes the free gateway, family gpt; a fresh snapshot
	// is served from cache.
	if code := dispatch("fix the parser"); code != 0 {
		t.Fatalf("plain dispatch: exit %d", code)
	}
	if row := lastLedgerRow(t); row["family"] != "gpt" || row["profile"] != "gw" {
		t.Fatalf("unpinned dispatch ledgered %+v, want gpt on gw", row)
	}
	if calls != 0 {
		t.Fatalf("a fresh snapshot must not cost a live read, got %d", calls)
	}
	if code := dispatch("--refresh", "fix the parser"); code != 0 {
		t.Fatalf("--refresh dispatch: exit %d", code)
	}
	if calls != 1 {
		t.Fatalf("--refresh must cause exactly one live quota read, got %d", calls)
	}

	// A pinned family is the ledgered family, even against a cheaper pick.
	if code := dispatch("--family", "claude", "fix the parser"); code != 0 {
		t.Fatalf("--family claude: exit %d", code)
	}
	if row := lastLedgerRow(t); row["family"] != "claude" || row["profile"] != "sub" {
		t.Fatalf("dispatch --family claude ledgered %+v, want claude on sub", row)
	}

	// A family no served model belongs to fails cleanly, and says which.
	var out, errb bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--family", "gemini", "fix the parser"},
		strings.NewReader(""), &out, &errb); code != 1 || !strings.Contains(errb.String(), "gemini") {
		t.Fatalf("a family none serves must fail by name: exit %d err %q", code, errb.String())
	}
}

// --no-decider must not ask the decider at all: a decider that would leave
// its failure note in the decision stays unasked.
func TestNoDeciderSkipsTheClassificationCall(t *testing.T) {
	dispatchEnv(t)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Decider = &Decider{URL: "http://127.0.0.1:1/decide"} // nothing answers there
	d, err := Resolve(c, Request{Prompt: "fix the bug in parse()"})
	if err == nil || d.Pick != nil {
		t.Fatalf("%v %+v", err, d)
	}
	if !strings.Contains(strings.Join(d.Notes, " "), "decider unavailable") {
		t.Fatalf("an asked decider that cannot answer leaves its note: %+v", d.Notes)
	}
	d, err = Resolve(c, Request{Prompt: "fix the bug in parse()", NoDecider: true})
	if err != nil || d.Pick == nil {
		t.Fatalf("%v %+v", err, d)
	}
	for _, n := range d.Notes {
		if strings.Contains(n, "decider") {
			t.Fatalf("NoDecider must not ask the decider at all: %+v", d.Notes)
		}
	}
}

func TestLaunchPolicyCheckRetriesOnceOnUsageStoreBusy(t *testing.T) {
	orig := taskSpendUSD
	t.Cleanup(func() { taskSpendUSD = orig })

	// Transient store-busy on attempt 1 clears on attempt 2 and sets remaining budget.
	calls := 0
	taskSpendUSD = func(task string) (float64, error) {
		calls++
		if calls == 1 {
			return 0, fmt.Errorf("usage store busy: %w", paths.ErrUsageStoreBusy)
		}
		return 1.25, nil
	}
	p := launchPolicy{task: "build", budget: 5.0}
	if out := p.check(); out != nil {
		t.Fatalf("transient store busy should recover on retry, got %+v", out)
	}
	if calls != 2 || p.remaining != 3.75 {
		t.Fatalf("calls=%d remaining=%v, want 2 and 3.75", calls, p.remaining)
	}

	// Persistent store-busy still fails closed after the single retry.
	calls = 0
	taskSpendUSD = func(task string) (float64, error) {
		calls++
		return 0, fmt.Errorf("usage store busy: %w", paths.ErrUsageStoreBusy)
	}
	if out := p.check(); out == nil || out.Status != 1 || !strings.Contains(out.Err, "task_spend_unavailable:") {
		t.Fatalf("persistent store busy must fail closed, got %+v", out)
	}
	if calls != 2 {
		t.Fatalf("persistent store busy calls=%d, want 2", calls)
	}

	// Non-busy errors are not retried.
	calls = 0
	taskSpendUSD = func(task string) (float64, error) {
		calls++
		return 0, errors.New("corrupt receipt")
	}
	if out := p.check(); out == nil || out.Status != 1 {
		t.Fatalf("non-busy error must fail immediately, got %+v", out)
	}
	if calls != 1 {
		t.Fatalf("non-busy error calls=%d, want 1", calls)
	}
}

// The flags mean the same in help as they do on dispatch. #1265: the page
// must also mean it about --dry-run — a preview that runs nothing and
// reserves nothing — and limit --id and the accept workflow to real runs;
// the old page sold the preview as a ledger reservation.
func TestDispatchHelpStatesEveryFlag(t *testing.T) {
	var out bytes.Buffer
	if code := Main([]string{"dispatch", "--help"}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"--family", "--no-decider", "--refresh", "--domain", "--tier", "--profile", "--model", "--cwd",
		"--dry-run", "finished answer is not scored", "when --profile and --model are both named",
		"--dry-run exits 3", "a named --profile and --model too",
		"print the pick only", "run nothing, reserve no route",
		"names real runs", "a --dry-run preview reserves no route and"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dispatch --help omits %s:\n%s", want, out.String())
		}
	}
	// The preview is never sold as a reservation: the sentence that did.
	for _, gone := range []string{"reserve it", "reserves it in the ledger"} {
		if strings.Contains(out.String(), gone) {
			t.Errorf("dispatch --help still calls the preview a reservation (%q):\n%s", gone, out.String())
		}
	}
}

// A family next to a named profile and model cannot narrow anything: the pair
// runs as named (#710), so the family is refused by name, never dropped.
func TestFamilyBesideANamedProfileAndModelIsRefusedByName(t *testing.T) {
	dispatchEnv(t)
	args := []string{"--domain", "code", "--tier", "mid", "--profile", "gw", "--model", "gpt-6-terra", "--family", "claude", "fix the parser"}
	var out, errb bytes.Buffer
	if code := Main(append([]string{"dispatch"}, args...), strings.NewReader(""), &out, &errb); code != 1 || !strings.Contains(errb.String(), `family "claude"`) {
		t.Fatalf("dispatch must refuse the family by name: exit %d err %q", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Main(append([]string{"dispatch", "--dry-run"}, args...), strings.NewReader(""), &out, &errb); code != 1 || !strings.Contains(errb.String(), `family "claude"`) {
		t.Fatalf("dispatch --dry-run must refuse the family by name: exit %d err %q", code, errb.String())
	}
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("a refused family must reserve nothing, ledger holds %+v", rows)
	}
}

// A named profile and model still refreshes the snapshot when the caller asks:
// the pair runs as named, but --refresh is never silently dropped.
func TestRefreshReadsLiveEvenForANamedProfileAndModel(t *testing.T) {
	dispatchEnv(t)
	calls := 0
	QuotaInput = func(names []string) string { calls++; return "" }
	t.Cleanup(func() { QuotaInput = nil })
	var out, errb bytes.Buffer
	if code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "--profile", "gw", "--model", "gpt-6-terra", "--refresh", "fix the parser"},
		strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d out %q", code, out.String())
	}
	if calls != 1 {
		t.Fatalf("--refresh on a named pair must cause exactly one live quota read, got %d", calls)
	}
	if row := lastLedgerRow(t); row["profile"] != "gw" || row["model"] != "gpt-6-terra" {
		t.Fatalf("the named pair must run as named: %+v", row)
	}
}

// --dry-run picks with the same flags and says so the way the help does: a
// family none serves exits 3 and reserves nothing.
func TestDryRunWithAFamilyNoneServesExitsThree(t *testing.T) {
	dispatchEnv(t)
	var out, errb bytes.Buffer
	if code := Main([]string{"dispatch", "--dry-run", "--domain", "code", "--tier", "mid", "--family", "gemini", "fix the parser"},
		strings.NewReader(""), &out, &errb); code != 3 {
		t.Fatalf("dispatch --dry-run --family gemini: exit %d out %q err %q", code, out.String(), errb.String())
	}
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("no pick, no reservation: %+v", rows)
	}
}

// #1265: the preview's whole promise, with a pick present. Every mode answers
// who would serve and leaves no route bookkeeping: no ledger row, no lock,
// and no reservation or accept line on screen. --id stays accepted, ignored.
func TestDryRunWithAPickReservesNothing(t *testing.T) {
	dispatchEnv(t)
	for _, mode := range [][]string{nil, {"--explain"}, {"--json"}} {
		var out, errb bytes.Buffer
		args := append([]string{"dispatch", "--dry-run", "--domain", "code", "--tier", "mid"}, mode...)
		args = append(args, "--id", "preview-only")
		if code := Main(append(args, "fix the parser"), strings.NewReader(""), &out, &errb); code != 0 {
			t.Fatalf("%v: exit %d out %q err %q", mode, code, out.String(), errb.String())
		}
		if !strings.Contains(out.String(), "gw") {
			t.Fatalf("%v: no pick printed:\n%s", mode, out.String())
		}
		for _, gone := range []string{"reserved", "accept", "route-", "preview-only"} {
			if strings.Contains(out.String(), gone) {
				t.Errorf("%v: the preview printed %q:\n%s", mode, gone, out.String())
			}
		}
	}
	if _, err := os.Stat(ledgerPath()); !os.IsNotExist(err) {
		t.Fatalf("a preview left route bookkeeping behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(routerDir(), "ledger.lock")); !os.IsNotExist(err) {
		t.Fatalf("a preview took the ledger lock: %v", err)
	}
}
