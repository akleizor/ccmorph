package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/modelid"
)

func TestParseAgentPin(t *testing.T) {
	t.Run("plain prompts are not directives", func(t *testing.T) {
		for _, p := range []string{
			"Fix parse()",
			"@ccmorph-extra foo\nbar",
			"please use @ccmorph llmgate/gemini-4-carbon",
		} {
			if _, found, err := parseAgentPin(p); found || err != nil {
				t.Errorf("%q: found=%v err=%v", p, found, err)
			}
		}
	})

	t.Run("valid forms", func(t *testing.T) {
		cases := []struct {
			in      string
			profile string
			model   string
			effort  string
			prompt  string
		}{
			{
				in:      "@ccmorph llmgate/gemini-4-carbon\n\nReview auth.go",
				profile: "llmgate", model: "gemini-4-carbon", prompt: "Review auth.go",
			},
			{
				in:      "@ccmorph llmgate/anthropic/claude-opus-5-5 effort=high\nReview diff",
				profile: "llmgate", model: "anthropic/claude-opus-5-5", effort: "high", prompt: "Review diff",
			},
			{
				in:      "  @ccmorph profile=kathy model=claude-fable-5-2 effort=max\r\n\r\nCheck this",
				profile: "kathy", model: "claude-fable-5-2", effort: "max", prompt: "Check this",
			},
			{
				in:      "@ccmorph llmgate\nJust pin profile",
				profile: "llmgate", prompt: "Just pin profile",
			},
			{
				in:      "\n\n@ccmorph llmgate/gemini-4-carbon\nLeading blank lines",
				profile: "llmgate", model: "gemini-4-carbon", prompt: "Leading blank lines",
			},
		}
		for _, tc := range cases {
			pin, found, err := parseAgentPin(tc.in)
			if !found || err != nil {
				t.Fatalf("%q: found=%v err=%v", tc.in, found, err)
			}
			if pin.Profile != tc.profile || pin.Model != tc.model || pin.Effort != tc.effort || pin.Prompt != tc.prompt {
				t.Fatalf("%q: got %+v", tc.in, pin)
			}
		}
	})

	t.Run("invalid directives return found=true and error", func(t *testing.T) {
		for _, bad := range []string{
			"@ccmorph\nDo work",
			"@ccmorph llmgate/",
			"@ccmorph llmgate/\nDo work",
			"@ccmorph llmgate/m effort=turbo\nDo work",
			"@ccmorph llmgate/m unknown=1\nDo work",
			"@ccmorph llmgate/m extra\nDo work",
			"@ccmorph llmgate/m model=other\nDo work",
			"@ccmorph profile=llmgate profile=other\nDo work",
			"@ccmorph llmgate/m",
			"@ccmorph llmgate/m\n   \n",
		} {
			if _, found, err := parseAgentPin(bad); !found || err == nil {
				t.Errorf("%q: want found=true err!=nil, got found=%v err=%v", bad, found, err)
			}
		}
	})
}

func decodeHookOutput(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid hook JSON %q: %v", raw, err)
	}
	hso, _ := m["hookSpecificOutput"].(map[string]any)
	return hso
}

func TestPreToolUseExplicitPinSameProfileNativeAndBypassRouterDisabled(t *testing.T) {
	hookEnv(t, false) // auto-router disabled; explicit pin must still work
	t.Setenv(modelid.TierEnvKey("opus"), "claude-opus-5-5")
	t.Setenv(WorkerEnv, "1") // even inside a worker, explicit pin is honored and stripped

	ev := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph here/claude-opus-5-5 effort=high\n\nReview main.go","description":"review","subagent_type":"Explore"}}`
	var out bytes.Buffer
	PreToolUse(strings.NewReader(ev), &out)

	hso := decodeHookOutput(t, out.String())
	if hso["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny: %v", hso)
	}
	upd, _ := hso["updatedInput"].(map[string]any)
	if upd["prompt"] != "Review main.go" || upd["model"] != "opus" || upd["effort"] != "high" {
		t.Fatalf("updatedInput = %#v", upd)
	}
	if rows := readRows(ledgerPath()); len(rows) != 0 {
		t.Fatalf("explicit pin must not write to auto-router bandit ledger: %v", rows)
	}
}

