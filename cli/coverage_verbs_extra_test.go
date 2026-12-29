package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util"
)

func verbsExtraLauncher(t *testing.T) *launcher {
	t.Helper()
	l := testLauncher(t)
	l.libDir = filepath.Join(l.dir, "lib")
	l.libexec = filepath.Join(l.dir, "libexec")
	help := sampleHelp
	l.claudeHelpMemo = &help
	for k, v := range map[string]string{
		"HOME": t.TempDir(), "CCMORPH_STATE_DIR": l.dir, "XDG_CONFIG_HOME": "",
		"CLAUDE_CONFIG_DIR": "", "CCMORPH_PROFILE": "", "CCMORPH_RELAY_ID": "",
		"CCMORPH_PRELAUNCH": "", "CCMORPH_CONTEXT_LOCKED": "1", "CCMORPH_PROFILE_LOCK_HELD": "", "CCMORPH_TUI": "",
		"MODEL_WINDOW_PROFILE_CONF": "", "MODEL_WINDOW_ENDPOINT_JSON": "",
	} {
		t.Setenv(k, v)
	}
	return l
}

func verbsExtraWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func verbsExtraContains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("output %q does not contain %q", got, s)
		}
	}
}

func TestProbeOptionSelection(t *testing.T) {
	l := verbsExtraLauncher(t)
	var selection probeSelection
	done, code := (probeCLI{env: l.runtimeEnv()}).parseOptions([]string{"--prof=first", "--profile", "second", "--model=m", "--declared-only", "--check", "--deadline", "1.5", "--probe-t=0.5", "--model"}, &selection)
	if done || code != 0 || !selection.checkOnly || selection.opts.Deadline != 1.5 || selection.opts.ProbeTimeout != 0.5 ||
		!slices.Equal(selection.profiles, []string{"first", "second"}) || !slices.Equal(selection.models, []string{"m", "-i"}) {
		t.Fatalf("parse = (%v, %d, %+v)", done, code, selection)
	}
}

func TestProbeValidationAndEmptyDiscovery(t *testing.T) {
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("acct"), "type=sub\nemail=fixture\x40example.test\n")
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"help before validation", []string{"missing", "--help"}, 0, "Usage: ccmorph models probe"},
		{"unknown flag", []string{"--strange"}, 2, "unrecognized arguments"},
		{"ambiguous", []string{"--pro"}, 2, "ambiguous option"},
		{"flag with value", []string{"--check=y"}, 2, "ignored explicit argument"},
		{"missing value", []string{"--deadline", "--check"}, 2, "expected one argument"},
		{"not a number", []string{"--deadline=nope"}, 2, "invalid positive_float"},
		{"not finite", []string{"--probe-timeout=NaN"}, 2, "must be finite and > 0"},
		{"positional bad name", []string{"-z"}, 1, "-z"},
		{"option bad name", []string{"--profile", "-z"}, 1, "-z"},
		{"account not listable", []string{"acct"}, 1, "has no model list"},
		{"model picker needs profile", []string{"--model", "-i"}, 2, "needs a profile"},
		{"nothing routed", []string{"--check"}, 0, "Nothing to probe."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return l.ctx().probeVerb(tc.args) })
			if code != tc.code {
				t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, out+stderr, tc.want)
		})
	}
}

