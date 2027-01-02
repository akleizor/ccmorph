package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/modelid"
)

type hookEnv struct {
	root       string
	state      string
	home       string
	agentDir   string
	benchmarks string
	rcLog      string
}

var hookMarkerRe = regexp.MustCompile(`\[ccmorph-pin:([0-9a-f]{16})\]`)

func hookDefaultConfs() map[string]string {
	return map[string]string{
		"acct": "type=sub\n" +
			"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-haiku-4-5\n" +
			"env.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6\n" +
			"env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6\n",
		"free":    "type=apikey\nbase_url=https://free.example.test\nmodel=free-model\n",
		"freetop": "type=apikey\nbase_url=https://free.example.test\nmodel=free-top-model\n",
		"other":   "type=apikey\nbase_url=https://other.example.test\nmodel=other-model\n",
	}
}

func hookDefaultLabels() map[string]Label {
	return map[string]Label{
		"free/free-model":        {Family: "demo"},
		"freetop/free-top-model": {Family: "demo"},
		"other/other-model":      {Family: "other"},
	}
}

func hookSetup(t *testing.T, cfg Config, confs map[string]string) hookEnv {
	t.Helper()
	root, state, home, agentDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "acct"))
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv(agentproxy.DirEnv, "")
	t.Setenv(WorkerEnv, "")
	for _, w := range modelid.TierWords() {
		t.Setenv(modelid.TierEnvKey(w), "")
	}

	benchPath := filepath.Join(root, "benchmarks.json")
	if err := os.WriteFile(benchPath, []byte(`{"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Benchmarks.BenchmarksFile = benchPath
	cfg.Benchmarks.BenchmarksURL = ""
	if cfg.Labels == nil {
		cfg.Labels = hookDefaultLabels()
	}
	if err := save(ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	for name, body := range confs {
		if err := os.WriteFile(filepath.Join(root, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return hookEnv{
		root:       root,
		state:      state,
		home:       home,
		agentDir:   agentDir,
		benchmarks: benchPath,
		rcLog:      filepath.Join(root, "rc.log"),
	}
}

func hookCall(verb string, ev map[string]any) (int, map[string]any, string, error) {
	b, err := json.Marshal(ev)
	if err != nil {
		return 0, nil, "", err
	}
	var out, errBuf bytes.Buffer
	code := Main([]string{"hook", verb}, bytes.NewReader(b), &out, &errBuf, nil)
	if strings.TrimSpace(out.String()) == "" {
		return code, nil, errBuf.String(), nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		return code, nil, errBuf.String(), fmt.Errorf("invalid hook JSON %q: %w", out.String(), err)
	}
	return code, decoded, errBuf.String(), nil
}

func hookRun(t *testing.T, verb string, ev map[string]any) (int, map[string]any, string) {
	t.Helper()
	code, out, stderr, err := hookCall(verb, ev)
	if err != nil {
		t.Fatalf("hook %s failed: %v (stderr=%q)", verb, err, stderr)
	}
	return code, out, stderr
}

func hookPreOutput(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	if out == nil {
		t.Fatal("expected PreToolUse hookSpecificOutput, got empty stdout")
	}
	h, ok := out["hookSpecificOutput"].(map[string]any)
	if !ok {
		t.Fatalf("missing hookSpecificOutput: %#v", out)
	}
	if h["hookEventName"] != "PreToolUse" {
		t.Fatalf("hookEventName = %v, want PreToolUse", h["hookEventName"])
	}
	return h
}

func hookAssertDenied(t *testing.T, out map[string]any, wantSubstr string) {
	t.Helper()
	h := hookPreOutput(t, out)
	if h["permissionDecision"] != "deny" {
		t.Fatalf("permissionDecision = %v, want deny (output=%#v)", h["permissionDecision"], h)
	}
	reason, _ := h["permissionDecisionReason"].(string)
	if reason == "" {
		t.Fatalf("deny missing permissionDecisionReason: %#v", h)
	}
	if wantSubstr != "" && !strings.Contains(reason, wantSubstr) {
		t.Fatalf("permissionDecisionReason = %q, want substring %q", reason, wantSubstr)
	}
}

func hookAssertAllowed(t *testing.T, out map[string]any) (map[string]any, string) {
	t.Helper()
	h := hookPreOutput(t, out)
	if h["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny: %v", h["permissionDecisionReason"])
	}
	in, ok := h["updatedInput"].(map[string]any)
	if !ok {
		t.Fatalf("missing updatedInput: %#v", h)
	}
	ctx, _ := h["additionalContext"].(string)
	return in, ctx
}

func hookReadPick(t *testing.T, dir, session, id string) agentproxy.Pick {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pending", session, "pin-"+id+".json"))
	if err != nil {
		t.Fatalf("missing pending pin file for %s: %v", id, err)
	}
	var p agentproxy.Pick
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("invalid pending pin JSON %q: %v", string(b), err)
	}
	return p
}

func hookState(t *testing.T, env hookEnv) map[string]record {
	t.Helper()
	var m map[string]record
	path := filepath.Join(env.state, "ccmorph", "router", "state.json")
	if err := read(path, &m); err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if m == nil {
		return map[string]record{}
	}
	return m
}

func hookOutcomes(t *testing.T, env hookEnv) []outcome {
	t.Helper()
	path := filepath.Join(env.state, "ccmorph", "router", "outcomes.jsonl")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read outcomes.jsonl: %v", err)
	}
	var rows []outcome
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var o outcome
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			t.Fatalf("invalid outcomes.jsonl line %q: %v", line, err)
		}
		rows = append(rows, o)
	}
	return rows
}

func hookWriteAgent(t *testing.T, cwd, name, model string) {
	t.Helper()
	dir := filepath.Join(cwd, ".claude", "agents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := fmt.Sprintf("---\nname: %s\nmodel: %s\n---\nbody\n", name, model)
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hookWriteTranscript(t *testing.T, dir, model string) string {
	t.Helper()
	p := filepath.Join(dir, "transcript.jsonl")
	line := fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","model":%q}}`+"\n", model)
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func hookShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func hookFakeRC(t *testing.T, logPath string, exitCode int) {
	t.Helper()
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nexit %d\n", hookShellQuote(logPath), exitCode)
	rcPath := filepath.Join(bin, "ccmorph-rc")
	if err := os.WriteFile(rcPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func hookPinMarker(t *testing.T, prompt string) string {
	t.Helper()
	m := hookMarkerRe.FindStringSubmatch(prompt)
	if len(m) != 2 {
		t.Fatalf("expected [ccmorph-pin:<16-hex>] in prompt %q", prompt)
	}
	return m[1]
}

func TestHookPrePolicyDecisions(t *testing.T) {
	allDisabled := map[string]Policy{
		"acct":    {Disabled: true},
		"free":    {Class: "free", Disabled: true},
		"freetop": {Class: "free", Disabled: true},
		"other":   {Disabled: true},
	}
	tests := []struct {
		name        string
		cfg         Config
		useProxy    bool
		frontmatter [2]string // name, model
		transcript  string
		input       map[string]any
		wantDeny    bool
		wantSubstr  string
		wantModel   string
		wantNoModel bool
		wantEffort  string
		wantPick    *agentproxy.Pick
	}{
		{
			name:     "deny-explicit-model-disabled-profile",
			cfg:      Config{Enabled: true, Profiles: map[string]Policy{"acct": {Disabled: true}}},
			input:    map[string]any{"prompt": "do work", "model": "claude-sonnet-4-6"},
			wantDeny: true, wantSubstr: "disabled",
		},
		{
			name:     "deny-explicit-model-unserved",
			cfg:      Config{Enabled: true},
			input:    map[string]any{"prompt": "do work", "model": "no-such-model"},
			wantDeny: true, wantSubstr: "no authorized candidates",
		},
		{
			name:     "deny-alias-disabled-model",
			cfg:      Config{Enabled: true, DisabledModels: []string{"claude-sonnet-4-6"}},
			input:    map[string]any{"prompt": "do work", "model": "sonnet"},
			wantDeny: true, wantSubstr: "disabled model",
		},
		{
			name:     "deny-alias-advisor-only",
			cfg:      Config{Enabled: true, AdvisorOnly: []string{"sonnet"}},
			input:    map[string]any{"prompt": "do work", "model": "sonnet"},
			wantDeny: true, wantSubstr: "advisor only",
		},
		{
			name:     "deny-explicit-model-includes-pin-hint",
			cfg:      Config{Enabled: true, DisabledModels: []string{"claude-opus-4-6"}},
			input:    map[string]any{"prompt": "do work", "model": "claude-opus-4-6"},
			wantDeny: true, wantSubstr: "@ccmorph <profile>/<model>",
		},
		{
			name:        "deny-frontmatter-advisor-only",
			cfg:         Config{Enabled: true, AdvisorOnly: []string{"sonnet"}},
			frontmatter: [2]string{"reviewer", `"claude-sonnet-4-6" # pinned`},
			input:       map[string]any{"prompt": "review", "subagent_type": "reviewer"},
			wantDeny:    true, wantSubstr: "advisor only",
		},
		{
			name:     "deny-auto-no-eligible",
			cfg:      Config{Enabled: true, Profiles: allDisabled},
			input:    map[string]any{"prompt": "do work"},
			wantDeny: true, wantSubstr: "no authorized candidates",
		},
		{
			name:     "deny-fork-unknown-model",
			cfg:      Config{Enabled: true},
			input:    map[string]any{"prompt": "fork work", "subagent_type": "fork"},
			wantDeny: true, wantSubstr: "unknown fork model",
		},
		{
			name:        "allow-fork-with-served-model",
			cfg:         Config{Enabled: true},
			transcript:  "claude-opus-4-6",
			input:       map[string]any{"prompt": "fork work", "subagent_type": "fork"},
			wantNoModel: true,
			wantEffort:  "medium",
		},
		{
			name:     "deny-profile-only-disabled",
			cfg:      Config{Enabled: true, Profiles: map[string]Policy{"acct": {Disabled: true}}},
			input:    map[string]any{"prompt": "@ccmorph acct\nrun"},
			wantDeny: true, wantSubstr: "disabled",
		},
		{
			name:     "deny-profile-only-free-disabled",
			cfg:      Config{Enabled: true, Profiles: map[string]Policy{"free": {Class: "free", Disabled: true}}},
			input:    map[string]any{"prompt": "@ccmorph free\nrun"},
			wantDeny: true, wantSubstr: "disabled",
		},
		{
			name:     "deny-profile-only-free-disabled-router-off",
			cfg:      Config{Enabled: false, Profiles: map[string]Policy{"free": {Class: "free", Disabled: true}}},
			input:    map[string]any{"prompt": "@ccmorph free\nrun"},
			wantDeny: true, wantSubstr: "disabled",
		},
		{
			name:     "deny-domain-hint-router-off",
			cfg:      Config{Enabled: false},
			input:    map[string]any{"prompt": "@ccmorph writing\nrun"},
			wantDeny: true, wantSubstr: "automatic router is disabled",
		},
		{
			name:     "deny-profile-only-free-advisor-only",
			cfg:      Config{Enabled: true, Profiles: map[string]Policy{"free": {Class: "free"}}, AdvisorOnly: []string{"free-model"}},
			input:    map[string]any{"prompt": "@ccmorph free\nrun"},
			wantDeny: true, wantSubstr: "advisor only",
		},
		{
			name:     "deny-full-pin-unserved",
			cfg:      Config{Enabled: true},
			useProxy: true,
			input:    map[string]any{"prompt": "@ccmorph acct/no-such-model\nrun"},
			wantDeny: true, wantSubstr: "no authorized candidates",
		},
		{
			name:     "deny-full-pin-without-proxy-or-edge",
			cfg:      Config{Enabled: true},
			input:    map[string]any{"prompt": "@ccmorph other/other-model\nrun"},
			wantDeny: true, wantSubstr: "no agent proxy or edge",
		},
		{
			name:       "allow-explicit-authorized-model",
			cfg:        Config{Enabled: true, Profiles: map[string]Policy{"free": {Disabled: true}, "freetop": {Disabled: true}, "other": {Disabled: true}}},
			input:      map[string]any{"prompt": "do work", "model": "claude-sonnet-4-6"},
			wantModel:  "claude-sonnet-4-6",
			wantEffort: "medium",
		},
		{
			name: "allow-full-pin-bypasses-policy-when-served",
			cfg: Config{
				Enabled:     true,
				Profiles:    map[string]Policy{"freetop": {Class: "free", Disabled: true}},
				AdvisorOnly: []string{"free-top-model"},
			},
			useProxy:    true,
			input:       map[string]any{"prompt": "@ccmorph freetop/free-top-model effort=high\nrun"},
			wantNoModel: true,
			wantEffort:  "high",
			wantPick:    &agentproxy.Pick{Word: "freetop", Model: "free-top-model", Strict: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := hookSetup(t, tc.cfg, hookDefaultConfs())
			if tc.useProxy {
				t.Setenv(agentproxy.DirEnv, env.agentDir)
			}
			cwd := t.TempDir()
			if tc.frontmatter[0] != "" {
				hookWriteAgent(t, cwd, tc.frontmatter[0], tc.frontmatter[1])
			}
			ev := map[string]any{
				"session_id":  "s1",
				"tool_name":   "Agent",
				"tool_use_id": "tu-1",
				"cwd":         cwd,
				"tool_input":  tc.input,
			}
			if tc.transcript != "" {
				ev["transcript_path"] = hookWriteTranscript(t, cwd, tc.transcript)
			}
			code, out, stderr := hookRun(t, "pre", ev)
			if code != 0 {
				t.Fatalf("exit %d, want 0 (stderr=%q)", code, stderr)
			}
			if tc.wantDeny {
				hookAssertDenied(t, out, tc.wantSubstr)
				if tc.useProxy && agentproxy.HasPending(env.agentDir, "s1") {
					t.Fatal("denied call must not stage a pending pick")
				}
				return
			}
			in, _ := hookAssertAllowed(t, out)
			if tc.wantNoModel {
				if _, exists := in["model"]; exists {
					t.Fatalf("updatedInput.model = %v, want deleted", in["model"])
				}
			} else if in["model"] != tc.wantModel {
				t.Fatalf("updatedInput.model = %v, want %q", in["model"], tc.wantModel)
			}
			if in["effort"] != tc.wantEffort {
				t.Fatalf("updatedInput.effort = %v, want %q", in["effort"], tc.wantEffort)
			}
			prompt, _ := in["prompt"].(string)
			if tc.wantPick == nil {
				if hookMarkerRe.MatchString(prompt) {
					t.Fatalf("unexpected pin marker in direct native prompt %q", prompt)
				}
				return
			}
			if strings.Contains(prompt, "@ccmorph") {
				t.Fatalf("directive not stripped from prompt %q", prompt)
			}
			id := hookPinMarker(t, prompt)
			got := hookReadPick(t, env.agentDir, "s1", id)
			if got != *tc.wantPick {
				t.Fatalf("staged pick = %+v, want %+v", got, *tc.wantPick)
			}
		})
	}
}

func TestHookSameProfileNativeAliasAndEffort(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Profiles: map[string]Policy{
			"free":    {Disabled: true},
			"freetop": {Disabled: true},
			"other":   {Disabled: true},
		},
	}
	env := hookSetup(t, cfg, hookDefaultConfs())
	for _, tc := range []struct {
		name       string
		id         string
		prompt     string
		wantAlias  string
		wantEffort string
		wantModel  string
		wantPrompt string
	}{
		{"explicit-effort", "tu-explicit", "@ccmorph code effort=high\nfix typo", "haiku", "high", "claude-haiku-4-5", "fix typo"},
		{"default-effort", "tu-default", "@ccmorph code\nfix parser", "haiku", "medium", "claude-haiku-4-5", "fix parser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := hookRun(t, "pre", map[string]any{
				"session_id":  "s1",
				"tool_name":   "Agent",
				"tool_use_id": tc.id,
				"tool_input":  map[string]any{"prompt": tc.prompt},
			})
			if code != 0 {
				t.Fatalf("exit %d, want 0 (stderr=%q)", code, stderr)
			}
			in, ctx := hookAssertAllowed(t, out)
			if in["model"] != tc.wantAlias {
				t.Fatalf("model = %v, want alias %q", in["model"], tc.wantAlias)
			}
			if in["effort"] != tc.wantEffort {
				t.Fatalf("effort = %v, want %q", in["effort"], tc.wantEffort)
			}
			if in["prompt"] != tc.wantPrompt {
				t.Fatalf("prompt = %q, want %q", in["prompt"], tc.wantPrompt)
			}
			if want := "router: acct/" + tc.wantModel + " · effort " + tc.wantEffort; ctx != want {
				t.Fatalf("additionalContext = %q, want %q", ctx, want)
			}
			if hookState(t, env)["pending:"+tc.id].Pending == nil {
				t.Fatalf("pending:%s missing from state.json", tc.id)
			}
		})
	}
}