func TestPreToolUseExplicitPinThroughEdgeAndFork(t *testing.T) {
	root := hookEnv(t, false)
	gateProfile(t, root)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	edgeSession(t, root, "route", map[string]int{"gate": 47670})

	var held []string
	defer func(f func(context.Context, string, string) error) { rcHold = f }(rcHold)
	rcHold = func(_ context.Context, profile, account string) error {
		held = append(held, profile+"@"+account)
		return nil
	}

	// 1. Fork subagent pinned to gate/gemini-4-carbon (even if same profile,
	// fork must go through edge so the proxy rewrites the wire model).
	ev := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph gate/gemini-4-carbon effort=high\n\nReview our diff","description":"review","subagent_type":"fork","model":"opus"}}`
	var out bytes.Buffer
	PreToolUse(strings.NewReader(ev), &out)

	hso := decodeHookOutput(t, out.String())
	if hso["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny: %v", hso)
	}
	upd, _ := hso["updatedInput"].(map[string]any)
	prompt1, _ := upd["prompt"].(string)
	if !strings.HasPrefix(prompt1, "Review our diff") || !strings.Contains(prompt1, "[ccmorph-pin:") || upd["effort"] != "high" {
		t.Fatalf("updatedInput = %#v", upd)
	}
	if _, hasModel := upd["model"]; hasModel {
		t.Fatalf("conflicting alias should be removed when proxy rewrites model: %#v", upd)
	}
	if len(held) != 0 {
		t.Fatalf("gate is the edge base route; expected no rcHold, got %v", held)
	}

	// Verify the staged pick is Strict and claimable by a fork request using the marked prompt.
	agents := filepath.Join(root, "profiles", ".rc-bridge", "agents")
	forkBody, _ := json.Marshal(map[string]any{
		"model": "claude-opus-5-5",
		"messages": []any{
			map[string]any{"role": "user", "content": "earlier"},
			map[string]any{"role": "assistant", "content": "ok"},
			map[string]any{"role": "user", "content": "STOP.\nDirective: " + prompt1},
		},
	})
	pick, ok := agentproxy.Claim(agents, "s1", "fork-agent-1", forkBody, time.Now())
	if !ok || pick != (agentproxy.Pick{Word: "route", Model: "gemini-4-carbon", Strict: true, ForkPrefix: 3}) {
		t.Fatalf("claimed pick = %+v ok=%v", pick, ok)
	}

	// 1b. Same-profile non-fork pin on edge MUST also stage Strict: true via edge
	// (never take the local shortcut that bypasses Strict and reads stale host env).
	t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
	evSame := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1b","tool_input":{"prompt":"@ccmorph gate/claude-sonnet-5-5\n\nSame profile strict check","description":"review"}}`
	out.Reset()
	PreToolUse(strings.NewReader(evSame), &out)
	hsoSame := decodeHookOutput(t, out.String())
	if hsoSame["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny on same-profile edge pin: %v", hsoSame)
	}
	samePrompt, _ := hsoSame["updatedInput"].(map[string]any)["prompt"].(string)
	sameBody, _ := json.Marshal(map[string]any{
		"model":    "claude-opus-5-5",
		"messages": []any{map[string]any{"role": "user", "content": samePrompt}},
	})
	samePick, ok := agentproxy.Claim(agents, "s1", "same-agent-1", sameBody, time.Now())
	if !ok || samePick != (agentproxy.Pick{Word: "route", Model: "claude-sonnet-5-5", Strict: true}) {
		t.Fatalf("same-profile edge pin must stage strict pick, got %+v ok=%v", samePick, ok)
	}

	// 2. Foreign profile on edge whose rcHold fails: MUST deny loudly, NEVER fall back.
	rcHold = func(context.Context, string, string) error { return errors.New("not supported") }
	ev2 := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu2","tool_input":{"prompt":"@ccmorph there/claude-fable-5-2\n\nSecond opinion","description":"review"}}`
	out.Reset()
	PreToolUse(strings.NewReader(ev2), &out)
	hso2 := decodeHookOutput(t, out.String())
	if hso2["permissionDecision"] != "deny" {
		t.Fatalf("unservable explicit pin on edge must deny loudly: %#v", hso2)
	}
}

