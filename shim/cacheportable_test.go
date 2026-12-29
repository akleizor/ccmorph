package shim

import (
	"strings"
	"testing"
)

// A cache_control marker can carry a ttl and a scope, and only Anthropic's own
// endpoint acts on either. When they reach a gateway route, a 5m side-query and
// the session's 1h main turn present the same cacheable prefix in two shapes,
// and an endpoint with no 5m-vs-1h write tier has one cache slot to divide
// between them. So a non-first-party target receives every marker in portable
// form — the surviving members, in order, with their original bytes — and a
// first-party target keeps every byte the client wrote.

// mainTurnBody and forkTurnBody are the same request from one session — same
// tools, system blocks, markers and history — with only the ttl values the
// client picked for each query kind differing.
const mainTurnBody = `{"model":"m",` +
	`"tools":[{"name":"Read","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","scope":"global","ttl":"1h"}}],` +
	`"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
	`"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`

const forkTurnBody = `{"model":"m",` +
	`"tools":[{"name":"Read","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"5m"}}],` +
	`"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"5m"}}],` +
	`"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`

const portableMarker = `"cache_control":{"type":"ephemeral"}`

func TestGatewayRoutesForwardPortableCacheMarkers(t *testing.T) {
	gateway := func() *Server { return NewServer("https://gateway.example") }

	t.Run("a fork and the main turn forward byte-identical", func(t *testing.T) {
		s := gateway()
		mainGot := forwardedThrough(t, s, "/v1/messages", mainTurnBody)
		forkGot := forwardedThrough(t, s, "/v1/messages", forkTurnBody)
		if mainGot != forkGot {
			t.Fatalf("one session's main turn and fork reached the gateway as different requests:\n main %s\n fork %s", mainGot, forkGot)
		}
		if strings.Contains(mainGot, `"ttl"`) || strings.Contains(mainGot, `"scope"`) {
			t.Fatalf("first-party-only marker fields reached a gateway route: %s", mainGot)
		}
		if n := strings.Count(mainGot, portableMarker); n != 3 {
			t.Fatalf("%d markers portable, want 3: %s", n, mainGot)
		}
	})

	t.Run("unknown marker keys stay in order while ttl and scope drop", func(t *testing.T) {
		body := `{"model":"m","system":[{"type":"text","text":"s","cache_control":{"scope":"global","type":"ephemeral","ttl":"1h","lru":"week","ttl":"5m"}}],"messages":[]}`
		got := forwardedThrough(t, gateway(), "/v1/messages", body)
		if want := `"cache_control":{"type":"ephemeral","lru":"week"}`; !strings.Contains(got, want) {
			t.Fatalf("marker rebuilt wrong, want %s in %s", want, got)
		}
		if strings.Contains(got, `"ttl"`) || strings.Contains(got, `"scope"`) {
			t.Fatalf("ttl or scope survived: %s", got)
		}
	})

	t.Run("tool_result nested content and count_tokens normalize", func(t *testing.T) {
		nested := `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"r","cache_control":{"type":"ephemeral","ttl":"1h"}}],"cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
		for _, tc := range []struct{ path, body string }{
			{"/v1/messages", nested},
			{"/v1/messages/count_tokens", forkTurnBody},
		} {
			got := forwardedThrough(t, gateway(), tc.path, tc.body)
			if strings.Contains(got, `"ttl"`) {
				t.Fatalf("%s forwarded a ttl: %s", tc.path, got)
			}
		}
		got := forwardedThrough(t, gateway(), "/v1/messages", nested)
		if n := strings.Count(got, portableMarker); n != 2 {
			t.Fatalf("%d nested markers portable, want 2: %s", n, got)
		}
	})

	t.Run("the top-level automatic breakpoint normalizes", func(t *testing.T) {
		body := `{"model":"m","cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[]}`
		want := `{"model":"m","cache_control":{"type":"ephemeral"},"messages":[]}`
		if got := forwardedThrough(t, gateway(), "/v1/messages", body); got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	})

	t.Run("bodies with nothing to make portable keep their exact bytes", func(t *testing.T) {
		for _, body := range []string{
			`{"model":"m","tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","lru":"week"}}],"messages":[]}`,
		} {
			if got := forwardedThrough(t, gateway(), "/v1/messages", body); got != body {
				t.Fatalf("an untouched body was re-encoded:\n got %s\nwant %s", got, body)
			}
		}
	})

	t.Run("a tool_use input is never entered", func(t *testing.T) {
		body := `{"model":"m",` +
			`"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"cache_control":{"ttl":"keep"},"ttl":"keep"}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok","cache_control":{"type":"ephemeral","ttl":"1h"}}]}],` +
			`"system":[{"type":"text","text":"s","cache_control":{"ttl":"1h"}}]}`
		got := forwardedThrough(t, gateway(), "/v1/messages", body)
		if want := `"input":{"cache_control":{"ttl":"keep"},"ttl":"keep"}`; !strings.Contains(got, want) {
			t.Fatalf("a cache key inside tool input was rewritten, want %s in %s", want, got)
		}
		if strings.Contains(got, `"ttl":"1h"`) {
			t.Fatalf("a real marker kept its ttl: %s", got)
		}
		if n := strings.Count(got, `"cache_control":{}`); n != 1 {
			t.Fatalf("%d emptied markers, want 1: %s", n, got)
		}
		if n := strings.Count(got, portableMarker); n != 1 {
			t.Fatalf("%d markers stripped to type only, want 1: %s", n, got)
		}
	})

	t.Run("a marker that is not an object is left alone", func(t *testing.T) {
		body := `{"model":"m","system":[{"type":"text","text":"s","cache_control":"soon"},` +
			`{"type":"text","text":"t","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[]}`
		got := forwardedThrough(t, gateway(), "/v1/messages", body)
		if want := `"cache_control":"soon"`; !strings.Contains(got, want) {
			t.Fatalf("a non-object marker was rewritten, want %s in %s", want, got)
		}
		if strings.Contains(got, `"ttl"`) {
			t.Fatalf("the object marker kept its ttl: %s", got)
		}
	})

	t.Run("a marker written with an escaped member-name spelling normalizes too", func(t *testing.T) {
		// The parser decodes member and field names, so these are a real
		// cache_control and a real ttl; a presence test on raw bytes could
		// miss them, a walk over the decoded names cannot.
		body := `{"model":"m","system":[{"type":"text","text":"s","cache` + `\u005fcontrol":{"type":"ephemeral","ttl":"1h"}}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"q","cache` + `\u005fcontrol":{"type":"ephemeral","t\u0074l":"5m"}}]}]}`
		got := forwardedThrough(t, gateway(), "/v1/messages", body)
		if strings.Contains(got, "ttl") {
			t.Fatalf("an escaped marker spelling kept a ttl field, in any spelling: %s", got)
		}
		if n := strings.Count(got, `{"type":"ephemeral"}`); n != 2 {
			t.Fatalf("%d markers portable, want 2: %s", n, got)
		}
	})

	t.Run("the usage row records the wire truth", func(t *testing.T) {
		body := `{"model":"m","tools":[{"name":"t1","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"probe","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
		row := relayRows(t, body)["msg_lin_1"]
		if _, names := lineageEntries(t, row); strings.Join(names, ",") != "t0:5m,m0.0:5m" {
			t.Fatalf("a body forwarded without ttl fields was recorded as %v, want [t0:5m m0.0:5m]", names)
		}
	})
}

func TestFirstPartyTargetsForwardCacheMarkersUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		upstream string
	}{
		{"direct first-party target", "https://api.anthropic.com", ""},
		{"first-party route over loopback target", "http://127.0.0.1:4000", "https://api.anthropic.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				s := NewServer(tc.target)
				if tc.upstream != "" {
					routeTo(t, s, tc.upstream)
				}
				for _, body := range []string{mainTurnBody, forkTurnBody} {
					if got := forwardedThrough(t, s, path, body); got != body {
						t.Fatalf("%s changed a first-party target's bytes:\n got %s\nwant %s", path, got, body)
					}
				}
			}
		})
	}
}

func TestGatewayClaudeModelsKeepCacheMarkersUnchanged(t *testing.T) {
	for _, model := range []string{
		"claude-opus-5-5",
		"claude-sonnet-5-5[1m]",
		"anthropic/claude-haiku-5-5",
		"claude-3-5-sonnet-20241022",
		"opus",
		"  vendor/OPUS[1M]  ",
	} {
		t.Run(model, func(t *testing.T) {
			body := strings.Replace(mainTurnBody, `"model":"m"`, `"model":"`+model+`"`, 1)
			for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				s := NewServer("https://gateway.example")
				if got := forwardedThrough(t, s, path, body); got != body {
					t.Fatalf("%s changed Claude model %q cache markers on gateway:\n got %s\nwant %s", path, model, got, body)
				}
			}
		})
	}

	t.Run("gateway Claude usage row records 1h lineage", func(t *testing.T) {
		body := `{"model":"claude-opus-5-5","tools":[{"name":"t1","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"probe","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
		got := relayRows(t, body)
		if len(got) != 1 {
			t.Fatalf("got %d usage rows, want 1: %v", len(got), got)
		}
		var row string
		for _, r := range got {
			row = r
		}
		if _, names := lineageEntries(t, row); strings.Join(names, ",") != "t0:1h,m0.0:1h" {
			t.Fatalf("Claude model on gateway recorded lineage %v, want [t0:1h m0.0:1h]", names)
		}
	})

	t.Run("Claude request mapped to a non-Claude target still normalizes", func(t *testing.T) {
		body := strings.Replace(mainTurnBody, `"model":"m"`, `"model":"claude-opus-5-5"`, 1)
		s := NewServer("https://gateway.example")
		routeTo(t, s, "https://gateway.example")
		target := "gemini-4-neon"
		s.Routes.modelMap = map[string]*string{"claude-opus-5-5": &target}
		got := forwardedThrough(t, s, "/v1/messages", body)
		if !strings.Contains(got, `"model":"gemini-4-neon"`) {
			t.Fatalf("mapping did not rewrite model: %s", got)
		}
		if strings.Contains(got, `"ttl"`) || strings.Contains(got, `"scope"`) {
			t.Fatalf("mapped non-Claude model kept Anthropic-only marker fields: %s", got)
		}
		if n := strings.Count(got, portableMarker); n != 3 {
			t.Fatalf("%d markers portable, want 3: %s", n, got)
		}
	})
}
