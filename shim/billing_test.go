package shim

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/billingheader"
)

// The billing header a 2.1.33x client writes: ten request-varying assignments
// among the ones that stay.
const (
	billingStable = "x-anthropic-billing-header: cc_version=2.1.332.a1b; cc_entrypoint=sdk-cli; " +
		"vendor-cc_prev_msg=keep; cc_prev_msg_extra=keep; meta=cc_prev_msg=keep; cc_workload=cron;"
	billingTurnA = "x-anthropic-billing-header: cc_version=2.1.332.a1b; cch=1111; cc_prev_req=req_A; " +
		"cc_prompt_id=p_A; cc_turn_origin=user; cc_prompt_index=0; cc_turn_index=1; cc_prev_msg=m_A; " +
		"cc_prev_prompt_index=0; cc_prev_turn_index=1; cc_dispatch_entrypoint=cli; " +
		"cc_entrypoint=sdk-cli; vendor-cc_prev_msg=keep; cc_prev_msg_extra=keep; meta=cc_prev_msg=keep; cc_workload=cron;"
	billingTurnB = "x-anthropic-billing-header: cc_version=2.1.332.a1b; cch=2222; cc_prompt_id=p_B; " +
		"cc_turn_origin=agent; cc_turn_index=9; cc_entrypoint=sdk-cli; vendor-cc_prev_msg=keep; " +
		"cc_prev_msg_extra=keep; meta=cc_prev_msg=keep; cc_workload=cron;"
)

func spacedBillingBody(text string) string {
	return "{\n" +
		`  "model": "m",` + "\n" +
		`  "max_tokens": 7,` + "\n" +
		`  "tools": [ {"name": "Read", "input_schema": {"type": "object"}} ],` + "\n" +
		`  "system": [` + "\n" +
		`    {"type": "text", "text": ` + quoteJSON(text) + `, "cache_control": {"type": "ephemeral", "ttl": "1h"}},` + "\n" +
		`    {"type": "text", "text": "You are Claude Code."}` + "\n" +
		`  ],` + "\n" +
		`  "messages": [ {"role": "user", "content": [ {"type": "text", "text": "hi", "cache_control": {"type": "ephemeral", "ttl": "1h"}} ]} ]` + "\n" +
		"}\n"
}

func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// forwardOnce relays one request through a server whose upstream is a
// transport stub, and returns the bytes the upstream received.
func forwardOnce(t *testing.T, s *Server, path, body string, headers map[string]string) []byte {
	t.Helper()
	var sent []byte
	stub := roundTrip(func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		sent = b
		resp := `{"id":"msg_x","type":"message","role":"assistant","content":[]}`
		return &http.Response{StatusCode: 200, Status: "200 OK",
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(resp)),
			ContentLength: int64(len(resp))}
	})
	s.remote = &http.Client{Transport: stub}
	s.loopback = &http.Client{Transport: stub}
	rq := httptest.NewRequest("POST", path, strings.NewReader(body))
	rq.Header.Set("x-api-key", "k")
	for k, v := range headers {
		rq.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, rq)
	if rec.Code != 200 {
		t.Fatalf("relay answered %d: %s", rec.Code, rec.Body.String())
	}
	if sent == nil {
		t.Fatal("the upstream received no request")
	}
	return sent
}

