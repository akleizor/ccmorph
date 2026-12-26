package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// A tier pin may arrive window-marked or uppercased (`@ccmorph x/opus[1m]`,
// `x/OPUS`). Every tier check in the hook — IsTier, HasTier, TierEnvKey and the
// kept alias — must ask it the same normalized way a lowercase pin does, so the
// alias stays the bare word, denyBareTierGap is never bypassed, and the staged
// pick keeps the marker only for the proxy that resolves it (GH-1540).
func TestPreToolUseWindowMarkedAndUppercaseTierPins(t *testing.T) {
	pins := []string{"opus", "OPUS", "opus[1m]"}

	t.Run("same-profile native first party", func(t *testing.T) {
		hookEnv(t, false)
		// The session remapped the tier env, so aliasFor cannot answer a bare word:
		// only the tier branch may keep it native.
		t.Setenv(modelid.TierEnvKey("opus"), "claude-opus-5-5")
		for _, pin := range pins {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph here/`+pin+`\nReview","description":"review"}}`), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("@ccmorph here/%s must run natively like the lowercase pin: %#v", pin, hso)
			}
			upd, _ := hso["updatedInput"].(map[string]any)
			if upd["model"] != "opus" {
				t.Fatalf("@ccmorph here/%s must keep the resolved tier alias: %#v", pin, upd)
			}
		}
	})

	t.Run("first-party alias kept through the agent proxy", func(t *testing.T) {
		hookEnv(t, false)
		proxyDir := filepath.Join(t.TempDir(), "agents")
		t.Setenv(agentproxy.DirEnv, proxyDir)
		for i, pin := range pins {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph there/`+pin+`\nCheck"}}`), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("unremapped first-party bare tier must keep its alias, not deny: %#v", hso)
			}
			upd, _ := hso["updatedInput"].(map[string]any)
			if upd["model"] != "opus" {
				t.Fatalf("@ccmorph there/%s must keep model=opus for Claude Code to resolve: %#v", pin, upd)
			}
			p, _ := upd["prompt"].(string)
			body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
				map[string]any{"role": "user", "content": p},
			}})
			// The staged pick carries the pin as given: the proxy resolves the
			// marker, the hook does not eat it.
			if got, ok := agentproxy.Claim(proxyDir, "s1", fmt.Sprintf("agent-%d", i), body, time.Now()); !ok || got != (agentproxy.Pick{Word: "there", Model: pin, Strict: true}) {
				t.Fatalf("staged pick = %+v ok=%v, want there/%s strict", got, ok, pin)
			}
		}
	})

	t.Run("unconfigured gateway tier denies in the hook", func(t *testing.T) {
		root := hookEnv(t, false)
		if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agentproxy.DirEnv, filepath.Join(t.TempDir(), "agents"))
		for _, pin := range pins {
			for _, fork := range []bool{false, true} {
				st := `"subagent_type":"fork",`
				if !fork {
					st = ""
				}
				var out bytes.Buffer
				PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{`+st+`"prompt":"@ccmorph gw/`+pin+`\nWork"}}`), &out)
				hso := decodeHookOutput(t, out.String())
				if hso["permissionDecision"] != "deny" {
					t.Fatalf("unconfigured gateway tier %s (fork=%v) must deny in the hook, never stage a literal: %#v", pin, fork, hso)
				}
				if reason, _ := hso["permissionDecisionReason"].(string); !strings.Contains(reason, "no model configured for tier") {
					t.Fatalf("reason %q must name the missing tier", reason)
				}
			}
		}
	})

	// The configured gateway is the case the deny table cannot show: the hook
	// must ALLOW and stage, keep the pin as given in the pick, and leave the
	// proxy a pick that resolves to the gateway's configured model.
	t.Run("configured gateway stages the pin and the proxy resolves it", func(t *testing.T) {
		root := hookEnv(t, false)
		gwConf := "type=apikey\nbase_url=https://gw.example\napi_key=k\nenv." + modelid.TierEnvKey("opus") + "=gpt-6-astra\n"
		if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(gwConf), 0o600); err != nil {
			t.Fatal(err)
		}
		proxyDir := filepath.Join(t.TempDir(), "agents")
		t.Setenv(agentproxy.DirEnv, proxyDir)
		for i, pin := range pins {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph gw/`+pin+`\nWork"}}`), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("a gateway with tier opus configured must allow %s and stage it: %#v", pin, hso)
			}
			p, _ := hso["updatedInput"].(map[string]any)["prompt"].(string)
			body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
				map[string]any{"role": "user", "content": p},
			}})
			got, ok := agentproxy.Claim(proxyDir, "s1", fmt.Sprintf("agent-%d", i), body, time.Now())
			if !ok || got != (agentproxy.Pick{Word: "gw", Model: pin, Strict: true}) {
				t.Fatalf("staged pick = %+v ok=%v, want gw/%s strict (the pin kept as given)", got, ok, pin)
			}
			// The pick exactly as the hook staged it resolves on the proxy side
			// to the configured gateway model: alias kept, nothing literal leaks.
			spec := agentproxy.TargetSpec{Tiers: map[string]string{"opus": "gpt-6-astra"}}
			if m, err := spec.Resolve(got, "claude-opus-5-5", false); err != nil || m != "gpt-6-astra" {
				t.Fatalf("hook-staged pick %v resolves to %q (%v), want gpt-6-astra", got, m, err)
			}
		}
	})

	// A first-party edge session: the pin keeps its alias through the edge for
	// every spelling, and the staged account pick resolves to the asked model.
	t.Run("first-party edge keeps the alias", func(t *testing.T) {
		root := hookEnv(t, false)
		edgeSession(t, root, "", map[string]int{"here": 47670})
		for i, pin := range pins {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph here/`+pin+`\nWork"}}`), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("first-party edge pin %s must be allowed: %#v", pin, hso)
			}
			upd, _ := hso["updatedInput"].(map[string]any)
			if upd["model"] != "opus" {
				t.Fatalf("first-party edge pin %s must keep model=opus (the normalized alias): %#v", pin, upd)
			}
			p, _ := upd["prompt"].(string)
			body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
				map[string]any{"role": "user", "content": p},
			}})
			got, ok := agentproxy.Claim(filepath.Join(rcBridge(), "agents"), "s1", fmt.Sprintf("edge-%d", i), body, time.Now())
			if !ok || got != (agentproxy.Pick{Word: "account", Model: pin, Strict: true}) {
				t.Fatalf("edge staged pick = %+v ok=%v, want account/%s strict (the pin kept as given)", got, ok, pin)
			}
			spec := agentproxy.TargetSpec{FirstParty: true}
			if m, err := spec.Resolve(got, "claude-opus-5-5", false); err != nil || m != "claude-opus-5-5" {
				t.Fatalf("edge-staged pick %v resolves to %q (%v), want the asked claude-opus-5-5", got, m, err)
			}
		}
	})

	// A route record whose model_map carries a lowercase alias key answers the
	// uppercased and window-marked spellings too: the hook's HasTier check and
	// the edge's resolution must agree, or the hook denies a pin the edge can
	// serve (GH-1540 review).
	t.Run("edge route model_map answers normalized tier spellings", func(t *testing.T) {
		root := hookEnv(t, false)
		if err := os.WriteFile(filepath.Join(root, "gwmap.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		edgeSession(t, root, "route", map[string]int{"gwmap": 47670})
		rec := `{"pid":1,"port":47670,"tiers":{},"model_map":{"opus":"gpt-n"}}`
		if err := os.WriteFile(filepath.Join(rcBridge(), "edges", "gwmap.json"), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, pin := range pins {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph gwmap/`+pin+`\nWork"}}`), &out)
			hso := decodeHookOutput(t, out.String())
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("edge route model_map[\"opus\"] must allow %s like the lowercase pin: %#v", pin, hso)
			}
			p, _ := hso["updatedInput"].(map[string]any)["prompt"].(string)
			body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
				map[string]any{"role": "user", "content": p},
			}})
			if got, ok := agentproxy.Claim(filepath.Join(rcBridge(), "agents"), "s1", fmt.Sprintf("edge-%d", i), body, time.Now()); !ok || got != (agentproxy.Pick{Word: "route", Model: pin, Strict: true}) {
				t.Fatalf("edge staged pick = %+v ok=%v, want route/%s strict", got, ok, pin)
			}
		}
	})

	t.Run("edge route", func(t *testing.T) {
		root := hookEnv(t, false)
		if err := os.WriteFile(filepath.Join(root, "gwno.conf"), []byte("type=apikey\nbase_url=https://gw.example\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		edgeSession(t, root, "route", map[string]int{"gwno": 47670})
		edge := func(pin string) map[string]any {
			var out bytes.Buffer
			PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu1","tool_input":{"prompt":"@ccmorph gwno/`+pin+`\nWork"}}`), &out)
			return decodeHookOutput(t, out.String())
		}
		for _, pin := range pins {
			if hso := edge(pin); hso["permissionDecision"] != "deny" {
				t.Fatalf("edge route with no published tier: %s must deny in the hook: %#v", pin, hso)
			}
		}
		// The route publishes an opus tier: every spelling is allowed and stages
		// its pick with the marker kept for the proxy.
		if err := os.WriteFile(filepath.Join(rcBridge(), "edges", "gwno.json"), []byte(`{"pid":1,"port":47670,"tiers":{"opus":"gpt-6-astra"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, pin := range pins {
			hso := edge(pin)
			if hso["permissionDecision"] == "deny" {
				t.Fatalf("edge route with a published opus tier: %s must be allowed: %#v", pin, hso)
			}
			p, _ := hso["updatedInput"].(map[string]any)["prompt"].(string)
			body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-5", "messages": []any{
				map[string]any{"role": "user", "content": p},
			}})
			if got, ok := agentproxy.Claim(filepath.Join(rcBridge(), "agents"), "s1", fmt.Sprintf("edge-%d", i), body, time.Now()); !ok || got != (agentproxy.Pick{Word: "route", Model: pin, Strict: true}) {
				t.Fatalf("edge staged pick = %+v ok=%v, want route/%s strict", got, ok, pin)
			}
		}
	})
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

func TestParseAgentDomainAndTierHints(t *testing.T) {
	t.Run("valid domain and tier forms", func(t *testing.T) {
		cases := []struct {
			in      string
			profile string
			model   string
			domain  string
			tier    string
			effort  string
			prompt  string
		}{
			{in: "@ccmorph writing\n\nSummarize notes", domain: "writing", prompt: "Summarize notes"},
			{in: "@ccmorph code/small\nRename helper", domain: "code", tier: "small", prompt: "Rename helper"},
			{in: "@ccmorph mechanical/top effort=high\nBulk edit", domain: "mechanical", tier: "top", effort: "high", prompt: "Bulk edit"},
			{in: "@ccmorph domain=vision effort=low\nInspect shot", domain: "vision", effort: "low", prompt: "Inspect shot"},
			{in: "@ccmorph domain=code tier=mid\nFix race", domain: "code", tier: "mid", prompt: "Fix race"},
			{in: "@ccmorph tier=small\nQuick check", tier: "small", prompt: "Quick check"},
			{in: "@ccmorph code\nClassify tier", domain: "code", prompt: "Classify tier"},
			{in: "@ccmorph search\nFind live docs", domain: "search", prompt: "Find live docs"},
			// Non-domain bare tokens (such as profile "x") and domain-named profiles paired with a model ID still parse as explicit pins.
			{in: "@ccmorph x\nExplicit profile pin", profile: "x", prompt: "Explicit profile pin"},
			{in: "@ccmorph search/grok-4\nExplicit pin", profile: "search", model: "grok-4", prompt: "Explicit pin"},
		}
		for _, tc := range cases {
			pin, found, err := parseAgentPin(tc.in)
			if !found || err != nil {
				t.Fatalf("%q: found=%v err=%v", tc.in, found, err)
			}
			if pin.Profile != tc.profile || pin.Model != tc.model || pin.Domain != tc.domain ||
				pin.Tier != tc.tier || pin.Effort != tc.effort || pin.Prompt != tc.prompt {
				t.Fatalf("%q: got %+v", tc.in, pin)
			}
			wantHint := tc.domain != "" || tc.tier != ""
			if pin.isHint() != wantHint {
				t.Fatalf("%q: isHint=%v want %v", tc.in, pin.isHint(), wantHint)
			}
		}
	})

	t.Run("invalid domain and tier directives", func(t *testing.T) {
		for _, bad := range []string{
			"@ccmorph writing/mid\nSummarize",
			"@ccmorph domain=writing tier=mid\nSummarize",
			"@ccmorph domain=bogus\nWork",
			"@ccmorph domain=x\nWork",
			"@ccmorph domain=image_gen\nWork",
			"@ccmorph tier=huge\nWork",
			"@ccmorph llmgate/m domain=code\nWork",
			"@ccmorph code/small profile=llmgate\nWork",
			"@ccmorph model=m tier=small\nWork",
			"@ccmorph domain=code domain=writing\nWork",
			"@ccmorph code/small tier=mid\nWork",
			"@ccmorph writing",
			"@ccmorph domain=code\n   \n",
		} {
			if _, found, err := parseAgentPin(bad); !found || err == nil {
				t.Errorf("%q: want found=true err!=nil, got found=%v err=%v", bad, found, err)
			}
		}
	})
}

func TestPreToolUseDomainAndTierHints(t *testing.T) {
	t.Run("flat and tiered hints skip classifier, strip directive, and route through Decide", func(t *testing.T) {
		hookEnv(t, true)
		t.Setenv(modelid.TierEnvKey("haiku"), "claude-haiku-4-5")
		t.Setenv(modelid.TierEnvKey("sonnet"), "claude-sonnet-5-5")
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("explicit domain/tier hint must not call decider")
		}))
		defer srv.Close()
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Decider = &Decider{URL: srv.URL}
		if err := writeJSON(ConfigPath(), cfg); err != nil {
			t.Fatal(err)
		}

		// 1. Flat domain hint routes natively, strips prompt, logs domain="writing", tier="".
		var out bytes.Buffer
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-w","tool_input":{"prompt":"@ccmorph writing\n\nSummarize this doc","description":"write"}}`), &out)
		hso := decodeHookOutput(t, out.String())
		if hso["permissionDecision"] == "deny" {
			t.Fatalf("unexpected deny: %#v", hso)
		}
		upd, _ := hso["updatedInput"].(map[string]any)
		if upd["prompt"] != "Summarize this doc" || upd["effort"] != "medium" {
			t.Fatalf("writing updatedInput = %#v", upd)
		}
		if ctx, _ := hso["additionalContext"].(string); !strings.Contains(ctx, "router: writing → ") {
			t.Fatalf("additionalContext = %q, want flat writing label", ctx)
		}

		// 2. Tiered domain/tier hint routes natively with effort override and logs domain="code", tier="small".
		out.Reset()
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-cs","tool_input":{"prompt":"@ccmorph code/small effort=low\nRename foo to bar","description":"rename"}}`), &out)
		hso2 := decodeHookOutput(t, out.String())
		if hso2["permissionDecision"] == "deny" {
			t.Fatalf("unexpected deny: %#v", hso2)
		}
		upd2, _ := hso2["updatedInput"].(map[string]any)
		if upd2["prompt"] != "Rename foo to bar" || upd2["effort"] != "low" {
			t.Fatalf("code/small updatedInput = %#v", upd2)
		}
		if ctx, _ := hso2["additionalContext"].(string); !strings.Contains(ctx, "router: code/small → ") {
			t.Fatalf("additionalContext = %q, want code/small label", ctx)
		}
		rows := readRows(ledgerPath())
		if len(rows) != 2 || rows[0]["domain"] != "writing" || rows[0]["tier"] != "" || rows[1]["domain"] != "code" || rows[1]["tier"] != "small" {
			t.Fatalf("ledger rows = %#v", rows)
		}
	})

	t.Run("cross-profile agentproxy hint stages stripped prompt so Claim matches", func(t *testing.T) {
		hookEnv(t, true)
		proxyDir := filepath.Join(t.TempDir(), "agents")
		t.Setenv(agentproxy.DirEnv, proxyDir)
		// Force cross-profile pick by giving `there` the free class so it beats `here`.
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Profiles = map[string]ProfileConfig{"there": {Class: "free"}, "here": {Class: "api"}}
		if err := writeJSON(ConfigPath(), cfg); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-p","tool_input":{"prompt":"@ccmorph domain=writing\nDraft release note","description":"draft"}}`), &out)
		hso := decodeHookOutput(t, out.String())
		upd, _ := hso["updatedInput"].(map[string]any)
		if !strings.HasPrefix(inputString(upd, "prompt"), "Draft release note\n\n[ccmorph-pin:") {
			t.Fatalf("updatedInput = %#v", upd)
		}
		body, _ := json.Marshal(map[string]any{
			"model":    "claude-sonnet-5-5",
			"messages": []any{map[string]any{"role": "user", "content": upd["prompt"]}},
		})
		if pick, ok := agentproxy.Claim(proxyDir, "s1", "a1", body, time.Now()); !ok || !pick.Strict || pick.Word != "there" {
			t.Fatalf("claimed pick = %+v ok=%v, want profile there via stripped prompt", pick, ok)
		}
	})

	t.Run("invalid flat-tier hint denies loudly; disabled router strips hint without leaking", func(t *testing.T) {
		hookEnv(t, false)
		var out bytes.Buffer
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-bad","tool_input":{"prompt":"@ccmorph writing/mid\nSummarize"}}`), &out)
		if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] != "deny" {
			t.Fatalf("flat domain with tier must deny loudly: %#v", hso)
		}

		out.Reset()
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-off","tool_input":{"prompt":"@ccmorph code/small effort=low\nRename var"}}`), &out)
		hsoOff := decodeHookOutput(t, out.String())
		if hsoOff["permissionDecision"] == "deny" {
			t.Fatalf("valid hint when router disabled must not deny: %#v", hsoOff)
		}
		updOff, _ := hsoOff["updatedInput"].(map[string]any)
		if updOff["prompt"] != "Rename var" || updOff["effort"] != "low" {
			t.Fatalf("disabled router must still strip hint line: %#v", updOff)
		}
	})

	t.Run("bare positional token colliding with a profile name denies until disambiguated", func(t *testing.T) {
		root := hookEnv(t, true)
		if err := os.WriteFile(filepath.Join(root, "search.conf"), []byte("type=apikey\nbase_url=https://search.example\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agentproxy.DirEnv, filepath.Join(t.TempDir(), "agents"))

		var out bytes.Buffer
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-amb","tool_input":{"prompt":"@ccmorph search\nCheck docs"}}`), &out)
		hso := decodeHookOutput(t, out.String())
		if hso["permissionDecision"] != "deny" {
			t.Fatalf("ambiguous @ccmorph search when profile search exists must deny: %#v", hso)
		}
		if reason, _ := hso["permissionDecisionReason"].(string); !strings.Contains(reason, "profile=search") || !strings.Contains(reason, "domain=search") {
			t.Fatalf("reason %q must tell caller how to disambiguate", reason)
		}

		// Make search routable so an ambiguous name is the only cause of denial.
		if err := writeJSON(ConfigPath(), Config{Enabled: true, Domains: map[string][]string{"search": {"claude"}}}); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-prof","tool_input":{"prompt":"@ccmorph profile=search\nCheck docs"}}`), &out)
		if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] == "deny" {
			t.Fatalf("explicit profile=search must pin without ambiguity: %#v", hso)
		}
		out.Reset()
		PreToolUse(strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_use_id":"tu-dom","tool_input":{"prompt":"@ccmorph domain=search\nCheck docs"}}`), &out)
		if hso := decodeHookOutput(t, out.String()); hso["permissionDecision"] == "deny" {
			t.Fatalf("explicit domain=search must hint without ambiguity: %#v", hso)
		}
	})
}
