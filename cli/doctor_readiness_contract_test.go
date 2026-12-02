package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

// TestKind50DoctorReadinessContract pins REVIEW.md kind 50: a verdict line
// reports ready without testing the thing it vouches for.
//
// The incident this test reproduces is 81d8767 (2026-11-12, the latest of the
// kind's three days): a gateway profile saved `model=opus`, a tier word launch
// resolves through the profile's tier alias to `m-mapped` before classifying
// it. Doctor's model_map translation (#412) stopped at the saved spelling, so
// it asked the adapter about `opus`; the listing declares only `m-mapped` as
// speaking the chat dialect, so doctor found no verdict, printed no adapter
// row, and ended `OK ready` — a verdict for a route whose launch dies at
// adapter start because the translator is not installed.
//
// The check reads the report the way a person does: the adapter row, the last
// line, and the exit status that carries it. The effective-model INFO row is
// not evidence on its own — at 81d8767 doctor printed `effective model: opus`
// beside the same false `OK ready`, so a test that only reads that row cannot
// see this failure.
func TestKind50DoctorReadinessContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		conf    string
		listing string
		// ready is the profile a launch of this route starts without a
		// translator: doctor's adapter row and verdict must say so.
		ready bool
		// effective is the model row doctor must print for the saved model a
		// launch resolves: the tier's alias (the id model_map is then applied
		// to at launch), never the saved tier word. It is checked beside the
		// verdict and adapter row, never in their place.
		effective string
	}{
		{
			// The incident: the tier word resolves through the profile's tier
			// alias to a gateway id the listing declares chat-only, and no
			// translator is installed.
			name: "tier_chat_missing_translator",
			conf: "type=apikey\nbase_url=https://gw.test\napi_key=test-key\n" +
				"model=opus\n" +
				"env.ANTHROPIC_DEFAULT_OPUS_MODEL=m-mapped\n",
			listing:   `{"data":[{"id":"m-mapped","supported_endpoints":["/v1/chat/completions"]}]}`,
			ready:     false,
			effective: "INFO effective model: m-mapped (profile default)",
		},
		{
			// The ordering control: the tier resolves to an alias, and only
			// then does model_map translate that alias to the id the listing
			// declares. A reader that classifies the saved word, or that maps
			// the tier word itself, cannot reach the same verdict.
			name: "tier_alias_then_model_map_chat_missing_translator",
			conf: "type=apikey\nbase_url=https://gw.test\napi_key=test-key\n" +
				"model=opus\n" +
				`model_map={"m-alias":"m-mapped"}` + "\n" +
				"env.ANTHROPIC_DEFAULT_OPUS_MODEL=m-alias\n",
			listing:   `{"data":[{"id":"m-mapped","supported_endpoints":["/v1/chat/completions"]}]}`,
			ready:     false,
			effective: "INFO effective model: m-alias (profile default)",
		},
		{
			// The green control: the same tier resolution reaches an id the
			// listing declares native, so the verdict really is ready and the
			// adapter row says why. Without this arm a doctor that refuses
			// every route would pass the failure checks above.
			name: "resolved_native_model_is_ready",
			conf: "type=apikey\nbase_url=https://gw.test\napi_key=test-key\n" +
				"model=opus\n" +
				"env.ANTHROPIC_DEFAULT_OPUS_MODEL=m-mapped\n",
			listing:   `{"data":[{"id":"m-mapped","supported_endpoints":["/v1/messages"]}]}`,
			ready:     true,
			effective: "INFO effective model: m-mapped (profile default)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.WriteFile(filepath.Join(state, "gw412.conf"), []byte(tc.conf), 0o600); err != nil {
				t.Fatal(err)
			}
			// The stubs' directory alone: the host's curl, claude and brew
			// cannot decide the report or contact a live backend.
			bin := t.TempDir()
			curl := "#!/bin/sh\nprintf '%s\\n' '" + tc.listing + "' '__CCMORPH_STATUS__200'\n"
			for _, exe := range []struct{ name, body string }{
				{"curl", curl},
				{"claude", "#!/bin/sh\nexit 0\n"},
			} {
				if err := os.WriteFile(filepath.Join(bin, exe.name), []byte(exe.body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			t.Setenv("HOME", t.TempDir())
			// Env is a tool too (REVIEW.md gate rule 3). Doctor's completion
			// row can start the inherited SHELL against the inherited ZDOTDIR
			// even though PATH is stub-only, and the probe's deadline comes
			// from CCMORPH_REACH_BOUND: pin every one this doctor reads, with a
			// shell stub of our own, an empty temp ZDOTDIR and FPATH, and the
			// shipped reach deadline, so no host value can decide the verdict.
			shell := filepath.Join(bin, "shell")
			if err := os.WriteFile(shell, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SHELL", shell)
			t.Setenv("ZDOTDIR", t.TempDir())
			t.Setenv("FPATH", "")
			t.Setenv("CCMORPH_REACH_BOUND", "5")
			t.Setenv("CCMORPH_REACH_PROGRESS", "1")
			// The machine's own cliproxyapi must not decide the row this test
			// is about: the incident's route has no translator installed.
			old := translatorInstalled
			translatorInstalled = func() bool { return false }
			t.Cleanup(func() { translatorInstalled = old })
			step := util.ClipInstallStep()

			// A fresh launcher, profile dirs and libDir per row: no
			// classification cache can answer for the listing this row sends,
			// and with no share/zsh/site-functions/_ccmorph under libDir the
			// completion probe cannot run at all.
			l := &launcher{
				dir:         state,
				libDir:      filepath.Join(t.TempDir(), "lib"),
				profileDirs: filepath.Join(t.TempDir(), "profiles"),
			}
			out, rc := doctorOutput(t, l, "gw412")

			wantAdapter := "FAIL adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: " + step
			wantLast := "FAIL not ready: install the translator: " + step
			wantRC := 1
			if tc.ready {
				wantAdapter = "OK adapter: this endpoint needs no translator"
				wantLast = "OK ready: start it with ccmorph run gw412"
				wantRC = 0
			}
			adapterRow := false
			for _, line := range strings.Split(out, "\n") {
				if line == wantAdapter {
					adapterRow = true
				}
			}
			last := strings.TrimSpace(out)
			if i := strings.LastIndex(last, "\n"); i >= 0 {
				last = last[i+1:]
			}
			if !adapterRow || last != wantLast || rc != wantRC {
				t.Fatalf("doctor's verdict is not the one this route earns.\n"+
					"cause: the report was decided for the saved spelling (%q), not the model launch resolves and classifies: "+
					"a tier word is resolved through the profile's tier alias and that id is then translated through model_map "+
					"before classification, so asking the adapter about the saved word finds no verdict and prints a green "+
					"last line with no adapter row.\n"+
					"fix: resolve the saved tier before classifying, through the same mapping launch uses (resolveTier, then "+
					"adapter.LaunchModel), and keep the verdict a promise about that id.\n"+
					"want adapter row: %s\nwant verdict: %s\nexit status: %d (want %d)\nreport:\n%s",
					tc.conf, wantAdapter, wantLast, rc, wantRC, out)
			}
			if !strings.Contains("\n"+out, "\n"+tc.effective+"\n") {
				t.Fatalf("doctor does not name the model a launch of this profile runs.\n"+
					"cause: the effective-model row was decided for the saved spelling, not the id launch resolves and "+
					"classifies; this row alone does not prove readiness, but it must agree with the verdict above.\n"+
					"fix: name the resolved id the adapter row and verdict were decided for.\n"+
					"want row: %s\nreport:\n%s", tc.effective, out)
			}
		})
	}
}
