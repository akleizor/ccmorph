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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
)

func hookEnv(t *testing.T, enabled bool) string {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(WorkerEnv, "")
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "") // the suite may itself run inside an edge session
	// or inside a budgeted dispatch: the launch env's task and cap reach dispatchPolicy.
	t.Setenv("CCMORPH_TASK", "")
	t.Setenv("CCMORPH_BUDGET_USD", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv(agentproxy.DirEnv, "") // or inside a session behind the agent proxy
	for _, a := range []string{"OPUS", "SONNET", "HAIKU"} {
		t.Setenv(modelid.TierEnvKey(a), "")
	}
	for _, n := range []string{"here", "there"} {
		if err := os.WriteFile(filepath.Join(root, n+".conf"), []byte("type=sub\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetEnabled(enabled); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	// Decide arms the process-wide ledger budget from a hook's deadline; the
	// next test starts unarmed.
	t.Cleanup(func() { armLock(time.Time{}) })
	return root
}

func quotaSnapshot(t *testing.T, used map[string]float64) {
	reset := time.Now().Add(150 * time.Minute).Unix()
	var entries []quota.Entry
	for n, u := range used {
		u := u
		entries = append(entries, quota.Entry{Profile: n, Kind: "claude", Windows: []quota.Window{{ID: "5h", Used: &u, ResetsAt: &reset}}})
	}
	if err := writeJSON(filepath.Join(routerDir(), "quota.json"), snapshot{ReadAt: nowSec(), Entries: entries}); err != nil {
		t.Fatal(err)
	}
}

const agentCall = `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"Fix the bug in parse()","description":"fix"}}`

func TestPreToolUseRunsASameProfilePickNativelyAndAnotherProfilesPickFallsBackToTheSessionsOwn(t *testing.T) {
	hookEnv(t, true)
	quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.9})
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"updatedInput"`) || !strings.Contains(out.String(), `"model":"sonnet"`) {
		t.Fatalf("same-profile pick runs natively: %s", out.String())
	}
	if ok, err := ledgerUpdate("tu1", Row{"seen": true}); !ok || err != nil {
		t.Fatalf("the native route is in the ledger under its tool_use_id: ok=%v err=%v", ok, err)
	}
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})
	out.Reset()
	PreToolUse(strings.NewReader(agentCall), &out)
	if strings.Contains(out.String(), `"deny"`) || !strings.Contains(out.String(), "→ here · sonnet") {
		t.Fatalf("another profile's pick never denies the call; the session's own sonnet runs it: %s", out.String())
	}
}

// A failed run whose text names no quota, auth or timeout is still not an
// answer: it must be ledgered as an error and back its model off, exactly as
// Dispatch's status != 0 fallback does.
func TestAHookFailureWithUnmatchedTextIsLedgeredErrorAndBacksTheModelOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		hook  func(io.Reader, io.Writer)
	}{
		{"post tool use", `{"tool_name":"Agent","tool_use_id":"tu1","tool_response":{"content":[{"type":"text","text":"the model stopped halfway"}],"is_error":true}}`, PostToolUse},
		{"subagent stop", `{"agent_type":"general-purpose","agent_id":"tu1","last_assistant_message":"the model stopped halfway","status":"failed"}`, SubagentStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookEnv(t, true)
			ledgerAppend(Row{"id": "route-1", "tool_use_id": "tu1", "profile": "here", "model": "sonnet",
				"brief": "fix the bug", "domain": "code", "tier": "mid", "outcome": nil})
			var out bytes.Buffer
			tc.hook(strings.NewReader(tc.event), &out)
			rows := readRows(ledgerPath())
			if len(rows) != 1 {
				t.Fatalf("ledger rows: %v", rows)
			}
			if got := rows[0]["outcome"]; got != "error" {
				t.Fatalf("outcome %v, want error: a failure is not a real answer", got)
			}
			if rows[0]["quality"] != nil {
				t.Fatalf("the failure verdict reached the decider: %v", rows[0])
			}
			if unavailableUntil("here/sonnet") <= nowSec() {
				t.Fatal("the failed model is still routable")
			}
		})
	}
}

func TestAHookPathQuotaReadNeverRunsTheLiveSweep(t *testing.T) {
	hookEnv(t, true) // a fresh state dir: no stored quota snapshot
	calls := 0
	old := QuotaInput
	QuotaInput = func(names []string) string {
		calls++
		return ""
	}
	defer func() { QuotaInput = old }()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	d, err := Decide(c, Request{Prompt: "Fix the bug in parse()", Deadline: time.Now().Add(16 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("kind 16: the hook started the live quota sweep %d time(s) — a cold cache made the hook path run unbounded work it cannot finish inside its deadline; fix: keep the hook cached-only even when no snapshot exists, and answer the missing reading without sweeping", calls)
	}
	if notes := strings.Join(d.Notes, "\n"); !strings.Contains(notes, "no stored quota reading") {
		t.Fatalf("kind 16: the missing reading is not named in the notes: %v — a cold cache must be answered cached-only, not by a live sweep the hook cannot bound; fix: keep the hook cached-only even when no snapshot exists and name the missing reading", d.Notes)
	}
}

func TestHooksStayQuietWhileTheRouterIsOffOrTheModelIsPinned(t *testing.T) {
	hookEnv(t, false)
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if out.Len() != 0 {
		t.Fatalf("router off: %s", out.String())
	}
	if err := SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	PreToolUse(strings.NewReader(`{"tool_name":"Agent","tool_input":{"prompt":"x","model":"opus"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("an explicit model is the caller's: %s", out.String())
	}
}

func TestPreToolUseRespectsAgentFrontmatterPinnedModel(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	hookEnv(t, true)
	quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.9})
	shared := filepath.Join(fakeHome, ".claude", "agents")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "Explore.md"), []byte("---\nname: Explore\nmodel: haiku # fast\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "Flex.md"), []byte("---\nname: Flex\nmodel: inherit\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	t.Chdir(proj)

	// Shared Explore pins model: haiku — PreToolUse must leave it alone.
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"tool_name":"Agent","tool_input":{"subagent_type":"Explore","prompt":"search files"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("agent frontmatter model: haiku must stay pinned, got %s", out.String())
	}

	// model: inherit is not pinned, so the router still routes it.
	if got := agentPinnedModel("Flex"); got != "" {
		t.Fatalf("model: inherit must not count as pinned, got %q", got)
	}

	// Project-level override without a pinned model overrides ~/.claude/agents.
	if err := os.MkdirAll(filepath.Join(proj, ".claude", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".claude", "agents", "Explore.md"), []byte("---\nname: Explore\nmodel: inherit\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := agentPinnedModel("Explore"); got != "" {
		t.Fatalf("project override with model: inherit must override shared Explore.md, got %q", got)
	}
}

func TestAGatewayRefusalBacksOffTheModelAndASubscriptionRefusalTheAccount(t *testing.T) {
	root := hookEnv(t, true)
	if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gemini-4-carbon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := LoadConfig()
	ledgerAppend(Row{"id": "g", "profile": "gw", "model": "gemini-4-carbon"})
	complete(c, "g", "", "auth")
	if unavailableUntil("gw") != 0 || unavailableUntil("gw/gemini-4-carbon") == 0 {
		t.Fatal("a gateway's 403 must back off that model only, never the whole gateway")
	}
	ledgerAppend(Row{"id": "s", "profile": "there", "model": "claude-opus-5-5"})
	complete(c, "s", "", "quota")
	if unavailableUntil("there") == 0 {
		t.Fatal("a subscription's quota refusal is the account's")
	}
}

func TestPreToolUseNeverBlocksWhenNoProfileCanTakeTheCall(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the host's ~/.claude/agents never leaks into this fixture
	root := hookEnv(t, true)
	// "worker" is defined only inside this session's profile home — the one
	// shape that is not portable — so only the session profile may take it,
	// and its quota is spent while "there" sits idle.
	if err := os.MkdirAll(filepath.Join(root, "profiles", "here", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "here", "agents", "worker.md"), []byte("---\nname: worker\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	quotaSnapshot(t, map[string]float64{"here": 1, "there": 0.1})
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu2","tool_input":{"prompt":"Fix the bug in parse()","subagent_type":"worker"}}`), &out)
	if strings.Contains(out.String(), `"deny"`) {
		t.Fatalf("an unplaceable call runs as asked, never denied: %s", out.String())
	}
	b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl"))
	if err != nil || !strings.Contains(string(b), "tu2") || !strings.Contains(string(b), "no profile serves this agent's domain and tier") {
		t.Fatalf("the session-only agent on an exhausted session is recorded unrouted, never handed to the idle profile: %s %v", b, err)
	}
}

// A subagent name is portable — every profile can run it — unless its definition
// file is held solely inside this session's profile home. That leaves portable:
// Claude Code built-ins with no .md file (web-fetch, Plan, ...), plugin agents,
// project agents under <cwd>/.claude/agents/, and shared harness agents under
// ~/.claude/agents/, which util.SetupProfile symlinks into every provisioned
// profile. The stores are told apart as files (os.SameFile), never as path
// strings: profile dirs are symlinks and homes have many spellings.
func TestPortableAgentTreatsANameWithNoDefinitionAsBuiltIn(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome) // the host's ~/.claude/agents never leaks into this fixture
	shared := filepath.Join(fakeHome, ".claude", "agents")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"harness.md", "linked.md", "override.md"} {
		if err := os.WriteFile(filepath.Join(shared, name), []byte("---\nname: shared\n---\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := t.TempDir()
	agents := filepath.Join(profile, "agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agents, "local.md"), []byte("---\nname: local\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agents, "override.md"), []byte("---\nname: the profile's own\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(shared, "linked.md"), filepath.Join(agents, "linked.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(profile, "gone.md"), filepath.Join(agents, "dangling.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(agents, "subdir.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	// Names with no definition file anywhere are built in; a dot name is no name
	// a definition file could answer; a broken link and a directory are no
	// definition; a per-file link to the shared store is the store's own file;
	// and "harness" the profile never copied has no local file to pin it.
	for _, agent := range []string{"", "web-fetch", "Plan", "Explore", "general-purpose",
		"pstack:worker", "../CLAUDE", ".", "..", "dangling", "subdir", "harness", "linked"} {
		if !portableAgent(agent) {
			t.Fatalf("every profile can run %q: no definition is held solely in this profile home", agent)
		}
	}
	// A real file inside this profile home is local unless it is the shared
	// store's own file: "override" shadows the store's namesake as a distinct file.
	for _, agent := range []string{"local", "override"} {
		if portableAgent(agent) {
			t.Fatalf("%q is defined only inside this session's profile home", agent)
		}
	}
	// A project agent defines itself under the cwd, not in the profile home:
	// every profile runs the project's own .claude/agents.
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".claude", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".claude", "agents", "proj.md"), []byte("---\nname: proj\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)
	if !portableAgent("proj") {
		t.Fatal("a project agent runs on every profile")
	}
	// The provisioned layout (util.SetupProfile): the profile's agents dir is a
	// link to the store, so every name it holds is the store's file, portable.
	provisioned := t.TempDir()
	if err := os.Symlink(shared, filepath.Join(provisioned, "agents")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", provisioned)
	for _, agent := range []string{"harness", "linked", "override"} {
		if !portableAgent(agent) {
			t.Fatalf("a shared harness agent is portable to every profile: %q", agent)
		}
	}
	// The home store answers under every spelling: no override, a trailing
	// slash, or a symlink to the dir — the same file each way.
	linkCfg := filepath.Join(t.TempDir(), "cfg")
	if err := os.Symlink(filepath.Join(fakeHome, ".claude"), linkCfg); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []string{"", filepath.Join(fakeHome, ".claude") + string(filepath.Separator), linkCfg} {
		t.Setenv("CLAUDE_CONFIG_DIR", cfg)
		if !portableAgent("harness") {
			t.Fatalf("CLAUDE_CONFIG_DIR=%q names the shared store itself: harness agents stay portable", cfg)
		}
	}
	// A chain of two links — profile dir to the home's, the home's to a store
	// elsewhere — still reaches one file the shared store keeps.
	store := t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "harness.md"), []byte("---\nname: shared\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chainedHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(chainedHome, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, filepath.Join(chainedHome, ".claude", "agents")); err != nil {
		t.Fatal(err)
	}
	chained := t.TempDir()
	if err := os.Symlink(filepath.Join(chainedHome, ".claude", "agents"), filepath.Join(chained, "agents")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", chainedHome)
	t.Setenv("CLAUDE_CONFIG_DIR", chained)
	if !portableAgent("harness") {
		t.Fatal("two links, one shared file: portable")
	}
}

// The session profile may be reserved (alex is the account this Mac signs in
// with; the router never routes to it). A built-in agent and a shared harness
// agent (~/.claude/agents/, whose store util.SetupProfile symlinks into the
// profile home) must still reach the profile that serves their domain and tier,
// through the agent proxy, instead of dead-ending on the reserved session (#1365).
func TestPreToolUseRoutesABuiltInAgentWhoseUndefinedNameIsNotLocal(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome) // the host's ~/.claude/agents never leaks into this fixture
	root := hookEnv(t, true)
	dir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, dir)
	shared := filepath.Join(fakeHome, ".claude", "agents")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "harness.md"), []byte("---\nname: harness\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "profiles", "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(root, "profiles", "here", "agents")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "there.conf"), []byte("type=token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles == nil {
		c.Profiles = map[string]ProfileConfig{}
	}
	c.Profiles["here"] = ProfileConfig{Class: "subscription", Reserved: true}
	if err := writeJSON(ConfigPath(), c); err != nil {
		t.Fatal(err)
	}
	quotaSnapshot(t, map[string]float64{"there": 0.1})

	for _, call := range []struct{ id, agent string }{
		{"tu3", "web-fetch"}, // a Claude Code built-in: no definition file anywhere
		{"tu4", "harness"},   // a shared harness agent, linked into this profile's home
	} {
		var out bytes.Buffer
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"`+call.id+`","tool_input":{"prompt":"Fetch https://artificialanalysis.ai/data-api/docs","subagent_type":"`+call.agent+`"}}`), &out)
		if !strings.Contains(out.String(), "→ there · ") || !strings.Contains(out.String(), "through the agent proxy") {
			t.Fatalf("%q routes past the reserved session: %s", call.agent, out.String())
		}
		if b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl")); err == nil && strings.Contains(string(b), call.id) {
			t.Fatalf("%q was recorded unrouted: %s", call.agent, b)
		}
	}
}

// gateProfile adds an API profile serving kimi-k3 (the user's first choice, with
// no native alias) beside a Claude sonnet and a small haiku-tier model.
func gateProfile(t *testing.T, root string) {
	t.Helper()
	conf := "model=kimi-k3\nenv.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5\nenv.ANTHROPIC_DEFAULT_HAIKU_MODEL=deepseek-v4.1-flash\n"
	if err := os.WriteFile(filepath.Join(root, "gate.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigPath(), []byte(`{"enabled":true,"order":["kimi-k3"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// edgeSession makes this process a Remote Control edge session whose switch word is word.
func edgeSession(t *testing.T, root, word string, ports map[string]int) {
	t.Helper()
	bridge := filepath.Join(root, "profiles", ".rc-bridge")
	if err := os.MkdirAll(filepath.Join(bridge, "edges"), 0o700); err != nil {
		t.Fatal(err)
	}
	if word != "" {
		if err := os.WriteFile(filepath.Join(bridge, "inference"), []byte(word+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for route, port := range ports {
		if err := os.WriteFile(filepath.Join(bridge, "edges", route+".json"), []byte(fmt.Sprintf(`{"pid":1,"port":%d}`, port)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
}

// A Remote Control edge session keeps the account profile as its config dir
// while inference goes where the edge's word says — believed as the edge's
// proxy believes it, a name only with its published hold; the router must
// route for that answer (2026-11-24: 160 Agent calls ran on the parent's Opus).
func TestSessionProfileInAnEdgeSessionIsWhereInferenceRuns(t *testing.T) {
	root := hookEnv(t, true)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670") // a user's own loopback proxy is not an edge
	if got := SessionProfile(); got != "here" {
		t.Fatalf("no edge record: want the config dir's profile, got %q", got)
	}
	for _, c := range []struct {
		word  string
		ports map[string]int
		want  string
	}{
		{"route", map[string]int{"llmgate": 47670, "other": 47100}, "llmgate"},
		{"", map[string]int{"llmgate": 47670}, "llmgate"}, // a missing switch file is "route"
		{"account", map[string]int{"llmgate": 47670}, "here"},
		// #1187 (kind 59): a name is not its own proof. The edge's proxy serves
		// a switched-in profile only while it has published holding one, and a
		// word left behind by a restart answers the route — the stale-word
		// divergence #595 and #873 pinned is closed. The positive case (a word
		// the edge has published) belongs to the word's owner: see
		// agentproxy.TestEdgeSessionProfileUsesTheOwnersSelectionAndHeldEvidence.
		{"there", map[string]int{"llmgate": 47670}, "llmgate"},
		{"route", map[string]int{"other": 47100}, ""},
		{"switched_in", map[string]int{"llmgate": 47670}, "llmgate"},
	} {
		os.RemoveAll(filepath.Join(root, "profiles", ".rc-bridge"))
		edgeSession(t, root, c.word, c.ports)
		if got := SessionProfile(); got != c.want {
			t.Errorf("word %q, edges %v: want %q, got %q", c.word, c.ports, c.want, got)
		}
	}
}

// A pick with no native alias is not the end of the call: the router decides
// again among the aliases the session runs, so the call never inherits the parent's model.
func TestPreToolUseDecidesAgainAmongNativeAliasesWhenThePickHasNone(t *testing.T) {
	root := hookEnv(t, true)
	gateProfile(t, root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "gate"))
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"sonnet"`) {
		t.Fatalf("the native sonnet runs the call: %q", out.String())
	}
	// With no native alias at all, the call is still left as written.
	t.Setenv(modelid.TierEnvKey("sonnet"), "gpt-x")
	t.Setenv(modelid.TierEnvKey("haiku"), "gpt-y")
	t.Setenv(modelid.TierEnvKey("opus"), "gpt-z")
	out.Reset()
	PreToolUse(strings.NewReader(agentCall), &out)
	if out.Len() != 0 {
		t.Fatalf("no native alias leaves the call as written: %s", out.String())
	}
}

func TestPreToolUseNativeFallbackFindsSessionOptionPastShortlistCap(t *testing.T) {
	root := hookEnv(t, true)
	gateProfile(t, root)
	// Add 8 higher-priority models on other profiles so gate's native sonnet
	// sits past Decision.Shortlist's 8-entry display cap.
	order := make([]string, 0, 9)
	for i := range 8 {
		name := fmt.Sprintf("other%d", i)
		model := fmt.Sprintf("kimi-k%d", i+10)
		order = append(order, model)
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte("model="+model+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	order = append(order, "kimi-k3")
	orderJSON, _ := json.Marshal(order)
	if err := os.WriteFile(ConfigPath(), []byte(fmt.Sprintf(`{"enabled":true,"order":%s}`, orderJSON)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "gate"))
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"sonnet"`) {
		t.Fatalf("session-native sonnet past shortlist cap should still be picked: %q", out.String())
	}
}

// The two routes of one PreToolUse share the hook's one budget: hookBudget is
// documented as an absolute window under the host's 20 s kill, and Decide
// stores its deadline as the process's ledger-lock budget, so a second Decide
// that re-arms it lets the hook run past the kill mid-ledger-write (#873).
// The assertion reads the stored ledgerDeadline at the first route's
// classification and after the fallback, so it pins the arithmetic, not a
// timing race.
func TestPreToolUseHandsBothRoutesOneBudget(t *testing.T) {
	root := hookEnv(t, true)
	gateProfile(t, root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "gate"))
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	quotaSnapshot(t, map[string]float64{"here": 0.5, "there": 0.5})
	// The stub decider call is the first route's measurable cost. At its first
	// arrival the first Decide has armed its budget, so the value stored then
	// is the hook's one window; time it with the hook already running.
	var asked atomic.Bool
	var askedAt, firstArmed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, classify := body.Questions["domain"]; classify && !asked.Swap(true) {
			askedAt.Store(time.Now().UnixNano())
			firstArmed.Store(ledgerDeadline.Load())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
			"domain": map[string]string{"choice": "code"}, "tier": map[string]string{"choice": "mid"},
			"family": map[string]string{"choice": "kimi"},
		}})
	}))
	defer srv.Close()
	if err := os.WriteFile(ConfigPath(), []byte(fmt.Sprintf(`{"enabled":true,"order":["kimi-k3"],"decider":{"url":%q}}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	old := hookBudget
	hookBudget = 4 * time.Second
	t.Cleanup(func() { hookBudget = old })

	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"sonnet"`) {
		t.Fatalf("both routes ran so the native sonnet answers: %s", out.String())
	}
	if !asked.Load() {
		t.Fatal("the stub decider never answered: the first route never ran, and the test proves nothing")
	}
	first, got := firstArmed.Load(), ledgerDeadline.Load()
	if first == 0 {
		t.Fatalf("kind 16: the first route's classification ran with no ledger deadline armed (first %v, final %v) — a deadline only cooperative steps honour does not bound the work; fix: arm one absolute deadline once at the hook's entry and hand it to both Decide calls",
			time.Unix(0, first), time.Unix(0, got))
	}
	if got != first {
		t.Fatalf("kind 16: the fallback route re-armed the hook's ledger budget (first %v, final %v) — rearming a relative budget for the fallback route extends the ledger-lock wait past the host's hook window, and a hook killed mid-reserve leaves a torn line and no updatedInput, so the Agent call runs on the parent's model; fix: compute one absolute deadline at the hook's entry and pass it to both Decide calls",
			time.Unix(0, first), time.Unix(0, got))
	}
	if windowEnd := time.Unix(0, askedAt.Load()).Add(hookBudget); time.Unix(0, got).After(windowEnd) {
		t.Fatalf("kind 16: the ledger deadline %v runs past the hook's start plus hookBudget (%v) (first %v, final %v) — rearming a relative budget for the fallback route extends the ledger-lock wait past the host's hook window, and a hook killed mid-write never prints its updatedInput, so the Agent call runs on the parent's model; fix: compute one absolute deadline at the hook's entry and pass it to both Decide calls",
			time.Unix(0, got), windowEnd, time.Unix(0, first), time.Unix(0, got))
	}
}

// In an edge session the route's own pick runs as picked: kimi-k3 has no alias
// in the session, so the proxy names it for that agent under the "route" word,
// with nothing to hold (the edge serves its route already).
func TestPreToolUseInAnEdgeSessionRunsTheRoutesPickThroughTheEdge(t *testing.T) {
	root := hookEnv(t, true)
	gateProfile(t, root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	edgeSession(t, root, "route", map[string]int{"gate": 47670})
	defer func(f func(context.Context, string, string) error) { rcHold = f }(rcHold)
	rcHold = func(context.Context, string, string) error { t.Fatal("the edge's own route needs no hold"); return nil }
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), "→ gate · kimi-k3") || !strings.Contains(out.String(), "through the edge") {
		t.Fatalf("the route's pick runs through the edge: %q", out.String())
	}
	b, err := os.ReadFile(filepath.Join(root, "profiles", ".rc-bridge", "agents", "pending", "s1", agentproxy.PromptKey("Fix the bug in parse()")+".json"))
	if err != nil || string(b) != `{"model":"kimi-k3","word":"route"}` {
		t.Fatalf("the pick names the route word and its model: %s %v", b, err)
	}
}

// #852 (residual site from the merge gate): the edge-record scan globs
// .rc-bridge/edges under the user-settable state root, which must stay
// literal. A root with an unclosed `[` made the joined pattern invalid, the
// ignored error enumerated no records, and SessionProfile failed to find the
// matching edge profile for an edge session.
func TestSessionProfileReadsEdgesUnderABracketedRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state[6")
	bridge := filepath.Join(root, "profiles", ".rc-bridge")
	if err := os.MkdirAll(filepath.Join(bridge, "edges"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bridge, "edges", "llmgate.json"),
		[]byte(`{"pid":1,"port":47670}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
	t.Setenv("https_proxy", "")
	if got := SessionProfile(); got != "llmgate" {
		t.Fatalf("edge record under a root holding `[`: got %q, want llmgate", got)
	}
}

// #1187: the hook asks the edge's owner with this session's own id, so
// `--switch --session`'s word decides the session profile exactly as it
// decides the proxy's routing. Here the shared word would answer the account
// profile "here" while the session's own word answers the route "there": only
// a hook that passed ev.SessionID can tell them apart, and the pick is made
// among the session's profiles, so the routing context names the one chosen.
func TestPreToolUseFollowsTheSessionsOwnEdgeWord(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the host's ~/.claude/agents never leaks into this fixture
	root := hookEnv(t, true)
	edgeSession(t, root, "account", map[string]int{"there": 47670})
	sessions := filepath.Join(root, "profiles", ".rc-bridge", "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "s1"), []byte("route\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// "worker" is defined only inside the config dir's profile home, so the call
	// is decided among the session's profiles only — which makes the session
	// answer observable.
	if err := os.MkdirAll(filepath.Join(root, "profiles", "here", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "here", "agents", "worker.md"), []byte("---\nname: worker\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu9","tool_input":{"prompt":"Fix the bug in parse()","subagent_type":"worker"}}`), &out)
	if !strings.Contains(out.String(), `"updatedInput"`) || !strings.Contains(out.String(), "→ there · ") {
		t.Fatalf("kind 59: the session's own edge word must decide the profile the hook routes for: %s", out.String())
	}
	if strings.Contains(out.String(), "→ here") {
		t.Fatalf("the shared word answered where the session's own word says otherwise: %s", out.String())
	}
	// The pick ran on the session's own native alias, not through the edge's
	// proxy: a session-profile answer that only reached "there" globally would
	// hand the pick to the edge instead, with no alias in the input.
	if !strings.Contains(out.String(), `"model":"sonnet"`) || strings.Contains(out.String(), "through the edge") {
		t.Fatalf("the session ran its session-only agent on its own alias: %s", out.String())
	}
}

// In an edge session a pick on another profile still runs as this session's own
// subagent: the hook has the proxy hold that profile, leaves the pick for the
// proxy under the prompt's key, and leaves the model to the proxy. When the
// proxy cannot hold it, the session's native alias runs the call as before.
func TestPreToolUseHandsAnotherProfilesPickToTheEdgeProxy(t *testing.T) {
	root := hookEnv(t, true)
	edgeSession(t, root, "account", map[string]int{"llmgate": 47670})
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})
	var held []string
	hold := error(nil)
	defer func(f func(context.Context, string, string) error) { rcHold = f }(rcHold)
	rcHold = func(_ context.Context, profile, account string) error {
		held = append(held, profile+"@"+account)
		return hold
	}

	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), "→ there · ") || !strings.Contains(out.String(), "through the edge") ||
		strings.Contains(out.String(), `"model":`) || !strings.Contains(out.String(), `"effort":`) {
		t.Fatalf("the pick goes through the edge with no alias: %s", out.String())
	}
	if !slices.Equal(held, []string{"there@here"}) {
		t.Fatalf("the proxy is asked to hold the pick's profile for the account: %v", held)
	}
	pending := filepath.Join(root, "profiles", ".rc-bridge", "agents", "pending", "s1", agentproxy.PromptKey(" Fix the bug in parse()\n")+".json")
	var pick map[string]string
	if b, err := os.ReadFile(pending); err != nil || json.Unmarshal(b, &pick) != nil || pick["word"] != "there" || pick["model"] == "" {
		t.Fatalf("the pick waits for its agent under the prompt's key: %v %v", pick, err)
	}
	if ok, err := ledgerUpdate("tu1", Row{"seen": true}); !ok || err != nil {
		t.Fatalf("the edge route is in the ledger under its tool_use_id: ok=%v err=%v", ok, err)
	}

	hold = errors.New("cannot serve")
	out.Reset()
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"sonnet"`) || strings.Contains(out.String(), "through the edge") {
		t.Fatalf("a profile the proxy cannot hold falls back to the session's own alias: %s", out.String())
	}

	bound := filepath.Join(root, "profiles", ".rc-bridge", "agents", "a1b2.json")
	if err := os.WriteFile(bound, []byte(`{"word":"there"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	SubagentStop(strings.NewReader(`{"agent_type":"general-purpose","agent_id":"a1b2","last_assistant_message":"done"}`), io.Discard)
	if _, err := os.Stat(bound); err != nil {
		t.Fatalf("a stopped agent keeps its binding, so a resume stays on its pick: %v", err)
	}
}

func TestPreToolUseHandsAnotherProfilesPickToTheAgentProxy(t *testing.T) {
	root := hookEnv(t, true)
	dir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, dir)
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.1})
	if err := os.WriteFile(filepath.Join(root, "there.conf"), []byte("type=token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), "→ there · ") || !strings.Contains(out.String(), "through the agent proxy") ||
		strings.Contains(out.String(), `"model":`) {
		t.Fatalf("the pick goes through the agent proxy with no alias: %s", out.String())
	}
	if p, ok := agentproxy.Claim(dir, "s1", "a1", []byte(`{"messages":[{"content":"Fix the bug in parse()"}]}`), time.Now()); !ok || p.Word != "there" || p.Model == "" {
		t.Fatalf("the proxy claims the pick from the agent's prompt: %+v %v", p, ok)
	}
	SubagentStop(strings.NewReader(`{"agent_type":"general-purpose","agent_id":"a1","last_assistant_message":"done"}`), io.Discard)
	if _, ok := agentproxy.Bound(dir, "a1"); !ok {
		t.Fatal("a stopped agent keeps its binding, so a resume stays on its pick")
	}

	// A provider or another subscription account is left for the proxy too.
	for _, typ := range []string{"provider", "sub"} {
		if err := os.WriteFile(filepath.Join(root, "there.conf"), []byte("type="+typ+"\nprovider=codex\nemail=a@b\nmodel=gpt-6.1-terra\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		PreToolUse(strings.NewReader(agentCall), &out)
		if !strings.Contains(out.String(), "through the agent proxy") {
			t.Fatalf("a %s pick goes through the agent proxy: %s", typ, out.String())
		}
	}

	// A profile of a type the proxy cannot carry keeps the
	// session's own alias.
	if err := os.WriteFile(filepath.Join(root, "there.conf"), []byte("type=bogus\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"sonnet"`) || strings.Contains(out.String(), "agent proxy") {
		t.Fatalf("an unservable profile falls back to the session's alias: %s", out.String())
	}
}

// The pending key is agentproxy.PromptKey: sha256 of the stripped prompt, the
// value Python's hashlib gives for "say hi".
func TestPromptKeyMatchesTheProxys(t *testing.T) {
	if got := agentproxy.PromptKey("  say hi\n"); got != "53eae7058490affdf5ca03d9cc9f08b34b7f408f21f6f8a5e397068709243ede" {
		t.Fatal(got)
	}
}

// #959: the pending file names the session that left it, so two edge sessions
// sending one prompt leave two picks instead of one overwriting the other. A
// pick with no valid session to name is never left at all.
func TestTheEdgePickNamesItsSession(t *testing.T) {
	root := hookEnv(t, true)
	prompt := " Fix the bug in parse()\n"
	key := agentproxy.PromptKey(prompt)
	want := map[string]string{"s1": "m1", "s2": "m2"}
	for session, model := range want {
		if err := leavePick(session, prompt, "there", model); err != nil {
			t.Fatalf("leave the pick for %s: %v", session, err)
		}
	}
	for session, model := range want {
		path := filepath.Join(root, "profiles", ".rc-bridge", "agents", "pending", session, key+".json")
		var pick map[string]string
		if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &pick) != nil ||
			pick["word"] != "there" || pick["model"] != model {
			t.Fatalf("pick for %s waits in its session's folder: %v %v", session, pick, err)
		}
	}
	for _, session := range []string{"", "../s1", "a/b", "s 1"} {
		if err := leavePick(session, prompt, "there", "m"); err == nil {
			t.Fatalf("a pick with session %q must not be left: no claim could match it", session)
		}
	}
}

func TestARefusalOnAnUnservedEdgeOrProxyRowPausesNothing(t *testing.T) {
	hookEnv(t, true)
	c, _ := LoadConfig()
	for _, via := range []string{"edge", "proxy"} {
		ledgerAppend(Row{"id": via, "profile": "there", "model": "claude-opus-5-5", via: "there"})
		complete(c, via, "", "quota")
		if unavailableUntil("there") != 0 || unavailableUntil("there/claude-opus-5-5") != 0 {
			t.Fatalf("a %s row nothing proved served must not pause its picked profile", via)
		}
		settled := false
		for _, r := range readRows(ledgerPath()) {
			settled = settled || r.matches(via) && r["outcome"] == "quota"
		}
		if !settled {
			t.Fatalf("the %s row's outcome is still recorded", via)
		}
	}
	// A timeout is the picked model's own failure, so it still backs that model off.
	ledgerAppend(Row{"id": "slow", "profile": "there", "model": "claude-opus-5-5", "proxy": "there"})
	complete(c, "slow", "", "timeout")
	if unavailableUntil("there/claude-opus-5-5") == 0 {
		t.Fatal("a proxy row that timed out must back its picked model off")
	}
}

func TestRCHoldAsksCCMorphRCToStopWithTermAtTheDeadline(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "termed")
	script := "#!/bin/sh\ntrap 'echo term > " + marker + "; exit 0' TERM\nwhile :; do sleep 0.1; done\n"
	if err := os.WriteFile(filepath.Join(dir, "ccmorph-rc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	rcHold(ctx, "there", "here")
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("the deadline must TERM ccmorph-rc so it can finish its handoff, not SIGKILL it")
	}
}

// GH-1138: profileTier dropped the refusal of a conf whose tier env it came to
// read: the tier defaulted silently while the launch names the very same conf.
// It now says the skip line on the hook's stderr path — never the event's
// stdout, which the PreToolUse contract gives to the JSON answer — at most
// once per profile per process, in the one sentence every reader shares.
func TestAHookNamesARefusedConfOncePerProfileOnTheHooksStderrPath(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", "")
	for name, body := range map[string]string{
		"broken": "email=a@b.c\r\n", // a CR on a line: the launch refuses this conf
		"good":   "type=sub\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=opus-x\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resetTierRefusals()
	t.Cleanup(resetTierRefusals)
	var stderr bytes.Buffer
	old := hookStderr
	hookStderr = &stderr
	t.Cleanup(func() { hookStderr = old })

	for _, tier := range modelid.TierWords {
		if got := profileTier("broken", tier); got != "" {
			t.Fatalf(`profileTier("broken", %q) = %q, want ""`, tier, got)
		}
	}
	if got := profileTier("good", "opus"); got != "opus-x" {
		t.Fatalf(`profileTier("good", "opus") = %q, want the env value`, got)
	}
	want := util.SkipNotice("broken", "fix broken.conf, or delete it: ccmorph rm broken")
	t.Run("override", func(t *testing.T) {
		override := filepath.Join(root, "broken.conf")
		t.Setenv("MODEL_WINDOW_PROFILE_CONF", override)
		for _, tier := range modelid.TierWords {
			if got := profileTier("good", tier); got != "" {
				t.Fatalf(`profileTier("good", %q) = %q, want "" with a refused override`, tier, got)
			}
		}
		wantOverride := "skipping invalid profile 'good' — MODEL_WINDOW_PROFILE_CONF=" + strconv.Quote(override) +
			": malformed config for 'broken'; fix that file or unset MODEL_WINDOW_PROFILE_CONF"
		lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
		if !slices.Equal(lines, []string{want, wantOverride}) {
			t.Fatalf("hook stderr = %q, want exactly %q and %q", stderr.String(), want, wantOverride)
		}
	})
}

// resetTierRefusals starts the once-per-process refusal memo fresh, so each
// test sees its first notice for its own names.
func resetTierRefusals() {
	tierRefusalMu.Lock()
	defer tierRefusalMu.Unlock()
	tierRefusalSeen = map[string]bool{}
}

func TestFlatDomainDeciderAndHookUseDomainWithoutTier(t *testing.T) {
	hookEnv(t, true)
	quotaSnapshot(t, map[string]float64{"here": 0.1, "there": 0.9})
	tier := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
			"domain": map[string]string{"choice": "writing"}, "tier": map[string]string{"choice": tier},
		}})
	}))
	defer srv.Close()
	for _, responseTier := range []string{"", "top"} {
		tier = responseTier
		task, note := classifyTask("write notes", &Decider{URL: srv.URL}, nil, time.Second)
		if note != "" || task.Domain != "writing" || task.Tier != "" || task.Source != "decider" {
			t.Fatalf("tier %q: task=%+v note=%q", tier, task, note)
		}
	}
	if err := os.WriteFile(ConfigPath(), []byte(fmt.Sprintf(`{"enabled":true,"decider":{"url":%q}}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), "router: writing → ") || strings.Contains(out.String(), "router: writing/") {
		t.Fatalf("flat domain label in hook: %s", out.String())
	}
}

func TestHookErrorFieldsDriveFailureClassification(t *testing.T) {
	root := hookEnv(t, true)
	if err := os.WriteFile(filepath.Join(root, "gw.conf"),
		[]byte("type=apikey\nbase_url=https://gw.example\nmodel=m1\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Profiles: map[string]ProfileConfig{"gw": {Class: "free"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := nowSec()

	// 1. PostToolUse with empty content and top-level ev.Error reporting an
	//    unsupported effort records the capability mismatch instead of generic error.
	ledgerAppend(Row{
		"id": "native-effort", "tool_use_id": "tu-effort", "ts": now,
		"profile": "gw", "model": "m1", "effort": "medium", "domain": "code", "tier": "mid",
	})
	var out bytes.Buffer
	PostToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-effort","tool_response":{"status":"failed"},"error":"API Error: 400 invalid reasoning_effort: unsupported effort medium"}`), &out)
	if reason := capabilityUnsupportedReason("gw", "m1", "medium", now); reason == "" {
		t.Fatalf("PostToolUse ev.Error did not record capability mismatch; out=%q", out.String())
	}

	// 2. PostToolUse with resp.error reporting balance exhaustion backs off provider gw.
	ledgerAppend(Row{
		"id": "native-bal", "tool_use_id": "tu-bal", "ts": now,
		"profile": "gw", "model": "m1", "effort": "high", "domain": "code", "tier": "mid",
	})
	out.Reset()
	PostToolUse(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-bal","tool_response":{"status":"failed","error":"API Error: 429 insufficient balance"}}`), &out)
	if !isAvailabilityBlocked("gw", now) {
		t.Fatalf("PostToolUse resp.error balance failure did not back off provider gw; out=%q", out.String())
	}

	// 3. SubagentStop with empty last_assistant_message and ev.Error reporting
	//    HTTP 401 backs off provider gw2 via CauseAuth instead of generic empty/error.
	if err := os.WriteFile(filepath.Join(root, "gw2.conf"),
		[]byte("type=apikey\nbase_url=https://gw2.example\nmodel=m2\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ledgerAppend(Row{
		"id": "native-substop", "agent_id": "ag-auth", "ts": now,
		"profile": "gw2", "model": "m2", "effort": "high", "domain": "code", "tier": "mid",
	})
	out.Reset()
	SubagentStop(strings.NewReader(`{"agent_type":"general-purpose","agent_id":"ag-auth","status":"failed","error":"API Error: 401 invalid api key"}`), &out)
	if !isAvailabilityBlocked("gw2", now) {
		t.Fatalf("SubagentStop ev.Error 401 did not back off provider gw2; out=%q", out.String())
	}
}

func TestPostToolUseFailureSettlesHealthLeasesAndInterrupts(t *testing.T) {
	// Verify share/claude-plugin-router/hooks/hooks.json registers PostToolUseFailure
	// for Agent|Task so failed native subagent tool calls never stay unsettled.
	rawHooks, err := os.ReadFile(filepath.Join("..", "share", "claude-plugin-router", "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read router hooks.json: %v", err)
	}
	var hooksDoc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(rawHooks, &hooksDoc); err != nil {
		t.Fatalf("parse router hooks.json: %v", err)
	}
	wantHooks := []struct {
		event   string
		matcher string
		cmd     string
	}{
		{"PostToolUse", "Agent|Task", `"$CLAUDE_PLUGIN_ROOT/../../libexec/ccmorph-core" cli router hook post`},
		{"PostToolUseFailure", "Agent|Task", `"$CLAUDE_PLUGIN_ROOT/../../libexec/ccmorph-core" cli router hook post-failure`},
		{"SubagentStop", "", `"$CLAUDE_PLUGIN_ROOT/../../libexec/ccmorph-core" cli router hook stop`},
	}
	for _, want := range wantHooks {
		entries := hooksDoc.Hooks[want.event]
		if len(entries) == 0 || entries[0].Matcher != want.matcher ||
			len(entries[0].Hooks) == 0 || entries[0].Hooks[0].Command != want.cmd {
			t.Fatalf("unexpected %s registration: %+v (want matcher=%q cmd=%q)", want.event, entries, want.matcher, want.cmd)
		}
	}

	root := hookEnv(t, true)
	for _, p := range []string{"gw", "gw2"} {
		if err := os.WriteFile(filepath.Join(root, p+".conf"),
			[]byte("type=apikey\nbase_url=https://"+p+".example\nmodel=m1\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Profiles: map[string]ProfileConfig{"gw": {Class: "free"}, "gw2": {Class: "free"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := nowSec()

	// 1. Balance exhaustion via CLI dispatch (`hook post-failure`): backs off provider gw,
	//    settles the ledger row, and emits hookEventName=PostToolUseFailure.
	ledgerAppend(Row{
		"id": "native-fail-bal", "tool_use_id": "tu-fail-bal", "ts": now,
		"profile": "gw", "model": "m1", "effort": "high", "domain": "code", "tier": "mid",
	})
	var out, errBuf bytes.Buffer
	rc := Main([]string{"hook", "post-failure"},
		strings.NewReader(`{"hook_event_name":"PostToolUseFailure","tool_name":"Agent","tool_use_id":"tu-fail-bal","error":"API Error: 402 insufficient balance","is_interrupt":false}`),
		&out, &errBuf)
	if rc != 0 {
		t.Fatalf("Main(hook post-failure) rc=%d stderr=%q", rc, errBuf.String())
	}
	if !isAvailabilityBlocked("gw", now) {
		t.Fatalf("PostToolUseFailure 402 balance error did not back off provider gw; out=%q", out.String())
	}
	var hookResp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &hookResp); err != nil {
		t.Fatalf("unmarshal hook output %q: %v", out.String(), err)
	}
	if hookResp.HookSpecificOutput.HookEventName != "PostToolUseFailure" || hookResp.HookSpecificOutput.AdditionalContext == "" {
		t.Fatalf("unexpected hookSpecificOutput: %+v", hookResp.HookSpecificOutput)
	}

	// 2. Effort incompatibility records capability mismatch scoped to (gw2, m1, medium).
	ledgerAppend(Row{
		"id": "native-fail-effort", "tool_use_id": "tu-fail-effort", "ts": now,
		"profile": "gw2", "model": "m1", "effort": "medium", "domain": "code", "tier": "mid",
	})
	out.Reset()
	PostToolUseFailure(strings.NewReader(`{"tool_name":"Task","tool_use_id":"tu-fail-effort","error":"API Error: 400 invalid reasoning_effort: unsupported effort medium"}`), &out)
	if reason := capabilityUnsupportedReason("gw2", "m1", "medium", now); reason == "" {
		t.Fatalf("PostToolUseFailure effort error did not record capability mismatch; out=%q", out.String())
	}

	// 3. User interrupt (is_interrupt: true) settles as aborted and releases probe lease
	//    without backing off gw2/m2 or emitting a misleading retry hint.
	seedHalfOpenProbe(t, "gw2/m2", now)
	if !claimProbeLeaseKeys([]string{"gw2/m2"}, now) {
		t.Fatal("failed to claim probe lease on gw2/m2")
	}
	ledgerAppend(Row{
		"id": "native-fail-int", "tool_use_id": "tu-fail-int", "ts": now,
		"profile": "gw2", "model": "m2", "effort": "high", "domain": "code", "tier": "mid",
	})
	out.Reset()
	PostToolUseFailure(strings.NewReader(`{"tool_name":"Agent","tool_use_id":"tu-fail-int","error":"Request interrupted by user","is_interrupt":true}`), &out)
	if out.Len() != 0 {
		t.Fatalf("user interrupt must not emit retry hint, got %q", out.String())
	}
	if isAvailabilityBlocked("gw2/m2", now) {
		t.Fatal("user interrupt must release probe lease and not cool down gw2/m2")
	}
	var gotOutcome any
	for _, r := range readRows(ledgerPath()) {
		if r.matches("tu-fail-int") {
			gotOutcome = r["outcome"]
			break
		}
	}
	if gotOutcome != "aborted" {
		t.Fatalf("interrupt ledger outcome = %v, want aborted", gotOutcome)
	}

	// 4. Non-Agent/Task tool failure is ignored.
	out.Reset()
	PostToolUseFailure(strings.NewReader(`{"tool_name":"Bash","tool_use_id":"tu-bash","error":"exit status 1"}`), &out)
	if out.Len() != 0 {
		t.Fatalf("non-Agent PostToolUseFailure produced output: %q", out.String())
	}
}

func TestPreToolUseReusesClassificationOnProbeLeaseRetry(t *testing.T) {
	root := hookEnv(t, true)
	gateProfile(t, root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "gate"))
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	t.Setenv(modelid.TierEnvKey("haiku"), "deepseek-v4.1-flash")
	quotaSnapshot(t, map[string]float64{"gate": 0.5})

	// Seed claude-sonnet-5-5 in half-open probe state and pre-claim its probe
	// lease from a racing sibling right when Decide runs, forcing PreToolUse's
	// probe-lease contention retry loop onto attempt 1.
	now := nowSec()
	seedHalfOpenProbe(t, "gate/claude-sonnet-5-5", now)

	var classifyCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, classify := body.Questions["domain"]; classify {
			if classifyCalls.Add(1) == 1 {
				// Simulate a sibling claiming the half-open probe lease between
				// Decide's read and deliver()'s claimProbeLeases on attempt 0.
				_ = claimProbeLeaseKeys([]string{"gate/claude-sonnet-5-5"}, nowSec())
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
			"domain": map[string]string{"choice": "code"}, "tier": map[string]string{"choice": "mid"},
		}})
	}))
	defer srv.Close()

	cfg := fmt.Sprintf(`{"enabled":true,"order":["claude-sonnet-5-5","deepseek-v4.1-flash"],"decider":{"url":%q}}`, srv.URL)
	if err := os.WriteFile(ConfigPath(), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	PreToolUse(strings.NewReader(agentCall), &out)
	if !strings.Contains(out.String(), `"model":"haiku"`) {
		t.Fatalf("expected retry to fall back to haiku after contested sonnet probe lease, got: %s", out.String())
	}
	if got := classifyCalls.Load(); got != 1 {
		t.Fatalf("decider classification POSTs = %d, want 1 across probe-lease retry", got)
	}
	rows := readRows(ledgerPath())
	if len(rows) == 0 || rows[len(rows)-1]["tier_source"] != "decider" {
		t.Fatalf("expected retry ledger row to preserve tier_source=decider, got: %+v", rows)
	}
}