func TestSlashPromptLocalAnswers(t *testing.T) {
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	verbsExtraWrite(t, l.conf("other"), "type=sub\nemail=other\x40example.test\n")
	for _, tc := range []struct {
		name, profile, relay, input, reason string
	}{
		{name: "profile", profile: "work", input: "\t\n {\"hook_event_name\":\"UserPromptSubmit\",\"prompt\":\" /ccmorph:profile \"}\r\n", reason: "work"},
		{name: "outside session", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile"}`, reason: "not inside a ccmorph session"},
		{name: "hop needs session id", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop"}`, reason: "usage: ccmorph hop"},
		{name: "hop needs relay", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop","session_id":"session"}`, reason: "not launched by the ccmorph relay"},
		{name: "hop choices", profile: "work", relay: "relay.fixture", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop","session_id":"session"}`, reason: "(now on work): other"},
		{name: "only whitespace", input: " \t\n"},
		{name: "not an object", input: `[]`},
		{name: "invalid JSON", input: `{"hook_event_name":`},
		{name: "invalid UTF-8", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile","extra":"` + "\xff" + `"}`},
		{name: "trailing object", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile"} {}`},
		{name: "wrong event", input: `{"hook_event_name":"Stop","prompt":"/ccmorph:profile"}`},
		{name: "named hop passes through", input: `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop other"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CCMORPH_PROFILE", tc.profile)
			t.Setenv("CCMORPH_RELAY_ID", tc.relay)
			path := filepath.Join(t.TempDir(), "stdin")
			verbsExtraWrite(t, path, tc.input)
			in, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			old := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = old; in.Close() }()
			out, stderr, code := capturePrepareOutput(t, l.runner().slashPrompt)
			if code != 0 || stderr != "" {
				t.Fatalf("exit = %d, stderr = %q", code, stderr)
			}
			if tc.reason == "" {
				if out != "" {
					t.Fatalf("pass-through emitted %q", out)
				}
				return
			}
			var response struct{ Decision, Reason string }
			if err := json.Unmarshal([]byte(out), &response); err != nil || response.Decision != "block" {
				t.Fatalf("expected block JSON, got %q (%v)", out, err)
			}
			verbsExtraContains(t, response.Reason, tc.reason)
		})
	}
}

func TestDoctorRCComparesPublishedTiersAndTurns(t *testing.T) {
	pid := os.Getpid()
	started, ok := util.ProcStartToken(pid)
	if !ok {
		t.Fatal("cannot identify the test process")
	}
	for _, tc := range []struct {
		name, hosted, edge string
		misses             int
		want               []string
	}{
		{name: "no record"},
		{name: "different route", hosted: `{"routes":["other"]}`},
		{name: "stale supervisor", hosted: fmt.Sprintf(`{"routes":["work"],"supervisor":{"pid":%d,"started":"stale"}}`, pid), want: []string{"not hosted", "which is not running"}},
		{name: "sibling edge ignored", hosted: `{"routes":["work"]}`, edge: `{"route":"other","tiers":{}}`, want: []string{"no edge record to compare"}},
		{name: "matched with native tier and window marker", hosted: fmt.Sprintf(`{"routes":["work"],"supervisor":{"pid":%d,"started":%q}}`, pid, "darwin:"+started), edge: fmt.Sprintf(`{"route":"work","pid":%d,"tiers":{"opus":"current[1m]","sonnet":"right","bad":42}}`, pid), want: []string{"all 3 session turns", "the edge pins the tiers this profile maps"}},
		{name: "wrong missing and extra tiers", hosted: `{"routes":["work"],"overrides":{"opus":"override","bad":"ignored"}}`, edge: fmt.Sprintf(`{"pid":%d,"tiers":{"opus":"old","haiku":"extra"}}`, pid), misses: 1, want: []string{"1 of 3 session turns", "last: route mismatch", "pins opus=old; this profile maps opus=override", "pins no sonnet model", "pins haiku=extra", "restart the supervisor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
			root := filepath.Join(l.dir, "profiles", ".rc-bridge")
			if tc.hosted != "" {
				verbsExtraWrite(t, filepath.Join(root, "hosted.json"), tc.hosted)
			}
			if tc.edge != "" {
				verbsExtraWrite(t, filepath.Join(root, "edges", "work.json"), tc.edge)
				verbsExtraWrite(t, filepath.Join(root, fmt.Sprintf("held.%d.json", pid)), fmt.Sprintf(`{"edge_started":%q}`, started))
				verbsExtraWrite(t, filepath.Join(root, fmt.Sprintf("served.%d.json", pid)), fmt.Sprintf(`{"edge_started":%q,"turns":3,"misses":%d,"last_miss":{"line":"route mismatch"}}`, started, tc.misses))
			}
			out, stderr, _ := capturePrepareOutput(t, func() int {
				l.doctor().doctorRemoteControl("work", map[string]string{
					"env.ANTHROPIC_DEFAULT_OPUS_MODEL": "current", "env.ANTHROPIC_DEFAULT_SONNET_MODEL": "right",
					"env.ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-native",
				})
				return 0
			})
			if stderr != "" || (len(tc.want) == 0 && out != "") {
				t.Fatalf("unexpected stdout=%q stderr=%q", out, stderr)
			}
			verbsExtraContains(t, out, tc.want...)
		})
	}
}

func TestModelsListingModes(t *testing.T) {
	const body = `{"data":[{"id":"kept"},{"id":"hidden"},{"id":"embed-only","capabilities":{"chat_completion":false}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, body)
	}))
	t.Cleanup(srv.Close)
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("work"), "type=apikey\nbase_url="+srv.URL+"\napi_key=fixture-key\nexcluded_models=hidden\n")
	for _, tc := range []struct {
		mode       string
		wantHidden bool
	}{
		{"", true}, {"--filtered", false}, {"--filtered-json", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			args := []string{"work"}
			if tc.mode != "" {
				args = append(args, tc.mode)
			}
			out, stderr, code := capturePrepareOutput(t, func() int { return l.ctx().models(args) })
			if code != 0 || stderr != "" || strings.Contains(out, "hidden") != tc.wantHidden || strings.Contains(out, "embed-only") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			if tc.mode == "--filtered-json" {
				var listing struct{ Data []struct{ ID string } }
				if err := json.Unmarshal([]byte(out), &listing); err != nil || len(listing.Data) != 1 || listing.Data[0].ID != "kept" {
					t.Fatalf("filtered JSON = %q (%v)", out, err)
				}
			} else {
				verbsExtraContains(t, out, "kept")
			}
		})
	}
	endpoint, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := l.ctx().modelsBridge(endpoint.Port(), "fixture-key"); !ok || got != body {
		t.Fatalf("bridge listing = %q, %v", got, ok)
	}
}

func TestModelsRefusalsAndSubcommands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/bad-json/") {
			fmt.Fprintln(w, `{"unexpected":true}`)
			return
		}
		http.Error(w, "fixture refusal", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("acct"), "type=sub\nemail=fixture\x40example.test\n")
	verbsExtraWrite(t, l.conf("work"), "type=apikey\nbase_url="+srv.URL+"\napi_key=fixture-key\n")
	verbsExtraWrite(t, l.conf("malformed"), "type=apikey\nbase_url="+srv.URL+"/bad-json\napi_key=fixture-key\n")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"price"}, 2, "usage: ccmorph models price"},
		{[]string{"context", "absent"}, 1, "absent"},
		{[]string{"probe", "--help"}, 0, "Usage: ccmorph models probe"},
		{[]string{"work", "--filtered", "extra"}, 2, "unexpected argument 'extra'"},
		{[]string{"work", "--bad"}, 2, "unexpected argument '--bad'"},
		{[]string{"absent"}, 1, "absent"},
		{[]string{"acct"}, 1, "has no model list"},
		{[]string{"work"}, 1, "HTTP 503"},
		{[]string{"malformed"}, 1, "no usable model list"},
		{[]string{"malformed", "--filtered-json"}, 1, ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return l.ctx().models(tc.args) })
			if code != tc.code || (tc.want == "" && out+stderr != "") {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, out+stderr, tc.want)
		})
	}
	empty := verbsExtraLauncher(t)
	out, stderr, code := capturePrepareOutput(t, func() int { return empty.ctx().models([]string{"--filtered"}) })
	if code != 1 || out != "" || !strings.Contains(stderr, noProfilesMsg) {
		t.Fatalf("picker without profiles: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestDispatchExtraHelpArityAndUnknown(t *testing.T) {
	l := verbsExtraLauncher(t)
	l.version = "test-version"
	l.env.backend = []string{"FIXTURE_BACKEND", "FIXTURE_SECOND"}
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	for _, tc := range []struct {
		args        []string
		code        int
		out, stderr string
	}{
		{nil, 0, "ccmorph", ""},
		{[]string{"--help", "models", "probe", "--help"}, 0, "Usage: ccmorph models probe", ""},
		{[]string{"help", "--help"}, 0, "Usage: ccmorph help", ""},
		{[]string{"help", "run"}, 0, "Usage: ccmorph run", ""},
		{[]string{"help", "models", "bad"}, 2, "", "unexpected argument 'bad'"},
		{[]string{"help", "run", "extra", "extra"}, 2, "", "unexpected argument 'extra'"},
		{[]string{"-V"}, 0, "ccmorph test-version", ""},
		{[]string{"version", "-h"}, 0, "Usage: ccmorph version", ""},
		{[]string{"version", "extra"}, 2, "", "unexpected argument 'extra'"},
		{[]string{"_env_keys", "backend"}, 0, "FIXTURE_BACKEND\nFIXTURE_SECOND", ""},
		{[]string{"_env_keys", "bad"}, 2, "", ""},
		{[]string{"_backend_env"}, 0, "FIXTURE_BACKEND\nFIXTURE_SECOND", ""},
		{[]string{"run", "--help"}, 0, "Usage: ccmorph run", ""},
		{[]string{"models", "-h"}, 0, "Usage: ccmorph models", ""},
		{[]string{"doctor", "check", "--help"}, 0, "Usage: ccmorph doctor check", ""},
		{[]string{"router", "--help"}, 0, "Usage: ccmorph router", ""},
		{[]string{"router", "dispatch", "--help", "--", "--help"}, 0, "ccmorph router dispatch", ""},
		{[]string{"list", "--help", "extra"}, 0, "Usage: ccmorph list", ""},
		{[]string{"quota", "spend", "--task", "one", "two", "extra"}, 2, "", "unexpected argument 'extra'"},
		{[]string{"hop", "--slash", "work", "extra"}, 2, "", "unexpected argument 'extra'"},
		{[]string{"rm", "--", "--help", "extra"}, 2, "", "unexpected argument 'extra'"},
		{[]string{"--hlep"}, 1, "", "Run: ccmorph --help"},
		{[]string{"--nonsense"}, 1, "", "ccmorph run --nonsense"},
		{[]string{"remove", "work"}, 1, "", "Run: ccmorph rm work"},
		{[]string{"work"}, 1, "", "To launch that profile: ccmorph run work"},
		{[]string{"lsit"}, 1, "", "Run: ccmorph list"},
		{[]string{"unlikely-verb"}, 1, "", "Run: ccmorph --help"},
		{[]string{"bad/name"}, 1, "", "Run: ccmorph --help"},
		{[]string{"_secure"}, 0, "", ""},
		{[]string{"list"}, 0, "work", ""},
		{[]string{"run", "work", "--help"}, 1, "", "cannot start the launch"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return l.dispatch(tc.args) })
			if code != tc.code || (tc.out == "" && out != "") || (tc.stderr == "" && stderr != "") {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, out, tc.out)
			verbsExtraContains(t, stderr, tc.stderr)
		})
	}
	if code, handled := (cliDispatcher{env: l.runtimeEnv()}).dispatchHelpAndArity("router", []string{"dispatch", "--", "--help"}); handled || code != 0 {
		t.Fatalf("worker help was intercepted: (%d, %v)", code, handled)
	}
}

