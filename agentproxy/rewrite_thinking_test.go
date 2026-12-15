package agentproxy

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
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