func TestHookParallelIdenticalPromptsGetUniqueStrictMarkers(t *testing.T) {
	runPair := func(t *testing.T, session, pickDir string) (string, string) {
		t.Helper()
		type res struct {
			code   int
			out    map[string]any
			stderr string
			err    error
		}
		results := make([]res, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				c, o, se, err := hookCall("pre", map[string]any{
					"session_id":  session,
					"tool_name":   "Agent",
					"tool_use_id": fmt.Sprintf("tu-p-%d", idx),
					"tool_input":  map[string]any{"prompt": "@ccmorph other/other-model\nsame task"},
				})
				results[idx] = res{c, o, se, err}
			}(i)
		}
		wg.Wait()
		var prompts, markers [2]string
		want := agentproxy.Pick{Word: "other", Model: "other-model", Strict: true}
		for i, r := range results {
			if r.err != nil || r.code != 0 {
				t.Fatalf("call %d: code=%d err=%v stderr=%q", i, r.code, r.err, r.stderr)
			}
			in, _ := hookAssertAllowed(t, r.out)
			if _, exists := in["model"]; exists {
				t.Fatalf("call %d: updatedInput.model = %v, want deleted", i, in["model"])
			}
			p, _ := in["prompt"].(string)
			if strings.Contains(p, "@ccmorph") || !strings.HasPrefix(p, "same task") {
				t.Fatalf("call %d: prompt = %q, want stripped task with marker", i, p)
			}
			id := hookPinMarker(t, p)
			if got := hookReadPick(t, pickDir, session, id); got != want {
				t.Fatalf("call %d: pick = %+v, want %+v", i, got, want)
			}
			prompts[i], markers[i] = p, id
		}
		if markers[0] == markers[1] {
			t.Fatalf("parallel identical prompts reused marker %q", markers[0])
		}
		return prompts[0], prompts[1]
	}

	t.Run("agentproxy", func(t *testing.T) {
		env := hookSetup(t, Config{Enabled: true}, hookDefaultConfs())
		t.Setenv(agentproxy.DirEnv, env.agentDir)
		p0, p1 := runPair(t, "s-proxy", env.agentDir)
		now := time.Now()
		want := agentproxy.Pick{Word: "other", Model: "other-model", Strict: true}
		for i, p := range []string{p0, p1} {
			body, _ := json.Marshal(map[string]any{"messages": []map[string]any{{"role": "user", "content": p}}})
			got, ok := agentproxy.Claim(env.agentDir, "s-proxy", fmt.Sprintf("ag-%d", i), body, now)
			if !ok || got != want {
				t.Fatalf("claim %d: ok=%v got=%+v want=%+v", i, ok, got, want)
			}
		}
	})

	t.Run("rc-edge-rehand", func(t *testing.T) {
		env := hookSetup(t, Config{Enabled: true}, hookDefaultConfs())
		t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "1")
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47123")
		hookFakeRC(t, env.rcLog, 0)
		edgeDir := filepath.Join(env.root, "profiles", ".rc-bridge", "agents")
		runPair(t, "s-edge", edgeDir)
		raw, err := os.ReadFile(env.rcLog)
		if err != nil {
			t.Fatalf("read fake ccmorph-rc log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 {
			t.Fatalf("ccmorph-rc invocations = %q, want 2 lines", string(raw))
		}
		for i, line := range lines {
			if line != "other --as acct --switch --rehand" {
				t.Fatalf("ccmorph-rc line %d = %q, want %q", i, line, "other --as acct --switch --rehand")
			}
		}
	})

	t.Run("rc-edge-rehand-failure-denies", func(t *testing.T) {
		env := hookSetup(t, Config{Enabled: true}, hookDefaultConfs())
		t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "1")
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47123")
		hookFakeRC(t, env.rcLog, 1)
		edgeDir := filepath.Join(env.root, "profiles", ".rc-bridge", "agents")
		code, out, stderr := hookRun(t, "pre", map[string]any{
			"session_id":  "s-edge-fail",
			"tool_name":   "Agent",
			"tool_use_id": "tu-edge-fail",
			"tool_input":  map[string]any{"prompt": "@ccmorph other/other-model\nsame task"},
		})
		if code != 0 {
			t.Fatalf("exit %d, want 0 (stderr=%q)", code, stderr)
		}
		hookAssertDenied(t, out, "edge cannot hold other")
		if agentproxy.HasPending(edgeDir, "s-edge-fail") {
			t.Fatal("failed rehand must not leave a pending pick")
		}
	})
}

