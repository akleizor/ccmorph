package shim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// routeTo attaches a model route whose real upstream is upstream, as the
// adapter hands the shim: the shim's own Target may be the loopback translator.
func routeTo(t *testing.T, s *Server, upstream string) {
	t.Helper()
	sum := sha256.Sum256([]byte("k"))
	spec := `{"profile":"","identity":"i","upstream":` + strconv.Quote(upstream) +
		`,"timeout":1,"key_sha256":` + strconv.Quote(hex.EncodeToString(sum[:])) + `}`
	routes, err := newModelRoutes(spec, s.transport.remote)
	if err != nil {
		t.Fatal(err)
	}
	s.Routes = routes
}

// forwardedThrough runs one POST through s and returns the body the upstream
// received. The transport answers in-process, so no socket or real endpoint is
// involved.
func forwardedThrough(t *testing.T, s *Server, path, body string) string {
	t.Helper()
	var got []byte
	client := &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
		got, _ = io.ReadAll(r.Body)
		const resp = `{"id":"msg_x","model":"m","usage":{"input_tokens":1}}`
		return &http.Response{StatusCode: 200, Status: "200 OK",
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(resp)),
			ContentLength: int64(len(resp))}
	})}
	s.transport.remote, s.transport.loopback = client, client
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("x-api-key", "k")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	return string(got)
}

const webSearchBody = `{"model":"Qwen3.8-Flash-Next-FP8","tools":[` +
	`{"name":"Read","input_schema":{"type":"object"}},` +
	`{"type":"web_search_20250305","name":"web_search","max_uses":8},` +
	`{"type":"custom","name":"CustomNoSchema"},` +
	`{"name":"NoType"}],` +
	`"tool_choice":{"type":"tool","name":"web_search"},` +
	`"messages":[` +
	`{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}}]},` +
	`{"role":"user","content":[{"type":"web_search_tool_result","tool_use_id":"s","content":[{"type":"text","text":"hit"}]},{"type":"text","text":"q"}]},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"Read","input":{}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`

// serverToolFree fails if got still carries a non-custom typed tool without
// input_schema, server tool history, or a tool_choice naming the dropped tool.
func serverToolFree(t *testing.T, got string) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("upstream body is not JSON: %v\n%s", err, got)
	}
	for _, raw := range doc["tools"].([]any) {
		tool, _ := raw.(map[string]any)
		if _, has := tool["input_schema"]; has {
			continue
		}
		typ, _ := tool["type"].(string)
		if typ != "" && typ != "custom" {
			t.Fatalf("a server tool without input_schema was forwarded: %v", tool)
		}
	}
	if _, ok := doc["tool_choice"]; ok {
		t.Fatalf("tool_choice naming a dropped server tool was forwarded: %s", got)
	}
	for _, raw := range doc["messages"].([]any) {
		msg := raw.(map[string]any)
		content, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, rawBlock := range content {
			block := rawBlock.(map[string]any)
			typ, _ := block["type"].(string)
			if strings.HasSuffix(typ, "_tool_use") || strings.HasSuffix(typ, "_tool_result") {
				t.Fatalf("a server tool history block was forwarded: %v", block)
			}
		}
	}
}

func TestServerToolsAreDroppedForNonFirstPartyTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		upstream string // route upstream; "" leaves no model route
		path     string
	}{
		{"direct gateway target", "https://gateway.example", "", "/v1/messages"},
		{"translator route over loopback target", "http://127.0.0.1:4000", "https://gateway.example", "/v1/messages"},
		{"count_tokens path", "https://gateway.example", "", "/v1/messages/count_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(tc.target)
			if tc.upstream != "" {
				routeTo(t, s, tc.upstream)
			}
			got := forwardedThrough(t, s, tc.path, webSearchBody)
			serverToolFree(t, got)
			var doc map[string]any
			if err := json.Unmarshal([]byte(got), &doc); err != nil {
				t.Fatal(err)
			}
			tools := doc["tools"].([]any)
			names := map[string]bool{}
			for _, raw := range tools {
				if n, ok := raw.(map[string]any)["name"].(string); ok {
					names[n] = true
				}
			}
			for _, name := range []string{"Read", "CustomNoSchema", "NoType"} {
				if !names[name] {
					t.Fatalf("client tool %q was dropped: %s", name, got)
				}
			}
			if names["web_search"] {
				t.Fatalf("web_search survived: %s", got)
			}
			msgs := doc["messages"].([]any)
			if len(msgs) != 4 {
				t.Fatalf("history turns changed count: %s", got)
			}
			first := msgs[0].(map[string]any)["content"].([]any)
			if len(first) != 1 || first[0].(map[string]any)["type"] != "text" {
				t.Fatalf("emptied turn has no text placeholder: %s", got)
			}
			last := msgs[3].(map[string]any)["content"].([]any)
			if len(last) != 1 || last[0].(map[string]any)["type"] != "tool_result" {
				t.Fatalf("client tool_result was not kept: %s", got)
			}
		})
	}
}

func TestServerToolsStayForFirstPartyTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		upstream string
	}{
		{"direct first-party target", "https://api.anthropic.com", ""},
		{"first-party route over loopback target", "http://127.0.0.1:4000", "https://api.anthropic.com"},
		{"first-party host with trailing dot and case", "https://API.ANTHROPIC.COM.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(tc.target)
			if tc.upstream != "" {
				routeTo(t, s, tc.upstream)
			}
			if got := forwardedThrough(t, s, "/v1/messages", webSearchBody); got != webSearchBody {
				t.Fatalf("a first-party target's body changed:\n got %s\nwant %s", got, webSearchBody)
			}
		})
	}
}

