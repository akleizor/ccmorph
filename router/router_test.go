package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/paths"
)

func TestEnabledReportsDamagedConfig(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
		on                 bool
	}{
		{name: "missing"},
		{name: "enabled", body: `{"enabled":true}`, on: true},
		{name: "disabled", body: `{"enabled":false}`},
		{name: "malformed", body: "{", reason: "decode"},
		{name: "null", body: "null", reason: "expected a JSON object"},
		{name: "mode-000", body: `{"enabled":true}`, reason: "permission denied"},
		{name: "fifo", reason: "not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "router.json")
			prepareRouterConfig(t, path, tc.name, tc.body)
			on, err := Enabled(dir)
			if on != tc.on || (err != nil) != (tc.reason != "") {
				t.Fatalf("Enabled = %t, %v; want %t, %q", on, err, tc.on, tc.reason)
			}
			if err != nil && (!strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.reason)) {
				t.Fatalf("error must name %s and %q: %v", path, tc.reason, err)
			}
		})
	}
}

func prepareRouterConfig(t *testing.T, path, name, body string) {
	t.Helper()
	var err error
	switch name {
	case "missing":
		return
	case "fifo":
		err = syscall.Mkfifo(path, 0o600)
	case "mode-000":
		if os.Geteuid() == 0 {
			t.Skip("root can read mode-000 files")
		}
		err = os.WriteFile(path, []byte(body), 0)
	default:
		err = os.WriteFile(path, []byte(body), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// TestConfigRejectsRetiredTierRestrictions holds the boundary: a config that
// carries a retired tier restriction ("tier_cap", "only") is refused at load,
// naming the key, before any pick — a saved limit must fail loud rather than
// route without it.
func TestConfigRejectsRetiredTierRestrictions(t *testing.T) {
	const modern = `{"enabled":true,"domains":{"search":["family-a"]},"order":["a/one"],"disabled_models":["b/two"],"profiles":{"a":{"class":"budget"}},"time_value":2,"rulers":{"code":"muse-glimmer-1.5"}}`
	for _, tc := range []struct {
		name string
		body string
		want []string // retired keys the error must name; nil means the config must load
	}{
		{name: "tier_cap", body: `{"enabled":true,"tier_cap":{"code":"small"}}`, want: []string{"tier_cap"}},
		{name: "only", body: `{"enabled":true,"only":{"top":["fixture-premium"]}}`, want: []string{"only"}},
		{name: "both", body: `{"enabled":true,"tier_cap":{"code":"small"},"only":{"top":["fixture-premium"]}}`, want: []string{"only", "tier_cap"}},
		{name: "null-still-retired", body: `{"enabled":true,"only":null}`, want: []string{"only"}},
		{name: "case-variants-retired", body: `{"enabled":true,"Tier_Cap":{"code":"small"},"ONLY":[]}`, want: []string{"only", "tier_cap"}},
		{name: "disabled-still-retired", body: `{"enabled":false,"tier_cap":{"code":"small"}}`, want: []string{"tier_cap"}},
		{name: "modern", body: modern},
		{name: "unknown-key-tolerated", body: `{"enabled":true,"advisor_only":["a"],"harness_future_key":{"any":"shape"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "router.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := loadConfig(path)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("loadConfig(%s): %v", tc.body, err)
				}
				if tc.name == "modern" && (!c.Enabled || c.Domains["search"][0] != "family-a" || c.Order[0] != "a/one" || c.Profiles["a"].Class != "budget" || c.TimeValue != 2) {
					t.Fatalf("modern config decoded wrong: %+v", c)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s loaded without error; want the load refused before any pick", tc.body)
			}
			for _, retired := range tc.want {
				if !strings.Contains(err.Error(), retired) {
					t.Errorf("error must name the retired restriction %q: %v", retired, err)
				}
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error must name %s: %v", path, err)
			}
			if !reflect.DeepEqual(c, Config{}) {
				t.Errorf("refused load returned %+v; want the zero Config so no route can be picked", c)
			}
			if on, loadErr := Enabled(dir); on || loadErr == nil {
				t.Errorf("Enabled = %t, %v; want false with the refusal, so the launcher routes nothing", on, loadErr)
			}
			if raw, rerr := os.ReadFile(path); rerr != nil || string(raw) != tc.body {
				t.Errorf("a refused load must not rewrite the policy: %s, %v", raw, rerr)
			}
		})
	}
}

func runCLI(t *testing.T, want int, args ...string) string {
	t.Helper()
	return runRouterCLI(t, func(args []string, in io.Reader, out, errw io.Writer) int {
		return Main(args, in, out, errw, nil)
	}, want, args...)
}

func runRouterCLI(t *testing.T, main func([]string, io.Reader, io.Writer, io.Writer) int, want int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	if got := main(args, strings.NewReader(""), &out, &stderr); got != want {
		t.Fatalf("%v returned %d, want %d: %s %s", args, got, want, out.String(), stderr.String())
	}
	return out.String()
}
func TestCommands(t *testing.T) {
	e := hookSetup(t, Config{}, hookDefaultConfs())
	for _, verb := range []string{"setup", "report", "accept"} {
		runCLI(t, 2, verb)
	}
	runCLI(t, 0, "on")
	runCLI(t, 0, "set", "free", "--class", "free", "--reserved")
	runCLI(t, 0, "set", "--ruler", "code=alpha", "--ruler", "writing=beta", "--classifier", "other:lite")
	c, err := LoadConfig()
	if err != nil || !c.Enabled || !c.Profiles["free"].Reserved || c.Profiles["free"].Class != "free" || c.Rulers["code"] != "alpha" || c.Rulers["writing"] != "beta" || c.Classifier.Model != "lite" {
		t.Fatalf("saved config: %+v %v", c, err)
	}
	runCLI(t, 0, "set", "--classifier", "off")
	runCLI(t, 0, "on", "free")
	runCLI(t, 0, "off", "acct")
	runCLI(t, 0, "off")
	var status struct {
		Enabled bool
		Pick    Option
	}
	var quotaProfiles [][]string
	statusArgs := []string{"status", "--refresh", "--json"}
	out := runRouterCLI(t, func(args []string, in io.Reader, out, errw io.Writer) int {
		return Main(args, in, out, errw, func(names []string) string {
			quotaProfiles = append(quotaProfiles, slices.Clone(names))
			return ""
		})
	}, 0, statusArgs...)
	if json.Unmarshal([]byte(out), &status) != nil || status.Enabled || status.Pick.Profile != "free" {
		t.Fatalf("status: %+v", status)
	}
	if cached := runCLI(t, 0, statusArgs...); cached != out {
		t.Fatalf("status without quota input changed output: %s", cached)
	}
	if len(quotaProfiles) != 1 {
		t.Fatalf("quota input leaked into another invocation or was not called: %v", quotaProfiles)
	}
	slices.Sort(quotaProfiles[0])
	if !slices.Equal(quotaProfiles[0], []string{"acct", "free", "freetop", "other"}) {
		t.Fatalf("quota input received profiles %v", quotaProfiles[0])
	}
	if !strings.Contains(runCLI(t, 0, "task", "--explain", "@ccmorph code\nwork"), "dropped: acct: disabled") {
		t.Fatal("missing exclusion")
	}
	if _, err := os.Stat(filepath.Join(e.state, "ccmorph/router/outcomes.jsonl")); !os.IsNotExist(err) {
		t.Fatal("preview wrote history")
	}
}
func TestRouterFlatJSON(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		wire string
		dst  any
	}{
		{"config", `{"enabled":true,"timeout":1,"benchmarks_file":"bench.json","benchmarks_url":"https://example.test/bench","rulers":{"writing":"model"}}`, &Config{}},
		{"empty config", `{"enabled":false}`, &Config{}},
		{"outcome", `{"dispatch_id":"id","attempt":1,"profile":"route","model":"model","effort":"low","domain":"code","ts":1,"finished":2,"input_tokens":10,"output_tokens":0,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}`, &outcome{}},
		{"option", `{"profile":"route","model":"model","class":"free","effort":"low","family":"demo","vision":false,"image_gen":true,"lambda":0,"runway":2,"runway_window":"month","expected_cost":0,"benchmark_score":42,"warm":false,"observations":1}`, &Option{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(tc.wire), tc.dst); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(tc.dst)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.wire {
				t.Fatalf("round-tripped JSON:\n got %s\nwant %s", got, tc.wire)
			}
		})
	}
}

func TestClassDefaults(t *testing.T) {
	for _, kind := range []string{"apikey", "unknown", ""} {
		for _, class := range []string{"", "unrecognized", "api"} {
			if got := servedClass(class, map[string]string{"type": kind}); got != "api" {
				t.Errorf("%s/%s = %s", kind, class, got)
			}
		}
	}
}
func TestLabelOverrideBeatsCachedState(t *testing.T) {
	const model = "muse-glimmer-1.5"
	const key = "label:" + model
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	hookSetup(t, Config{Decider: &judge{URL: server.URL}, Labels: map[string]Label{"local/" + model: {ImageGen: ptr(false), Vision: ptr(true)}}}, map[string]string{"local": "type=apikey\nbase_url=https://local.test\nmodel=" + model + "\n"})
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	old := Label{ImageGen: ptr(true), Vision: ptr(false), Family: "cached"}
	now := time.Now().Unix()
	if err := save(data("state.json"), map[string]record{key: {Label: &old, Until: now + 86400}}); err != nil {
		t.Fatal(err)
	}
	d, err := newRouterRuntime(nil).resolve(context.Background(), c, &Request{domain: "vision"})
	if err != nil {
		t.Fatal(err)
	}
	if o := d.Pick; o.key() != "local/"+model || o.Label.Family != "cached" || *o.Label.ImageGen || !*o.Label.Vision {
		t.Fatalf("bad override: %+v", o)
	}
	if calls != 0 {
		t.Fatalf("expected 0 per-model decider calls, got %d", calls)
	}
}
func TestConfiguredClassifierAndHint(t *testing.T) {
	for _, kind := range []string{"decider", "classifier"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if kind == "decider" {
					io.WriteString(w, `{"answers":{"domain":{"choice":"mechanical"}}}`)
					return
				}
				if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "fixture" {
					t.Errorf("wrong classifier request")
				}
				io.WriteString(w, `{"content":[{"type":"text","text":"{\"domain\":\"mechanical\"}"}]}`)
			}))
			defer server.Close()
			conf := map[string]string{"acct": "type=apikey\nbase_url=" + server.URL + "\napi_key=fixture\nmodel=claude-haiku-4-5\n"}
			c := Config{Enabled: true, Decider: &judge{URL: server.URL}}
			if kind == "classifier" {
				c.Decider = nil
				c.Classifier = &judge{Profile: "acct"}
			}
			hookSetup(t, c, conf)
			if !strings.Contains(runCLI(t, 0, "task", "work"), "effort low") {
				t.Fatal("ignored classifier")
			}
			server.Close()
			runCLI(t, 3, "task", "work")
			code, msg, stderr := hookRun(t, "pre", object{"tool_name": "Agent", "tool_input": object{"prompt": "work"}})
			if code != 0 || msg != nil {
				t.Fatalf("classifier outage on plain native Agent must pass through, got exit %d out %#v (stderr=%q)", code, msg, stderr)
			}
			runCLI(t, 0, "task", "@ccmorph code\nwork")
		})
	}
}
func TestBenchmarksFromURLAndDisk(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"models":[{"id":"claude-sonnet-5-5","eng":60},{"id":"alpha","eng":59},{"id":"beta","eng":61}]}`)
	}))
	defer server.Close()
	e := hookSetup(t, Config{}, map[string]string{"low": "type=apikey\nmodel=alpha\n", "high": "type=apikey\nmodel=beta\n"})
	runCLI(t, 0, "set", "--benchmarks-file", "", "--benchmarks-url", server.URL)
	for _, args := range [][]string{{"task", "--refresh", "work"}, {"task", "work"}} {
		if got := runCLI(t, 0, args...); !strings.Contains(got, "high · beta") {
			t.Fatal(got)
		}
		server.Close()
	}
	if b, err := os.ReadFile(e.benchmarks); err != nil || string(b) != `{"models":[]}` {
		t.Fatal("changed operator file")
	}
	if b, err := os.ReadFile(data("benchmarks.json")); err != nil || !bytes.Contains(b, []byte("beta")) {
		t.Fatal("no persisted snapshot")
	}
}

func worker(t *testing.T, c Config, body string) hookEnv {
	t.Helper()
	conf := map[string]string{}
	if c.Labels == nil {
		c.Labels = map[string]Label{}
	}
	for _, n := range []string{"alpha", "beta", "gamma"} {
		conf[n] = "type=apikey\nbase_url=https://invalid.test\nmodel=" + n + "\n"
	}
	c.Order = []string{"alpha", "gamma", "beta"}
	e := hookSetup(t, c, conf)
	for _, k := range []string{"CCMORPH_DEADLINE", "CCMORPH_BUDGET_USD", "CCMORPH_TASK"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", e.root+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$HOME/launches"
test "$CCMORPH_ROUTER_WORKER" = 1
` + body
	if err := os.WriteFile(filepath.Join(e.root, "ccmorph"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return e
}
func TestDispatchRefusesBeforeSpawn(t *testing.T) {
	e := worker(t, Config{DisabledModels: []string{"alpha", "gamma"}}, "exit 1")
	for _, args := range [][]string{{"--model", "other"}, {"--model=other"}, {"--fallback-model", "other"}, {"--settings", `{"model":"other"}`}, {"--settings=/file"}, {"--setting-sources", "user"}, {"--setting-sources=user,project"}, {"--agent", "other"}, {"--effort", "max"}, {"--mcp-config", "--model"}, {"--", "-p"}} {
		runCLI(t, 2, append([]string{"dispatch", "work", "--"}, args...)...)
		runCLI(t, 2, append([]string{"dispatch", "--dry-run", "work", "--"}, args...)...)
	}
	runCLI(t, 2, "dispatch", "--dry-run", "--cwd", filepath.Join(e.home, "missing"), "work")
	runCLI(t, 2, "dispatch", "--dry-run", "--budget", "-1", "work")
	runCLI(t, 3, "dispatch", "--profile", "alpha", "--model", "alpha", "work")
	runCLI(t, 3, "dispatch", "--model", "gamma", "work")
	runCLI(t, 3, "dispatch", "--profile", "alpha", "work")
	runCLI(t, 3, "dispatch", "@ccmorph alpha/missing\nwork")
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatal("worker spawned for a denied request")
	}
}

// Scheduled research leads launch as `dispatch -- --append-system-prompt-file
// R.md --agents agents.json --tools ...`: worker data flags must pass child()
// and prepareJob() in both space and = form and reach the worker argv, while
// model/effort/settings routing overrides stay rejected.
func TestDispatchChildWorkerArgs(t *testing.T) {
	// prepareJob reads the task tag and budget from the process environment
	// before it ever sees child()'s verdict, so a caller's scheduled-run
	// environment (CCMORPH_TASK, CCMORPH_BUDGET_USD) must not decide whether
	// these cases pass or fail; clear it before the first call.
	for _, k := range []string{"CCMORPH_DEADLINE", "CCMORPH_BUDGET_USD", "CCMORPH_TASK"} {
		t.Setenv(k, "")
	}
	cwd := t.TempDir()
	for _, tc := range []struct{ in, want []string }{
		{[]string{"--append-system-prompt-file", "RESEARCH-STANDARD.md"}, []string{"--append-system-prompt-file", "RESEARCH-STANDARD.md"}},
		{[]string{"--append-system-prompt-file=docs/RESEARCH-STANDARD.md"}, []string{"--append-system-prompt-file", "docs/RESEARCH-STANDARD.md"}},
		{[]string{"--agents", "agents.json"}, []string{"--agents", "agents.json"}},
		{[]string{`--agents={"lead":{"model":"sonnet"}}`}, []string{"--agents", `{"lead":{"model":"sonnet"}}`}},
		{[]string{"--append-system-prompt-file", "R.md", "--agents", "agents.json", "--tools", "default"},
			[]string{"--append-system-prompt-file", "R.md", "--agents", "agents.json", "--tools", "default"}},
	} {
		out, _, err := child(tc.in, cwd)
		if err != nil || !slices.Equal(out, tc.want) {
			t.Fatalf("child(%v) = %v, %v; want %v", tc.in, out, err, tc.want)
		}
		_, forwarded, _, _, _, err := prepareJob(job{cwd: cwd, id: "job", args: tc.in})
		if err != nil || !slices.Equal(forwarded, tc.want) {
			t.Fatalf("prepareJob(%v) = %v, %v; want %v", tc.in, forwarded, err, tc.want)
		}
	}
	for _, in := range [][]string{
		{"--agent", "other"}, {"--settings", `{"model":"other"}`}, {"--setting-sources", "user"},
		{"--model", "other"}, {"--effort", "max"}, {"--fallback-model", "other"},
		{"--append-system-prompt-file", "--model"}, {"--agents", "--model"},
		{"--append-system-prompt-file"}, {"--agents"}, {"--append-system-prompt-file="},
		{"--append-system-prompt-file", "R.md", "--model", "other"},
	} {
		if out, _, err := child(in, cwd); err == nil || out != nil {
			t.Fatalf("child(%v) = %v, %v; want rejection", in, out, err)
		}
		if _, _, _, _, _, err := prepareJob(job{cwd: cwd, id: "job", args: in}); err == nil {
			t.Fatalf("prepareJob(%v) passed; want rejection", in)
		}
	}
	e := worker(t, Config{}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	runCLI(t, 0, "dispatch", "--dry-run", "work", "--", "--append-system-prompt-file", "R.md", "--agents", "agents.json")
	runCLI(t, 0, "dispatch", "--id", "job-flags", "work", "--", "--append-system-prompt-file", "R.md", "--agents", "agents.json", "--tools", "default")
	b, err := os.ReadFile(filepath.Join(e.home, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(b))
	if !strings.Contains(line, "--append-system-prompt-file R.md ") || !strings.Contains(line, "--agents agents.json ") || !strings.Contains(line, "--tools default ") {
		t.Fatalf("worker argv lost worker flags: %s", b)
	}
}

func TestDispatchChildSettingsFile(t *testing.T) {
	for _, k := range []string{"CCMORPH_DEADLINE", "CCMORPH_BUDGET_USD", "CCMORPH_TASK"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	settings := filepath.Join(dir, "hive-turn.json")
	if err := os.WriteFile(settings, []byte(`{"env":{"HIVE_TURN":"1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable.json")
	if err := os.WriteFile(unreadable, []byte(`{}`), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
	for _, tc := range []struct{ in, want []string }{
		{[]string{"--settings", settings}, []string{"--settings", settings}},
		{[]string{"--settings=" + settings}, []string{"--settings", settings}},
		{[]string{"--settings", settings, "--append-system-prompt-file", "R.md"}, []string{"--settings", settings, "--append-system-prompt-file", "R.md"}},
	} {
		out, _, err := child(tc.in, dir)
		if err != nil || !slices.Equal(out, tc.want) {
			t.Fatalf("child(%v) = %v, %v; want %v", tc.in, out, err, tc.want)
		}
		_, forwarded, _, _, _, err := prepareJob(job{cwd: dir, id: "job", args: tc.in})
		if err != nil || !slices.Equal(forwarded, tc.want) {
			t.Fatalf("prepareJob(%v) = %v, %v; want %v", tc.in, forwarded, err, tc.want)
		}
	}
	for _, inline := range []string{`{"model":"other"}`, `["model"]`} {
		if err := os.WriteFile(filepath.Join(dir, inline), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rejected := [][]string{
		{"--settings", `{"model":"other"}`},
		{"--settings=" + `{"model":"other"}`},
		{"--settings", `["model"]`},
		{"--settings=" + `["model"]`},
		{"--settings", filepath.Join(dir, "missing.json")},
		{"--settings", dir},
		{"--settings"},
		{"--settings="},
		{"--settings", "--model"},
		{"--settings", settings, "--model", "other"},
		{"--settings", settings, "--effort", "max"},
		{"--settings", settings, "--unknown-flag"},
		{"--settings", settings, "--bogus=1"},
	}
	if os.Geteuid() != 0 {
		rejected = append(rejected, []string{"--settings", unreadable})
	}
	for _, in := range rejected {
		if out, _, err := child(in, dir); err == nil || out != nil {
			t.Fatalf("child(%v) = %v, %v; want rejection", in, out, err)
		}
		if _, _, _, _, _, err := prepareJob(job{cwd: dir, id: "job", args: in}); err == nil {
			t.Fatalf("prepareJob(%v) passed; want rejection", in)
		}
	}

	routerDir := t.TempDir()
	workerDir := t.TempDir()
	relative := "hive-relative.json"
	if err := os.WriteFile(filepath.Join(workerDir, relative), []byte(`{"env":{"HIVE_TURN":"1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(routerDir, "only-router.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workerDir, "present"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "blocker"), []byte("plain file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(routerDir)
	for _, tc := range []struct{ in, want []string }{
		{[]string{"--settings", relative}, []string{"--settings", relative}},
		{[]string{"--settings=" + relative}, []string{"--settings", relative}},
		{[]string{"--settings", "present/../" + relative}, []string{"--settings", "present/../" + relative}},
		{[]string{"--settings", relative, "--append-system-prompt-file", "R.md"}, []string{"--settings", relative, "--append-system-prompt-file", "R.md"}},
	} {
		out, _, err := child(tc.in, workerDir)
		if err != nil || !slices.Equal(out, tc.want) {
			t.Fatalf("child(%v, workerDir) = %v, %v; want %v", tc.in, out, err, tc.want)
		}
		_, forwarded, _, _, _, err := prepareJob(job{cwd: workerDir, id: "job", args: tc.in})
		if err != nil || !slices.Equal(forwarded, tc.want) {
			t.Fatalf("prepareJob(%v, workerDir) = %v, %v; want %v", tc.in, forwarded, err, tc.want)
		}
	}
	for _, in := range [][]string{
		{"--settings", "only-router.json"},
		{"--settings=only-router.json"},
		{"--settings", "missing-relative.json"},
		{"--settings", "missing/../" + relative},
		{"--settings=missing/../" + relative},
		{"--settings", "blocker/../" + relative},
		{"--settings", `  {"model":"other"}`},
		{"--settings", workerDir + string(os.PathSeparator) + "missing/../" + relative},
	} {
		if out, _, err := child(in, workerDir); err == nil || out != nil {
			t.Fatalf("child(%v, workerDir) = %v, %v; want rejection", in, out, err)
		}
		if _, _, _, _, _, err := prepareJob(job{cwd: workerDir, id: "job", args: in}); err == nil {
			t.Fatalf("prepareJob(%v, workerDir) passed; want rejection", in)
		}
	}
	t.Setenv("EXPECTED_WORKER_DIR", workerDir)
	e := worker(t, Config{}, `[ "$(pwd)" != "$EXPECTED_WORKER_DIR" ] || test -r hive-relative.json
printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	runCLI(t, 0, "dispatch", "--dry-run", "--cwd", workerDir, "hive remote turn", "--", "--settings", relative, "--append-system-prompt-file", "R.md")
	runCLI(t, 0, "dispatch", "--cwd", workerDir, "--id", "job-relative-settings", "hive remote turn", "--", "--settings", relative)
	runCLI(t, 0, "dispatch", "--cwd", workerDir, "--id", "job-uncleaned-settings", "hive remote turn", "--", "--settings", "present/../"+relative)
	runCLI(t, 2, "dispatch", "--dry-run", "--cwd", workerDir, "hive remote turn", "--", "--settings", "only-router.json")
	runCLI(t, 2, "dispatch", "--dry-run", "--cwd", workerDir, "hive remote turn", "--", "--settings", "missing/../"+relative)
	b, err := os.ReadFile(filepath.Join(e.home, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "--settings "+relative) || !strings.Contains(string(b), "--settings present/../"+relative) {
		t.Fatalf("worker argv lost caller settings file: %s", b)
	}
	runCLI(t, 0, "dispatch", "--dry-run", "hive remote turn", "--", "--settings", settings, "--append-system-prompt-file", "R.md")
	runCLI(t, 0, "dispatch", "--id", "job-settings", "hive remote turn", "--", "--settings", settings)
	b, err = os.ReadFile(filepath.Join(e.home, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "--settings "+settings) {
		t.Fatalf("worker argv lost caller settings file: %s", b)
	}
}

func TestResolveBindsDeciderRequestToContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		req  Request
	}{
		{"task", Config{Enabled: true}, Request{prompt: "work"}},
		{"benchmark", Config{Enabled: true}, Request{prompt: "fix bug", domain: "code", mode: requestMode{preview: true, noJudge: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			canceled := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Drain the request so net/http can observe the client closing the connection.
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return
				}
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
					select {
					case canceled <- struct{}{}:
					default:
					}
				case <-time.After(2 * time.Second):
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer srv.Close()
			cfg := tc.cfg
			if tc.name == "benchmark" {
				cfg.Benchmarks.BenchmarksURL = srv.URL
			} else {
				cfg.Decider = &judge{URL: srv.URL}
			}
			hookSetup(t, cfg, map[string]string{"acct": "type=apikey\nbase_url=https://invalid.test\nmodel=acct-model\n"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := newRouterRuntime(nil).resolve(ctx, cfg, &tc.req)
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("route resolution request was never made")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Resolve error = %v, want context canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Resolve did not stop after cancellation")
			}
			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("route resolution request was not bound to the context")
			}
		})
	}
}

func TestDispatchDeadlineCancelsStalledBenchmarkFetch(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	e := worker(t, Config{Timeout: 0.5}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Benchmarks.BenchmarksFile = ""
	c.Benchmarks.BenchmarksURL = srv.URL
	if err := save(ConfigPath(), c); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	runCLI(t, 124, "dispatch", "--domain", "code", "work")
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("dispatch took %v; benchmark fetch ignored the 500ms deadline", elapsed)
	}
	select {
	case <-started:
	default:
		t.Fatal("benchmark request was never made")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("benchmark request was not canceled at the deadline")
	}
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatalf("worker launched after the benchmark deadline: %v", err)
	}
}

// dispatchDeadlineOverhead bounds duration overhead beyond the configured
// dispatch timeout; the 500ms quota test keeps the pre-#2071 1.5s whole-call
// budget.
const dispatchDeadlineOverhead = time.Second

// quotaProbeServer serves a stalled quota gateway probe. started closes once
// the probe request reaches the handler; canceled receives when that request's
// context is canceled.
func quotaProbeServer(t *testing.T) (url string, started, canceled <-chan struct{}) {
	t.Helper()
	startedCh := make(chan struct{})
	canceledCh := make(chan struct{}, 1)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(startedCh) })
		select {
		case <-r.Context().Done():
			select {
			case canceledCh <- struct{}{}:
			default:
			}
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, startedCh, canceledCh
}

// dispatchDeadlineArm records when the test-armed dispatch deadline started
// counting; zero until the helper sees the quota gateway probe.
type dispatchDeadlineArm struct {
	at atomic.Int64
}

func (a *dispatchDeadlineArm) since() (time.Duration, bool) {
	ns := a.at.Load()
	if ns == 0 {
		return 0, false
	}
	return time.Since(time.Unix(0, ns)), true
}

// withDispatchDeadlineAfterStart replaces dispatchContext so the dispatch
// timeout starts only after the quota gateway probe reaches its server.
// Configuration, inventory, quota preparation and transport setup can
// therefore take arbitrarily long on a loaded runner without the deadline
// firing before the probe exists, while the probe still gets the full timeout
// and is canceled when it stalls (#2071).
func withDispatchDeadlineAfterStart(t *testing.T, rt *routerRuntime, started <-chan struct{}) *dispatchDeadlineArm {
	t.Helper()
	arm := &dispatchDeadlineArm{}
	stop := make(chan struct{})
	rt.dispatchContext = func(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
		timeout := time.Until(deadline)
		ctx, cancel := context.WithCancel(parent)
		go func() {
			select {
			case <-started:
			case <-stop:
				cancel()
				return
			case <-time.After(5 * time.Second):
				cancel()
				return
			}
			arm.at.Store(time.Now().UnixNano())
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case <-timer.C:
				cancel()
			case <-stop:
				cancel()
			}
		}()
		return ctx, cancel
	}
	t.Cleanup(func() { close(stop) })
	return arm
}

func TestDispatchDeadlineCancelsStalledQuotaRefresh(t *testing.T) {
	url, started, canceled := quotaProbeServer(t)
	e := worker(t, Config{Timeout: 0.5}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	rt := newRouterRuntime(func([]string) string { return "alpha\tgateway\t" + url + "\t\tkey\n" })
	arm := withDispatchDeadlineAfterStart(t, &rt, started)
	start := time.Now()
	runRouterCLI(t, rt.main, 124, "dispatch", "--refresh", "--domain", "code", "work")
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("dispatch took %v; quota refresh ignored the 500ms deadline", elapsed)
	}
	select {
	case <-started:
	default:
		t.Fatal("quota gateway probe was never made")
	}
	if _, armed := arm.since(); !armed {
		t.Fatal("quota gateway probe was never made while the deadline was armed")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("quota gateway probe was not canceled at the deadline")
	}
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatalf("worker launched after the quota deadline: %v", err)
	}
}

// TestDispatchDeadlineStartsAfterQuotaProbeStarted pins the startup
// synchronization from #2071: a quota gateway whose preparation takes longer
// than the whole dispatch timeout still makes its stalled probe, because the
// deadline does not arm until the probe starts. Without the synchronization the
// 20ms deadline expires during the 100ms preparation and the probe is never
// made.
func TestDispatchDeadlineStartsAfterQuotaProbeStarted(t *testing.T) {
	const (
		timeout   = 20 * time.Millisecond
		prepDelay = 100 * time.Millisecond
	)
	url, started, canceled := quotaProbeServer(t)
	e := worker(t, Config{Timeout: timeout.Seconds()}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	rt := newRouterRuntime(func([]string) string {
		time.Sleep(prepDelay)
		return "alpha\tgateway\t" + url + "\t\tkey\n"
	})
	arm := withDispatchDeadlineAfterStart(t, &rt, started)
	start := time.Now()
	runRouterCLI(t, rt.main, 124, "dispatch", "--refresh", "--domain", "code", "work")
	total := time.Since(start)
	elapsed, armed := arm.since()
	if !armed {
		t.Fatal("quota gateway probe was never made after slow quota preparation")
	}
	if total > prepDelay+timeout+dispatchDeadlineOverhead {
		t.Fatalf("dispatch took %v; slow quota preparation plus the %v deadline exceeded the budget", total, timeout)
	}
	if elapsed > timeout+dispatchDeadlineOverhead {
		t.Fatalf("dispatch took %v after the deadline was armed; quota refresh ignored the %v deadline", elapsed, timeout)
	}
	select {
	case <-started:
	default:
		t.Fatal("quota gateway probe was never made after slow quota preparation")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled quota gateway probe was not canceled at the deadline")
	}
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatalf("worker launched after the quota deadline: %v", err)
	}
}

func TestDispatchDeadlineCancelsStalledDecider(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain the request so net/http can observe the client closing the connection.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	e := worker(t, Config{Timeout: 0.5, Decider: &judge{URL: srv.URL}}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	start := time.Now()
	runCLI(t, 124, "dispatch", "work")
	elapsed := time.Since(start)
	select {
	case <-started:
	default:
		t.Fatal("decider request was never made")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("decider request was not canceled at the deadline")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("dispatch took %v; routing ignored the 500ms deadline", elapsed)
	}
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatalf("worker launched after the routing deadline: %v", err)
	}
}

func TestDispatchDeadlineSharesAcrossFallback(t *testing.T) {
	var marker string
	var first sync.Once
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(marker); err != nil {
			first.Do(func() { time.Sleep(3 * time.Second) })
			io.WriteString(w, `{"models":[{"id":"claude-sonnet-5-5","eng":55}]}`)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-time.After(12 * time.Second):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	e := worker(t, Config{
		Timeout:    5.0,
		Benchmarks: benchmarkSources{BenchmarksURL: srv.URL},
		Labels:     map[string]Label{"alpha": {}, "beta": {}, "gamma": {}},
	}, `if test "$2" = alpha; then
  rm -f "$XDG_STATE_HOME/ccmorph/router/benchmarks.json"
  touch "$HOME/failed"
  printf '%s\n' '{"type":"result","is_error":true,"result":"429 rate limit","num_turns":0,"usage":{"input_tokens":0}}'
  exit 1
fi
printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Benchmarks.BenchmarksFile = ""
	c.Benchmarks.BenchmarksURL = srv.URL
	if err := save(ConfigPath(), c); err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(e.home, "failed")
	start := time.Now()
	runCLI(t, 124, "dispatch", "--domain", "code", "work")
	elapsed := time.Since(start)
	select {
	case <-started:
	default:
		t.Fatal("fallback route resolution did not make a benchmark request")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("fallback request was not canceled at the original deadline")
	}
	if elapsed > 6500*time.Millisecond {
		t.Fatalf("fallback took %v; it did not share the original deadline", elapsed)
	}
	b, err := os.ReadFile(filepath.Join(e.home, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "run alpha ") {
		t.Fatalf("fallback launches = %q, want only alpha", b)
	}
}

func TestDispatchFractionalTimeoutPrecision(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		t.Setenv("CCMORPH_DEADLINE", "")
		const timeout = 0.123456789
		want := time.Duration(timeout * float64(time.Second))
		before := time.Now()
		deadline := dispatchDeadline(Config{Timeout: timeout})
		after := time.Now()
		if deadline.Before(before.Add(want)) || deadline.After(after.Add(want)) {
			t.Fatalf("deadline = %v (in %v), want precise timeout %v between %v and %v", deadline, time.Until(deadline), want, before.Add(want), after.Add(want))
		}
	})
	t.Run("expires", func(t *testing.T) {
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Drain the request so net/http can observe the client closing the connection.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				select {
				case canceled <- struct{}{}:
				default:
				}
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		defer srv.Close()
		e := worker(t, Config{Timeout: 0.5, Decider: &judge{URL: srv.URL}}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
		start := time.Now()
		runCLI(t, 124, "dispatch", "work")
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("dispatch took %v; 500ms fractional deadline was not precise", elapsed)
		}
		select {
		case <-started:
		default:
			t.Fatal("decider request was never made")
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("decider request was not canceled at the 500ms deadline")
		}
		if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
			t.Fatalf("worker launched after the fractional deadline: %v", err)
		}
	})
}

func TestDispatchClassifierErrorBeforeDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	e := worker(t, Config{Timeout: 2.0, Decider: &judge{URL: srv.URL}}, `printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
	runCLI(t, 3, "dispatch", "work")
	if _, err := os.Stat(filepath.Join(e.home, "launches")); !os.IsNotExist(err) {
		t.Fatalf("worker launched after classifier error: %v", err)
	}
}

func TestDispatchPreflightOnly(t *testing.T) {
	for _, tc := range []struct {
		name, prior, result string
		want                int
	}{
		{"confirmed", "", `"num_turns":0,"usage":{"input_tokens":0}`, 0},
		{"no proof", "", `"num_turns":0`, 1},
		{"billed", "", `"num_turns":0,"usage":{"output_tokens":1}`, 1},
		{"tool", `{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"tool_use"}]}}`, `"num_turns":0,"usage":{}`, 1},
		{"real turn", `{"type":"assistant","message":{"model":"alpha"}}`, `"num_turns":0,"usage":{}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := worker(t, Config{}, fmt.Sprintf(`if test "$2" = alpha; then
 test -z '%s' || printf '%%s\n' '%s'
 printf '%%s\n' '{"type":"result","is_error":true,"result":"429 rate limit",%s}'
 exit 1
fi
printf '%%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'
`, tc.prior, tc.prior, tc.result))
			result := runCLI(t, tc.want, "dispatch", "--id", "job", "work", "--", "--mcp-config", "project.json")
			b, err := os.ReadFile(filepath.Join(e.home, "launches"))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if !strings.HasPrefix(lines[0], "run alpha --model alpha ") || !strings.Contains(lines[0], `"disableAllHooks":true`) || !strings.Contains(lines[0], "--strict-mcp-config") || !strings.Contains(lines[0], "--mcp-config project.json") {
				t.Fatalf("argv: %s", b)
			}
			rows := hookOutcomes(t, e)
			if len(rows) != len(lines) || rows[0].ID != "job" || rows[0].Preflight != (tc.want == 0) {
				t.Fatalf("outcomes: %+v", rows)
			}
			if tc.want == 0 {
				if len(lines) != 2 || !strings.HasPrefix(lines[1], "run gamma --model gamma ") || result != "done\n" || !slices.Equal([]int{rows[0].Attempt, rows[1].Attempt}, []int{1, 2}) {
					t.Fatalf("bad retry: %s %s %+v", b, result, rows)
				}
			} else if len(lines) != 1 {
				t.Fatalf("unsafe replay: %s", b)
			}
		})
	}
}

func TestDispatchMidRunBudgetRefusal(t *testing.T) {
	worker(t, Config{}, `printf '%s\n' '{"type":"assistant","message":{"model":"alpha"}}'
printf '%s\n' '{"type":"result","is_error":true,"result":"API Error: 402 ccmorph refused this request locally: the ticket'\''s remaining budget is exhausted; nothing was sent to the provider"}'
exit 1`)
	runCLI(t, 20, "dispatch", "--id", "job-budget", "work")
	var state map[string]record
	if err := read(data("state.json"), &state); err != nil {
		t.Fatal(err)
	}
	if s := state["alpha/alpha"]; s.Until != 0 || s.Failures != 0 {
		t.Fatalf("local budget refusal must not back off model: %+v", s)
	}
	if p := state["alpha"]; p.Until != 0 || p.Failures != 0 {
		t.Fatalf("local budget refusal must not back off provider: %+v", p)
	}
}

func TestDispatchFailureTextSeparatesResultAndError(t *testing.T) {
	e := worker(t, Config{}, `printf '%s\n' '{"type":"assistant","message":{"model":"alpha"}}'
printf '%s\n' '{"type":"result","is_error":true,"result":"server_error","error":"500 Internal Server Error."}'
exit 1`)
	runCLI(t, 1, "dispatch", "--id", "job-fields", "work")
	rows := hookOutcomes(t, e)
	if len(rows) != 1 || rows[0].ID != "job-fields" || rows[0].Failure != "transient" {
		t.Fatalf("outcomes = %+v, want single transient failure", rows)
	}
	var state map[string]record
	if err := read(data("state.json"), &state); err != nil {
		t.Fatal(err)
	}
	if rec := state["alpha/alpha"]; rec.Until == 0 || rec.Failures != 1 {
		t.Fatalf("state[alpha/alpha] = %+v, want transient backoff", rec)
	}
}

func TestDispatchPrelaunchOutageFailsOverAndRecoveryResetsFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errLine  string
		exitCode int
		wantFail string
	}{
		{"gateway_timeout_rc75", "ccmorph: cannot reach 'alpha': Operation timed out", 75, "transient"},
		{"adapter_not_ready", "ccmorph: adapter for 'alpha' did not become ready", 1, "transient"},
		{"launcher_signed_out", "ccmorph: alpha: not signed in", 1, "auth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := worker(t, Config{}, fmt.Sprintf(`if test "$2" = alpha; then
 printf '%%s\n' %q >&2
 exit %d
fi
printf '%%s\n' '{"type":"result","result":"recovered","usage":{"output_tokens":3}}'
`, tc.errLine, tc.exitCode))
			if got := runCLI(t, 0, "dispatch", "--id", "job-prelaunch", "work"); got != "recovered\n" {
				t.Fatalf("got %q, want recovered", got)
			}
			var state map[string]record
			if err := read(data("state.json"), &state); err != nil {
				t.Fatal(err)
			}
			if p := state["alpha"]; p.Until <= time.Now().Unix() || p.Failures != 1 {
				t.Fatalf("expected provider-scoped backoff on alpha, got %+v", p)
			}
			rows := hookOutcomes(t, e)
			if len(rows) != 2 || !rows[0].Preflight || rows[0].Failure != tc.wantFail || rows[1].Failure != "" {
				t.Fatalf("outcomes: %+v", rows)
			}
			// A subsequent success on alpha clears both provider and model failure streaks.
			now := time.Now().Unix()
			state["alpha/alpha"] = record{Until: now - 10, Failures: 2}
			state["alpha"] = record{Until: now - 10, Failures: 2}
			if err := (outcome{Profile: "alpha", Model: "alpha", End: now}).settle(state); err != nil {
				t.Fatal(err)
			}
			if m, p := state["alpha/alpha"], state["alpha"]; m.Failures != 0 || m.Until != 0 || p.Failures != 0 || p.Until != 0 {
				t.Fatalf("success must reset failure streaks: model=%+v provider=%+v", m, p)
			}
		})
	}
}

func TestAdvisorOnlyMatchesModelNameNotTierAlias(t *testing.T) {
	benchPath := filepath.Join(t.TempDir(), "benchmarks.json")
	if err := os.WriteFile(benchPath, []byte(`{"models":[{"id":"claude-sonnet-5-5","eng":34},{"id":"workhorse-1","eng":40}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Enabled:     true,
		AdvisorOnly: []string{"fable"},
		Benchmarks:  benchmarkSources{BenchmarksFile: benchPath},
		Profiles: map[string]Policy{
			"gateway": {Class: "free"},
			"first":   {Class: "free"},
		},
	}
	hookSetup(t, cfg, map[string]string{
		"gateway": "type=apikey\nbase_url=https://gateway.test\nmodel=vendor/workhorse-1\n" +
			"env.ANTHROPIC_DEFAULT_FABLE_MODEL=vendor/workhorse-1\n" +
			"env.ANTHROPIC_DEFAULT_OPUS_MODEL=vendor/workhorse-1\n" +
			"env.ANTHROPIC_DEFAULT_SONNET_MODEL=vendor/workhorse-1\n" +
			"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=vendor/workhorse-1\n",
		"first": "type=apikey\napi_key=test-key\n",
	})
	d, err := newRouterRuntime(nil).resolve(context.Background(), cfg, &Request{prompt: "fix bug", domain: "code", mode: requestMode{preview: true, noJudge: true}})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	var sawGateway, sawFable bool
	for _, o := range d.Shortlist {
		if o.key() == "gateway/vendor/workhorse-1" {
			sawGateway = true
		}
		if o.Model == "fable" {
			sawFable = true
		}
	}
	if !sawGateway {
		t.Fatalf("gateway model bound to FABLE alias must not be blocked by advisor_only; shortlist=%+v dropped=%v", d.Shortlist, d.Dropped)
	}
	if sawFable {
		t.Fatalf("actual fable model must still be blocked by advisor_only; shortlist=%+v", d.Shortlist)
	}
}

func TestResolveSkipsPerModelDeciderCalls(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			State map[string]string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if m := body.State["model"]; m != "" {
			seen = append(seen, m)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{}})
	}))
	defer srv.Close()

	benchPath := filepath.Join(t.TempDir(), "benchmarks.json")
	benchData := `{"models":[
		{"id":"claude-sonnet-5-5","eng":50},
		{"id":"eligible-model","eng":55},
		{"id":"weak-model","eng":10},
		{"id":"disabled-prof-model","eng":60},
		{"id":"banned-model","eng":60},
		{"id":"astra-advisor","eng":60}
	]}`
	if err := os.WriteFile(benchPath, []byte(benchData), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Enabled:        true,
		Decider:        &judge{URL: srv.URL},
		Benchmarks:     benchmarkSources{BenchmarksFile: benchPath},
		DisabledModels: []string{"banned-model"},
		AdvisorOnly:    []string{"astra"},
		Profiles: map[string]Policy{
			"live": {Class: "free"},
			"off":  {Class: "free", Disabled: true},
		},
	}
	hookSetup(t, cfg, map[string]string{
		"live": "type=apikey\nbase_url=https://live.test\nmodel=eligible-model\n" +
			"discovered_models=eligible-model:128000,weak-model:128000,banned-model:128000,astra-advisor:128000\n",
		"off": "type=apikey\nbase_url=https://off.test\nmodel=disabled-prof-model\n",
	})
	req := Request{prompt: "fix bug", domain: "code", mode: requestMode{preview: true}}
	d, err := newRouterRuntime(nil).resolve(context.Background(), cfg, &req)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if d.Pick == nil || d.Pick.key() != "live/eligible-model" {
		t.Fatalf("unexpected pick: %+v", d.Pick)
	}
	if len(seen) != 0 {
		t.Fatalf("resolve must not make per-model decider HTTP calls, got %v", seen)
	}
}