// TestShimForwardsStableBillingAttribution is issue #986's gate: on a direct
// gateway /v1/messages call the only edit is the billing text's per-request
// assignments, so two turns whose bodies differ only there reach the gateway
// byte-identical and a warm prefix survives.
func TestShimForwardsStableBillingAttribution(t *testing.T) {
	bodyA := spacedBillingBody(billingTurnA)
	bodyB := spacedBillingBody(billingTurnB)
	expected := spacedBillingBody(billingStable)

	t.Run("two turns differing only in billing attribution forward one body", func(t *testing.T) {
		s := NewServer("http://up.invalid")
		gotA := forwardOnce(t, s, "/v1/messages?beta=true", bodyA, nil)
		gotB := forwardOnce(t, s, "/v1/messages?beta=true", bodyB, nil)
		if string(gotA) != expected {
			t.Fatalf("turn A was not edited to the stable body:\n got %q\nwant %q", gotA, expected)
		}
		if string(gotB) != expected {
			t.Fatalf("turn B was not edited to the stable body:\n got %q\nwant %q", gotB, expected)
		}
		if string(gotA) != string(gotB) {
			t.Fatalf("two turns with the same stable prompt forwarded different bytes:\n%s\n%s", gotA, gotB)
		}
	})

	t.Run("a loopback gateway is a gateway too", func(t *testing.T) {
		s := NewServer("http://127.0.0.1:43210")
		if got := forwardOnce(t, s, "/v1/messages", bodyA, nil); string(got) != expected {
			t.Fatalf("a loopback gateway got the unstable body:\n got %q\nwant %q", got, expected)
		}
	})

	t.Run("a native model route still stabilizes", func(t *testing.T) {
		stateHome(t)
		s := NewServer("http://up.invalid")
		routes, err := newModelRoutes(`{"profile":"p","identity":"i","upstream":"http://up.invalid","timeout":1,"key_sha256":"`+sha256Hex("k")+`"}`, nil)
		if err != nil {
			t.Fatal(err)
		}
		routes.usage.prices = nil
		s.Routes = routes
		if got := forwardOnce(t, s, "/v1/messages?beta=true", bodyB, nil); string(got) != expected {
			t.Fatalf("a native route got the unstable body:\n got %q\nwant %q", got, expected)
		}
	})

	t.Run("everything the change is not about passes through", func(t *testing.T) {
		for _, c := range []struct {
			name, target, path, body string
			routes                   *ModelRoutes
		}{
			{"already stable", "http://up.invalid", "/v1/messages", spacedBillingBody(billingStable), nil},
			{"ordinary system text", "http://up.invalid", "/v1/messages", spacedBillingBody("You are Claude Code."), nil},
			{"string system", "http://up.invalid", "/v1/messages",
				`{"model":"m","system":` + quoteJSON(billingTurnA) + `,"messages":[]}`, nil},
			{"malformed JSON", "http://up.invalid", "/v1/messages", `{"model":"m","system":[`, nil},
			{"Anthropic with case, port and a trailing dot", "http://API.Anthropic.COM.:8443", "/v1/messages", bodyA, nil},
			{"count_tokens", "http://up.invalid", "/v1/messages/count_tokens", bodyA, nil},
			{"another path", "http://up.invalid", "/v1/complete", bodyA, nil},
			{"known translator", "http://up.invalid", "/v1/messages", bodyA,
				&ModelRoutes{command: []string{"translator"}, known: map[string]bool{"m": true}, keySHA256: sha256Hex("k")}},
		} {
			t.Run(c.name, func(t *testing.T) {
				s := NewServer(c.target)
				s.Routes = c.routes
				if got := forwardOnce(t, s, c.path, c.body, nil); string(got) != c.body {
					t.Fatalf("%s changed:\n got %q\nwant %q", c.name, got, c.body)
				}
			})
		}
	})

	t.Run("a billing-only change keeps the client's own escape spelling", func(t *testing.T) {
		// The stable turn spells the marker's space and an unknown value with
		// \u escapes. Removing the assignment from the other turn must leave
		// those spellings exactly as sent, or the forwarded bodies still differ
		// although only a per-request field changed.
		stable := `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header:\u0020cc_version=1; cc_entrypoint=sdk-cli; cc_workload=caf\u00e9;"}],"messages":[{"role":"user","content":"hi"}]}`
		changed := `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header:\u0020cc_version=1; cc_entrypoint=sdk-cli; cch=a; cc_workload=caf\u00e9;"}],"messages":[{"role":"user","content":"hi"}]}`
		if got := forwardOnce(t, NewServer("http://up.invalid"), "/v1/messages", stable, nil); string(got) != stable {
			t.Fatalf("an already-stable literal was rewritten:\n got %q\nwant %q", got, stable)
		}
		if got := forwardOnce(t, NewServer("http://up.invalid"), "/v1/messages", changed, nil); string(got) != stable {
			t.Fatalf("the retained escapes moved with the removed field:\n got %q\nwant %q", got, stable)
		}

		// The removed field itself may be spelled with escapes, whitespace
		// included; deleting its raw bytes must leave no separator behind.
		plain := `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=1;"}],"messages":[]}`
		escaped := `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=1;\u0020c\u0063h=a;"}],"messages":[]}`
		if got := forwardOnce(t, NewServer("http://up.invalid"), "/v1/messages", escaped, nil); string(got) != plain {
			t.Fatalf("an escaped assignment was not removed whole:\n got %q\nwant %q", got, plain)
		}
	})

	t.Run("a billing block outside the system array is not touched", func(t *testing.T) {
		body := `{"model":"m","system":[{"type":"text","text":` + quoteJSON(billingStable) + `}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":` + quoteJSON(billingTurnA) + `}]}]}`
		if got := forwardOnce(t, NewServer("http://up.invalid"), "/v1/messages", body, nil); string(got) != body {
			t.Fatalf("a message block was edited:\n got %q\nwant %q", got, body)
		}
	})
}

// The text rule the shim and the agent proxy share, pinned at its edges.
func TestBillingHeaderStableEdges(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"not a billing block", "You are Claude Code.", "You are Claude Code."},
		{"marker only", billingheader.Marker, billingheader.Marker},
		{"empty value", billingheader.Marker + " cch=; cc_version=1;", billingheader.Marker + " cc_version=1;"},
		{"missing semicolon before a space-separated neighbour",
			billingheader.Marker + " cch=abc cc_workload=cron;", billingheader.Marker + " cc_workload=cron;"},
		{"escaped tab and newline separators",
			billingheader.Marker + " cc_version=1;\tcch=abc;\ncc_turn_index=2;\rcc_entrypoint=cli;",
			billingheader.Marker + " cc_version=1;\rcc_entrypoint=cli;"},
		{"several adjacent removals", billingheader.Marker + " cch=a;cc_prev_req=b;cc_prompt_id=c;", billingheader.Marker},
		{"no space after a semicolon", billingheader.Marker + " cc_version=1;cch=x;cc_entrypoint=cli;", billingheader.Marker + " cc_version=1;cc_entrypoint=cli;"},
		{"lookalike names and a value that looks like a key",
			billingheader.Marker + " vendor-cc_prev_msg=1; cc_prev_msg_extra=2; meta=cc_prev_msg=3; cch_extra=4; xcc_prev_req=5;",
			billingheader.Marker + " vendor-cc_prev_msg=1; cc_prev_msg_extra=2; meta=cc_prev_msg=3; cch_extra=4; xcc_prev_req=5;"},
		{"a bare key without an assignment stays", billingheader.Marker + " cch", billingheader.Marker + " cch"},
		{"cc_version keeps its suffix and cc_entrypoint stays",
			billingheader.Marker + " cch=1; cc_version=2.1.332.a1b; cc_entrypoint=cli;",
			billingheader.Marker + " cc_version=2.1.332.a1b; cc_entrypoint=cli;"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := billingheader.Stable(c.in); got != c.want {
				t.Fatalf("Stable(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
