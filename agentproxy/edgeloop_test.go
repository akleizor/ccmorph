package agentproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
)

func parsed(t *testing.T, body string) *ordjson.Obj {
	t.Helper()
	v, err := ordjson.Parse([]byte(body))
	o, _ := v.(*ordjson.Obj)
	if err != nil || o == nil {
		t.Fatalf("test body: %v", err)
	}
	return o
}

const (
	toolUse     = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}`
	toolResult  = `{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}`
	humanPrompt = `{"role":"user","content":"fix it"}`
)

// test_midloop_is_judged_by_structure: real request shapes from Claude Code
// transcripts, last message only.
func TestAToolLoopIsToldFromANewTurnByTheFinalMessagesStructure(t *testing.T) {
	for _, c := range []struct {
		name string
		last string
		mid  bool
	}{
		{"tool_result only", `{"role":"user","content":[` + toolResult + `]}`, true},
		{"several tool_results", `{"role":"user","content":[` + toolResult + `,` + toolResult + `]}`, true},
		{"tool_result then a reminder text", `{"role":"user","content":[` + toolResult + `,{"type":"text","text":"<system-reminder>x</system-reminder>"}]}`, true},
		{"string prompt", `{"role":"user","content":"hello"}`, false},
		{"text blocks prompt", `{"role":"user","content":[{"type":"text","text":"<system-reminder>x</system-reminder>"},{"type":"text","text":"hello"}]}`, false},
		{"image and text prompt", `{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA"}},{"type":"text","text":"look"}]}`, false},
		{"stop hook feedback", `{"role":"user","content":"Stop hook feedback:\n[observe and fix]: keep going"}`, false},
		{"continue after resume", `{"role":"user","content":[{"type":"text","text":"Continue from where you left off."}]}`, false},
		{"last is the assistant", toolUse, false},
	} {
		body := `{"messages":[` + humanPrompt + `,` + toolUse + `,` + c.last + `]}`
		if got := midLoop(parsed(t, body)); got != c.mid {
			t.Errorf("%s: midLoop = %v, want %v", c.name, got, c.mid)
		}
	}
	// The earlier loop in the history does not matter, only the last message.
	hist := `{"messages":[` + humanPrompt + `,` + toolUse + `,{"role":"user","content":[` + toolResult + `]},` + toolUse + `,` + humanPrompt + `]}`
	if midLoop(parsed(t, hist)) {
		t.Error("a new human prompt after a finished loop is a new turn")
	}
	for _, bad := range []string{`{}`, `{"messages":[]}`, `{"messages":["x"]}`, `{"messages":[{"role":"user"}]}`} {
		if midLoop(parsed(t, bad)) {
			t.Errorf("%s is no loop", bad)
		}
	}
}

func TestPinsExpireAndStayBounded(t *testing.T) {
	var l loopPins
	now := time.Now()
	l.set("a", loopPin{producer: producer{target: "gw"}}, now)
	if p, ok := l.get("a", now.Add(pinTTL-time.Second)); !ok || p.target != "gw" {
		t.Fatalf("%+v %v", p, ok)
	}
	if _, ok := l.get("a", now.Add(pinTTL+time.Second)); ok {
		t.Fatal("an idle pin outlived its bound")
	}
	old := pinMax
	pinMax = 3
	defer func() { pinMax = old }()
	for i, k := range []string{"k1", "k2", "k3", "k4", "k5"} {
		l.set(k, loopPin{producer: producer{target: "route"}}, now.Add(time.Duration(i)*time.Second))
	}
	if len(l.m) != 3 {
		t.Fatalf("table holds %d, want 3", len(l.m))
	}
	if _, ok := l.get("k1", now); ok {
		t.Fatal("the oldest pin should be the one dropped")
	}
}

func loopBody(prompt bool) []byte {
	last := `{"role":"user","content":[` + toolResult + `]}`
	if prompt {
		last = `{"role":"user","content":"next question"}`
	}
	return []byte(`{"model":"claude-opus-5-5","messages":[` + humanPrompt + `,` + toolUse + `,` + last + `]}`)
}

