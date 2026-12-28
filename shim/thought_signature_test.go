package shim

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMixedTranslatorPreservesToolIDsOnlyOnTranslatedReplies(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, translated := range []bool{false, true} {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if translated {
					w.Header().Set(PreserveToolIDsHeader, "true")
				}
				block := `{"type":"tool_use","id":"call_a","name":"demo","input":{}}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, `data: {"type":"content_block_start","index":0,"content_block":`+block+"}\n\ndata: {\"type\":\"message_stop\"}\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"type":"message","content":[`+block+`]}`)
				}
			}))
			defer up.Close()
			srv := NewServer(up.URL)
			var err error
			srv.Routes, err = newModelRoutes(`{"key_sha256":"k","timeout":5,"upstream":"https://gateway.invalid","adapter":"/bin/ccmorph-core","config":"config.json","port":4000}`, nil)
			if err != nil {
				t.Fatal(err)
			}
			srv.Routes.keySHA256 = sha256Hex("")
			status, got := postMessages(t, srv)
			if status != 200 || strings.Contains(got, "call_a") != translated {
				t.Fatalf("stream=%v translated=%v: %d %s", stream, translated, status, got)
			}
		}
	}
}

// vertexRefusal is the refusal the gateway relays verbatim for a Gemini tool
// call whose signature did not come back: a paragraph naming a tool position,
// with no repair in it.
const vertexRefusal = `{"error":{"code":400,"message":"Google Vertex bad request: Function call is missing a thought_signature in functionCall parts. function call ` + "`default_api:Bash`" + `, position 3","status":"INVALID_ARGUMENT"}}`

// refusing is an upstream that answers every POST with status and body.
func refusing(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
}

func postMessages(t *testing.T, s *Server) (int, string) {
	t.Helper()
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// oneLineError is the message of an Anthropic error body that is one line.
func oneLineError(t *testing.T, body string) string {
	t.Helper()
	var doc struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("not JSON: %v: %s", err, body)
	}
	if doc.Type != "error" || doc.Error.Type != "invalid_request_error" || strings.ContainsAny(doc.Error.Message, "\r\n") {
		t.Fatalf("not a one-line Anthropic error: %s", body)
	}
	if strings.Contains(body, "position 3") || strings.Contains(body, "default_api") {
		t.Fatalf("the raw Vertex text reached the client: %s", body)
	}
	if !strings.Contains(doc.Error.Message, "thought_signature") {
		t.Fatalf("the error does not name thought_signature: %s", body)
	}
	return doc.Error.Message
}

// A shim with no translator behind it names the gateway, never a translator build.
func TestThoughtSignatureRefusalBecomesOneLine(t *testing.T) {
	up := refusing(400, vertexRefusal)
	defer up.Close()
	status, got := postMessages(t, NewServer(up.URL))
	if status != 400 {
		t.Fatalf("status %d", status)
	}
	msg := oneLineError(t, got)
	if !strings.Contains(msg, "no translator") || !strings.Contains(msg, "gateway") || strings.Contains(msg, "cliproxyapi") {
		t.Fatalf("a direct route must name the gateway: %s", msg)
	}
}

// Behind the translator the line says the upstream gateway dropped the
// signature and tells the user to /clear, naming no translator build.
func TestThoughtSignatureRefusalBehindTheTranslatorNamesTheGateway(t *testing.T) {
	msg := oneLineError(t, string(thoughtSignatureRefusal([]byte(vertexRefusal), true)))
	for _, want := range []string{"upstream gateway dropped it", "/clear"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the line lacks %q: %s", want, msg)
		}
	}
	for _, banned := range []string{"cliproxyapi", "CLIProxyAPI", "brew install"} {
		if strings.Contains(msg, banned) {
			t.Fatalf("the line names a translator build (%q): %s", banned, msg)
		}
	}
}

