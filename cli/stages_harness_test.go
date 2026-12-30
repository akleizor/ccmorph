//go:build ccmorph_test_harness

package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/budget"
)

// TestEveryStageNamesItsOperands keeps the stage table and its usage lines in step:
// a stage added without one would still panic on a short argv (#162).
func TestEveryStageNamesItsOperands(t *testing.T) {
	t.Parallel()
	for name := range stages {
		if _, ok := stageOperands[name]; !ok {
			t.Errorf("stage %s has no usage line", name)
		}
	}
	for name := range stageOperands {
		if stages[name] == nil {
			t.Errorf("usage line for %s names no stage", name)
		}
	}
}

func TestStagesDispatchFixtures(t *testing.T) {
	l := verbsExtraLauncher(t)
	const listing = `{"data":[{"id":"fixture-model"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, listing)
	}))
	t.Cleanup(srv.Close)
	base := srv.URL
	const key = "fixture-key"
	l.runner().routes.rememberListing(base, key, listing)
	l.logPath = filepath.Join(l.dir, "scratch.log")
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\ncontext_window.fixture-model=131072\n")
	verbsExtraWrite(t, l.conf("gateway"), "type=apikey\nbase_url="+base+"\n"+"api_key="+key+"\nmonthly_budget_usd=20\n")
	removed := filepath.Join(l.profileDirs, "removable", "marker")
	verbsExtraWrite(t, removed, "temporary")
	for _, k := range []string{"MODEL", "EFFORT", "SNAPSHOT", "TYPE", "ENDPOINT", "CREDENTIAL", "MATERIALIZE"} {
		t.Setenv("_CCM_CONFIG_"+k, "")
	}
	t.Setenv("_CCM_MATERIALIZE", "")
	for _, tc := range []struct {
		args        []string
		code        int
		out, stderr string
	}{
		{[]string{"--profile-ok"}, 2, "", "usage: ccmorph --internal launch --profile-ok <profile>"},
		{[]string{"--run-claude", "EXAMPLE=1"}, 2, "", ""},
		{[]string{"--project-picker", "work", "", ""}, 0, "", ""},
		{[]string{"--project", "one", "work", "--model=x"}, 2, "", ""},
		{[]string{"--project", "one", "absent", "--"}, 10, "", "profile no longer exists"},
		{[]string{"--project", "pair", "absent", "--"}, 10, "", "profile no longer exists"},
		{[]string{"--invariant", "work"}, 0, "", ""},
		{[]string{"--launch-window", "work", "fixture-model"}, 0, "", ""},
		{[]string{"--fold", "work"}, 0, "", ""},
		{[]string{"--hazard-set", "work", "10", "20", "", "extra"}, 2, "", ""},
		{[]string{"--hazard-set", "absent", "10", "20", "", "--"}, 0, "", ""},
		{[]string{"--model-window", "work", "fixture-model"}, 0, "131072", ""},
		{[]string{"--model-window", "work", "unrecognized-fixture-id"}, 0, `"source":"default"`, ""},
		{[]string{"--prelaunch", "work"}, 0, "", ""},
		{[]string{"--remove-profile", "removable"}, 0, "", ""},
		{[]string{"--carry-session", "not a uuid", "work"}, 1, "", ""},
		{[]string{"--models-json", "gateway"}, 0, listing, ""},
		{[]string{"--models-json", "absent"}, 1, "", "absent"},
		{[]string{"--profile-ok", "absent"}, 1, "", ""},
		{[]string{"--config-store", "get", "gateway", "monthly_budget_usd"}, 0, "20", ""},
		{[]string{"--listing-has-unsized", "work", listing}, 1, "", ""},
		{[]string{"--claude-subcommand", "mcp"}, 0, "", ""},
		{[]string{"--listing", base, key, base, key}, 0, listing + "\n" + listing, ""},
		{[]string{"--listing", "", key}, 1, "", ""},
		{[]string{"--resume-model", "invalid\nid"}, 1, "", ""},
		{[]string{"--probe-nudge", "work"}, 0, "", ""},
		{[]string{"--log", "stage", "message"}, 0, "", ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int {
				code, handled := dispatchLaunchStage(l.controller(), tc.args, nil)
				if !handled {
					t.Errorf("registered stage not dispatched: %v", tc.args)
				}
				return code
			})
			if code != tc.code {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, out, tc.out)
			verbsExtraContains(t, stderr, tc.stderr)
		})
	}
	if _, err := os.Stat(removed); !os.IsNotExist(err) {
		t.Errorf("remove stage left its profile directory: %v", err)
	}
	log, err := os.ReadFile(l.logPath)
	if err != nil {
		t.Fatal(err)
	}
	verbsExtraContains(t, string(log), "stage message\n")
	if usage, short := stageShort([]string{"--model-window", "work"}); !short || usage != "usage: ccmorph --internal launch --model-window <profile> <model>" {
		t.Errorf("short model-window usage = %q, %v", usage, short)
	}
}

func TestMeteredLaunchRefusesStage(t *testing.T) {
	l := verbsExtraLauncher(t)
	checkFlowCases(t, func(args []string) int {
		return l.controller().runLaunchMain(args, &budget.TicketBudget{Reserve: 1})
	}, []flowCase{{"stage bypass refused", []string{"--profile-ok", "p"}, 1, "", "metered launch requires a full session"}})
}

func TestHarnessEnvKeys(t *testing.T) {
	l := verbsExtraLauncher(t)
	l.env.backend = []string{"FIXTURE_BACKEND", "FIXTURE_SECOND"}
	checkFlowCases(t, l.dispatch, []flowCase{
		{"backend", []string{"_env_keys", "backend"}, 0, "FIXTURE_BACKEND\nFIXTURE_SECOND", ""},
		{"unknown list", []string{"_env_keys", "bad"}, 2, "", ""},
	})
}
