package quirks

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
			got := resendWithoutThinking([]byte(tc.in), nil, nil, shim.RequestInfo{Path: "/v1/messages"})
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

// thinkingUpstream answers 400 whenever a request carries a thinking or
// redacted_thinking block and 200 otherwise, recording every body it receives.
type thinkingUpstream struct {
	mu       sync.Mutex
	bodies   [][]byte
	refusals int
}

func (u *thinkingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	think := bytes.Contains(b, []byte(`"type":"thinking"`)) ||
		bytes.Contains(b, []byte(`"type":"redacted_thinking"`))
	u.mu.Lock()
	u.bodies = append(u.bodies, append([]byte(nil), b...))
	if think {
		u.refusals++
	}
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if think {
		w.WriteHeader(400)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking blocks are not supported"}}`))
		return
	}
	w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
}

// Once the upstream accepts a resend without thinking blocks, later requests
// omit them before the first attempt instead of paying another 400 round-trip.
func TestThinkingRejectedUpstreamIsNotAskedTwice(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
	}{
		{"thinking and redacted_thinking both stripped",
			`{"type":"thinking","thinking":"t","signature":"s"},{"type":"redacted_thinking","data":"AAA"},{"type":"text","text":"hello"}`,
			`{"type":"text","text":"hello"}`},
		{"redacted_thinking alone stripped",
			`{"type":"redacted_thinking","data":"AAA"},{"type":"text","text":"hello"}`,
			`{"type":"text","text":"hello"}`},
		{"emptied assistant turn gets a placeholder",
			`{"type":"thinking","thinking":"t","signature":"s"}`,
			`{"type":"text","text":"."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &thinkingUpstream{}
			srv := httptest.NewServer(up)
			defer srv.Close()
			h, err := build("", "")
			if err != nil {
				t.Fatal(err)
			}
			s := shim.NewServer(srv.URL)
			s.Hooks = h
			front := httptest.NewServer(s)
			defer front.Close()

			body := `{"model":"m","messages":[{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[` + tc.content + `]},` +
				`{"role":"user","content":"again"}]}`
			want := `{"model":"m","messages":[{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[` + tc.want + `]},` +
				`{"role":"user","content":"again"}]}`
			send := func(n int) {
				t.Helper()
				resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				got, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("client request %d got status %d: %s", n, resp.StatusCode, got)
				}
			}
			send(1)
			send(2)

			up.mu.Lock()
			defer up.mu.Unlock()
			if up.refusals != 1 {
				t.Fatalf("upstream refused %d requests with 400, want 1 across both client requests", up.refusals)
			}
			if len(up.bodies) != 3 {
				t.Fatalf("upstream saw %d requests, want first, one resend and the second without thinking", len(up.bodies))
			}
			if got := string(up.bodies[len(up.bodies)-1]); got != want {
				t.Fatalf("second request reached upstream as %s, want %s", got, want)
			}
		})
	}
}

// A 400 whose stripped resend is refused too is not proof the upstream rejects
// thinking blocks: later requests must still carry them untouched.
func TestARefusedResendDoesNotStripThinkingFromLaterRequests(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`))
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
	for i := 1; i <= 2; i++ {
		resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(signedTurn))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("client request %d status %d", i, resp.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 || bodies[2] != signedTurn {
		t.Fatalf("later request was stripped after a refused resend: %q", bodies)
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
			os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n"+script+"\n"), 0o755)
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

// Acceptance for one resolved model is not acceptance for another model served
// through the same shim: model b must still reach upstream with its thinking
// blocks untouched after model a has learned to strip them.
func TestThinkingRejectionIsRememberedPerModel(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		think := bytes.Contains(b, []byte(`"type":"thinking"`))
		modelA := bytes.Contains(b, []byte(`"model":"a"`))
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if modelA && think {
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking blocks are not supported"}}`))
			return
		}
		w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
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
	turn := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"}]}]}`
	}
	send := func(model string) {
		t.Helper()
		resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(turn(model)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("model %s status %d", model, resp.StatusCode)
		}
	}
	send("a")
	send("a") // now model a is remembered as rejecting thinking
	send("b")
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("upstream saw %d bodies, want 3 for model a and 1 for model b: %q", len(bodies), bodies)
	}
	if got, want := bodies[3], turn("b"); got != want {
		t.Fatalf("model b reached upstream as %s, want its thinking block untouched %s", got, want)
	}
}

