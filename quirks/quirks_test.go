package quirks

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/shim"
)

func tools(names ...string) string {
	var parts []string
	for _, n := range names {
		parts = append(parts, `{"name":"`+n+`","input_schema":{"properties":{"name":{}}}}`)
	}
	return `"tools":[` + strings.Join(parts, ",") + `]`
}

func result(inner string) string {
	return `"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[` + inner + `]}]}]`
}

func TestRepairToolReferences(t *testing.T) {
	declared := `{"type":"tool_reference","tool_name":"Read"}`
	for _, tc := range []struct {
		name, in, want string // want "" means untouched
	}{
		{"dangling becomes text",
			`{` + tools("Read") + `,` + result(`{"type":"tool_reference","tool_name":"Gone"}`) + `}`,
			`{` + tools("Read") + `,` + result(`{"type":"text","text":"[tool_reference: Gone]"}`) + `}`},
		{"no name",
			`{` + tools("Read") + `,` + result(`{"type":"tool_reference"}`) + `}`,
			`{` + tools("Read") + `,` + result(`{"type":"text","text":"[tool_reference]"}`) + `}`},
		{"declared is untouched", `{` + tools("Read") + `,` + result(declared) + `}`, ""},
		{"grouped toolset declares",
			`{"tools":[{"name":"set","tools":[{"name":"Read"}]}],` + result(declared) + `}`, ""},
		{"depth three names do not declare",
			`{"tools":[{"name":"set","tools":[{"name":"x","tools":[{"name":"Read"}]}]}],` + result(declared) + `}`,
			`{"tools":[{"name":"set","tools":[{"name":"x","tools":[{"name":"Read"}]}]}],` + result(`{"type":"text","text":"[tool_reference: Read]"}`) + `}`},
		{"schema property named name does not declare",
			`{"tools":[{"name":"A","input_schema":{"name":"Read"}}],` + result(declared) + `}`,
			`{"tools":[{"name":"A","input_schema":{"name":"Read"}}],` + result(`{"type":"text","text":"[tool_reference: Read]"}`) + `}`},
		{"no tools at all makes every reference dangling",
			`{` + result(declared) + `}`, `{` + result(`{"type":"text","text":"[tool_reference: Read]"}`) + `}`},
		{"reference outside a tool_result is left alone",
			`{"messages":[{"role":"user","content":[{"type":"tool_reference","tool_name":"Gone"}]}]}`, ""},
		{"string content", `{"messages":[{"role":"user","content":[{"type":"tool_result","content":"x"}]}]}`, ""},
		{"not an object", `[1]`, ""},
		{"spacing and key order survive",
			"{ \"z\":1 ,\"tools\":[],\n\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"content\":[ {\"type\":\"tool_reference\",\"tool_name\":\"G\"} ]}]}] }",
			"{ \"z\":1 ,\"tools\":[],\n\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"content\":[ {\"type\":\"text\",\"text\":\"[tool_reference: G]\"} ]}]}] }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := repairRequest([]byte(tc.in))
			if tc.want == "" {
				if ok || got != nil {
					t.Fatalf("changed: %s", got)
				}
				return
			}
			if !ok || string(got) != tc.want {
				t.Fatalf("got %s", got)
			}
		})
	}
}

func TestResendWithoutThinking(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"strips both kinds, keeps the rest",
			`{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"s"},{"type":"redacted_thinking","data":"d"},{"type":"text","text":"a"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"}]}]}`},
		{"a signed thinking block goes too, whatever its signature",
			`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":".","signature":"any-producer:abc"},{"type":"text","text":"a"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"}]}]}`},
		{"an emptied turn gets a placeholder",
			`{"messages":[{"role":"assistant","content":[{"type":"thinking"}]}]}`,
			`{"messages":[{"role":"assistant","content":[{"type":"text","text":"."}]}]}`},
		{"user turns are not touched",
			`{"messages":[{"role":"user","content":[{"type":"thinking"}]}]}`, ""},
		{"thinking inside tool input is data",
			`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"E","input":{"x":{"type":"thinking"}}}]}]}`, ""},
		{"no thinking", `{"messages":[{"role":"assistant","content":"x"}]}`, ""},
		{"top-level thinking config is not a block", `{"thinking":{"type":"enabled"},"messages":[]}`, ""},
		{"not an object", `[]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resendWithoutThinking([]byte(tc.in), nil)
			if string(got) != tc.want {
				t.Fatalf("got %s", got)
			}
		})
	}
}

// signedTurn is an assistant turn carrying a signed thinking block, the shape a
// gateway that hands signatures back leaves in the history.
const signedTurn = `{"model":"m","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":".","signature":"sig"}]}]}`

// On a turn the upstream accepts, the stock hooks send the request byte for
// byte, once: the resend runs only after a 400.
func TestStockHooksSendTheRequestUntouchedWhenAccepted(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"done"}]}`))
	}))
	defer up.Close()
	h, err := build("", "")
	if err != nil {
		t.Fatal(err)
	}
	s := shim.NewServer(up.URL)
	s.Hooks = h
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(signedTurn))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if len(bodies) != 1 || bodies[0] != signedTurn {
		t.Fatalf("upstream got %d bodies: %q", len(bodies), bodies)
	}
}