func TestServerToolEdgeCases(t *testing.T) {
	s := func() *Server { return NewServer("https://gateway.example") }
	for _, tc := range []struct {
		name, body, want string // want "" means the exact input stays
	}{
		{"client tools and custom type stay",
			`{"tools":[{"name":"Read","input_schema":{}},{"type":"custom","name":"C"},{"name":"NoType"},{"type":"srv","input_schema":{}}],"messages":[]}`,
			""},
		{"null input_schema counts as absent",
			`{"tools":[{"name":"Read","input_schema":{}},{"type":"web_search_20250305","name":"web_search","input_schema":null}],"messages":[]}`,
			`{"tools":[{"name":"Read","input_schema":{}}],"messages":[]}`},
		{"tool_choice naming a surviving tool stays",
			`{"tools":[{"name":"Read","input_schema":{}},{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"Read"},"messages":[]}`,
			`{"tools":[{"name":"Read","input_schema":{}}],"tool_choice":{"type":"tool","name":"Read"},"messages":[]}`},
		{"tool_choice any stays while a tool remains",
			`{"tools":[{"name":"Read","input_schema":{}},{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any"},"messages":[]}`,
			`{"tools":[{"name":"Read","input_schema":{}}],"tool_choice":{"type":"any"},"messages":[]}`},
		{"tool_choice any goes with the last tool",
			`{"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any"},"messages":[]}`,
			`{"tools":[],"messages":[]}`},
		{"tool_choice none stays",
			`{"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"none"},"messages":[]}`,
			`{"tools":[],"tool_choice":{"type":"none"},"messages":[]}`},
		{"plain tool_result history stays",
			`{"tools":[{"name":"Read","input_schema":{}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}]}`,
			""},
		{"spaced body without server tools stays byte-identical",
			`{ "z" : 1 , "tools" : [ {"name":"Read","input_schema":{}} ] , "messages" : [] }`,
			""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := forwardedThrough(t, s(), "/v1/messages", tc.body)
			want := tc.want
			if want == "" {
				want = tc.body
			}
			if got != want {
				t.Fatalf("got  %s\nwant %s", got, want)
			}
		})
	}
}

func TestStrictNonFirstPartyUpstreamNeverGetsSchemaLessWebSearch(t *testing.T) {
	var gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		var doc struct {
			Tools []map[string]any `json:"tools"`
		}
		_ = json.Unmarshal(raw, &doc)
		for _, tool := range doc.Tools {
			if _, ok := tool["input_schema"]; !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"code":400,"msg":"client_error","detailMsg":"aliyun-qwen 400 client error"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_clean","type":"message","role":"assistant","model":"Qwen3.8-Flash-Next-FP8","content":[{"type":"text","text":"clean reply"}],"usage":{}}`))
	}))
	defer up.Close()
	s := NewServer(up.URL)
	body := `{"model":"Qwen3.8-Flash-Next-FP8","max_tokens":64,"tools":[` +
		`{"name":"Read","input_schema":{"type":"object"}},` +
		`{"type":"web_search_20250305","name":"web_search","max_uses":8}],` +
		`"messages":[{"role":"user","content":"today's market news"}]}`
	resp := post(t, front(t, s), "/v1/messages", body, "x-api-key", "k")
	defer resp.Body.Close()
	reply, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("WebSearch request got HTTP %d, want a clean 200 reply: %s", resp.StatusCode, reply)
	}
	if !strings.Contains(string(reply), "clean reply") {
		t.Fatalf("clean reply not relayed: %s", reply)
	}
	if strings.Contains(gotBody, "web_search_20250305") {
		t.Fatalf("strict upstream received the server tool declaration: %s", gotBody)
	}
	serverToolFree(t, gotBody)
}

func TestKeepAdvisorOptInPreservesAdvisorAndStillDropsWebSearch(t *testing.T) {
	body := `{"model":"claude-opus-5-5","tools":[` +
		`{"name":"Read","input_schema":{"type":"object"}},` +
		`{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-5"},` +
		`{"type":"web_search_20250305","name":"web_search","max_uses":4}],` +
		`"tool_choice":{"type":"tool","name":"advisor"},` +
		`"messages":[` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"adv1","name":"advisor","input":{}},` +
		`{"type":"advisor_tool_result","tool_use_id":"adv1","content":"advice"},` +
		`{"type":"server_tool_use","id":"ws1","name":"web_search","input":{"query":"q"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"ws1","content":"hit"}]}]}`

	// Default (KeepAdvisor=false) strips both advisor and web_search.
	sDefault := NewServer("https://gateway.example")
	gotDefault := forwardedThrough(t, sDefault, "/v1/messages", body)
	serverToolFree(t, gotDefault)

	// Opted-in (KeepAdvisor=true) preserves advisor tool, history, and tool_choice
	// while still stripping non-advisor server tools like web_search.
	sKeep := NewServer("https://gateway.example")
	sKeep.policy.KeepAdvisor = true
	gotKeep := forwardedThrough(t, sKeep, "/v1/messages", body)
	if !strings.Contains(gotKeep, `"advisor_20260301"`) {
		t.Fatalf("KeepAdvisor=true dropped advisor_20260301 declaration: %s", gotKeep)
	}
	if !strings.Contains(gotKeep, `"advisor_tool_result"`) || !strings.Contains(gotKeep, `"id":"adv1"`) {
		t.Fatalf("KeepAdvisor=true dropped advisor history blocks: %s", gotKeep)
	}
	if !strings.Contains(gotKeep, `"tool_choice":{"type":"tool","name":"advisor"}`) {
		t.Fatalf("KeepAdvisor=true dropped advisor tool_choice: %s", gotKeep)
	}
	if strings.Contains(gotKeep, "web_search") {
		t.Fatalf("KeepAdvisor=true leaked non-advisor web_search tool/history: %s", gotKeep)
	}
}