func TestHookSettlement(t *testing.T) {
	prePending := func(t *testing.T, env hookEnv, session, id string) {
		t.Helper()
		code, out, stderr := hookRun(t, "pre", map[string]any{
			"session_id":  session,
			"tool_name":   "Agent",
			"tool_use_id": id,
			"tool_input":  map[string]any{"prompt": "@ccmorph code\nfix bug", "model": "claude-sonnet-4-6"},
		})
		if code != 0 {
			t.Fatalf("pre exit %d (stderr=%q)", code, stderr)
		}
		hookAssertAllowed(t, out)
		if hookState(t, env)["pending:"+id].Pending == nil {
			t.Fatalf("expected pending:%s after pre", id)
		}
	}
	seedOn := func(t *testing.T, session, id string) hookEnv {
		t.Helper()
		cfg := Config{
			Enabled:  true,
			Profiles: map[string]Policy{"free": {Disabled: true}, "freetop": {Disabled: true}, "other": {Disabled: true}},
		}
		env := hookSetup(t, cfg, hookDefaultConfs())
		prePending(t, env, session, id)
		return env
	}
	seed := func(t *testing.T, id string) hookEnv {
		t.Helper()
		return seedOn(t, "s1", id)
	}
	const key = "acct/claude-sonnet-4-6"

	t.Run("post-success", func(t *testing.T) {
		env := seed(t, "tu-ok")
		code, _, stderr := hookRun(t, "post", map[string]any{
			"tool_name":   "Agent",
			"tool_use_id": "tu-ok",
			"tool_response": map[string]any{
				"status": "completed",
				"usage": map[string]any{
					"input_tokens":                100,
					"output_tokens":               20,
					"cache_creation_input_tokens": 50,
					"cache_read_input_tokens":     10,
				},
			},
		})
		if code != 0 {
			t.Fatalf("post exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-ok"].Pending != nil {
			t.Fatal("pending:tu-ok not cleared")
		}
		if rec := st[key]; rec.Warm == 0 || rec.Until != 0 || rec.Failures != 0 {
			t.Fatalf("state[%s] = %+v, want warm>0 with no backoff", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 {
			t.Fatalf("outcomes count = %d, want 1", len(rows))
		}
		got := rows[0]
		if got.ID != "tu-ok" || got.Failure != "" || got.End == 0 || got.Usage != (usage{In: 100, Out: 20, Write: 50, Read: 10}) {
			t.Fatalf("outcome = %+v, unexpected fields", got)
		}
	})

	t.Run("fail-transient-backoff", func(t *testing.T) {
		env := seed(t, "tu-fail")
		code, _, stderr := hookRun(t, "fail", map[string]any{
			"tool_name":   "Agent",
			"tool_use_id": "tu-fail",
			"error":       "HTTP 503 overloaded",
		})
		if code != 0 {
			t.Fatalf("fail exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-fail"].Pending != nil {
			t.Fatal("pending:tu-fail not cleared")
		}
		if rec := st[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want until>0 and failures=1", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-fail" || rows[0].Failure != "transient" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want single transient failure", rows)
		}
	})

	t.Run("fail-interrupt-aborted", func(t *testing.T) {
		env := seed(t, "tu-int")
		code, _, stderr := hookRun(t, "fail", map[string]any{
			"tool_name":    "Agent",
			"tool_use_id":  "tu-int",
			"is_interrupt": true,
			"error":        "interrupted",
		})
		if code != 0 {
			t.Fatalf("fail exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-int"].Pending != nil {
			t.Fatal("pending:tu-int not cleared")
		}
		if rec := st[key]; rec.Until != 0 || rec.Failures != 0 {
			t.Fatalf("state[%s] = %+v, interrupt must not penalize backoff", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-int" || rows[0].Failure != "aborted" {
			t.Fatalf("outcomes = %+v, want single aborted outcome", rows)
		}
	})

	t.Run("async-post-then-stop", func(t *testing.T) {
		env := seed(t, "tu-async")
		code, _, stderr := hookRun(t, "post", map[string]any{
			"tool_name":   "Agent",
			"tool_use_id": "tu-async",
			"tool_response": map[string]any{
				"status":  "async_launched",
				"agentId": "ag-1",
			},
		})
		if code != 0 {
			t.Fatalf("async post exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-async"].Pending != nil || st["pending:ag-1"].Pending == nil {
			t.Fatalf("async post did not move pending key: %+v", st)
		}
		if rows := hookOutcomes(t, env); len(rows) != 0 {
			t.Fatalf("async post must not settle outcome early: %+v", rows)
		}
		code, _, stderr = hookRun(t, "stop", map[string]any{
			"agent_id":    "ag-1",
			"tool_use_id": "tu-async",
			"status":      "completed",
		})
		if code != 0 {
			t.Fatalf("stop exit %d (stderr=%q)", code, stderr)
		}
		st = hookState(t, env)
		if st["pending:ag-1"].Pending != nil {
			t.Fatal("pending:ag-1 not cleared by stop")
		}
		if rec := st[key]; rec.Warm == 0 || rec.Until != 0 {
			t.Fatalf("state[%s] = %+v, want warm>0 with no backoff", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-async" || rows[0].Failure != "" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want single settled async outcome", rows)
		}
	})

	t.Run("stopfailure-agent-quota-backoff", func(t *testing.T) {
		env := seed(t, "tu-sf-agent")
		code, _, stderr := hookRun(t, "post", map[string]any{
			"session_id":  "s1",
			"tool_name":   "Agent",
			"tool_use_id": "tu-sf-agent",
			"tool_response": map[string]any{
				"status":  "async_launched",
				"agentId": "ag-sf",
			},
		})
		if code != 0 {
			t.Fatalf("async post exit %d (stderr=%q)", code, stderr)
		}
		code, _, stderr = hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"agent_id":               "ag-sf",
			"agent_type":             "general-purpose",
			"hook_event_name":        "StopFailure",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:ag-sf"].Pending != nil {
			t.Fatal("pending:ag-sf not cleared by stopfailure")
		}
		if rec := st[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want until>0 and failures=1", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-agent" || rows[0].Failure != "quota" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want single quota failure for the async dispatch", rows)
		}
	})

	t.Run("stopfailure-main-settles-sync", func(t *testing.T) {
		env := seed(t, "tu-sf-sync")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-sf-sync"].Pending != nil {
			t.Fatal("pending:tu-sf-sync not cleared by main stopfailure")
		}
		if rec := st[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want until>0 and failures=1", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-sync" || rows[0].Failure != "quota" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want single quota failure for the sync dispatch", rows)
		}
	})

	t.Run("stopfailure-main-keeps-other-session", func(t *testing.T) {
		env := seed(t, "tu-sf-mine")
		prePending(t, env, "s2", "tu-sf-theirs")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-sf-mine"].Pending != nil {
			t.Fatal("pending:tu-sf-mine not cleared by its session's stopfailure")
		}
		if st["pending:tu-sf-theirs"].Pending == nil {
			t.Fatal("stopfailure must not settle another session's pending dispatch")
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-mine" {
			t.Fatalf("outcomes = %+v, want only the failing session's dispatch", rows)
		}
	})

	t.Run("stopfailure-main-keeps-background", func(t *testing.T) {
		env := seed(t, "tu-sf-bg")
		code, _, stderr := hookRun(t, "post", map[string]any{
			"session_id":  "s1",
			"tool_name":   "Agent",
			"tool_use_id": "tu-sf-bg",
			"tool_response": map[string]any{
				"status":  "async_launched",
				"agentId": "ag-bg",
			},
		})
		if code != 0 {
			t.Fatalf("async post exit %d (stderr=%q)", code, stderr)
		}
		code, _, stderr = hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:ag-bg"].Pending == nil {
			t.Fatal("main stopfailure must leave a background agent pending for its own StopFailure")
		}
		if rows := hookOutcomes(t, env); len(rows) != 0 {
			t.Fatalf("outcomes = %+v, want no settlement of a background agent from the main turn", rows)
		}
	})

	t.Run("stopfailure-main-requires-session", func(t *testing.T) {
		env := seedOn(t, "", "tu-sf-unscoped")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"hook_event_name":        "StopFailure",
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		if hookState(t, env)["pending:tu-sf-unscoped"].Pending == nil {
			t.Fatal("stopfailure without a session must not settle an unscoped pending dispatch")
		}
		if rows := hookOutcomes(t, env); len(rows) != 0 {
			t.Fatalf("outcomes = %+v, want no settlement without a session match", rows)
		}
	})

	t.Run("stopfailure-without-error-still-fails", func(t *testing.T) {
		env := seed(t, "tu-sf-bare")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":      "s1",
			"hook_event_name": "StopFailure",
			"is_interrupt":    true,
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		if hookState(t, env)["pending:tu-sf-bare"].Pending != nil {
			t.Fatal("pending:tu-sf-bare not cleared by stopfailure")
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-bare" || rows[0].Failure == "" || rows[0].Failure == "aborted" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want a failed (not successful or aborted) outcome", rows)
		}
	})

	t.Run("stopfailure-ignores-interrupt", func(t *testing.T) {
		env := seed(t, "tu-sf-int")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"is_interrupt":           true,
			"error":                  "rate_limit",
			"last_assistant_message": "API Error: Request rejected (429) · The usage limit has been reached",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		st := hookState(t, env)
		if st["pending:tu-sf-int"].Pending != nil {
			t.Fatal("pending:tu-sf-int not cleared by stopfailure")
		}
		if rec := st[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want quota backoff even when is_interrupt is set", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-int" || rows[0].Failure != "quota" || rows[0].End == 0 {
			t.Fatalf("outcomes = %+v, want quota failure, never aborted", rows)
		}
	})

	t.Run("stopfailure-separates-error-and-message", func(t *testing.T) {
		env := seed(t, "tu-sf-sep")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"error":                  "server_error",
			"last_assistant_message": "500 Internal Server Error.",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		if rec := hookState(t, env)[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want transient backoff from adjacent error/message fields", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-sep" || rows[0].Failure != "transient" {
			t.Fatalf("outcomes = %+v, want single transient failure", rows)
		}
	})

	t.Run("stopfailure-message-classifies", func(t *testing.T) {
		env := seed(t, "tu-sf-msg")
		code, _, stderr := hookRun(t, "stopfailure", map[string]any{
			"session_id":             "s1",
			"hook_event_name":        "StopFailure",
			"error":                  "server_error",
			"last_assistant_message": "API Error: 500 Internal server error.",
		})
		if code != 0 {
			t.Fatalf("stopfailure exit %d (stderr=%q)", code, stderr)
		}
		if rec := hookState(t, env)[key]; rec.Until == 0 || rec.Failures != 1 {
			t.Fatalf("state[%s] = %+v, want transient backoff from last_assistant_message", key, rec)
		}
		rows := hookOutcomes(t, env)
		if len(rows) != 1 || rows[0].ID != "tu-sf-msg" || rows[0].Failure != "transient" {
			t.Fatalf("outcomes = %+v, want single transient failure", rows)
		}
	})
}

func TestHookPluginRegistersStopFailure(t *testing.T) {
	b, err := os.ReadFile("../share/claude-plugin-router/hooks/hooks.json")
	if err != nil {
		t.Fatalf("read router plugin hooks: %v", err)
	}
	var cfg struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("decode router plugin hooks: %v", err)
	}
	found := false
	for _, group := range cfg.Hooks["StopFailure"] {
		for _, h := range group.Hooks {
			if strings.Contains(h.Command, "cli router hook stopfailure") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("router plugin must register a StopFailure hook calling `cli router hook stopfailure`")
	}
}

func TestHookResumedAgent(t *testing.T) {
	hookSetup(t, Config{Enabled: true, Profiles: map[string]Policy{"alpha": {Class: "free"}}}, hookDefaultConfs())
	code, out, stderr := hookRun(t, "pre", map[string]any{
		"tool_name":  "Agent",
		"session_id": "s1",
		"tool_input": map[string]any{"prompt": "continue", "resume": "ag-1"},
	})
	if code != 0 || out != nil || stderr != "" {
		t.Fatalf("resumed agent without directive must pass through: code=%d out=%v stderr=%q", code, out, stderr)
	}
	code, out, _ = hookRun(t, "pre", map[string]any{
		"tool_name":  "Agent",
		"session_id": "s1",
		"tool_input": map[string]any{"prompt": "@ccmorph alpha/claude-sonnet-4-6\ncontinue", "resume": "ag-1"},
	})
	if code != 0 {
		t.Fatalf("pre exit %d", code)
	}
	hookAssertDenied(t, out, "cannot reroute a resumed agent")
}

func TestEdgeSwitchTimeoutKillsChild(t *testing.T) {
	bin := t.TempDir()
	childFile := filepath.Join(bin, "child")
	t.Setenv("PATH", bin)
	t.Setenv("CHILD_PID_FILE", childFile)
	script := `#!/bin/sh
/bin/sleep 10 &
child=$!
printf '%s\n' "$child" > "$CHILD_PID_FILE"
wait "$child"
`
	if err := os.WriteFile(filepath.Join(bin, "ccmorph-rc"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, expire := context.WithCancelCause(context.Background())
	defer expire(nil)
	done := make(chan error, 1)
	go func() {
		word, err := resolveEdgeTarget(ctx, "other", "acct", "bridge", 1234)
		if word != "" {
			err = fmt.Errorf("edge switch returned %q after the deadline", word)
		}
		done <- err
	}()
	pid := waitForRouterPIDFile(t, childFile, 5*time.Second)
	// Fire the deadline only after the fake has a child to clean up.
	expire(context.DeadlineExceeded)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "edge cannot hold other") {
			t.Fatalf("edge switch returned %v, want a timeout error", err)
		}
	case <-time.After(time.Second):
		t.Error("edge switch did not stop within 1s of the deadline")
	}
	waitForRouterProcessGone(t, pid, "remote control child", syscall.SIGKILL)
}

func TestDirectiveDomainAndEffort(t *testing.T) {
	hookSetup(t, Config{}, nil)
	for _, tc := range []struct {
		name, line, domain, effort, wantErr string
	}{
		{name: "automatic", line: "@ccmorph architecture", domain: "architecture"},
		{name: "explicit_effort", line: "@ccmorph code effort=high", domain: "code", effort: "high"},
		{name: "removed_slash_tier", line: "@ccmorph code/top", wantErr: "invalid or ambiguous @ccmorph directive"},
		{name: "removed_tier_key", line: "@ccmorph code tier=top", wantErr: "invalid or ambiguous @ccmorph directive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Request{prompt: tc.line + "\nwork"}
			err := directive(&r)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("directive error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || r.domain != tc.domain || r.effort != tc.effort || r.prompt != "work" || r.mode.fullPin {
				t.Fatalf("directive = %+v, error %v; want domain %q, effort %q, work prompt and no pin", r, err, tc.domain, tc.effort)
			}
		})
	}
}

func TestHookPreSoftBackoffFallbackAndFullPin(t *testing.T) {
	cfg := Config{Enabled: true, Profiles: map[string]Policy{"free": {Disabled: true}, "freetop": {Disabled: true}, "other": {Disabled: true}}}
	env := hookSetup(t, cfg, hookDefaultConfs())
	t.Setenv(agentproxy.DirEnv, env.agentDir)
	cwd := t.TempDir()

	// Seed a pending Agent on acct/claude-sonnet-4-6, then fail it with a per-request model timeout.
	code, out, stderr := hookRun(t, "pre", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-1", "cwd": cwd,
		"tool_input": map[string]any{"prompt": "long task", "model": "claude-sonnet-4-6"},
	})
	if code != 0 {
		t.Fatalf("seed pre exit %d: %s", code, stderr)
	}
	hookAssertAllowed(t, out)
	code, _, stderr = hookRun(t, "fail", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-1",
		"error": "API Error: The request took too long to process. Processing time exceeded the model timeout length.",
	})
	if code != 0 {
		t.Fatalf("fail hook exit %d: %s", code, stderr)
	}
	if rec := hookState(t, env)["acct/claude-sonnet-4-6"]; rec.Failures != 1 || rec.Until <= time.Now().Unix() {
		t.Fatalf("expected transient soft backoff, got %+v", rec)
	}

	// Next Agent call matching only the backed-off model must fall back instead of denying PreToolUse.
	code, out, stderr = hookRun(t, "pre", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-2", "cwd": cwd,
		"tool_input": map[string]any{"prompt": "retry task", "model": "claude-sonnet-4-6"},
	})
	if code != 0 {
		t.Fatalf("retry pre exit %d: %s", code, stderr)
	}
	hookAssertAllowed(t, out)

	// Hard capability rejection (model_not_found) denies unpinned calls, and the suggested @ccmorph full pin overrides it.
	code, _, stderr = hookRun(t, "fail", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-2",
		"error": "model_not_found: claude-sonnet-4-6",
	})
	if code != 0 {
		t.Fatalf("model fail hook exit %d: %s", code, stderr)
	}
	code, out, _ = hookRun(t, "pre", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-3", "cwd": cwd,
		"tool_input": map[string]any{"prompt": "unpinned", "model": "claude-sonnet-4-6"},
	})
	if code != 0 {
		t.Fatalf("unpinned pre exit %d", code)
	}
	hookAssertDenied(t, out, "backoff")

	code, out, stderr = hookRun(t, "pre", map[string]any{
		"session_id": "s1", "tool_name": "Agent", "tool_use_id": "tu-4", "cwd": cwd,
		"tool_input": map[string]any{"prompt": "@ccmorph acct/claude-sonnet-4-6\nexplicit pin"},
	})
	if code != 0 {
		t.Fatalf("full pin pre exit %d: %s", code, stderr)
	}
	hookAssertAllowed(t, out)
}