// Through the real shim: a 400 is resent once with every thinking block gone,
// signed or not, and the client gets the resend's answer.
func TestTheResendStripsSignedThinkingThroughTheShim(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 0 {
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"nope"}}`))
			return
		}
		w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"done"}]}`))
	}))
	defer up.Close()
	h, err := build("", "")
	if err != nil {
		t.Fatal(err)
	}
	s := shim.NewServer(up.URL)
	s.Hooks = h
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(signedTurn))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := `{"model":"m","messages":[{"role":"assistant","content":[{"type":"text","text":"."}]}]}`
	if resp.StatusCode != 200 || len(bodies) != 2 || bodies[1] != want {
		t.Fatalf("status %d upstream got %q", resp.StatusCode, bodies)
	}
}

func TestAffinityHeader(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		ok           bool
	}{
		{"plain", "X-Session-Affinity", true},
		{"empty means off", "", true},
		{"space", "X Bad", false},
		{"colon", "X:Bad", false},
		{"underscore", "X_Bad", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := build(tc.header, "")
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
			if !tc.ok || tc.header == "" {
				if tc.ok && h.OutboundHeaders != nil {
					t.Fatal("hook set while off")
				}
				return
			}
			hd := http.Header{}
			hd["x-session-affinity"] = []string{"stale"} // non-canonical variant
			hd.Add("X-Session-Affinity", "old")
			h.OutboundHeaders(hd, "sess-1")
			if len(hd) != 1 || hd.Get("X-Session-Affinity") != "sess-1" {
				t.Fatal(hd)
			}
			hd = http.Header{}
			h.OutboundHeaders(hd, "")
			if len(hd) != 0 {
				t.Fatal("no session must add no header", hd)
			}
		})
	}
}

func TestUserAgent(t *testing.T) {
	h, err := build("", "claude-cli/{version} (external, cli)")
	if err != nil {
		t.Fatal(err)
	}
	for client, want := range map[string]string{
		"claude-cli/2.1.300 (external, sdk-cli)": "claude-cli/2.1.300 (external, cli)",
		"claude-cli/2.1.300":                     "claude-cli/2.1.300 (external, cli)",
		"curl/8":                                 "curl/8",
		"":                                       "",
	} {
		if got := h.UserAgent(client); got != want {
			t.Errorf("%q -> %q, want %q", client, got, want)
		}
	}
	off, _ := build("", "")
	if off.UserAgent != nil || off.TranslatorUserAgent != nil {
		t.Fatal("user agent hooks set while off")
	}
}

func TestTranslatorUserAgent(t *testing.T) {
	h, _ := build("", "claude-cli/{version} (external, cli)")
	fake := func(script string) {
		dir := t.TempDir()
		if script != "" {
			if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", dir)
	}
	fake(`echo "2.1.301 (Claude Code)"`)
	if got := h.TranslatorUserAgent(); got != "claude-cli/2.1.301 (external, cli)" {
		t.Fatal(got)
	}
	fake(`echo "not a version"`)
	if got := h.TranslatorUserAgent(); got != "" {
		t.Fatal(got)
	}
	fake("") // claude not installed
	if got := h.TranslatorUserAgent(); got != "" {
		t.Fatal(got)
	}
	t.Run("inherited-stdout", func(t *testing.T) {
		old := versionProbeTimeout
		versionProbeTimeout = 300 * time.Millisecond
		t.Cleanup(func() { versionProbeTimeout = old })
		fake(`echo "2.1.301 (Claude Code)"; /bin/sleep 10 &`)
		start := time.Now()
		if got := h.TranslatorUserAgent(); got != "" {
			t.Fatalf("blocked version probe returned %q, want fallback", got)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("version probe took %v, want under 2s", elapsed)
		}
	})
}

func TestFromEnvReadsTheProfileEnv(t *testing.T) {
	t.Setenv("CCMORPH_AFFINITY_HEADER", "bad name")
	if _, err := FromEnv(); err == nil {
		t.Fatal("invalid header name must be a startup error")
	}
	t.Setenv("CCMORPH_AFFINITY_HEADER", "X-A")
	t.Setenv("CCMORPH_USER_AGENT", "ua/{version}")
	h, err := FromEnv()
	if err != nil || h.OutboundHeaders == nil || h.UserAgent == nil || h.RepairRequest == nil || h.ResendBody == nil {
		t.Fatal(h, err)
	}
}

func TestCompatOffGivesNoHooks(t *testing.T) {
	t.Setenv("CCMORPH_AFFINITY_HEADER", "X-A")
	t.Setenv("CCMORPH_USER_AGENT", "ua/{version}")
	t.Setenv("CCMORPH_QUIRKS", "off")
	h, err := FromEnv()
	if err != nil || h.OutboundHeaders != nil || h.UserAgent != nil || h.TranslatorUserAgent != nil || h.RepairRequest != nil || h.ResendBody != nil {
		t.Fatal(h, err)
	}
}
