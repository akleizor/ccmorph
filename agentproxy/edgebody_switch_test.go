package agentproxy

import (
	"net/url"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
)

// The first-party account keeps its own reasoning; only signatures a known
// foreign producer wrote are removed, and nothing inside tool data is walked.
func TestAccountThinkingKeepsFirstPartyAndDropsKnownForeign(t *testing.T) {
	p := mustObj(t, `{"messages":[
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"a","signature":"agy-thought"},
			{"type":"thinking","thinking":"b","signature":"cliproxy-reasoning-details:Zm9v"},
			{"type":"thinking","thinking":"c","signature":"opaque-first-party"},
			{"type":"redacted_thinking","data":"opaque"},
			{"type":"tool_use","id":"t","name":"E","input":{"nested":{"type":"thinking","signature":"agy-thought"}}},
			{"type":"text","text":"done"}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"u","content":[{"type":"thinking","thinking":"kept","signature":"agy-thought"}]}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"only","signature":"cliproxy-reasoning-details:Zm9v"}]}]}`)
	if !stripThinking(p, false) {
		t.Fatal("nothing stripped")
	}
	msgs := list(p, "messages")
	want := `[{"type":"thinking","thinking":"c","signature":"opaque-first-party"},{"type":"redacted_thinking","data":"opaque"},{"type":"tool_use","id":"t","name":"E","input":{"nested":{"type":"thinking","signature":"agy-thought"}}},{"type":"text","text":"done"}]`
	if got := enc(t, list(msgs[0].(*ordjson.Obj), "content")); got != want {
		t.Fatalf("assistant content:\n got %s\nwant %s", got, want)
	}
	// A tool_result's content is data the model reads, not replayable history.
	if got := enc(t, msgs[1]); !strings.Contains(got, `"signature":"agy-thought"`) {
		t.Fatalf("a tool_result's content was rewritten: %s", got)
	}
	// A turn that held only a foreign block keeps its place.
	if got := enc(t, list(msgs[2].(*ordjson.Obj), "content")); got != `[{"type":"text","text":"."}]` {
		t.Fatalf("an emptied turn: %s", got)
	}
	if stripThinking(p, false) {
		t.Fatal("a second pass changed it")
	}
}

// A known producer change removes every reasoning block, the first-party ones
// included, and keeps the turns valid.
func TestProducerSwitchDropsAllThinkingWithAPlaceholder(t *testing.T) {
	p := mustObj(t, `{"messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"a","signature":"opaque"},{"type":"redacted_thinking","data":"d"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"b","signature":"opaque"},{"type":"tool_use","id":"t","name":"E","input":{}}]},
		{"role":"user","content":[{"type":"text","text":"go"}]}]}`)
	if !stripThinking(p, true) {
		t.Fatal("nothing stripped")
	}
	msgs := list(p, "messages")
	for i, want := range []string{
		`[{"type":"text","text":"."}]`,
		`[{"type":"tool_use","id":"t","name":"E","input":{}}]`,
		`[{"type":"text","text":"go"}]`,
	} {
		if got := enc(t, list(msgs[i].(*ordjson.Obj), "content")); got != want {
			t.Errorf("message %d:\n got %s\nwant %s", i, got, want)
		}
	}
	if stripThinking(p, true) {
		t.Fatal("a second pass changed it")
	}
	clean := mustObj(t, `{"messages":[{"role":"assistant","content":[{"type":"text","text":"hi"}]}]}`)
	body := enc(t, clean)
	if stripThinking(clean, true) || enc(t, clean) != body {
		t.Fatal("a body without reasoning changed")
	}
}

// The account rule names what the account would receive before a body is
// touched, including the cases where it can serve nothing.
func TestAccountRuleResolvesBeforeRewrite(t *testing.T) {
	route := map[string]string{"fable": "route-model-f[1m]", "opus": "route-model-f"}
	r := modelRule{tiers: map[string]string{"opus": "account-model-o"}, routeTiers: route, account: true}
	// The marker on the route's own tier never hides the alias; the one alias
	// the account holds a model for wins over the picker's order.
	if got := r.served("route-model-f"); got != "account-model-o" {
		t.Fatalf("pinned model served as %q", got)
	}
	p := mustObj(t, `{"model":"route-model-f","messages":[]}`)
	if !r.setModel(p) {
		t.Fatal("the pinned model was not rewritten")
	}
	if m, _ := str(p, "model"); m != "account-model-o" {
		t.Fatalf("body model %q", m)
	}

	// A route-pinned id the account holds no model for is one it cannot serve.
	if got := (modelRule{routeTiers: map[string]string{"fable": "foreign-model-x"}, account: true}).served("foreign-model-x"); got != "" {
		t.Fatalf("an unservable pinned model resolved to %q", got)
	}
	// A route pinned to a full first-party id stays that id on the account.
	if got := (modelRule{routeTiers: map[string]string{"fable": "claude-opus-0-synthetic"}, account: true}).served("claude-opus-0-synthetic"); got != "claude-opus-0-synthetic" {
		t.Fatalf("a first-party pinned id served as %q", got)
	}

	r2 := modelRule{tiers: map[string]string{"opus": "account-model-o"}, account: true}
	// A full id the phone picked is never re-mapped through a family tier.
	if got := r2.served("claude-sonnet-0-synthetic"); got != "claude-sonnet-0-synthetic" {
		t.Fatalf("a picked full id served as %q", got)
	}
	// A bare tier word is served as the account's model for it, marker gone.
	if got := r2.served("OPUS[1m]"); got != "account-model-o" {
		t.Fatalf("a tier word served as %q", got)
	}
	if got := r2.served("claude-sonnet-0-synthetic[1m]"); got != "claude-sonnet-0-synthetic" {
		t.Fatalf("a marked id served as %q", got)
	}

	// Custom aliases resolve in a stable order and prefer a mapped alias.
	r3 := modelRule{tiers: map[string]string{"alpha": "account-model-a"},
		routeTiers: map[string]string{"zeta": "route-model-z", "alpha": "route-model-z"}, account: true}
	for i := 0; i < 8; i++ { // map order varies; the answer may not
		if got := r3.served("route-model-z"); got != "account-model-a" {
			t.Fatalf("custom alias %d served as %q", i, got)
		}
	}
}