// test_a_switch_waits_for_the_turn_boundary: a loop started on route A stays
// there when the held route becomes B, and the next new prompt goes to B.
func TestASwitchTakesEffectAtTheNextTurnNeverMidLoop(t *testing.T) {
	r := newEdgeRig(t, nil)
	h, _ := json.Marshal(map[string]any{"upstream": r.otherU, "key": "gw-key", "tiers": map[string]string{"opus": "gw-opus"}})
	write(t, filepath.Join(r.bridge, "switch-gw.json"), h)
	sess, agent := "s1", "agent-1"

	r.post(t, msgs, sess, "", "claude-opus-5-5", "start the loop") // a new turn on the route
	r.expect(t, r.route, "the route")
	r.word(t, "gw") // the switch lands mid-loop
	r.send(t, msgs, sess, "", loopBody(false), nil)
	r.expect(t, r.route, "the loop's own route")
	r.quiet(t, r.other, "the new profile")
	r.send(t, msgs, sess, "", loopBody(false), nil) // and keeps landing there
	r.expect(t, r.route, "the loop's own route")

	r.send(t, msgs, "s2", "", loopBody(false), nil) // a session with no pin (edge restart): the held route
	g := r.expect(t, r.other, "a pinless session")
	if g.body["model"] != "gw-opus" {
		t.Fatalf("%+v", g)
	}

	r.send(t, msgs, sess, "", loopBody(true), nil) // the next prompt: the switch
	r.expect(t, r.other, "the next turn")
	r.send(t, msgs, sess, "", loopBody(false), nil) // its loop now stays on the profile
	r.expect(t, r.other, "the new loop")

	r.word(t, "route") // a switch back waits the same way
	r.send(t, msgs, sess, "", loopBody(false), nil)
	r.expect(t, r.other, "the loop's own profile")
	// A stop hook's text continuation is a new turn: the switch lands.
	hook := []byte(`{"model":"claude-opus-5-5","messages":[` + humanPrompt + `,` + toolUse + `,{"role":"user","content":"Stop hook feedback: go on"}]}`)
	r.send(t, msgs, sess, "", hook, nil)
	r.expect(t, r.route, "the turn after the hook")

	// A subagent's loop is its own: it neither inherits nor disturbs the main one.
	r.word(t, "gw")
	r.send(t, msgs, sess, agent, loopBody(true), nil) // the subagent starts fresh on gw
	r.expect(t, r.other, "the subagent")
	r.word(t, "route")
	r.send(t, msgs, sess, "", loopBody(false), nil) // main loop is still on the route
	r.expect(t, r.route, "the main loop")
	r.send(t, msgs, sess, agent, loopBody(false), nil) // the subagent's still on gw
	r.expect(t, r.other, "the subagent's loop")
}

func TestLoopProducerUsesResolvedModelAndEndpoint(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.word(t, "switch-profile")
	hold := func(upstream, key, model string) {
		r.e.handoffs.mu.Lock()
		defer r.e.handoffs.mu.Unlock()
		r.e.handoffs.handoff["switch-profile"] = endpoint{upstream: upstream, key: key, modelMap: map[string]string{"input-old": model, "input-new": "served-new"}}
	}
	hold(r.otherU, "old-key", "served-old")
	r.post(t, msgs, "session", "", "input-old", "start")
	if g := r.expect(t, r.other, "original producer"); g.body["model"] != "served-old" {
		t.Fatal(g.body)
	}
	follow := []byte(`{"model":"input-new","messages":[` + humanPrompt + `,` + toolUse + `,{"role":"user","content":[` + toolResult + `]}]}`)
	r.send(t, msgs, "session", "", follow, nil)
	if g := r.expect(t, r.other, "same endpoint's original model"); g.body["model"] != "served-old" || g.key != "old-key" {
		t.Fatalf("producer changed: %+v", g)
	}
	hold(r.e.Upstream.String(), "new-key", "remapped-old")
	r.send(t, msgs, "session", "", follow, nil)
	if g := r.expect(t, r.other, "original endpoint after handoff"); g.body["model"] != "served-old" || g.key != "old-key" {
		t.Fatalf("producer changed: %+v", g)
	}
	r.post(t, msgs, "session", "", "input-new", "next turn")
	if g := r.expect(t, r.route, "new endpoint at turn boundary"); g.body["model"] != "served-new" || g.key != "new-key" {
		t.Fatalf("new producer not served: %+v", g)
	}
}