func TestPreToolUseExplicitPinThroughAgentProxy(t *testing.T) {
	hookEnv(t, false)
	proxyDir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, proxyDir)

	ev := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph there/claude-fable-5-2\n\nCheck design","description":"review","effort":"xhigh"}}`
	var out bytes.Buffer
	PreToolUse(strings.NewReader(ev), &out)

	hso := decodeHookOutput(t, out.String())
	if hso["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny: %v", hso)
	}
	upd, _ := hso["updatedInput"].(map[string]any)
	p, _ := upd["prompt"].(string)
	if !strings.HasPrefix(p, "Check design") || !strings.Contains(p, "[ccmorph-pin:") || upd["effort"] != "xhigh" {
		t.Fatalf("updatedInput = %#v", upd)
	}
	body, _ := json.Marshal(map[string]any{
		"model":    "claude-sonnet-5-5",
		"messages": []any{map[string]any{"role": "user", "content": p}},
	})
	pick, ok := agentproxy.Claim(proxyDir, "s1", "a1", body, time.Now())
	if !ok || pick != (agentproxy.Pick{Word: "there", Model: "claude-fable-5-2", Strict: true}) {
		t.Fatalf("claimed pick = %+v ok=%v", pick, ok)
	}
}

func TestPreToolUseExplicitPinDeniesLoudlyWhenUnroutableOrMalformed(t *testing.T) {
	hookEnv(t, false)
	// No edge, no CCMORPH_AGENT_PROXY.
	for _, tc := range []struct {
		name   string
		prompt string
		want   string
	}{
		{"malformed directive", "@ccmorph\nDo work", "requires a profile"},
		{"unknown profile", "@ccmorph ghost/model-x\nDo work", `profile "ghost"`},
		{"no proxy for foreign profile", "@ccmorph there/claude-fable-5-2\nDo work", "no edge or agent proxy"},
		{"no proxy for non-alias model on same profile", "@ccmorph here/gemini-4-carbon\nDo work", "no edge or agent proxy"},
		{"no proxy for fork on same profile with explicit model", "@ccmorph here/sonnet\nDo work", "no edge or agent proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := "general-purpose"
			if strings.Contains(tc.name, "fork") {
				st = "fork"
			}
			in, _ := json.Marshal(map[string]any{
				"session_id":  "s1",
				"tool_name":   "Agent",
				"tool_use_id": "tu1",
				"tool_input":  map[string]any{"prompt": tc.prompt, "subagent_type": st},
			})
			var out bytes.Buffer
			PreToolUse(bytes.NewReader(in), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] != "deny" {
				t.Fatalf("want deny, got %#v", hso)
			}
			reason, _ := hso["permissionDecisionReason"].(string)
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("reason %q does not mention %q", reason, tc.want)
			}
		})
	}
}