func TestDispatchExtraOneEdit(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"list", "list", true}, {"líst", "list", true}, {"listx", "list", true},
		{"list", "listx", true}, {"lsit", "list", true}, {"lxis", "list", false}, {"l", "list", false},
	} {
		if got := oneEdit(tc.a, tc.b); got != tc.want {
			t.Errorf("oneEdit(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if got := oneEditFrom("cot", []string{"cat", "cut"}); got != "" {
		t.Errorf("ambiguous spelling suggested %q", got)
	}
}

func TestDispatchExtraRunArguments(t *testing.T) {
	for _, tc := range []struct {
		name, active, account, diagnostic string
		profile, picker                   bool
		args, want                        []string
		code                              int
	}{
		{name: "legacy profile flag", args: []string{"--profile=work"}, code: 2, diagnostic: "launch profile is positional"},
		{name: "unknown short option", args: []string{"-x"}, code: 1, diagnostic: "-x"},
		{name: "leading picker", args: []string{"-i"}, picker: true},
		{name: "explicit profile and picker", profile: true, account: "work", picker: true, args: []string{"work", "--interactive", "--model", "m", "--", "version"}, want: []string{"--model", "m", "version"}},
		{name: "bare version", profile: true, account: "work", args: []string{"work", "version"}, want: []string{"--version"}},
		{name: "later separator belongs to Claude", profile: true, account: "work", args: []string{"work", "-p", "--", "version"}, want: []string{"-p", "--", "version"}},
		{name: "Claude subcommand with default", profile: true, active: "work", account: "work", args: []string{"mcp", "list"}, want: []string{"mcp", "list"}},
		{name: "Claude short flag with default", profile: true, active: "work", account: "work", args: []string{"-pc"}, want: []string{"-pc"}},
		{name: "bad name", args: []string{"bad/name"}, code: 1, diagnostic: "bad/name"},
		{name: "unknown profile", profile: true, args: []string{"absent"}, code: 1, diagnostic: "absent"},
		{name: "no profiles", code: 1, diagnostic: noProfilesMsg},
		{name: "no default", profile: true, code: 1, diagnostic: "no default profile set"},
		{name: "broken pointer and no profiles", active: "bad/name", code: 1, diagnostic: noProfilesMsg},
		{name: "broken pointer with saved profile", active: "absent", profile: true, code: 1, diagnostic: "set a default with ccmorph use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			if tc.profile {
				verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
			}
			if tc.active != "" {
				verbsExtraWrite(t, filepath.Join(l.dir, "active"), tc.active+"\n")
			}
			var account string
			var picker bool
			var rest []string
			_, stderr, code := capturePrepareOutput(t, func() int {
				var rc int
				account, picker, rest, rc = (cliDispatcher{env: l.runtimeEnv()}).parseRunVerbArgs(tc.args)
				return rc
			})
			if code != tc.code || account != tc.account || picker != tc.picker || !slices.Equal(prepareRunVerbClaudeArgs(rest), tc.want) {
				t.Fatalf("got account=%q picker=%v rest=%v code=%d stderr=%q", account, picker, rest, code, stderr)
			}
			verbsExtraContains(t, stderr, tc.diagnostic)
		})
	}
}