func TestCountTokensLeavesLivePinReadOnly(t *testing.T) {
	r := newEdgeRig(t, nil)
	const count = "/v1/messages/count_tokens"
	key := pinKey("session", "")
	r.post(t, count, "session", "", "probe", "preflight")
	r.expect(t, r.route, "first token count")
	if _, ok := r.e.pins.get(key, time.Now()); ok {
		t.Fatal("count_tokens created a pin")
	}
	r.post(t, msgs, "session", "", "first-model", "first turn")
	r.expect(t, r.route, "live turn")
	before, ok := r.e.pins.get(key, time.Now())
	if !ok {
		t.Fatal("messages did not publish a pin")
	}
	r.word(t, "account")
	r.post(t, count, "session", "", "second-model", "next turn preview")
	r.expect(t, r.first, "new-turn token count")
	r.send(t, count, "session", "", loopBody(false), nil)
	if g := r.expect(t, r.route, "mid-loop token count"); g.body["model"] != "first-model" {
		t.Fatal(g.body)
	}
	if after, _ := r.e.pins.get(key, time.Now()); after != before {
		t.Fatal("count_tokens refreshed or replaced the live producer")
	}
}

func TestRecoveredPickWaitsForFallbackLoopToFinish(t *testing.T) {
	for _, name := range []string{"missing", "quota", "account rejoin"} {
		t.Run(name, func(t *testing.T) {
			r := newEdgeRig(t, nil)
			hold := func() {
				r.e.handoffs.mu.Lock()
				r.e.handoffs.handoff["picked"] = endpoint{upstream: r.otherU, key: "pick-key"}
				r.e.handoffs.mu.Unlock()
			}
			fallback := r.route
			if name == "account rejoin" {
				r.word(t, "account")
				fallback = r.first
			}
			if name == "quota" {
				hold()
				r.e.backoff.noteAndLog("picked", "pick-model", "60", http.StatusTooManyRequests, r.e.now(), r.e.logf)
			}
			marked := stagePick(t, r.e.AgentsDir(), "session", "do work", Pick{Word: "picked", Model: "pick-model"})
			r.post(t, msgs, "session", "worker", "fallback-model", marked)
			g := r.expect(t, fallback, "fallback producer")
			if g.body["model"] != "fallback-model" || (name == "account rejoin" && g.auth != "Bearer ACCOUNT-SECRET") {
				t.Fatalf("wrong fallback producer: %+v", g)
			}
			hold()
			r.e.backoff.clear("picked")
			r.send(t, msgs, "session", "worker", loopBody(false), nil)
			if g := r.expect(t, fallback, "fallback's tool result"); g.body["model"] != "fallback-model" {
				t.Fatal(g.body)
			}
			r.post(t, msgs, "session", "worker", "fallback-model", "new turn")
			if g := r.expect(t, r.other, "recovered pick"); g.body["model"] != "pick-model" {
				t.Fatal(g.body)
			}
		})
	}
}