// Verify that when a profile has type=cmd/unknown, proxyServes denies loudly.
func TestPreToolUseExplicitPinDeniesWhenAgentProxyCannotServeProfile(t *testing.T) {
	root := hookEnv(t, false)
	if err := os.WriteFile(filepath.Join(root, "unsupported.conf"), []byte("type=other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agentproxy.DirEnv, filepath.Join(t.TempDir(), "agents"))

	ev := `{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph unsupported/m1\nDo work"}}`
	var out bytes.Buffer
	PreToolUse(strings.NewReader(ev), &out)
	hso := decodeHookOutput(t, out.String())
	if hso["permissionDecision"] != "deny" {
		t.Fatalf("want deny, got %#v", hso)
	}
}

func TestPreToolUseParallelIdenticalPromptsDoNotOverwritePendingPick(t *testing.T) {
	root := hookEnv(t, false)
	if err := os.WriteFile(filepath.Join(root, "gate.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proxyDir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, proxyDir)

	var out1, out2 bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-fable","tool_input":{"prompt":"@ccmorph there/claude-fable-5-2\nReview diff"}}`), &out1)
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-carbon","tool_input":{"prompt":"@ccmorph gate/gemini-4-carbon\nReview diff"}}`), &out2)

	hso1 := decodeHookOutput(t, out1.String())
	hso2 := decodeHookOutput(t, out2.String())
	if hso1["permissionDecision"] == "deny" || hso2["permissionDecision"] == "deny" {
		t.Fatalf("unexpected deny: hso1=%#v hso2=%#v", hso1, hso2)
	}
	upd1 := hso1["updatedInput"].(map[string]any)
	upd2 := hso2["updatedInput"].(map[string]any)
	p1, _ := upd1["prompt"].(string)
	p2, _ := upd2["prompt"].(string)
	if p1 == p2 || !strings.Contains(p1, "[ccmorph-pin:") || !strings.Contains(p2, "[ccmorph-pin:") {
		t.Fatalf("both parallel calls must carry distinct strict markers: p1=%q p2=%q", p1, p2)
	}

	// Claim in reverse order as wrapped fork subagents: neither can mis-claim the other.
	b1, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
		map[string]any{"role": "user", "content": "u0"},
		map[string]any{"role": "assistant", "content": "a0"},
		map[string]any{"role": "user", "content": "STOP.\nDirective: " + p1 + "\nBe concise."},
	}})
	b2, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
		map[string]any{"role": "user", "content": "u0"},
		map[string]any{"role": "assistant", "content": "a0"},
		map[string]any{"role": "user", "content": "STOP.\nDirective: " + p2 + "\nBe concise."},
	}})
	pick2, ok2 := agentproxy.Claim(proxyDir, "s1", "agent-2", b2, time.Now())
	pick1, ok1 := agentproxy.Claim(proxyDir, "s1", "agent-1", b1, time.Now())
	if !ok1 || pick1.Word != "there" || pick1.Model != "claude-fable-5-2" {
		t.Fatalf("agent-1 got wrong pick: %+v ok=%v", pick1, ok1)
	}
	if !ok2 || pick2.Word != "gate" || pick2.Model != "gemini-4-carbon" {
		t.Fatalf("agent-2 got wrong pick: %+v ok=%v", pick2, ok2)
	}
}

func TestPreToolUseSameProfileForkProfileOnlyPinRunsNativelyAndUnconfiguredGatewayTierDenies(t *testing.T) {
	root := hookEnv(t, false)
	// No edge, no agent proxy: `@ccmorph here` on a fork keeps the session's own model natively.
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph here\nKeep model","subagent_type":"fork"}}`), &out)
	hso := decodeHookOutput(t, out.String())
	if hso["permissionDecision"] == "deny" {
		t.Fatalf("same-profile profile-only fork pin should succeed natively: %#v", hso)
	}

	// Gateway profile without an opus tier pin: fork `@ccmorph gw/opus` is denied right in PreToolUse.
	if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agentproxy.DirEnv, filepath.Join(t.TempDir(), "agents"))
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu2","tool_input":{"prompt":"@ccmorph gw/opus\nReview","subagent_type":"fork"}}`), &out)
	hso2 := decodeHookOutput(t, out.String())
	if hso2["permissionDecision"] != "deny" {
		t.Fatalf("unconfigured bare tier on gateway fork should deny in hook: %#v", hso2)
	}
}

func TestPreToolUseNonForkBareTierPinPreservesAliasForFirstPartyResolution(t *testing.T) {
	hookEnv(t, false)
	proxyDir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, proxyDir)
	t.Setenv(modelid.TierEnvKey("sonnet"), "")

	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph there/sonnet\nCheck code"}}`), &out)
	upd := decodeHookOutput(t, out.String())["updatedInput"].(map[string]any)
	if upd["model"] != "sonnet" {
		t.Fatalf("non-fork bare tier pin on unremapped first-party profile should keep model=sonnet for Claude Code to resolve, got %#v", upd)
	}
}

