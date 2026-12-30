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

	"github.com/akleizor/ccmorph/agentproxy"
)

func verbsExtraLauncher(t *testing.T) *launcher {
	t.Helper()
	l, help := testLauncher(t), sampleHelp
	l.libDir, l.libexec, l.claudeHelpMemo = filepath.Join(l.dir, "lib"), filepath.Join(l.dir, "libexec"), &help
	for k, v := range map[string]string{"HOME": t.TempDir(), "CCMORPH_STATE_DIR": l.dir, "XDG_CONFIG_HOME": "", "CLAUDE_CONFIG_DIR": "", "CCMORPH_PROFILE": "", "CCMORPH_RELAY_ID": "", "CCMORPH_PRELAUNCH": "", "CCMORPH_CONTEXT_LOCKED": "1", "CCMORPH_PROFILE_LOCK_HELD": "", "CCMORPH_TUI": "", "MODEL_WINDOW_PROFILE_CONF": "", "MODEL_WINDOW_ENDPOINT_JSON": ""} {
		t.Setenv(k, v)
	}
	return l
}

func verbsExtraWrite(t *testing.T, path, body string) { extraWrite(t, path, body, 0o600) }

func verbsExtraContains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("output %q does not contain %q", got, s)
		}
	}
}

type verbCase struct {
	name        string
	args        []string
	code        int
	out, stderr string
}

func runVerbCases(t *testing.T, act func([]string) int, combined, exact bool, cases []verbCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := capturePrepareOutput(t, func() int { return act(tc.args) })
			if code != tc.code || (exact && ((combined && tc.out == "" && out+stderr != "") || (!combined && ((tc.out == "" && out != "") || (tc.stderr == "" && stderr != ""))))) {
				t.Fatalf("args=%q exit=%d want=%d out=%q err=%q", tc.args, code, tc.code, out, stderr)
			}
			if combined {
				verbsExtraContains(t, out+stderr, tc.out)
			} else {
				verbsExtraContains(t, out, tc.out)
				verbsExtraContains(t, stderr, tc.stderr)
			}
		})
	}
}

func TestProbeOptionsAndValidation(t *testing.T) {
	l := verbsExtraLauncher(t)
	var sel probeSelection
	if done, code := (probeCLI{env: l.runtimeEnv()}).parseOptions([]string{"--prof=first", "--profile", "second", "--model=m", "--declared-only", "--check", "--deadline", "1.5", "--probe-t=0.5", "--model"}, &sel); done || code != 0 || !sel.checkOnly || sel.opts.Deadline != 1.5 || sel.opts.ProbeTimeout != 0.5 || !slices.Equal(sel.profiles, []string{"first", "second"}) || !slices.Equal(sel.models, []string{"m", "-i"}) {
		t.Fatalf("parse=(%v,%d,%+v)", done, code, sel)
	}
	verbsExtraWrite(t, l.conf("acct"), "type=sub\nemail=fixture\x40example.test\n")
	runVerbCases(t, l.ctx().probeVerb, true, false, []verbCase{
		{"help", []string{"missing", "--help"}, 0, "Usage: ccmorph models probe", ""}, {"unknown", []string{"--strange"}, 2, "unrecognized arguments", ""},
		{"ambig", []string{"--pro"}, 2, "ambiguous option", ""}, {"flag-val", []string{"--check=y"}, 2, "ignored explicit argument", ""},
		{"missing-val", []string{"--deadline", "--check"}, 2, "expected one argument", ""}, {"nan-val", []string{"--deadline=nope"}, 2, "invalid positive_float", ""},
		{"inf-val", []string{"--probe-timeout=NaN"}, 2, "must be finite and > 0", ""}, {"pos-bad", []string{"-z"}, 1, "-z", ""},
		{"opt-bad", []string{"--profile", "-z"}, 1, "-z", ""}, {"acct", []string{"acct"}, 1, "has no model list", ""},
		{"picker", []string{"--model", "-i"}, 2, "needs a profile", ""}, {"empty", []string{"--check"}, 0, "Nothing to probe.", ""},
	})
}

