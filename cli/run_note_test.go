package cli

import (
	"strings"
	"testing"
)

// The receipt's parenthetical is display only (#1216): the public kind label,
// the endpoint only an API key runs on, and never a credential or a raw URL.
// A control or Unicode line separator would split or steer the one-line record,
// so the whole detail is replaced instead.
func TestProfileNoteDetail(t *testing.T) {
	for _, c := range []struct {
		name   string
		typ    string
		f      map[string]string
		want   string
		hidden []string
	}{
		{"native key", "apikey", map[string]string{"api_key": "sk-canary"}, "API key → api.anthropic.com", []string{"sk-canary"}},
		{"gateway key", "apikey", map[string]string{"base_url": "http://127.0.0.1:9/", "api_key": "sk-canary"}, "API key → http://127.0.0.1:9/", []string{"sk-canary"}},
		{"subscription", "sub", map[string]string{"email": "{{EMAIL_canary}}"}, "Claude account", []string{"{{EMAIL_canary}}"}},
		{"token", "token", map[string]string{"token": "token-canary"}, "Claude token", []string{"token-canary"}},
		{"provider", "provider", map[string]string{"provider": "xai"}, "xAI", nil},
		{"provider with no name", "provider", nil, "Provider", nil},
		{"userinfo and query", "apikey", map[string]string{
			"base_url": "https://user-canary:pass-canary" + "@gateway.invalid/v1?q=query-canary#frag-canary", "api_key": "sk-canary"},
			"API key → https://gateway.invalid/v1", []string{"user-canary", "pass-canary", "query-canary", "frag-canary", "sk-canary"}},
		{"control in endpoint", "apikey", map[string]string{"base_url": "http://127.0.0.1:9/\x1b[31m", "api_key": "sk-canary"}, "<redacted>", []string{"\x1b"}},
		{"line separator", "provider", map[string]string{"provider": "xai\u2028xai"}, "<redacted>", nil},
		{"paragraph separator", "provider", map[string]string{"provider": "xai\u2029xai"}, "<redacted>", nil},
	} {
		got := profileNoteDetail(c.typ, c.f)
		if got != c.want {
			t.Errorf("%s: profileNoteDetail(%q, %v) = %q, want %q", c.name, c.typ, c.f, got, c.want)
		}
		if strings.ContainsAny(got, "\x1b\n\r\u2028\u2029") {
			t.Errorf("%s: detail %q carries a control or line separator", c.name, got)
		}
		for _, secret := range c.hidden {
			if strings.Contains(got, secret) {
				t.Errorf("%s: detail %q carries %q", c.name, got, secret)
			}
		}
	}
	if got := profileNote("work", "API key → http://127.0.0.1:9/"); got != "ccmorph: work (API key → http://127.0.0.1:9/)\n" {
		t.Errorf("profileNote = %q", got)
	}
}