func TestPreToolUseStrictPinEdgeCasesAndHardening(t *testing.T) {
	root := hookEnv(t, false)
	proxyDir := filepath.Join(t.TempDir(), "agents")
	t.Setenv(agentproxy.DirEnv, proxyDir)
	t.Setenv(modelid.TierEnvKey("opus"), "")
	t.Setenv(modelid.TierEnvKey("sonnet"), "")

	// Gateway profile with no tiers configured.
	if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Non-fork bare tier on unconfigured gateway must deny upfront (never keep model=opus).
	var out bytes.Buffer
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph gw/opus\nReview"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
		t.Fatalf("non-fork unconfigured gateway bare tier must deny upfront: %#v", hso)
	}

	// 2. First-party bare tier on fork (no tier override) must deny upfront instead of 502ing mid-flight.
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu2","tool_input":{"prompt":"@ccmorph there/sonnet\nReview","subagent_type":"fork"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
		t.Fatalf("first-party bare tier on fork must deny upfront: %#v", hso)
	}

	// 3. Resumed agent cannot be silently re-pinned.
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu3","tool_input":{"prompt":"@ccmorph there/claude-fable-5-2\nContinue","resume":"agent-old"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
		t.Fatalf("resumed agent with @ccmorph pin must deny upfront: %#v", hso)
	}

	// 4. Leading whitespace-only line before @ccmorph is parsed and stripped.
	pin, found, err := parseAgentPin("  \t \n@ccmorph there/claude-fable-5-2\nCheck")
	if err != nil || !found || pin.Profile != "there" || pin.Model != "claude-fable-5-2" || pin.Prompt != "Check" {
		t.Fatalf("whitespace-only leading line broke parseAgentPin: pin=%+v found=%v err=%v", pin, found, err)
	}

	// 5. Same-profile [1m] window marker matches aliasFor natively.
	t.Setenv(modelid.TierEnvKey("opus"), "claude-opus-5-5")
	if got := aliasFor("here", "claude-opus-5-5[1m]"); got != "opus" {
		t.Fatalf("aliasFor should trim [1m] on requested model, got %q", got)
	}

	// 6. Non-@ccmorph fork/pinned calls when router is disabled must be a zero-output no-op.
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu4","tool_input":{"prompt":"Plain task","subagent_type":"fork"}}`), &out)
	if out.Len() != 0 {
		t.Fatalf("non-@ccmorph call with router disabled should emit nothing, got %q", out.String())
	}

	// 7. Non-edge agentproxy path must NOT treat model_map tier keys as configured tiers
	// (only Edge reads model_map; agentproxy reads env tier keys only).
	if err := os.WriteFile(filepath.Join(root, "gwmap.conf"), []byte("type=apikey\nbase_url=https://gw.example\nmodel_map={\"sonnet\":\"gpt-x\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu5","tool_input":{"prompt":"@ccmorph gwmap/sonnet\nWork"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
		t.Fatalf("agentproxy bare tier backed only by model_map must deny upfront: %#v", hso)
	}

	// 8. Edge route bare tier configured in edges/<route>.json (e.g. rc-hosts --tier)
	// must be allowed even when the route's profile conf omits that tier env.
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "profiles", "here"))
	edgesDir := filepath.Join(rcBridge(), "edges")
	if err := os.MkdirAll(edgesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(edgesDir, "gw.json"), []byte(`{"pid":1,"port":47670,"route":"gw","tiers":{"fable":"gpt-6.2-astra"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu6","tool_input":{"prompt":"@ccmorph gw/fable\nReview"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] == "deny" {
		t.Fatalf("edge route bare tier declared in edges/<route>.json must be allowed: %#v", hso)
	}

	// 9. Edge account bare tier on a fork must check account-tiers.json, not profile conf env.
	if err := os.WriteFile(filepath.Join(root, "here.conf"), []byte("type=sub\nenv.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu7","tool_input":{"prompt":"@ccmorph here/sonnet\nFork work","subagent_type":"fork"}}`), &out)
	if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
		t.Fatalf("edge account fork bare tier without account-tiers.json must deny upfront: %#v", hso)
	}
}