func TestDispatchExtraSecureDirs(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"tighten permissions", true}, {"symlink root", false}, {"file root", false},
		{"symlink active refused", false}, {"symlink active bypassed", true}, {"symlink conf", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			active := filepath.Join(l.dir, "active")
			target := filepath.Join(t.TempDir(), "target")
			verbsExtraWrite(t, target, "fixture\n")
			var link string
			switch tc.name {
			case "symlink root":
				link = l.profileDirs
			case "file root":
				verbsExtraWrite(t, l.profileDirs, "not a directory")
			case "symlink active refused", "symlink active bypassed":
				link = active
			case "symlink conf":
				link = l.conf("work")
			case "tighten permissions":
				verbsExtraWrite(t, active, "work\n")
				verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
				for _, path := range []string{l.dir, active, l.conf("work")} {
					if err := os.Chmod(path, 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			if link != "" {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			_, stderr, code := capturePrepareOutput(t, func() int { return rc(l.secureDirs(tc.name == "symlink active bypassed")) })
			if (code == 0) != tc.want {
				t.Fatalf("secureDirs exit=%d stderr=%q", code, stderr)
			}
			if tc.name == "tighten permissions" {
				for path, mode := range map[string]os.FileMode{l.dir: 0o700, l.profileDirs: 0o700, active: 0o600, l.conf("work"): 0o600} {
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().Perm() != mode {
						t.Errorf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
					}
				}
			}
		})
	}
}

func TestMainEnvClaudeSubcommandScan(t *testing.T) {
	l := verbsExtraLauncher(t)
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--interactive", "--dangerously-skip-permissions", "mcp"}, true},
		{[]string{"--model", "doctor", "mcp"}, true}, {[]string{"--model=fixture", "mcp"}, true},
		{[]string{"--debug", "scope", "mcp"}, true}, {[]string{"--debug", "--model=x", "mcp"}, true},
		{[]string{"--", "mcp"}, false}, {[]string{"--print=prompt", "mcp"}, false},
		{[]string{"--unknown", "mcp"}, false}, {[]string{"doctor"}, true}, {[]string{"list"}, false}, {[]string{"--debug"}, false},
	} {
		if got := l.hasClaudeSubcommand(tc.args); got != tc.want {
			t.Errorf("scan %q = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestMainEnvPrintsProfileAndRejectsInvalidRoutes(t *testing.T) {
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	for _, tc := range []struct {
		args        []string
		code        int
		out, stderr string
	}{
		{[]string{"_env", "work"}, 0, "CCMORPH_PROFILE=work", ""},
		{[]string{"_route_env", "work"}, 0, "CCMORPH_PROFILE=work", ""},
		{[]string{"_env"}, 1, "", ""}, {[]string{"_route_env", "bad/name"}, 1, "", ""},
		{[]string{"_env", "missing"}, 1, "", "unknown profile 'missing'"},
		{[]string{"_route_env", "missing"}, 1, "", "unknown profile 'missing'"},
		{[]string{"_route_stop"}, 0, "", ""}, {[]string{"_route_stop", "provider|invalid"}, 1, "", ""},
		{[]string{"_route_stop", "provider|0"}, 0, "", ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return l.dispatch(tc.args) })
			if code != tc.code || (tc.out == "" && out != "") || (tc.stderr == "" && stderr != "") || strings.Contains(out, "CCMORPH_ROUTE_HANDLE=") {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, out, tc.out)
			verbsExtraContains(t, stderr, tc.stderr)
		})
	}
}

func TestMainEnvInstallerHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, setup string
		args        []string
		code        int
		out, stderr string
	}{
		{"invalid ref", "", []string{"update", "bad..ref"}, 2, "", "invalid ref"},
		{"checkout", "checkout", []string{"update"}, 1, "", "is a git checkout"},
		{"brew", "brew", []string{"uninstall"}, 1, "", "brew uninstall ccmorph"},
		{"missing installer", "", []string{"update"}, 1, "", "no installer at"},
		{"explicit ref", "script", []string{"update", "topic/test"}, 0, "--remote|topic/test\n", ""},
		{"no ref", "script", []string{"update"}, 0, "--remote|unset\n", ""},
		{"uninstall forwards exit", "script", []string{"uninstall"}, 7, "--uninstall|inherited\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			t.Setenv("CCMORPH_REF", "inherited")
			// Only the scratch installer runs; it uses shell builtins and never installs anything.
			t.Setenv("PATH", "/bin")
			switch tc.setup {
			case "checkout":
				verbsExtraWrite(t, filepath.Join(l.dir, ".git"), "fixture")
			case "brew":
				l.libDir = filepath.Join(l.dir, "Cellar", "ccmorph", "test", "lib")
			case "script":
				verbsExtraWrite(t, filepath.Join(l.dir, "install.sh"), "printf '%s|%s\\n' \"$1\" \"${CCMORPH_REF-unset}\"\ncase $1 in\n--uninstall) exit 7;;\nesac\n")
			}
			out, stderr, code := capturePrepareOutput(t, func() int { return l.dispatch(tc.args) })
			if code != tc.code || out != tc.out || (tc.stderr == "" && stderr != "") {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, stderr, tc.stderr)
		})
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
			if usage, short := stageShort(tc.args); short {
				t.Fatalf("invalid fixture: %s", usage)
			}
			out, stderr, code := capturePrepareOutput(t, func() int { return stages[tc.args[0]](l.controller(), tc.args) })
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
	if usage, short := stageShort([]string{"--model-window", "work"}); !short || usage != "usage: ccmorph-core launch --model-window <profile> <model>" {
		t.Errorf("short model-window usage = %q, %v", usage, short)
	}
}