func TestPostToolUseReportsLedgerPersistenceFailures(t *testing.T) {
	t.Run("async update", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := ledgerAppend(Row{"id": "tu-async", "profile": "gw", "model": "m1"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice, out bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })
		event := `{"tool_name":"Agent","tool_use_id":"tu-async","tool_response":{"status":"async_launched","agentId":"ag-1"}}`

		PostToolUse(strings.NewReader(event), &out)
		if out.Len() != 0 {
			t.Fatalf("the hook wrote %q to stdout, want no diagnostic there", out.String())
		}
		if !strings.Contains(notice.String(), "could not record tu-async") {
			t.Fatalf("a failed async ledger update was not reported on stderr: %q", notice.String())
		}
		if row := findLedgerRow("tu-async"); row == nil || row["agent_id"] != nil {
			t.Fatalf("a failed async update changed the row: %v", row)
		}
		if err := os.Chmod(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		PostToolUse(strings.NewReader(event), &out)
		if notice.Len() != 0 {
			t.Fatalf("a successful async update reported a failure: %q", notice.String())
		}
		if row := findLedgerRow("tu-async"); row == nil || row["agent_id"] != "ag-1" {
			t.Fatalf("the async update did not land: %v", row)
		}
	})

	t.Run("unrouted outcome", func(t *testing.T) {
		hookEnv(t, true)
		if err := os.MkdirAll(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice, out bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })
		event := `{"tool_name":"Agent","tool_use_id":"tu-unrouted","tool_input":{"prompt":"fix","model":"claude-pinned"}}`

		PreToolUse(strings.NewReader(event), &out)
		if out.Len() != 0 {
			t.Fatalf("the hook wrote %q to stdout, want no diagnostic there", out.String())
		}
		if !strings.Contains(notice.String(), "could not record unrouted outcome for tu-unrouted") {
			t.Fatalf("a failed unrouted outcome was not reported on stderr: %q", notice.String())
		}
		if _, err := os.Stat(filepath.Join(routerDir(), "outcomes.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("a failed unrouted outcome created outcomes.jsonl: %v", err)
		}
		if err := os.Chmod(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		PreToolUse(strings.NewReader(event), &out)
		if notice.Len() != 0 {
			t.Fatalf("a successful unrouted outcome reported a failure: %q", notice.String())
		}
		if b, err := os.ReadFile(filepath.Join(routerDir(), "outcomes.jsonl")); err != nil || !strings.Contains(string(b), "tu-unrouted") {
			t.Fatalf("the unrouted outcome was not recorded once writable: %q %v", b, err)
		}
	})

	t.Run("settled usage update", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := ledgerAppend(Row{"id": "tu-use", "profile": "gw", "model": "m1", "outcome": "completed"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(routerDir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(routerDir(), 0o700) })
		var notice, out bytes.Buffer
		old := ledgerStderr
		ledgerStderr = &notice
		t.Cleanup(func() { ledgerStderr = old })
		event := `{"tool_name":"Agent","tool_use_id":"tu-use","tool_response":{"status":"completed","content":"done","usage":{"input_tokens":10,"output_tokens":5}}}`

		PostToolUse(strings.NewReader(event), &out)
		if out.Len() != 0 {
			t.Fatalf("the hook wrote %q to stdout, want no diagnostic there", out.String())
		}
		if !strings.Contains(notice.String(), "could not record tu-use") {
			t.Fatalf("a failed settled-row usage update was not reported on stderr: %q", notice.String())
		}
		if row := findLedgerRow("tu-use"); row == nil || row["in_tok"] != nil {
			t.Fatalf("a failed usage update changed the row: %v", row)
		}
		if err := os.Chmod(routerDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		notice.Reset()
		PostToolUse(strings.NewReader(event), &out)
		if notice.Len() != 0 {
			t.Fatalf("a successful settled-row usage update reported a failure: %q", notice.String())
		}
		if row := findLedgerRow("tu-use"); row == nil || row["in_tok"] == nil {
			t.Fatalf("the usage update did not land: %v", row)
		}
	})
}
