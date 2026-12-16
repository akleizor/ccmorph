package agentproxy

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/ordjson"
)

func TestRewriteBodyStripsForeignAgyThinkingForFirstPartyTarget(t *testing.T) {
	u, err := url.Parse("https://api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	body := `{
		"model": "model-alpha",
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "synthetic agy thought", "signature": "agy-thought"},
				{"type": "thinking", "thinking": "real signed thought", "signature": "valid-first-party-sig"},
				{"type": "text", "text": "hello"}
			]},
			{"role": "user", "content": "next"}
		]
	}`
	out := rewriteBody([]byte(body), "model-alpha", Target{Base: u})
	if strings.Contains(string(out), "agy-thought") || strings.Contains(string(out), "synthetic agy thought") {
		t.Fatalf("foreign agy-thought block was not stripped:\n%s", out)
	}
	if !strings.Contains(string(out), "valid-first-party-sig") || !strings.Contains(string(out), "hello") {
		t.Fatalf("genuine signed thinking or text block was unexpectedly removed:\n%s", out)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("rewritten body is not valid JSON: %v\n%s", err, out)
	}
}

func TestRewriteBodyPreservesCarrierSignatureOnNonFirstPartyAndStripsBothOnFirstParty(t *testing.T) {
	body := `{
		"model": "model-alpha",
		"thinking": {"type": "adaptive", "display": "updates"},
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "placeholder", "signature": "agy-thought"},
				{"type": "thinking", "thinking": "", "signature": "cliproxy-reasoning-details:opaque-sig"},
				{"type": "text", "text": "calling tool"}
			]},
			{"role": "user", "content": "tool result"}
		]
	}`

	gwURL, err := url.Parse("http://gateway.example.test")
	if err != nil {
		t.Fatal(err)
	}
	gwOut := string(rewriteBody([]byte(body), "model-alpha", Target{Base: gwURL}))
	if strings.Contains(gwOut, "agy-thought") {
		t.Fatalf("non-first-party target did not strip placeholder agy-thought:\n%s", gwOut)
	}
	if !strings.Contains(gwOut, "cliproxy-reasoning-details:opaque-sig") {
		t.Fatalf("non-first-party target stripped translator carrier signature:\n%s", gwOut)
	}
	if !strings.Contains(gwOut, `"display":"summarized"`) {
		t.Fatalf("non-first-party target did not rewrite display=updates to summarized:\n%s", gwOut)
	}

	fpURL, err := url.Parse("https://api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	fpOut := string(rewriteBody([]byte(body), "model-alpha", Target{Base: fpURL}))
	if strings.Contains(fpOut, "agy-thought") || strings.Contains(fpOut, "cliproxy-reasoning-details:") {
		t.Fatalf("first-party target must strip both placeholder and carrier signatures:\n%s", fpOut)
	}
}

func rewriteBody(body []byte, model string, target Target) []byte {
	v, _ := ordjson.Parse(body)
	obj, _ := v.(*ordjson.Obj)
	out, _ := rewriteBodyForPick(body, obj, &Pick{Model: model}, target, false, "", "")
	return out
}