func TestSlashPromptLocalAnswers(t *testing.T) {
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	verbsExtraWrite(t, l.conf("other"), "type=sub\nemail=other\x40example.test\n")
	for _, tc := range []struct{ name, profile, relay, input, reason string }{
		{"profile", "work", "", "\t\n {\"hook_event_name\":\"UserPromptSubmit\",\"prompt\":\" /ccmorph:profile \"}\r\n", "work"},
		{"outside", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile"}`, "not inside a ccmorph session"},
		{"hop-no-sid", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop"}`, "usage: ccmorph hop"},
		{"hop-no-relay", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop","session_id":"s"}`, "not launched by the ccmorph relay"},
		{"hop-choices", "work", "relay.fixture", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop","session_id":"s"}`, "(now on work): other"},
		{"ws", "", "", " \t\n", ""}, {"array", "", "", `[]`, ""}, {"bad-json", "", "", `{"hook_event_name":`, ""},
		{"bad-utf8", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile","extra":"` + "\xff" + `"}`, ""},
		{"trailing", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:profile"} {}`, ""},
		{"event", "", "", `{"hook_event_name":"Stop","prompt":"/ccmorph:profile"}`, ""}, {"named-hop", "", "", `{"hook_event_name":"UserPromptSubmit","prompt":"/ccmorph:hop other"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CCMORPH_PROFILE", tc.profile)
			t.Setenv("CCMORPH_RELAY_ID", tc.relay)
			p := filepath.Join(t.TempDir(), "stdin")
			verbsExtraWrite(t, p, tc.input)
			in, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			old := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = old; in.Close() }()
			out, stderr, code := capturePrepareOutput(t, l.runner().slashPrompt)
			if code != 0 || stderr != "" || (tc.reason == "" && out != "") {
				t.Fatalf("exit=%d err=%q out=%q", code, stderr, out)
			}
			if tc.reason != "" {
				var resp struct{ Decision, Reason string }
				if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.Decision != "block" {
					t.Fatalf("want block JSON, got %q (%v)", out, err)
				}
				verbsExtraContains(t, resp.Reason, tc.reason)
			}
		})
	}
}

func TestDoctorRCComparesPublishedTiersAndTurns(t *testing.T) {
	pid := os.Getpid()
	started, ok := agentproxy.ProcStarted(pid)
	if !ok {
		t.Fatal("cannot identify test process")
	}
	for _, tc := range []struct {
		name, hosted, edge string
		misses             int
		want               []string
	}{
		{name: "none"}, {name: "other-route", hosted: `{"routes":["other"]}`},
		{name: "stale", hosted: fmt.Sprintf(`{"routes":["work"],"supervisor":{"pid":%d,"started":"stale"}}`, pid), want: []string{"not hosted", "which is not running"}},
		{name: "sibling", hosted: `{"routes":["work"]}`, edge: `{"route":"other","tiers":{}}`, want: []string{"no edge record to compare"}},
		{name: "match", hosted: fmt.Sprintf(`{"routes":["work"],"supervisor":{"pid":%d,"started":%q}}`, pid, started), edge: fmt.Sprintf(`{"route":"work","pid":%d,"tiers":{"opus":"current[1m]","sonnet":"right","bad":42}}`, pid), want: []string{"all 3 session turns", "the edge pins the tiers this profile maps"}},
		{name: "mismatch", hosted: `{"routes":["work"],"overrides":{"opus":"override","bad":"ignored"}}`, edge: fmt.Sprintf(`{"pid":%d,"tiers":{"opus":"old","haiku":"extra"}}`, pid), misses: 1, want: []string{"1 of 3 session turns", "last: route mismatch", "pins opus=old; this profile maps opus=override", "pins no sonnet model", "pins haiku=extra", "restart the supervisor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
			root := agentproxy.BridgeDir(l.dir)
			if tc.hosted != "" {
				verbsExtraWrite(t, agentproxy.HostedPath(root), tc.hosted)
			}
			if tc.edge != "" {
				verbsExtraWrite(t, agentproxy.EdgeRecordPath(agentproxy.EdgesDir(root), "work"), tc.edge)
				verbsExtraWrite(t, filepath.Join(root, fmt.Sprintf("held.%d.json", pid)), fmt.Sprintf(`{"edge_started":%q}`, started))
				verbsExtraWrite(t, filepath.Join(root, fmt.Sprintf("served.%d.json", pid)), fmt.Sprintf(`{"edge_started":%q,"turns":3,"misses":%d,"last_miss":{"line":"route mismatch"}}`, started, tc.misses))
			}
			out, stderr, _ := capturePrepareOutput(t, func() int {
				l.doctor().doctorRemoteControl("work", map[string]string{"env.ANTHROPIC_DEFAULT_OPUS_MODEL": "current", "env.ANTHROPIC_DEFAULT_SONNET_MODEL": "right", "env.ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-native"})
				return 0
			})
			if stderr != "" || (len(tc.want) == 0 && out != "") {
				t.Fatalf("unexpected out=%q err=%q", out, stderr)
			}
			verbsExtraContains(t, out, tc.want...)
		})
	}
}

func TestModelsListingAndRefusals(t *testing.T) {
	const body = `{"data":[{"id":"kept"},{"id":"hidden"},{"id":"embed-only","capabilities":{"chat_completion":false}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
			fmt.Fprintln(w, body)
		case strings.HasPrefix(r.URL.Path, "/bad-json/"):
			fmt.Fprintln(w, `{"unexpected":true}`)
		default:
			http.Error(w, "fixture refusal", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("acct"), "type=sub\nemail=fixture\x40example.test\n")
	verbsExtraWrite(t, l.conf("work"), "type=apikey\nbase_url="+srv.URL+"\napi_key=fixture-key\nexcluded_models=hidden\n")
	verbsExtraWrite(t, l.conf("down"), "type=apikey\nbase_url="+srv.URL+"/down\napi_key=fixture-key\n")
	verbsExtraWrite(t, l.conf("bad"), "type=apikey\nbase_url="+srv.URL+"/bad-json\napi_key=fixture-key\n")
	for _, tc := range []struct {
		mode       string
		wantHidden bool
	}{{"", true}, {"--filtered", false}, {"--filtered-json", false}} {
		args := []string{"work"}
		if tc.mode != "" {
			args = append(args, tc.mode)
		}
		out, stderr, code := capturePrepareOutput(t, func() int { return l.ctx().models(args) })
		if code != 0 || stderr != "" || strings.Contains(out, "hidden") != tc.wantHidden || strings.Contains(out, "embed-only") {
			t.Fatalf("%q: exit=%d out=%q err=%q", tc.mode, code, out, stderr)
		}
		if tc.mode == "--filtered-json" {
			var listing struct{ Data []struct{ ID string } }
			if err := json.Unmarshal([]byte(out), &listing); err != nil || len(listing.Data) != 1 || listing.Data[0].ID != "kept" {
				t.Fatalf("filtered JSON=%q (%v)", out, err)
			}
		} else {
			verbsExtraContains(t, out, "kept")
		}
	}
	ep, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := l.ctx().modelsBridge(ep.Port(), "fixture-key"); !ok || got != body {
		t.Fatalf("bridge=%q %v", got, ok)
	}
	runVerbCases(t, l.ctx().models, true, true, []verbCase{
		{"price", []string{"price"}, 2, "usage: ccmorph models price", ""}, {"ctx-absent", []string{"context", "absent"}, 1, "absent", ""},
		{"probe-help", []string{"probe", "--help"}, 0, "Usage: ccmorph models probe", ""}, {"extra", []string{"work", "--filtered", "extra"}, 2, "unexpected argument 'extra'", ""},
		{"bad-flag", []string{"work", "--bad"}, 2, "unexpected argument '--bad'", ""}, {"absent", []string{"absent"}, 1, "absent", ""},
		{"acct", []string{"acct"}, 1, "has no model list", ""}, {"503", []string{"down"}, 1, "HTTP 503", ""},
		{"bad-json", []string{"bad"}, 1, "no usable model list", ""}, {"bad-json-mode", []string{"bad", "--filtered-json"}, 1, "", ""},
	})
	if out, stderr, code := capturePrepareOutput(t, func() int { return verbsExtraLauncher(t).ctx().models([]string{"--filtered"}) }); code != 1 || out != "" || !strings.Contains(stderr, noProfilesMsg) {
		t.Fatalf("empty picker: exit=%d out=%q err=%q", code, out, stderr)
	}
}

func TestDispatchExtraCases(t *testing.T) {
	l := verbsExtraLauncher(t)
	l.version, l.env.backend = "test-version", []string{"FIXTURE_BACKEND", "FIXTURE_SECOND"}
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	runVerbCases(t, l.dispatch, false, true, []verbCase{
		{"empty", nil, 0, "ccmorph", ""}, {"help-probe", []string{"--help", "models", "probe", "--help"}, 0, "Usage: ccmorph models probe", ""},
		{"help-help", []string{"help", "--help"}, 0, "Usage: ccmorph help", ""}, {"help-run", []string{"help", "run"}, 0, "Usage: ccmorph run", ""},
		{"help-models-bad", []string{"help", "models", "bad"}, 2, "", "unexpected argument 'bad'"}, {"help-run-extra", []string{"help", "run", "extra", "extra"}, 2, "", "unexpected argument 'extra'"},
		{"-V", []string{"-V"}, 0, "ccmorph test-version", ""}, {"ver-extra", []string{"version", "extra"}, 2, "", "unexpected argument 'extra'"},
		{"_backend_env", []string{"_backend_env"}, 0, "FIXTURE_BACKEND\nFIXTURE_SECOND", ""}, {"router-dispatch", []string{"router", "dispatch", "--help", "--", "--help"}, 0, "ccmorph router dispatch", ""},
		{"list-help-extra", []string{"list", "--help", "extra"}, 0, "Usage: ccmorph list", ""}, {"quota-extra", []string{"quota", "spend", "--task", "one", "two", "extra"}, 2, "", "unexpected argument 'extra'"},
		{"hop-extra", []string{"hop", "--slash", "work", "extra"}, 2, "", "unexpected argument 'extra'"}, {"rm-extra", []string{"rm", "--", "--help", "extra"}, 2, "", "unexpected argument 'extra'"},
		{"--hlep", []string{"--hlep"}, 1, "", "Run: ccmorph --help"}, {"--nonsense", []string{"--nonsense"}, 1, "", "ccmorph run --nonsense"},
		{"remove", []string{"remove", "work"}, 1, "", "Run: ccmorph rm work"}, {"work", []string{"work"}, 1, "", "To launch that profile: ccmorph run work"},
		{"lsit", []string{"lsit"}, 1, "", "Run: ccmorph list"}, {"unlikely", []string{"unlikely-verb"}, 1, "", "Run: ccmorph --help"},
		{"bad-name", []string{"bad/name"}, 1, "", "Run: ccmorph --help"}, {"_secure", []string{"_secure"}, 0, "", ""},
		{"list", []string{"list"}, 0, "work", ""}, {"run-help", []string{"run", "work", "--help"}, 1, "", "cannot start the launch"},
	})
	if code, handled := (cliDispatcher{env: l.runtimeEnv()}).dispatchHelpAndArity("router", []string{"dispatch", "--", "--help"}); handled || code != 0 {
		t.Fatalf("worker help intercepted: (%d,%v)", code, handled)
	}
}

func TestDispatchExtraRunArgsAndSecureDirs(t *testing.T) {
	for _, tc := range []struct {
		name, active, account, diag string
		profile, picker             bool
		args, want                  []string
		code                        int
	}{
		{name: "profile-flag", args: []string{"--profile=work"}, code: 2, diag: "launch profile is positional"}, {name: "short-opt", args: []string{"-x"}, code: 1, diag: "-x"},
		{name: "picker", args: []string{"-i"}, picker: true}, {name: "explicit", profile: true, account: "work", picker: true, args: []string{"work", "--interactive", "--model", "m", "--", "version"}, want: []string{"--model", "m", "version"}},
		{name: "bare-ver", profile: true, account: "work", args: []string{"work", "version"}, want: []string{"--version"}}, {name: "later-sep", profile: true, account: "work", args: []string{"work", "-p", "--", "version"}, want: []string{"-p", "--", "version"}},
		{name: "subcmd", profile: true, active: "work", account: "work", args: []string{"mcp", "list"}, want: []string{"mcp", "list"}}, {name: "short-flag", profile: true, active: "work", account: "work", args: []string{"-pc"}, want: []string{"-pc"}},
		{name: "bad-name", args: []string{"bad/name"}, code: 1, diag: "bad/name"}, {name: "absent", profile: true, args: []string{"absent"}, code: 1, diag: "absent"},
		{name: "no-profiles", code: 1, diag: noProfilesMsg}, {name: "no-default", profile: true, code: 1, diag: "no default profile set"},
		{name: "broken-empty", active: "bad/name", code: 1, diag: noProfilesMsg}, {name: "broken-saved", active: "absent", profile: true, code: 1, diag: "set a default with ccmorph use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			if tc.profile {
				verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
			}
			if tc.active != "" {
				verbsExtraWrite(t, filepath.Join(l.dir, "active"), tc.active+"\n")
			}
			var acct string
			var picker bool
			var rest []string
			_, stderr, code := capturePrepareOutput(t, func() int {
				var rc int
				acct, picker, rest, rc = (cliDispatcher{env: l.runtimeEnv()}).parseRunVerbArgs(tc.args)
				return rc
			})
			if code != tc.code || acct != tc.account || picker != tc.picker || !slices.Equal(prepareRunVerbClaudeArgs(rest), tc.want) {
				t.Fatalf("acct=%q picker=%v rest=%v code=%d err=%q", acct, picker, rest, code, stderr)
			}
			verbsExtraContains(t, stderr, tc.diag)
		})
	}
	for _, tc := range []struct {
		name string
		want bool
	}{{"tighten", true}, {"sym-root", false}, {"file-root", false}, {"sym-active", false}, {"sym-active-ok", true}, {"sym-conf", false}} {
		t.Run(tc.name, func(t *testing.T) {
			l := verbsExtraLauncher(t)
			active, target := filepath.Join(l.dir, "active"), filepath.Join(t.TempDir(), "target")
			verbsExtraWrite(t, target, "fixture\n")
			var link string
			switch tc.name {
			case "sym-root":
				link = l.profileDirs
			case "file-root":
				verbsExtraWrite(t, l.profileDirs, "x")
			case "sym-active", "sym-active-ok":
				link = active
			case "sym-conf":
				link = l.conf("work")
			case "tighten":
				verbsExtraWrite(t, active, "work\n")
				verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
				for _, p := range []string{l.dir, active, l.conf("work")} {
					if err := os.Chmod(p, 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			if link != "" {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			if _, stderr, code := capturePrepareOutput(t, func() int {
				if l.secureDirs(tc.name == "sym-active-ok") {
					return 0
				}
				return 1
			}); (code == 0) != tc.want {
				t.Fatalf("secureDirs=%d err=%q", code, stderr)
			}
			if tc.name == "tighten" {
				for p, mode := range map[string]os.FileMode{l.dir: 0o700, l.profileDirs: 0o700, active: 0o600, l.conf("work"): 0o600} {
					if info, err := os.Stat(p); err != nil || info.Mode().Perm() != mode {
						t.Errorf("%s err=%v mode=%o want=%o", p, err, info.Mode().Perm(), mode)
					}
				}
			}
		})
	}
}

func TestMainEnvSubcommandsRoutesAndInstaller(t *testing.T) {
	l := verbsExtraLauncher(t)
	verbsExtraWrite(t, l.conf("work"), "type=sub\nemail=fixture\x40example.test\n")
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--interactive", "--dangerously-skip-permissions", "mcp"}, true}, {[]string{"--model", "doctor", "mcp"}, true}, {[]string{"--model=fixture", "mcp"}, true},
		{[]string{"--debug", "scope", "mcp"}, true}, {[]string{"--debug", "--model=x", "mcp"}, true}, {[]string{"--", "mcp"}, false},
		{[]string{"--print=prompt", "mcp"}, false}, {[]string{"--unknown", "mcp"}, false}, {[]string{"--debug"}, false}, {[]string{"doctor"}, true}, {[]string{"list"}, false},
	} {
		if got := l.hasClaudeSubcommand(tc.args); got != tc.want {
			t.Errorf("scan %q=%v want=%v", tc.args, got, tc.want)
		}
	}
	runVerbCases(t, l.dispatch, false, true, []verbCase{
		{"_env-ok", []string{"_env", "work"}, 0, "CCMORPH_PROFILE=work", ""}, {"_route-ok", []string{"_route_env", "work"}, 0, "CCMORPH_PROFILE=work", ""},
		{"_env", []string{"_env"}, 1, "", ""}, {"_route-bad", []string{"_route_env", "bad/name"}, 1, "", ""},
		{"_env-miss", []string{"_env", "missing"}, 1, "", "unknown profile 'missing'"}, {"_route-miss", []string{"_route_env", "missing"}, 1, "", "unknown profile 'missing'"},
		{"_stop", []string{"_route_stop"}, 0, "", ""}, {"_stop-bad", []string{"_route_stop", "provider|invalid"}, 1, "", ""}, {"_stop-ok", []string{"_route_stop", "provider|0"}, 0, "", ""},
	})
	for _, args := range [][]string{{"_env", "work"}, {"_route_env", "work"}} {
		if out, _, _ := capturePrepareOutput(t, func() int { return l.dispatch(args) }); strings.Contains(out, "CCMORPH_ROUTE_HANDLE=") {
			t.Fatalf("%q leaked route handle: %q", args, out)
		}
	}
	for _, tc := range []struct {
		name, setup string
		args        []string
		code        int
		out, stderr string
	}{
		{"bad-ref", "", []string{"update", "bad..ref"}, 2, "", "invalid ref"}, {"checkout", "checkout", []string{"update"}, 1, "", "is a git checkout"},
		{"brew", "brew", []string{"uninstall"}, 1, "", "brew uninstall ccmorph"}, {"missing", "", []string{"update"}, 1, "", "no installer at"},
		{"ref", "script", []string{"update", "topic/test"}, 0, "--remote|topic/test\n", ""}, {"no-ref", "script", []string{"update"}, 0, "--remote|unset\n", ""},
		{"uninstall", "script", []string{"uninstall"}, 7, "--uninstall|inherited\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			il := verbsExtraLauncher(t)
			t.Setenv("CCMORPH_REF", "inherited")
			t.Setenv("PATH", "/bin")
			switch tc.setup {
			case "checkout":
				verbsExtraWrite(t, filepath.Join(il.dir, ".git"), "fixture")
			case "brew":
				il.libDir = filepath.Join(il.dir, "Cellar", "ccmorph", "test", "lib")
			case "script":
				verbsExtraWrite(t, filepath.Join(il.dir, "install.sh"), "printf '%s|%s\\n' \"$1\" \"${CCMORPH_REF-unset}\"\ncase $1 in\n--uninstall) exit 7;;\nesac\n")
			}
			out, stderr, code := capturePrepareOutput(t, func() int { return il.dispatch(tc.args) })
			if code != tc.code || out != tc.out || (tc.stderr == "" && stderr != "") {
				t.Fatalf("exit=%d want=%d out=%q err=%q", code, tc.code, out, stderr)
			}
			verbsExtraContains(t, stderr, tc.stderr)
		})
	}
}