// A learning event on POST /v1/messages must not rewrite the token-count
// endpoint, which is a different operation and never calls PrepareMessage.
func TestThinkingRejectionDoesNotRewriteCountTokens(t *testing.T) {
	var mu sync.Mutex
	var paths, bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		think := bytes.Contains(b, []byte(`"type":"thinking"`))
		mu.Lock()
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/messages" && think {
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking blocks are not supported"}}`))
			return
		}
		w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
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
	post := func(path string) {
		t.Helper()
		resp, err := http.Post(front.URL+path, "application/json", strings.NewReader(signedTurn))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("POST %s status %d", path, resp.StatusCode)
		}
	}
	post("/v1/messages")
	post("/v1/messages")
	post("/v1/messages/count_tokens")
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 4 || paths[3] != "/v1/messages/count_tokens" {
		t.Fatalf("paths %q", paths)
	}
	if bodies[3] != signedTurn {
		t.Fatalf("count_tokens was rewritten after a messages learning event: %s", bodies[3])
	}
}

// When a pre-stripped message request is refused, the resend hook gets the
// original body to try instead; if upstream accepts that original, the learned
// model state is cleared and the next request sends thinking first again.
func TestRejectedPreparedMessageCanReturnToItsOriginal(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		think := bytes.Contains(b, []byte(`"type":"thinking"`))
		mu.Lock()
		n := len(bodies) + 1
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			if !think {
				t.Errorf("first request should carry thinking")
			}
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking blocks are not supported"}}`))
			return
		case 2:
			if think {
				t.Errorf("first resend should be stripped")
				w.WriteHeader(400)
				return
			}
			w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
			return
		default:
			if think {
				w.Write([]byte(`{"id":"msg_ok","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
				return
			}
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"stripped request refused"}}`))
		}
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
	send := func(n int) {
		t.Helper()
		resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(signedTurn))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("request %d status %d", n, resp.StatusCode)
		}
	}
	send(1) // 400 with thinking, 200 stripped: learns for model m
	send(2) // preflight stripped is refused; original with thinking is accepted and unlearns
	send(3) // must start with the original thinking body directly
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 5 {
		t.Fatalf("upstream saw %d bodies, want 5: %q", len(bodies), bodies)
	}
	if bodies[4] != signedTurn {
		t.Fatalf("third request did not return to the original body: %s", bodies[4])
	}
}

// The stock hook itself also refuses to learn or rewrite outside messages, so a
// direct caller cannot make token counting depend on a message 400.
func TestThinkingHooksRefuseNonMessagePaths(t *testing.T) {
	h, err := build("", "")
	if err != nil {
		t.Fatal(err)
	}
	thinking := func(model string) []byte {
		return []byte(`{"model":"` + model + `","messages":[{"role":"assistant","content":[{"type":"thinking"}]}]}`)
	}
	h.ResendAccepted([]byte(`{"model":"m"}`), shim.RequestInfo{Path: "/v1/messages", Model: "m"})
	if out, ok := h.PrepareMessage(thinking("m"), shim.RequestInfo{Path: "/v1/messages/count_tokens", Model: "m"}); ok || out != nil {
		t.Fatalf("PrepareMessage rewrote count_tokens: %s", out)
	}
	h.ResendAccepted([]byte(`{"model":"n"}`), shim.RequestInfo{Path: "/v1/messages/count_tokens", Model: "n"})
	if out, ok := h.PrepareMessage(thinking("n"), shim.RequestInfo{Path: "/v1/messages", Model: "n"}); ok || out != nil {
		t.Fatalf("count_tokens acceptance taught messages to strip: %s", out)
	}
}
