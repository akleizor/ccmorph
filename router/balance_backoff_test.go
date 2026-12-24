package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	msProfile = "ms"
	msModelA  = "deepseek-ai/DeepSeek-V4.1-Flash-1214"
	msModelB  = "Qwen/Qwen4-35B-A3B"
)

func writeMSProvider(t *testing.T, root string) {
	t.Helper()
	conf := "env.ANTHROPIC_DEFAULT_SONNET_MODEL=" + msModelA + "\n" +
		"env.ANTHROPIC_DEFAULT_OPUS_MODEL=" + msModelB + "\n"
	if err := os.WriteFile(filepath.Join(root, msProfile+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
}

func midOptions(t *testing.T) []Option {
	t.Helper()
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := Profiles(c, false, true, nil)
	labels := func(_, model string) (Label, bool) {
		l := HeuristicLabel(model)
		l.Tier = "mid"
		l.Source = "config"
		return l, true
	}
	opts, _, err := Options(Task{Domain: "code", Tier: "mid", Source: "given"}, ps, labels, nil, nowSec(), Pin{})
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

func optionsOn(opts []Option, profile string) []Option {
	var out []Option
	for _, o := range opts {
		if o.Profile == profile {
			out = append(out, o)
		}
	}
	return out
}

func hasOption(opts []Option, profile, model string) bool {
	for _, o := range optionsOn(opts, profile) {
		if o.Model == model {
			return true
		}
	}
	return false
}

func settleToolResponse(t *testing.T, id, text string) string {
	t.Helper()
	ledgerAppend(Row{"id": "route-" + id, "tool_use_id": id, "profile": msProfile, "model": msModelA,
		"brief": "fix the bug in parse()", "domain": "code", "tier": "mid", "outcome": nil})
	event := fmt.Sprintf(`{"tool_name":"Agent","tool_use_id":%q,"tool_response":{"content":[{"type":"text","text":%q}],"is_error":true}}`, id, text)
	var out bytes.Buffer
	PostToolUse(strings.NewReader(event), &out)
	var msg struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &msg) != nil || msg.HookSpecificOutput.AdditionalContext == "" {
		t.Fatalf("the settle said nothing: %q", out.String())
	}
	settled := false
	for _, r := range readRows(ledgerPath()) {
		if r.matches(id) {
			settled = r["outcome"] == "quota"
		}
	}
	if !settled {
		t.Fatalf("the refusal did not settle as quota: %v", readRows(ledgerPath()))
	}
	return msg.HookSpecificOutput.AdditionalContext
}

// A 429 insufficient-balance on one model of a multi-model gateway marks the
// whole provider out of quota, so its sibling is not routable at the same tier
// and another provider still is.
func TestInsufficientBalance429MarksTheWholeProviderOutOfQuota(t *testing.T) {
	for _, text := range []string{
		"API Error: Request rejected (429) - insufficient balance",
		"API Error: 429 insufficient_balance",
		"API Error: 429 Insufficient Balance; please top up your account",
	} {
		t.Run(text, func(t *testing.T) {
			root := hookEnv(t, true)
			writeMSProvider(t, root)
			if err := os.WriteFile(filepath.Join(root, "other.conf"),
				[]byte("type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gemini-4-carbon\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if !hasOption(midOptions(t), msProfile, msModelB) {
				t.Fatalf("setup: ms sibling model is not routable before the refusal")
			}
			hint := settleToolResponse(t, "tu1", text)
			if unavailableUntil(msProfile) <= nowSec() {
				t.Fatalf("429 insufficient-balance left the ms provider available: %q", hint)
			}
			if still := optionsOn(midOptions(t), msProfile); len(still) > 0 {
				t.Fatalf("the zero-balance provider is still routable for the same-tier retry: %v (hint %q)", still, hint)
			}
			if !hasOption(midOptions(t), "other", "gemini-4-carbon") {
				t.Fatalf("a refusal on ms paused another provider: %v", midOptions(t))
			}
			if !strings.Contains(hint, "on the next profile") {
				t.Fatalf("hint does not point the retry at another profile: %q", hint)
			}
		})
	}
}

// Dispatch retries a pre-tool account refusal once; a zero-balance gateway
// must fail over to another profile instead of retrying its sibling model.
func TestDispatchFailsOverFromAZeroBalanceProvider(t *testing.T) {
	root := hookEnv(t, true)
	writeMSProvider(t, root)
	if err := writeJSON(ConfigPath(), Config{
		Enabled:  true,
		Order:    []string{msModelA, msModelB},
		Profiles: map[string]ProfileConfig{msProfile: {Class: "free"}},
		Labels: map[string]Label{
			msModelA: {Family: "deepseek", Tier: "mid", Source: "config"},
			msModelB: {Family: "qwen", Tier: "mid", Source: "config"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	quotaSnapshot(t, map[string]float64{"here": 0.9, "there": 0.9})
	runs := filepath.Join(t.TempDir(), "runs")
	fakeWorker(t, `echo "$2 $4" >> "`+runs+`"
if [ "$2" = "`+msProfile+`" ]; then printf 'API Error: Request rejected (429) - insufficient balance'; exit 1; fi
printf 'delegated-answer'`)

	var out, errOut bytes.Buffer
	code := Main([]string{"dispatch", "--domain", "code", "--tier", "mid", "fix the bug"},
		strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("dispatch did not fail over off the zero-balance provider: exit %d err %q", code, errOut.String())
	}
	if out.String() != "delegated-answer" {
		t.Fatalf("answer changed: %q", out.String())
	}
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || lines[0] != msProfile+" "+msModelA {
		t.Fatalf("first attempt should be the ms provider: %q", data)
	}
	if strings.HasPrefix(lines[1], msProfile+" ") {
		t.Fatalf("the retry burned the zero-balance provider's sibling model: %q", data)
	}
	if !strings.Contains(errOut.String(), "on the next profile") {
		t.Fatalf("dispatch did not report the failover: %q", errOut.String())
	}
}

// Gateway refusal without balance evidence keeps its existing narrow pause:
// only the refused model cools down, never the whole gateway, for quota or auth.
func TestGatewayQuotaWithoutBalanceEvidenceCoolsOnlyTheModel(t *testing.T) {
	for _, tc := range []struct {
		name, text, hard string
	}{
		{"plain 429", "API Error: 429 rate limit exceeded", "quota"},
		{"gateway auth", "API Error: 403 forbidden", "auth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hookEnv(t, true)
			conf := "type=apikey\nbase_url=http://127.0.0.1:9\nmodel=gpt-6-terra\n" +
				"env.ANTHROPIC_DEFAULT_SONNET_MODEL=gemini-4-carbon\n"
			if err := os.WriteFile(filepath.Join(root, "gw.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			ledgerAppend(Row{"id": "gw-route", "tool_use_id": "tu-gw", "profile": "gw", "model": "gpt-6-terra",
				"brief": "fix the bug in parse()", "domain": "code", "tier": "mid", "outcome": nil})
			event := fmt.Sprintf(`{"tool_name":"Agent","tool_use_id":"tu-gw","tool_response":{"content":[{"type":"text","text":%q}],"is_error":true}}`, tc.text)
			var out bytes.Buffer
			PostToolUse(strings.NewReader(event), &out)
			settled := false
			for _, r := range readRows(ledgerPath()) {
				if r.matches("tu-gw") {
					settled = r["outcome"] == tc.hard
				}
			}
			if !settled {
				t.Fatalf("%s did not settle as %s: %v", tc.text, tc.hard, readRows(ledgerPath()))
			}
			if unavailableUntil("gw") != 0 {
				t.Fatalf("%s paused the whole gateway, not just the refused model", tc.name)
			}
			if unavailableUntil("gw/gpt-6-terra") <= nowSec() {
				t.Fatalf("%s did not cool down the refused model", tc.name)
			}
			if !hasOption(midOptions(t), "gw", "gemini-4-carbon") {
				t.Fatalf("%s left the gateway's sibling model unroutable: %v", tc.name, midOptions(t))
			}
		})
	}
}