func TestInventoryFallbackMonthSpendSinglePass(t *testing.T) {
	cfg := Config{Enabled: true}
	hookSetup(t, cfg, map[string]string{
		"a": "type=apikey\nbase_url=https://a.test\nmodel=claude-sonnet-5-5\nmonthly_budget_usd=100\n",
		"b": "type=apikey\nbase_url=https://b.test\nmodel=claude-sonnet-5-5\nmonthly_budget_usd=50\n",
		"c": "type=apikey\nbase_url=https://c.test\nmodel=claude-sonnet-5-5\nmonthly_budget_usd=20\n",
	})
	now := time.Now()
	usageDir := filepath.Join(paths.StateDir(), "usage")
	if err := os.MkdirAll(usageDir, 0700); err != nil {
		t.Fatal(err)
	}
	day := now.UTC().Format("2006-01-02")
	for _, rec := range []struct {
		name string
		cost float64
	}{{"a", 25}, {"b", 10}, {"c", 15}} {
		line := fmt.Sprintf(`{"schema":1,"response_id":"r-%s","timestamp":"%s","profile":%q,"complete":true,"usage":{"input_tokens":5,"cost":%.2f}}`,
			rec.name, now.UTC().Format(time.RFC3339), rec.name, rec.cost)
		if err := os.WriteFile(filepath.Join(usageDir, day+"-"+rec.name+".json"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	rt := newRouterRuntime(nil)
	rt.monthSpends = func() (map[string]float64, error) {
		calls++
		return quota.MonthSpends()
	}

	// Profile "c" already has cached Spend in quota.json; "a" and "b" fall back to local receipts in one pass.
	bud := 20.0
	if err := save(data("quota.json"), map[string]any{
		"read_at": float64(now.Unix()),
		"entries": []quota.Entry{{Profile: "c", Spend: &quota.Spend{MonthUSD: 4, BudgetUSD: &bud}}},
	}); err != nil {
		t.Fatal(err)
	}
	s, err := rt.inventoryContext(context.Background(), cfg, Request{mode: requestMode{preview: true}}, now)
	if err != nil {
		t.Fatalf("inventory failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 MonthSpends pass for 2 fallback profiles, got %d", calls)
	}
	for name, want := range map[string]float64{"a": 25, "b": 10, "c": 4} {
		sp := s.entries[name].Spend
		if sp == nil || sp.MonthUSD != want {
			t.Fatalf("profile %s spend = %+v, want MonthUSD=%.2f", name, sp, want)
		}
	}
	// When every budget profile already has Spend or Error in quota.json,
	// inventory must not touch the usage store at all.
	calls = 0
	if err := save(data("quota.json"), map[string]any{
		"read_at": float64(now.Unix()),
		"entries": []quota.Entry{
			{Profile: "a", Error: "unavailable"},
			{Profile: "b", Spend: &quota.Spend{MonthUSD: 7, BudgetUSD: &bud}},
			{Profile: "c", Spend: &quota.Spend{MonthUSD: 4, BudgetUSD: &bud}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	s2, err := rt.inventoryContext(context.Background(), cfg, Request{mode: requestMode{preview: true}}, now)
	if err != nil {
		t.Fatalf("inventory with cached spend/error failed: %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 MonthSpends calls when Spend/Error already cached, got %d", calls)
	}
	if s2.entries["a"].Spend != nil || s2.entries["b"].Spend.MonthUSD != 7 || s2.entries["c"].Spend.MonthUSD != 4 {
		t.Fatalf("unexpected cached spend entries: a=%+v b=%+v c=%+v", s2.entries["a"].Spend, s2.entries["b"].Spend, s2.entries["c"].Spend)
	}
}

// GH-2145: live dry-run dispatch selects the benchmarked Qwen and DeepSeek
// routes instead of dropping them below floor. Candidate routes are ranked by
// their benchmarked list prices using recorded outcomes; no Config.Order
// preference is supplied.
func TestDispatchDryRunBenchmarkLookup(t *testing.T) {
	const (
		qwenModel = "Qwen4-35B-A3B-FP8"
		glmModel  = "glm-5.3-flash"
		dsModel   = "deepseek-v4.1-flash"
		msModel   = "deepseek-ai/DeepSeek-V4.1-Flash-1214:auto"
		solModel  = "gpt-6.2-sol"
	)
	confs := map[string]string{
		"qwen":     "type=apikey\nbase_url=https://invalid.test\nmodel=" + qwenModel + "\n",
		"glm":      "type=apikey\nbase_url=https://invalid.test\nmodel=" + glmModel + "\n",
		"deepseek": "type=apikey\nbase_url=https://invalid.test\nmodel=" + dsModel + "\n",
		"ms":       "type=apikey\nbase_url=https://invalid.test\nmodel=" + msModel + "\n",
		"sol":      "type=apikey\nbase_url=https://invalid.test\nmodel=" + solModel + "\n",
	}
	e := hookSetup(t, Config{}, confs)
	var outcomes []outcome
	for _, c := range []struct {
		profile, model string
	}{
		{"qwen", qwenModel},
		{"glm", glmModel},
		{"deepseek", dsModel},
		{"ms", msModel},
		{"sol", solModel},
	} {
		for _, domain := range []string{"mechanical", "code", "architecture"} {
			for i := 0; i < 3; i++ {
				outcomes = append(outcomes, settled(c.profile, c.model, domain, "", 100, 160, 50000, 0, 50000, 0))
			}
		}
	}
	outPath := data("outcomes.jsonl")
	if err := os.MkdirAll(filepath.Dir(outPath), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, row := range outcomes {
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.benchmarks, []byte(benchmarkLookupFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		domain      string
		wantEffort  string
		wantProfile string
		wantModel   string
	}{
		{name: "mechanical", domain: "mechanical", wantEffort: "low", wantProfile: "glm", wantModel: glmModel},
		{name: "code", domain: "code", wantEffort: "high", wantProfile: "deepseek", wantModel: dsModel},
		{name: "architecture", domain: "architecture", wantEffort: "medium", wantProfile: "sol", wantModel: solModel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := runCLI(t, 0, "dispatch", "--dry-run", "--json", "--domain", tc.domain, "work")
			var d Decision
			if err := json.Unmarshal([]byte(out), &d); err != nil {
				t.Fatalf("decode decision %q: %v", out, err)
			}
			if d.Task.Domain != tc.domain {
				t.Fatalf("task domain = %q, want %q", d.Task.Domain, tc.domain)
			}
			if d.Pick == nil || d.Pick.Profile != tc.wantProfile || d.Pick.Model != tc.wantModel || d.Pick.Effort != tc.wantEffort {
				t.Fatalf("pick = %+v, want %s/%s effort=%s", d.Pick, tc.wantProfile, tc.wantModel, tc.wantEffort)
			}
			if d.Pick.Samples != 3 {
				t.Fatalf("samples = %d, want 3 matching settled turns", d.Pick.Samples)
			}
		})
	}
}

const frontierLLMError = "API Error: deepseek-v4.1-flash can't help with this. Start a new session to continue.\nDetails: `[frontier_llm]`\nMessage ID: msg_bdrk_... (error type invalid_request)"

func TestFailureClassifiesFrontierLLMRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string
		want  string
	}{
		{"exact issue payload", []string{frontierLLMError}, "refused"},
		{"marker only", []string{"Details: [frontier_llm]"}, "refused"},
		{"phrase only", []string{"API Error: deepseek-v4.1-flash can't help with this. Start a new session to continue."}, "refused"},
		{"uppercase phrase", []string{"API Error: MODEL CAN'T HELP WITH THIS."}, "refused"},
		{"curly apostrophe phrase", []string{"API Error: model can’t help with this."}, "refused"},
		{"split fields with invalid_request", []string{"invalid_request", frontierLLMError}, "refused"},
		{"content_filter control", []string{"API Error: content_filter (error type invalid_request)"}, "refused"},
		{"model_refusal control", []string{"API Error: model_refusal (error type invalid_request)"}, "refused"},
		{"plain invalid_request", []string{"API Error: invalid_request"}, "request"},
		{"invalid_request without safeguard text", []string{"API Error: model returned 400 (error type invalid_request)"}, "request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := failure(tc.parts...); got != tc.want {
				t.Fatalf("failure(%q) = %q, want %q", tc.parts, got, tc.want)
			}
		})
	}
}

func TestDispatchFrontierLLMRefusalMatchesRefusalHandling(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		wantExit     int
		wantFailure  string
	}{
		{"frontier_llm invalid_request", frontierLLMError, 21, "refused"},
		{"can't help phrase", "API Error: deepseek-v4.1-flash can't help with this. Start a new session to continue.", 21, "refused"},
		{"content_filter control", "API Error: content_filter (error type invalid_request)", 21, "refused"},
		{"model_refusal control", "API Error: model_refusal (error type invalid_request)", 21, "refused"},
		{"plain invalid_request", "API Error: invalid_request", 1, "request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.result)
			if err != nil {
				t.Fatal(err)
			}
			lines := fmt.Sprintf("{\"type\":\"assistant\",\"message\":{\"model\":\"alpha\"}}\n{\"type\":\"result\",\"is_error\":true,\"result\":%s}\n", encoded)
			e := worker(t, Config{}, "cat <<'CCMORPH_RESULT'\n"+lines+"CCMORPH_RESULT\nexit 1")
			runCLI(t, tc.wantExit, "dispatch", "--id", "job-refusal", "work")
			rows := hookOutcomes(t, e)
			if len(rows) != 1 || rows[0].ID != "job-refusal" || rows[0].Failure != tc.wantFailure || rows[0].End == 0 {
				t.Fatalf("outcomes = %+v, want single %s outcome", rows, tc.wantFailure)
			}
			var state map[string]record
			if err := read(data("state.json"), &state); err != nil {
				t.Fatal(err)
			}
			if rec := state["alpha/alpha"]; rec.Warm != 0 || rec.Until != 0 || rec.Failures != 0 {
				t.Fatalf("state[alpha/alpha] = %+v, want no model warm or backoff", rec)
			}
			if rec := state["alpha"]; rec.Warm != 0 || rec.Until != 0 || rec.Failures != 0 {
				t.Fatalf("state[alpha] = %+v, want no provider warm or backoff", rec)
			}
		})
	}
}

func TestHookFrontierLLMRefusalMatchesRefusalHandling(t *testing.T) {
	for _, tc := range []struct {
		name, eventError, message string
		async                     bool
		wantFailure               string
	}{
		{"sync frontier_llm invalid_request", "invalid_request", frontierLLMError, false, "refused"},
		{"async frontier_llm invalid_request", "invalid_request", frontierLLMError, true, "refused"},
		{"sync marker only", "invalid_request", "Details: [frontier_llm]", false, "refused"},
		{"sync can't help phrase", "invalid_request", "API Error: deepseek-v4.1-flash can't help with this. Start a new session to continue.", false, "refused"},
		{"sync content_filter control", "invalid_request", "API Error: content_filter (error type invalid_request)", false, "refused"},
		{"sync model_refusal control", "invalid_request", "API Error: model_refusal (error type invalid_request)", false, "refused"},
		{"sync plain invalid_request", "invalid_request", "API Error: model returned 400 (error type invalid_request)", false, "request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Enabled: true, Profiles: map[string]Policy{"free": {Disabled: true}, "freetop": {Disabled: true}, "other": {Disabled: true}}}
			env := hookSetup(t, cfg, hookDefaultConfs())
			id := "tu-refusal"
			code, out, stderr := hookRun(t, "pre", map[string]any{
				"session_id":  "s1",
				"tool_name":   "Agent",
				"tool_use_id": id,
				"tool_input":  map[string]any{"prompt": "@ccmorph code\nfix bug"},
			})
			if code != 0 {
				t.Fatalf("pre exit %d (stderr=%q)", code, stderr)
			}
			hookAssertAllowed(t, out)
			pending := "pending:" + id
			event := map[string]any{
				"session_id":             "s1",
				"hook_event_name":        "StopFailure",
				"error":                  tc.eventError,
				"last_assistant_message": tc.message,
			}
			if tc.async {
				code, _, stderr = hookRun(t, "post", map[string]any{
					"session_id":  "s1",
					"tool_name":   "Agent",
					"tool_use_id": id,
					"tool_response": map[string]any{
						"status":  "async_launched",
						"agentId": "ag-refusal",
					},
				})
				if code != 0 {
					t.Fatalf("async post exit %d (stderr=%q)", code, stderr)
				}
				pending = "pending:ag-refusal"
				event["agent_id"] = "ag-refusal"
			}
			code, _, stderr = hookRun(t, "stopfailure", event)
			if code != 0 {
				t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
			}
			st := hookState(t, env)
			if st[pending].Pending != nil {
				t.Fatalf("%s not cleared by stopfailure", pending)
			}
			key := "acct/claude-sonnet-4-6"
			if rec := st[key]; rec.Warm != 0 || rec.Until != 0 || rec.Failures != 0 {
				t.Fatalf("state[%s] = %+v, want no model warm or backoff", key, rec)
			}
			if rec := st["acct"]; rec.Warm != 0 || rec.Until != 0 || rec.Failures != 0 {
				t.Fatalf("state[acct] = %+v, want no provider warm or backoff", rec)
			}
			rows := hookOutcomes(t, env)
			if len(rows) != 1 || rows[0].ID != id || rows[0].Failure != tc.wantFailure || rows[0].End == 0 {
				t.Fatalf("outcomes = %+v, want single %s outcome", rows, tc.wantFailure)
			}
		})
	}
}

func TestDispatchEffortPreflightFallback(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		flags                   []string
		wantProfile, wantEffort string
	}{
		{name: "automatic_retries_same_model", wantProfile: "alpha", wantEffort: "medium"},
		{name: "explicit_effort_retries_another_model", flags: []string{"--effort", "high"}, wantProfile: "gamma", wantEffort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := worker(t, Config{}, `if test "$2" = alpha && test "$7" = high; then
  printf '%s\n' '{"type":"result","is_error":true,"result":"unsupported effort","num_turns":0,"usage":{"input_tokens":0}}'
  exit 1
fi
printf '%s\n' '{"type":"result","result":"done","usage":{"output_tokens":3}}'`)
			const bench = `{"models":[{"id":"alpha","variants":[{"effort":"high","eng":75},{"effort":"medium","eng":60}]}]}`
			if err := os.WriteFile(e.benchmarks, []byte(bench), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"dispatch", "--domain", "code"}, tc.flags...)
			if got := runCLI(t, 0, append(args, "work")...); got != "done\n" {
				t.Fatalf("worker result = %q, want done", got)
			}
			state := hookState(t, e)
			if got := state["alpha/alpha/high"].Until; got == 0 || state["alpha/alpha"].Until != 0 || state["alpha"].Until != 0 {
				t.Fatalf("backoff must be scoped to alpha/alpha/high, got %+v", state)
			}
			rows := hookOutcomes(t, e)
			if len(rows) != 2 {
				t.Fatalf("outcomes = %+v, want one failed attempt and one successful retry", rows)
			}
			if first := rows[0]; first.Attempt != 1 || first.Profile != "alpha" || first.Model != "alpha" || first.Effort != "high" || !first.Preflight || first.Failure != "effort" {
				t.Fatalf("first attempt = %+v, want alpha/alpha/high effort preflight rejection", first)
			}
			if retry := rows[1]; retry.Attempt != 2 || retry.Profile != tc.wantProfile || retry.Model != tc.wantProfile || retry.Effort != tc.wantEffort || retry.Failure != "" {
				t.Fatalf("retry = %+v, want successful %s/%s/%s", retry, tc.wantProfile, tc.wantProfile, tc.wantEffort)
			}
		})
	}
}