// ccmorph's own window marker never reaches any target, first party included.
func TestWindowMarkerIsNormalizedForEveryTarget(t *testing.T) {
	p := mustObj(t, `{"model":"route-model[1m]","messages":[]}`)
	if !normalizeBody(p, modelRule{}) {
		t.Fatal("the marker stayed on a routed body")
	}
	if m, _ := str(p, "model"); m != "route-model" {
		t.Fatalf("routed model %q", m)
	}

	body := `{"model":"route-model[1m]","thinking":{"type":"adaptive","display":"updates"},` +
		`"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[]}`
	first, _ := url.Parse("https://api.anthropic.com")
	out := string(rewriteBody([]byte(body), "", Target{Base: first}))
	if !strings.Contains(out, `"model":"route-model"`) || strings.Contains(out, "[1m]") {
		t.Fatalf("the account kept the marker: %s", out)
	}
	// The account's own fields are still untouched.
	if !strings.Contains(out, `"display":"updates"`) || !strings.Contains(out, `"scope":"global"`) {
		t.Fatalf("a first-party body was made portable: %s", out)
	}

	gw, _ := url.Parse("https://gateway.example")
	out = string(rewriteBody([]byte(body), "", Target{Base: gw}))
	if !strings.Contains(out, `"model":"route-model"`) || strings.Contains(out, "[1m]") {
		t.Fatalf("a routed target kept the marker: %s", out)
	}
}

// A route may serve server tools, so it keeps their declarations and history;
// a gateway cannot, so both go with the tool_choice that named one.
func TestServerToolsKeepTheirHistoryUntilAnEndpointCannotServeThem(t *testing.T) {
	body := `{"model":"m","tools":[{"name":"E","input_schema":{}},{"type":"web_search_20250305","name":"web_search"}],` +
		`"tool_choice":{"type":"tool","name":"web_search"},"messages":[` +
		`{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}}]},` +
		`{"role":"user","content":[{"type":"web_search_tool_result","tool_use_id":"s","content":[{"type":"text","text":"hit"}]},{"type":"text","text":"q"}]}]}`
	p := mustObj(t, body)
	if normalizeBody(p, modelRule{}) || enc(t, p) != body {
		t.Fatalf("the route changed server tools or their history: %s", enc(t, p))
	}

	gw, _ := url.Parse("https://gateway.example")
	out := mustObj(t, string(rewriteBody([]byte(body), "", Target{Base: gw})))
	want := `{"model":"m","tools":[{"name":"E","input_schema":{}}],` +
		`"messages":[{"role":"assistant","content":[{"type":"text","text":"."}]},` +
		`{"role":"user","content":[{"type":"text","text":"q"}]}]}`
	if enc(t, out) != want {
		t.Fatalf("gateway body:\n got %s\nwant %s", enc(t, out), want)
	}
}

// tool_choice survives only while it names a tool the body still declares.
func TestToolChoiceSurvivesOnlyWithItsTool(t *testing.T) {
	gw, _ := url.Parse("https://gateway.example")
	tg := Target{Base: gw}
	for _, c := range []struct{ name, body, want string }{
		{"kept-tool", `{"tools":[{"name":"E","input_schema":{}},{"type":"srv_a","name":"s"}],"tool_choice":{"type":"tool","name":"E"},"messages":[]}`,
			`{"tools":[{"name":"E","input_schema":{}}],"tool_choice":{"type":"tool","name":"E"},"messages":[]}`},
		{"dropped-tool", `{"tools":[{"type":"srv_a","name":"s"}],"tool_choice":{"type":"tool","name":"s"},"messages":[]}`,
			`{"tools":[],"messages":[]}`},
		{"any-with-none-left", `{"tools":[{"type":"srv_a","name":"s"}],"tool_choice":{"type":"any"},"messages":[]}`,
			`{"tools":[],"messages":[]}`},
		{"none-stays", `{"tools":[{"type":"srv_a","name":"s"}],"tool_choice":{"type":"none"},"messages":[]}`,
			`{"tools":[],"tool_choice":{"type":"none"},"messages":[]}`},
		{"plain-result-stays", `{"tools":[],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
			`{"tools":[],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if out := string(rewriteBody([]byte(c.body), "", tg)); out != c.want {
				t.Fatalf("got %s\nwant %s", out, c.want)
			}
		})
	}
}