// Only Gemini's missing-signature refusal under a 400 is rewritten: a 400 that
// merely names the field, and the same refusal under another status, reach
// the client as the upstream sent them.
func TestOnlyTheMissingSignatureRefusalIsRewritten(t *testing.T) {
	unknownField := `{"error":{"code":400,"message":"Invalid JSON payload received. Unknown name \"thought_signature\" at 'contents[1].parts[0]': Cannot find field.","status":"INVALID_ARGUMENT"}}`
	for _, translator := range []bool{false, true} {
		if got := string(thoughtSignatureRefusal([]byte(unknownField), translator)); got != unknownField {
			t.Fatalf("translator=%v: rewrote a refusal that only names the field: %s", translator, got)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
	}{{400, unknownField}, {422, vertexRefusal}} {
		up := refusing(tc.status, tc.body)
		status, got := postMessages(t, NewServer(up.URL))
		up.Close()
		if status != tc.status || got != tc.body {
			t.Fatalf("status %d: got %d %s", tc.status, status, got)
		}
	}
}

// The route spec says whether the shim fronts the translator: only a spec that
// names a translator config does.
func TestBehindTranslatorReadsTheRouteSpec(t *testing.T) {
	if (&Server{}).behindTranslator() {
		t.Fatal("a shim with no route spec is behind no translator")
	}
	for _, tc := range []struct {
		spec string
		want bool
	}{
		{`{"key_sha256":"k","timeout":5,"upstream":"https://gw"}`, false},
		{`{"key_sha256":"k","timeout":5,"upstream":"https://gw","adapter":"/bin/ccmorph-core","adapter_args":["adapter"],"config":"/tmp/config.json","port":4000}`, true},
	} {
		r, err := newModelRoutes(tc.spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := (&Server{Routes: r}).behindTranslator(); got != tc.want {
			t.Fatalf("%s: behindTranslator %v, want %v", tc.spec, got, tc.want)
		}
	}
}

func TestAnOrdinaryRefusalIsEchoedUnchanged(t *testing.T) {
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 32000 is more than this model accepts"}}`
	up := refusing(400, body)
	defer up.Close()
	status, got := postMessages(t, NewServer(up.URL))
	if status != 400 || !strings.Contains(got, "max_tokens: 32000") {
		t.Fatalf("status %d body %s", status, got)
	}
}

// A 400 that merely quotes the refusal — an invalid tool enum value, say — is
// not Gemini's missing-signature refusal and must reach the client as sent.
func TestAnUnrelatedRefusalQuotingTheWordsIsEchoed(t *testing.T) {
	body := `{"error":{"code":400,"message":"Invalid enum value. Supported values: [\"Function call is missing a thought_signature in functionCall parts.\"]","status":"INVALID_ARGUMENT"}}`
	up := refusing(400, body)
	defer up.Close()
	status, got := postMessages(t, NewServer(up.URL))
	if status != 400 || got != body {
		t.Fatalf("status %d: got %s", status, got)
	}
}

// Gateways that wrap Vertex's raw error JSON (or array) inside a string
// detailMsg field get the same one-line diagnostic instead of leaking the raw
// escaped payload, while unrelated 400s quoting the phrase inside detailMsg
// stay untouched.
func TestThoughtSignatureRefusalUnwrapsDetailMsgAndVertexArray(t *testing.T) {
	vertexArray := `[{"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts. Additional data, function call ` + "`default_api:Bash`" + `, position 2.","status":"INVALID_ARGUMENT"}}]`
	wrapped, err := json.Marshal(map[string]any{
		"code":          400,
		"msg":           "client_error",
		"error_code":    "400",
		"error_message": "client_error",
		"detailMsg":     "vertex-gemini 400 client error " + vertexArray,
	})
	if err != nil {
		t.Fatal(err)
	}
	prefixed, err := json.Marshal(map[string]any{
		"code":      400,
		"detailMsg": `[upstream] {"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts. Additional data, function call ` + "`default_api:Bash`" + `, position 2."}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{
		"vertex_array":     vertexArray,
		"detailMsg_array":  string(wrapped),
		"detailMsg_prefix": string(prefixed),
	} {
		t.Run(name, func(t *testing.T) {
			up := refusing(400, payload)
			defer up.Close()
			status, got := postMessages(t, NewServer(up.URL))
			if status != 400 {
				t.Fatalf("status %d", status)
			}
			msg := oneLineError(t, got)
			if !strings.Contains(msg, "/clear") {
				t.Fatalf("expected recovery hint in %q", msg)
			}
			msgTrans := oneLineError(t, string(thoughtSignatureRefusal([]byte(payload), true)))
			if !strings.Contains(msgTrans, "upstream gateway dropped it") || !strings.Contains(msgTrans, "/clear") {
				t.Fatalf("expected gateway fallback hint in %q", msgTrans)
			}
		})
	}
	quotedInDetail, err := json.Marshal(map[string]any{
		"code":      400,
		"detailMsg": `vertex-gemini 400 client error [{"error":{"code":400,"message":"Invalid enum value: [\"Function call is missing a thought_signature in functionCall parts.\"]"}}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(thoughtSignatureRefusal(quotedInDetail, false)); got != string(quotedInDetail) {
		t.Fatalf("rewrote unrelated detailMsg refusal: %s", got)
	}
}

// A resend refused with a retryable status is passed through, never replaced by
// the first 400, and the breaker records the failure it saw.
func TestAResendRefusedWith429KeepsThe429(t *testing.T) {
	first := `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens is too high"}}`
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(400)
			w.Write([]byte(first))
			return
		}
		w.WriteHeader(429)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	}))
	defer up.Close()
	r := newRetrying(t, up.URL)
	r.s.Hooks = Hooks{ResendBody: func(_, _, _ []byte, _ RequestInfo) []byte { return []byte(`{"messages":[]}`) }}
	resp := post(t, r.url, "/v1/messages", resendOriginal)
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("status %d, want the 429", resp.StatusCode)
	}
	if len(r.s.Breaker.failures) == 0 {
		t.Fatal("the breaker recorded no failure for the 429")
	}
}