func TestRejectedRouteDoesNotReplacePin(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.post(t, msgs, "session", "", "original", "start")
	r.expect(t, r.route, "original producer")
	r.word(t, "invalid-profile")
	r.e.handoffs.mu.Lock()
	r.e.handoffs.handoff["invalid-profile"] = endpoint{upstream: "file:///not-an-http-endpoint"}
	r.e.handoffs.mu.Unlock()
	if code, _ := r.post(t, msgs, "session", "", "replacement", "rejected"); code != http.StatusBadGateway {
		t.Fatalf("invalid endpoint returned %d", code)
	}
	r.send(t, msgs, "session", "", loopBody(false), nil)
	if g := r.expect(t, r.route, "surviving producer"); g.body["model"] != "original" {
		t.Fatal(g.body)
	}
	r.word(t, "account")
	before, _ := r.e.pins.get(pinKey("session", ""), time.Now())
	r.send(t, msgs, "session", "", []byte(`not JSON`), nil)
	if g := r.expect(t, r.route, "opaque body remains with its prior route"); string(g.raw) != `not JSON` {
		t.Fatalf("opaque body changed: %q", g.raw)
	}
	if after, _ := r.e.pins.get(pinKey("session", ""), time.Now()); after != before {
		t.Fatal("an opaque request refreshed or replaced the pin")
	}
}

func TestLoopSelectionIsExclusivePerConversation(t *testing.T) {
	var pins loopPins
	ctx := context.Background()
	release, err := pins.begin(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	releaseOther, err := pins.begin(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOther()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if done, err := pins.begin(canceled, "one"); !errors.Is(err, context.Canceled) {
		if done != nil {
			done()
		}
		t.Fatalf("a concurrent turn took an occupied slot: %v", err)
	}
	release()
	again, err := pins.begin(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestAccountThinkingFollowsProducer(t *testing.T) {
	r := newEdgeRig(t, nil)
	body := []byte(`{"model":"request-model","messages":[` + humanPrompt + `,
		{"role":"assistant","content":[{"type":"thinking","thinking":"signed","signature":"native-signature"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"foreign","signature":"agy-thought"}]},` + humanPrompt + `]}`)
	r.post(t, msgs, "switched", "", "request-model", "start elsewhere")
	r.expect(t, r.route, "wrapped producer")
	r.word(t, "account")
	for _, tc := range []struct {
		session string
		want    string
	}{{"staying", "thinking"}, {"switched", "text"}} {
		r.send(t, msgs, tc.session, "", body, nil)
		g := r.expect(t, r.first, tc.session)
		msgs := list(parsed(t, string(g.raw)), "messages")
		for i, want := range []string{tc.want, "text"} {
			turn := msgs[i+1].(*ordjson.Obj)
			blocks := list(turn, "content")
			if len(blocks) != 1 {
				t.Fatalf("assistant content in %s: %v", tc.session, blocks)
			}
			blk := blocks[0].(*ordjson.Obj)
			if kind, _ := str(blk, "type"); kind != want {
				t.Fatalf("assistant block in %s: got %s, want %s", tc.session, kind, want)
			}
			if want == "text" {
				if text, _ := str(blk, "text"); text != "." {
					t.Fatalf("empty assistant not repaired: %q", text)
				}
			}
		}
	}
}

func TestQuotaReplayPublishesTheSuccessfulProducer(t *testing.T) {
	var quota atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if quota.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	r := newEdgeRig(t, nil)
	r.word(t, "limited")
	r.e.handoffs.mu.Lock()
	r.e.handoffs.handoff["limited"] = endpoint{upstream: upstream.URL, key: "limited-key", modelMap: map[string]string{"request-model": "limited-model"}}
	r.e.handoffs.mu.Unlock()
	if code, _ := r.post(t, msgs, "session", "", "request-model", "start"); code != http.StatusOK {
		t.Fatalf("initial turn: %d", code)
	}
	quota.Store(true)
	body := []byte(`{"model":"request-model","messages":[` + humanPrompt + `,` + toolUse + `,{"role":"user","content":[` + toolResult + `]}]}`)
	r.send(t, msgs, "session", "", body, nil)
	g := r.expect(t, r.route, "quota replay")
	if g.body["model"] != "request-model" || strings.Contains(string(g.raw), `"signature":"sig"`) || !strings.Contains(string(g.raw), `"type":"tool_result"`) {
		t.Fatalf("wrong portable replay: %s", g.raw)
	}
	quota.Store(false)
	r.e.backoff.clear("limited")
	r.send(t, msgs, "session", "", body, nil)
	r.expect(t, r.route, "tool results stay with the successful fallback")
}
