package shim

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/wire"
)

func TestCanonMatchesPythonDumps(t *testing.T) {
	src := `{ "model" : "m", "text":"\u7cb5\u8a9e \u00e9 \u2028 \u007f \ud83d\ude00 \/", "n":[1, 2.5, null, true], "e":{} }`
	for _, tc := range []struct {
		ascii, spaced bool
		want          string
	}{
		{false, false, "{\"model\":\"m\",\"text\":\"粵語 é   \x7f 😀 /\",\"n\":[1,2.5,null,true],\"e\":{}}"},
		{true, false, `{"model":"m","text":"\u7cb5\u8a9e \u00e9 \u2028 \u007f \ud83d\ude00 /","n":[1,2.5,null,true],"e":{}}`},
		{true, true, `{"model": "m", "text": "\u7cb5\u8a9e \u00e9 \u2028 \u007f \ud83d\ude00 /", "n": [1, 2.5, null, true], "e": {}}`},
	} {
		got, ok := (&canon{ascii: tc.ascii, spaced: tc.spaced}).encode([]byte(src), nil)
		if !ok || string(got) != tc.want {
			t.Errorf("ascii=%v spaced=%v\n got %s\nwant %s", tc.ascii, tc.spaced, got, tc.want)
		}
	}
}

func TestLoneSurrogateFallsBackToAscii(t *testing.T) {
	got, ok := encodeBody([]byte(`{"a":"\ud800 é"}`), nil)
	if !ok || string(got) != `{"a":"\ud800 \u00e9"}` {
		t.Fatalf("got %s %v", got, ok)
	}
}

// A literal that ends inside an escape decodes to what precedes it instead of
// panicking: the guard ordjson's walker always had, which shim's private copy
// lacked, rides along with the one walker both share (#524).
func TestUnquoteOfATruncatedEscapeKeepsThePrefix(t *testing.T) {
	if got := Unquote([]byte(`"ab\"`)); got != "ab" {
		t.Fatalf("got %q", got)
	}
}

// One surrogate rule across both rewriters (#524): the escape canon's ascii
// fallback writes for a lone surrogate is the escape ordjson decodes back to
// the same WTF-8 bytes and writes as that escape again, so a body the shim
// rewrote survives a rewrite by the other rewriter byte for byte.
func TestLoneSurrogateRoundTripsThroughBothRewriters(t *testing.T) {
	orig := []byte(`{"a":"\ud800 é"}`)
	rewritten, ok := encodeBody(orig, nil)
	if !ok {
		t.Fatal("canon refused the body")
	}
	v, err := ordjson.Parse(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if back := string(ordjson.Marshal(v, false)); back != string(orig) {
		t.Fatalf("ordjson wrote back %s", back)
	}
}

func TestDeepBodyIsRefused(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 5000) + "1" + strings.Repeat("}", 5000)
	if _, ok := (&canon{}).encode([]byte(deep), []Edit{{}}); ok {
		t.Fatal("5000-deep body must not be re-encoded")
	}
	s := NewServer("http://x")
	out, changed := s.rewrite([]byte(deep), "", false, false)
	if changed || string(out) != deep {
		t.Fatal("deep payload must pass through byte-identical")
	}
}

func TestReparseReusesTheDocOfTheSameBytes(t *testing.T) {
	b := []byte(`{"model":"m"}`)
	d := parseDoc(b)
	if reparse(append([]byte(nil), b...), d) != d {
		t.Fatal("equal bytes must reuse the held doc")
	}
	if reparse(b, nil, d) != d {
		t.Fatal("a nil held doc is skipped")
	}
	if nd := reparse([]byte(`{"model":"n"}`), d); nd == nil || nd == d {
		t.Fatal("different bytes must be parsed")
	}
	if reparse([]byte(`[1]`), d) != nil {
		t.Fatal("bytes that are not an object have no doc")
	}
}

func TestWithModelKeepsKeyOrder(t *testing.T) {
	d := parseDoc([]byte(`{"z":1,"model":"a","a":[{"model":"x"}]}`))
	if got := string(withModel(d, "b[1m]")); got != `{"z":1,"model":"b[1m]","a":[{"model":"x"}]}` {
		t.Fatal(got)
	}
}

func rewritten(t *testing.T, s *Server, in, answerAs string, spaced bool) string {
	t.Helper()
	out, _ := s.rewrite([]byte(in), answerAs, spaced, false)
	return string(out)
}

var shimID = regexp.MustCompile(`toolu_shim_[0-9a-f]{8}_\d+`)

func TestRewriteIDsUniqueAndNested(t *testing.T) {
	s := NewServer("http://x")
	// The objects under "input" are tool arguments, not protocol blocks: one
	// that happens to spell type tool_use keeps its own id, at any nesting.
	in := `{"content":[{"type":"tool_use","id":"Bash_0","input":{"x":{"type":"tool_use","id":"in_0"},"y":[{"type":"tool_use","id":"in_1"}]}},{"type":"text","id":"keep"}]}`
	out := rewritten(t, s, in, "", true)
	ids := shimID.FindAllString(out, -1)
	if len(ids) != 1 || strings.Contains(out, "Bash_0") || !strings.Contains(out, `"id": "in_0"`) ||
		!strings.Contains(out, `"id": "in_1"`) || !strings.Contains(out, `"id": "keep"`) {
		t.Fatalf("%s", out)
	}
	s.policy.PreserveIDs = true
	if got := rewritten(t, s, in, "", true); got != in {
		t.Fatalf("preserve: %s", got)
	}
}

func TestEmptyThinkingRemovedFromJSON(t *testing.T) {
	for _, preserve := range []bool{false, true} {
		emptyThinkingRemovedFromJSON(t, preserve)
	}
}

func emptyThinkingRemovedFromJSON(t *testing.T, preserve bool) {
	s := NewServer("http://x")
	s.policy.PreserveIDs = preserve
	for name, tc := range map[string]struct{ in, want string }{
		"empty dropped":                       {`{"content":[{"type":"thinking","thinking":""},{"type":"text","text":"a"}]}`, `{"content":[{"type":"text","text":"a"}]}`},
		"missing text":                        {`{"content":[{"type":"thinking"},{"type":"text","text":"a"}]}`, `{"content":[{"type":"text","text":"a"}]}`},
		"only block":                          {`{"content":[{"type":"thinking","thinking":"","signature":""}]}`, `{"content":[]}`},
		"signed empty kept":                   {`{"content":[{"type":"thinking","thinking":"","signature":"s"}]}`, ""},
		"text kept":                           {`{"content":[{"type":"thinking","thinking":"hm"}]}`, ""},
		"mixed: only the unsigned block goes": {`{"content":[{"type":"thinking","thinking":""},{"type":"thinking","thinking":"","signature":"s","extra":"keep"},{"type":"tool_use","name":"E","input":{"content":[{"type":"thinking","thinking":""}]}}]}`, `{"content":[{"type":"thinking","thinking":"","signature":"s","extra":"keep"},{"type":"tool_use","name":"E","input":{"content":[{"type":"thinking","thinking":""}]}}]}`},
		"tool input untouched":                {`{"content":[{"type":"tool_use","name":"E","input":{"content":[{"type":"thinking"}]}}]}`, ""},
	} {
		out, changed := s.rewrite([]byte(tc.in), "", false, false)
		if tc.want == "" {
			if changed {
				t.Errorf("%s: changed %s", name, out)
			}
			continue
		}
		if string(out) != tc.want {
			t.Errorf("%s: got %s want %s", name, out, tc.want)
		}
	}
}

func TestAnswerAs(t *testing.T) {
	s := NewServer("http://x")
	if got := rewritten(t, s, `{"type":"message","model":"Int_X"}`, "claude-opus-5", false); got != `{"type":"message","model":"claude-opus-5"}` {
		t.Fatal(got)
	}
	if got := rewritten(t, s, `{"type":"message_start","message":{"type":"message","model":"Int_X"}}`, "claude-opus-5", false); got != `{"type":"message_start","message":{"type":"message","model":"claude-opus-5"}}` {
		t.Fatal(got)
	}
	in := `{"type":"content_block_delta","model":"Int_X"}`
	if got := rewritten(t, s, in, "claude-opus-5", false); got != in {
		t.Fatal(got)
	}
}

func TestUnwrapGatewayError(t *testing.T) {
	inner := `{"message":"tool_addition refused"}`
	hexs := ""
	for _, b := range []byte(inner) {
		hexs += string("0123456789abcdef"[b>>4]) + string("0123456789abcdef"[b&15])
	}
	body := `{"code":400,"detailMsg":"bedrock 400 SdkBytes(bytes=0x` + hexs + `)"}`
	want := `{"type": "error", "error": {"type": "invalid_request_error", "message": "tool_addition refused"}}`
	if got := string(unwrapGatewayError([]byte(body))); got != want {
		t.Fatal(got)
	}
	for _, bad := range []string{`{"detailMsg":"nothing"}`, `[1]`, `{"detailMsg":"SdkBytes(bytes=0xabc)"}`, `not json`} {
		if unwrapGatewayError([]byte(bad)) != nil {
			t.Errorf("%s", bad)
		}
	}
}

func TestClaudeVersionAndResolve(t *testing.T) {
	set := func(ids ...string) map[string]bool {
		m := map[string]bool{}
		for _, i := range ids {
			m[i] = true
		}
		return m
	}
	for _, tc := range []struct {
		asked  string
		served map[string]bool
		want   string
	}{
		{"claude-opus-5", nil, "claude-opus-5"},
		{"claude-opus-5", set("claude-opus-5"), "claude-opus-5"},
		{"claude-opus-5", set("claude-opus-5-20260901"), "claude-opus-5-20260901"},
		{"claude-opus-5", set("claude-opus-5-1", "claude-opus-5-20260901"), "claude-opus-5-20260901"},
		{"claude-opus-5", set("claude-opus-5-1", "claude-opus-6"), "claude-opus-6"},
		{"claude-opus-5-1", set("claude-opus-5"), "claude-opus-5-1"},
		{"claude-opus-5-0", set("claude-opus-5-20260901"), "claude-opus-5-20260901"},
		{"claude-opus-5", set("claude-sonnet-9"), "claude-opus-5"},
		{"gpt-x", set("claude-opus-5"), "gpt-x"},
		{"claude-opus-5-5", set("claude-opus-5-6", "claude-opus-5", "claude-sonnet-5", "kimi-k3"), "claude-opus-5-6"},
		{"claude-haiku-4-5", set("claude-opus-5-6", "claude-sonnet-5"), "claude-haiku-4-5"},
		{"kimi-k3", set("claude-opus-5-6", "kimi-k3"), "kimi-k3"},
		{"claude-opus-5-5", set("claude-opus-5-6", "claude-opus-5-5-20260101"), "claude-opus-5-5-20260101"},
		// Never a downgrade: only same-family versions that are not older count.
		{"claude-opus-5-5", set("claude-opus-5", "claude-opus-5-4-20260101", "claude-sonnet-5-5"), "claude-opus-5-5"},
		{"claude-opus-5-5", set("claude-opus-5", "claude-opus-5-4-20260101", "claude-opus-5-5-20260301"), "claude-opus-5-5-20260301"},
		{"claude-opus-5-1", set("claude-opus-5", "claude-opus-5-4-20260101", "claude-opus-5-6"), "claude-opus-5-6"},
		// A trailing -0 is spelling, not a newer version.
		{"claude-opus-4-0", set("claude-opus-4"), "claude-opus-4"},
		{"claude-sonnet-4-0", set("claude-sonnet-4"), "claude-sonnet-4"},
		{"claude-opus-5-0", set("claude-opus-5"), "claude-opus-5"},
		{"claude-opus-5-0", set("claude-opus-4"), "claude-opus-5-0"},
	} {
		if got := resolveModel(tc.asked, tc.served); got != tc.want {
			t.Errorf("%s over %v: got %s want %s", tc.asked, tc.served, got, tc.want)
		}
	}
}

func TestClaudeVersionOfADatedID(t *testing.T) {
	family, version, ok := claudeVersion("claude-opus-4-5-20251101")
	if !ok || family != "opus" || len(version) != 2 || version[0] != 4 || version[1] != 5 {
		t.Fatal(family, version, ok)
	}
}

func TestUsageBuckets(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"input_tokens":1,"service_tier":"standard","unknown":9,"output_tokens":true}`, `{"input_tokens":1}`},
		{`{"cost":0.25,"output_tokens":3}`, `{"output_tokens":3,"cost":0.25}`},
		{`{"cost":-1}`, `{}`},
		{`{"cost":1e999}`, `{}`},
		{`{"cost":"2"}`, `{}`},
		{`{"cost":1e300}`, `{}`},
		{`{"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":"x"}}`, `{"cache_creation":{"ephemeral_5m_input_tokens":2}}`},
		{`{"cache_creation":{"ephemeral_1h_input_tokens":"x"}}`, `{}`},
	} {
		b := []byte(tc.in)
		if got := string(bucketsOf(b, Span{0, len(b)}, true).json()); got != tc.want {
			t.Errorf("%s: got %s want %s", tc.in, got, tc.want)
		}
	}
}

func TestTaskTags(t *testing.T) {
	h := http.Header{}
	h.Set("x-ccmorph-task", "issue-42")
	h.Set("x-ccmorph-attempt", "3")
	if g := tagsOf(h); g.task == nil || *g.task != "issue-42" || g.attempt != 3 {
		t.Fatal(g)
	}
	// The boundaries of util's two validators, which the launcher writes by and
	// this relay reads by (#638): the shapes must agree on both sides.
	h.Set("x-ccmorph-task", strings.Repeat("a", 64))
	h.Set("x-ccmorph-attempt", "999")
	if g := tagsOf(h); g.task == nil || *g.task != strings.Repeat("a", 64) || g.attempt != 999 {
		t.Fatalf("the longest tag the launcher writes was dropped: %v", g)
	}
	h.Set("x-ccmorph-task", strings.Repeat("a", 65))
	h.Set("x-ccmorph-attempt", "1000")
	if g := tagsOf(h); g.task != nil || g.attempt != 1 {
		t.Fatalf("a tag past the launcher's shape was kept: %v", g)
	}
	for _, bad := range [][2]string{{"a/b", "0"}, {"x y", "²"}, {strings.Repeat("a", 65), "1000"}, {"", "-1"}} {
		h.Set("x-ccmorph-task", bad[0])
		h.Set("x-ccmorph-attempt", bad[1])
		if g := tagsOf(h); g.task != nil || g.attempt != 1 {
			t.Errorf("%q: %v", bad, g)
		}
	}
	// Header values are trimmed first, so a trailing newline tags as its clean
	// core; the raw regexp refuses one outright (outcome takes argv, no trim).
	h.Set("x-ccmorph-task", "x\n")
	if g := tagsOf(h); g.task == nil || *g.task != "x" {
		t.Fatal(g)
	}
	h.Set("x-claude-code-session-id", "0b9e5a52-1c7d-4f1e-9a43-2f6d3c8e7a10")
	if g := tagsOf(h); g.session == nil || *g.session != "0b9e5a52-1c7d-4f1e-9a43-2f6d3c8e7a10" {
		t.Fatal(g)
	}
	for _, bad := range []string{"", "a b", "a/b", strings.Repeat("s", 65)} {
		h.Set("x-claude-code-session-id", bad)
		if g := tagsOf(h); g.session != nil {
			t.Errorf("%q: %v", bad, *g.session)
		}
	}
	h.Set("x-api-key", "sk-key")
	h.Set("x-claude-code-session-id", "sk-key")
	if g := tagsOf(h); g.session != nil {
		t.Errorf("the request's own key must never become a session: %v", *g.session)
	}
	if wire.ValidTaskTag("x\n") {
		t.Fatal("$ must not match before a trailing newline")
	}
}

func TestBreaker(t *testing.T) {
	now := 0.0
	b := &Breaker{clock: func() float64 { return now }}
	for i := 0; i < breakerFailures-1; i++ {
		b.record(false)
	}
	if b.wait() != nil {
		t.Fatal("open too early")
	}
	b.record(false)
	if w := b.wait(); w == nil || *w != breakerOpen {
		t.Fatal("must be open", w)
	}
	now = breakerOpen + 1
	if b.wait() != nil {
		t.Fatal("first request after the hold is the probe")
	}
	if b.wait() == nil {
		t.Fatal("only one probe at a time")
	}
	b.record(false) // probe fails: reopens
	if b.wait() == nil {
		t.Fatal("failed probe must reopen")
	}
	now += breakerOpen + 1
	b.wait()
	b.record(true)
	if b.wait() != nil {
		t.Fatal("success closes")
	}
	// failures outside the window do not add up
	now += breakerWindow + 1
	b.record(false)
	b.record(false)
	now += breakerWindow + 1
	b.record(false)
	if b.wait() != nil {
		t.Fatal("stale failures must expire")
	}
}

func TestDeviceIDSwap(t *testing.T) {
	s := NewServer("http://x")
	s.policy.RandomDeviceID = true
	user := `{"device_id":"` + strings.Repeat("d", 64) + `","account_uuid":"","session_id":"sess-1"}`
	quoted, _ := jsontext.AppendQuote(nil, user)
	body := []byte(`{"model":"m","metadata":{"user_id":` + string(quoted) + `},"x":"粵"}`)
	var session string
	out, _ := s.cleanRequest(body, parseDoc(body), true, &session)
	if session != "sess-1" || bytes.Equal(out, body) {
		t.Fatalf("%q %s", session, out)
	}
	var v struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
		X string `json:"x"`
	}
	if err := jsonv2.Unmarshal(out, &v); err != nil || v.X != "粵" || !strings.Contains(string(out), `"x":"粵"`) {
		t.Fatalf("%v %s", err, out)
	}
	if !strings.HasPrefix(string(out), `{"model":"m","metadata":{"user_id":`) ||
		strings.Contains(v.Metadata.UserID, strings.Repeat("d", 64)) ||
		!strings.Contains(v.Metadata.UserID, `"session_id":"sess-1"`) ||
		!strings.Contains(v.Metadata.UserID, `"device_id":"`+s.deviceID("sess-1")+`"`) {
		t.Fatalf("%s", v.Metadata.UserID)
	}
	if s.deviceID("sess-1") == s.deviceID("sess-2") {
		t.Fatal("one device id per session")
	}
	// no user_id, not an object, wrong types: bytes untouched
	for _, in := range []string{`{"model":"m"}`, "not json \xff metadata", `{ "model": "m",  "messages": [] }`, `{"metadata":{"user_id":"device_abc_session_def"}}`, `{"metadata":{"user_id":"{\"session_id\":\"s\"}"}}`, `[1]`, `{"metadata":{"user_id":"x"}}`, `{"metadata":{"user_id":"{\"a\":1}"}}`, `nope`} {
		if got, _ := s.cleanRequest([]byte(in), parseDoc([]byte(in)), true, new(string)); string(got) != in {
			t.Errorf("%s -> %s", in, got)
		}
	}
}

func TestDeviceIDSwapLoneSurrogate(t *testing.T) {
	s := NewServer("http://x")
	body := []byte(`{"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"s\\ud800\"}"},"x":"é"}`)
	swapped, _ := s.cleanRequest(body, parseDoc(body), true, new(string))
	out := string(swapped)
	// The outer body stays raw UTF-8 and valid; the inner surrogate stays an escape.
	if !jsontext.Value(out).IsValid() || !strings.Contains(out, `\\ud800`) || !strings.Contains(out, `"x":"é"`) {
		t.Fatal(out)
	}
}

func TestHookRepairAndSession(t *testing.T) {
	var seen string
	s := NewServer("http://x")
	s.Hooks.RepairRequest = func(b []byte) ([]byte, bool) {
		if strings.Contains(string(b), `"dirty"`) {
			return []byte(strings.Replace(string(b), `"dirty"`, `"clean"`, 1)), true
		}
		return nil, false
	}
	s.Hooks.OutboundHeaders = func(h http.Header, session string) { seen = session }
	if got, _ := s.cleanRequest([]byte(`{"hooks": "dirty"}`), parseDoc([]byte(`{"hooks": "dirty"}`)), false, new(string)); string(got) != `{"hooks":"clean"}` {
		t.Fatal(string(got))
	}
	raw := `{"hooks":"clean"}`
	if got, _ := s.cleanRequest([]byte(raw), parseDoc([]byte(raw)), false, new(string)); string(got) != raw {
		t.Fatal(string(got))
	}
	s.Hooks.RepairRequest = func([]byte) ([]byte, bool) { panic("boom") }
	raw = `{"hooks":"dirty"}`
	if got, _ := s.cleanRequest([]byte(raw), parseDoc([]byte(raw)), false, new(string)); string(got) != raw {
		t.Fatal("a panicking hook must leave the bytes unchanged")
	}
	var session string
	s.cleanRequest([]byte(`{"metadata":{"user_id":"{\"session_id\":\"sess-1\"}"}}`), parseDoc([]byte(`{"metadata":{"user_id":"{\"session_id\":\"sess-1\"}"}}`)), false, &session)
	if session != "sess-1" {
		t.Fatal("hooks need the session id with no flag set", seen)
	}
}

// One parse per body version on the relay path (issue #477): a routed,
// device-swapped, masked POST re-serialises the body three times (model map,
// device-id swap, masking), and every version is scanned by parseDoc exactly
// once — the request as sent, the model-resolved body, the device-swapped
// body. The masked body is never read as JSON again, so it is not parsed.
func TestRelayParsesEachBodyVersionOnce(t *testing.T) {
	stateHome(t)
	s := NewServer("http://up.invalid")
	// No listener: the upstream answers in-process, and the client request
	// goes through the handler directly.
	s.transport.remote = &http.Client{Transport: roundTrip(func(*http.Request) *http.Response {
		const body = `{"id":"msg_x","model":"m","usage":{"input_tokens":1}}`
		return &http.Response{StatusCode: 200, Status: "200 OK",
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body))}
	})}
	sum := sha256.Sum256([]byte("k"))
	spec := `{"profile":"p","identity":"i","upstream":"http://up.invalid","timeout":1,"key_sha256":"` +
		hex.EncodeToString(sum[:]) + `","model_map":{"m":"routed-target"}}`
	routes, err := newModelRoutes(spec, s.transport.remote)
	if err != nil {
		t.Fatal(err)
	}
	routes.usage.prices = nil // no price book: this test writes rows only
	s.Routes = routes
	s.policy.RandomDeviceID = true
	s.mask = testMasker(t, "")

	// Count the parses of this request's bytes: every version carries the
	// probe string, the canned response and the usage row never do.
	needle := []byte("probe-477")
	real := parseDoc
	parses := 0
	parseDoc = func(b []byte) *doc {
		if bytes.Contains(b, needle) {
			parses++
		}
		return real(b)
	}
	t.Cleanup(func() { parseDoc = real })

	user := `{"device_id":"` + strings.Repeat("d", 64) + `","session_id":"sess-1"}`
	quoted, _ := jsontext.AppendQuote(nil, user)
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(
		`{"model":"m","metadata":{"user_id":`+string(quoted)+
			`},"messages":[{"role":"user","content":"probe-477 sk-ant-api03-`+strings.Repeat("a1B2", 6)+`"}]}`))
	req.Header.Set("x-api-key", "k")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	const want = 3 // as sent, model-resolved, device-swapped
	if parses != want {
		t.Fatalf("the request's body versions were parsed %d times, want %d", parses, want)
	}
}

// --- SSE ------------------------------------------------------------------------------

func TestRelayNeverRescansAnUnchangedVersion(t *testing.T) {
	deep := strings.Repeat("[", 1500) + strings.Repeat("]", 1500)
	tooDeep := `{"model":"m","deep":` + deep + `,"messages":[{"role":"user","content":"probe-477"}]}`
	plain := `{"model":"m","messages":[{"role":"user","content":"probe-477"}]}`
	repaired := `{"model":"m","messages":[{"role":"user","content":"probe-477 repaired"}]}`
	for _, tc := range []struct {
		name   string
		sent   string
		routed bool
		repair func([]byte) ([]byte, bool)
		parses int
		up     string // the bytes the upstream must receive
	}{
		{"encoder refuses the routed rewrite", tooDeep, true, nil, 1, tooDeep},
		{"repair hook returns the bytes it got", plain, false,
			func(b []byte) ([]byte, bool) { return append([]byte(nil), b...), true }, 1, plain},
		{"repair hook's compact answer re-encodes to itself", plain, false,
			func([]byte) ([]byte, bool) { return []byte(repaired), true }, 2, repaired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateHome(t)
			s := NewServer("http://up.invalid")
			var got []byte
			s.transport.remote = &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
				if r.URL.Path == "/v1/messages" {
					got, _ = io.ReadAll(r.Body)
				}
				const body = `{"id":"msg_x","model":"m","usage":{"input_tokens":1}}`
				return &http.Response{StatusCode: 200, Status: "200 OK",
					Header:        http.Header{"Content-Type": []string{"application/json"}},
					Body:          io.NopCloser(strings.NewReader(body)),
					ContentLength: int64(len(body))}
			})}
			if tc.routed {
				sum := sha256.Sum256([]byte("k"))
				spec := `{"profile":"p","identity":"i","upstream":"http://up.invalid","timeout":1,"key_sha256":"` +
					hex.EncodeToString(sum[:]) + `","model_map":{"m":"routed-target"}}`
				routes, err := newModelRoutes(spec, s.transport.remote)
				if err != nil {
					t.Fatal(err)
				}
				routes.usage.prices = nil
				s.Routes = routes
			}
			s.Hooks.RepairRequest = tc.repair
			needle := []byte("probe-477")
			real := parseDoc
			parses := 0
			parseDoc = func(b []byte) *doc {
				if bytes.Contains(b, needle) {
					parses++
				}
				return real(b)
			}
			t.Cleanup(func() { parseDoc = real })
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(tc.sent))
			req.Header.Set("x-api-key", "k")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if parses != tc.parses {
				t.Errorf("parsed %d times, want %d", parses, tc.parses)
			}
			if string(got) != tc.up {
				t.Errorf("upstream got %.200q, want %.200q", got, tc.up)
			}
		})
	}
}

// --- SSE ------------------------------------------------------------------------------

func streamThrough(t *testing.T, s *Server, upstream string, sidecar *UsageSidecar, answerAs string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(upstream))
	}))
	defer srv.Close()
	s.Target = srv.URL
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	return b.String()
}

func TestSSERewriteFramingAndTerminal(t *testing.T) {
	s := NewServer("")
	up := "event:content_block_start\r\ndata:{\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"Bash_0\",\"name\":\"Bash\",\"input\":{}}}\r\n\r\n" +
		"event:message_stop\ndata:{\"type\":\"message_stop\"}\n\n" + "data:never\n\n"
	got := streamThrough(t, s, up, nil, "")
	if strings.Contains(got, "Bash_0") || strings.Contains(got, "never") || !strings.HasSuffix(got, "data:{\"type\":\"message_stop\"}\n\n") {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(got, "\"name\":\"Bash\",\"input\":{}}}\r\n\r\n") {
		t.Fatalf("CRLF framing lost: %q", got)
	}
	if !shimID.MatchString(got) {
		t.Fatal(got)
	}
}

func TestSSEErrorEventIsTerminal(t *testing.T) {
	s := NewServer("")
	got := streamThrough(t, s, "event:error\ndata:{\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\ndata:x\n\n", nil, "")
	if strings.Contains(got, "data:x") || !strings.HasSuffix(got, "}}\n\n") {
		t.Fatalf("%q", got)
	}
}

func TestEmptyThinkingStream(t *testing.T) {
	s := NewServer("")
	start := func(i int, block string) string {
		return `event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":` + string(rune('0'+i)) + `,"content_block":` + block + `}` + "\n\n"
	}
	stop := func(i int) string {
		return `event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":` + string(rune('0'+i)) + `}` + "\n\n"
	}
	delta := `event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}` + "\n\n"
	// dropped: empty thinking start + stop, later indexes shift down
	up := start(0, `{"type":"thinking","thinking":""}`) + stop(0) + start(1, `{"type":"text","text":""}`) + stop(1)
	want := start(0, `{"type":"text","text":""}`) + stop(0)
	want = strings.ReplaceAll(want, `, `, `,`)
	got := streamThrough(t, s, up, nil, "")
	if strings.ReplaceAll(strings.ReplaceAll(got, ` {"type"`, `{"type"`), `data:`, `data: `) != strings.ReplaceAll(strings.ReplaceAll(want, ` {"type"`, `{"type"`), `data:`, `data: `) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	s.policy.PreserveIDs = true
	if got := streamThrough(t, s, up, nil, ""); strings.ReplaceAll(strings.ReplaceAll(got, ` {"type"`, `{"type"`), `data:`, `data: `) != strings.ReplaceAll(strings.ReplaceAll(want, ` {"type"`, `{"type"`), `data:`, `data: `) {
		t.Fatalf("preserved ids: %q", got)
	}
	s.policy.PreserveIDs = false
	// no thinking at all: relayed unchanged
	if plain := start(0, `{"type":"text","text":""}`) + stop(0); streamThrough(t, s, plain, nil, "") != plain {
		t.Fatal("a stream without thinking changed")
	}
	// a delta releases the held block untouched
	up = start(0, `{"type":"thinking","thinking":""}`) + delta + stop(0)
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("healthy block changed: %q", got)
	}
	// signed empty block is kept
	up = start(0, `{"type":"thinking","thinking":"","signature":"s"}`) + stop(0)
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("signed block changed: %q", got)
	}
}

func TestTrailingEmptyThinkingAfterText(t *testing.T) {
	s := NewServer("http://x")
	s.policy.PreserveIDs = true

	// JSON path
	for name, tc := range map[string]struct{ in, want string }{
		"trailing signed empty thinking after text dropped": {
			`{"content":[{"type":"text","text":"0.6.31"},{"type":"thinking","thinking":"","signature":"S"}]}`,
			`{"content":[{"type":"text","text":"0.6.31"}]}`,
		},
		"signed empty thinking before tool_use kept": {
			`{"content":[{"type":"text","text":"checking"},{"type":"thinking","thinking":"","signature":"S"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]}`,
			"",
		},
		"leading signed empty thinking before tool_use kept": {
			`{"content":[{"type":"thinking","thinking":"","signature":"S"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]}`,
			"",
		},
		"trailing non-empty thinking after text kept": {
			`{"content":[{"type":"text","text":"a"},{"type":"thinking","thinking":"real thought","signature":"S"}]}`,
			"",
		},
	} {
		out, changed := s.rewrite([]byte(tc.in), "", false, false)
		if tc.want == "" {
			if changed {
				t.Errorf("json %s: unexpectedly changed to %s", name, out)
			}
			continue
		}
		if string(out) != tc.want {
			t.Errorf("json %s: got %s, want %s", name, out, tc.want)
		}
	}

	// SSE path
	ev := func(kind, data string) string { return "event: " + kind + "\ndata: " + data + "\n\n" }
	start := func(i int, cb string) string {
		return ev("content_block_start", `{"type":"content_block_start","index":`+strconv.Itoa(i)+`,"content_block":`+cb+`}`)
	}
	stop := func(i int) string {
		return ev("content_block_stop", `{"type":"content_block_stop","index":`+strconv.Itoa(i)+`}`)
	}
	textDelta := func(i int, txt string) string {
		return ev("content_block_delta", `{"type":"content_block_delta","index":`+strconv.Itoa(i)+`,"delta":{"type":"text_delta","text":`+strconv.Quote(txt)+`}}`)
	}
	sigDelta := func(i int, sig string) string {
		return ev("content_block_delta", `{"type":"content_block_delta","index":`+strconv.Itoa(i)+`,"delta":{"type":"signature_delta","signature":`+strconv.Quote(sig)+`}}`)
	}
	thinkDelta := func(i int, txt string) string {
		return ev("content_block_delta", `{"type":"content_block_delta","index":`+strconv.Itoa(i)+`,"delta":{"type":"thinking_delta","thinking":`+strconv.Quote(txt)+`}}`)
	}
	msgDelta := ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	msgStop := ev("message_stop", `{"type":"message_stop"}`)
	ping := ev("ping", `{"type":"ping"}`)

	// 1a. [text("0.6.31"), thinking("", sig="S")] + message_delta -> trailing thinking dropped (inline signature)
	textBlock := start(0, `{"type":"text","text":""}`) + textDelta(0, "0.6.31") + stop(0)
	up := textBlock + start(1, `{"type":"thinking","thinking":"","signature":"S"}`) + stop(1) + msgDelta + msgStop
	want := textBlock + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != want {
		t.Fatalf("sse trailing inline sig:\n got %q\nwant %q", got, want)
	}

	// 1b. [text("0.6.31"), thinking("") + signature_delta("S")] + ping + message_delta -> trailing thinking dropped, ping kept
	up = textBlock + start(1, `{"type":"thinking","thinking":""}`) + sigDelta(1, "S") + stop(1) + ping + msgDelta + msgStop
	want = textBlock + ping + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != want {
		t.Fatalf("sse trailing signature_delta:\n got %q\nwant %q", got, want)
	}

	// 2. [text("checking"), thinking("", sig="S"), tool_use(Read)] -> signed thinking kept before tool_use
	checkBlock := start(0, `{"type":"text","text":""}`) + textDelta(0, "checking") + stop(0)
	toolBlock := start(2, `{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}`) + stop(2)
	up = checkBlock + start(1, `{"type":"thinking","thinking":""}`) + sigDelta(1, "S") + stop(1) + toolBlock + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("sse signed thinking before tool_use changed:\n got %q\nwant %q", got, up)
	}

	// 3. [thinking("", sig="S"), tool_use(Read)] -> kept
	up = start(0, `{"type":"thinking","thinking":"","signature":"S"}`) + stop(0) +
		start(1, `{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}`) + stop(1) + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("sse leading signed thinking before tool_use changed:\n got %q\nwant %q", got, up)
	}

	// 4. [text("a"), thinking("real thought", sig="S")] -> kept
	up = start(0, `{"type":"text","text":""}`) + textDelta(0, "a") + stop(0) +
		start(1, `{"type":"thinking","thinking":""}`) + thinkDelta(1, "real thought") + sigDelta(1, "S") + stop(1) + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("sse non-empty trailing thinking changed:\n got %q\nwant %q", got, up)
	}

	// 5. [text("0.6.31"), thinking("", unsigned), thinking("", sig="S")] -> both dropped, no index drift
	up = textBlock +
		start(1, `{"type":"thinking","thinking":""}`) + stop(1) +
		start(2, `{"type":"thinking","thinking":""}`) + sigDelta(2, "S") + stop(2) +
		msgDelta + msgStop
	want = textBlock + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != want {
		t.Fatalf("sse mixed trailing empty thinking blocks:\n got %q\nwant %q", got, want)
	}

	// 6. Pre-text unsigned empty thinking receives signature_delta -> released intact
	up = start(0, `{"type":"thinking","thinking":""}`) + sigDelta(0, "S") + stop(0) +
		start(1, `{"type":"text","text":""}`) + textDelta(1, "ok") + stop(1) + msgDelta + msgStop
	if got := streamThrough(t, s, up, nil, ""); got != up {
		t.Fatalf("sse pre-text signature_delta thinking changed:\n got %q\nwant %q", got, up)
	}
}

// SSE reads a line with no colon as a field name with an empty value, so a
// line that is the bytes "data" alone is an empty data field. A data line with
// a colon, a name that differs by case, length or a trailing space, and an
// empty line are not.
func TestBareDataFieldIsTheNameAlone(t *testing.T) {
	for line, want := range map[string]bool{
		"data":    true,
		"data:":   false,
		"data: x": false,
		"data ":   false,
		"Data":    false,
		"dat":     false,
		"datum":   false,
		"event":   false,
		"":        false,
	} {
		if got := bareDataField([]byte(line)); got != want {
			t.Errorf("bareDataField(%q) = %v, want %v", line, got, want)
		}
	}
}

// sseClientEvents reads an SSE byte stream as Claude Code's SDK does: an event
// ends at a blank line; its data lines, minus "data:" and one optional space
// (a bare "data" is an empty one), join with "\n". Any event with an event: or
// data field must carry JSON or [DONE]; comment, id: and retry: lines carry
// nothing. It returns each event's joined data in order.
func sseClientEvents(t *testing.T, stream string) []string {
	t.Helper()
	var events, data []string
	named, hasData := false, false
	flush := func() {
		if named || hasData {
			joined := strings.Join(data, "\n")
			if joined != "[DONE]" && !jsontext.Value(joined).IsValid() {
				t.Fatalf("client event with unparsable data %q in %q", joined, stream)
			}
			events = append(events, joined)
		}
		data, named, hasData = nil, false, false
	}
	// SSE allows CRLF, LF and a bare CR as line terminators.
	for _, line := range strings.Split(strings.ReplaceAll(strings.ReplaceAll(stream, "\r\n", "\n"), "\r", "\n"), "\n") {
		switch {
		case line == "":
			flush()
		case line == "data" || strings.HasPrefix(line, "data:"):
			v := strings.TrimPrefix(strings.TrimPrefix(line, "data"), ":")
			data = append(data, strings.TrimPrefix(v, " "))
			hasData = true
		case line == "event" || strings.HasPrefix(line, "event:"):
			named = true
		}
	}
	flush()
	return events
}

// A gateway heartbeat arrives as an SSE event with an empty data: field
// (llmgate, issue #689: "event:content_block_delta" then "data:"). No client can
// parse "" as JSON, so the relay drops the whole event — header lines, data line
// and the blank line closing it — and the bytes the CLI reads stay parseable.
// The terminal event survives untouched. The empty event is the gateway's: the
// shim's only self-authored event ("event: error") always carries JSON.
func TestEmptyDataEventNeverReachesTheClient(t *testing.T) {
	s := NewServer("")
	empty := "event: content_block_delta\ndata:\n\n" + "event: content_block_delta\ndata:  \n\n"
	delta := "event: content_block_delta\ndata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	stop := "event: message_stop\ndata:{\"type\":\"message_stop\"}\n\n"
	got := streamThrough(t, s, empty+delta+stop, nil, "")
	if got != delta+stop {
		t.Fatalf("got %q\nwant %q", got, delta+stop)
	}
	// Read it as a client would: every event carries JSON or [DONE].
	sseClientEvents(t, got)
	// An empty data: line inside an event that has a real payload belongs to
	// that event: SSE joins data lines with newlines, so it only adds trailing
	// whitespace to the JSON. The event must stay byte-exact — dropping the
	// line or the blank line closing it merges this event into the next one.
	up := "event: content_block_delta\ndata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\ndata:\n\n" + stop
	got = streamThrough(t, s, up, nil, "")
	if got != up {
		t.Fatalf("multi-line data event mangled: got %q\nwant %q", got, up)
	}
	sseClientEvents(t, got)
	// Same the other way round: empty line first, payload after. The joined
	// data is valid JSON with a leading newline, so the event survives whole.
	up = "event: content_block_delta\ndata:\ndata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" + stop
	got = streamThrough(t, s, up, nil, "")
	if got != up {
		t.Fatalf("empty-first data event mangled: got %q\nwant %q", got, up)
	}
	sseClientEvents(t, got)
	// An empty event between a held empty-thinking start and its stop is not
	// the "next data event": it neither releases nor rescues the block, so the
	// malformed pair is still dropped as a unit.
	up = `event: content_block_start` + "\n" +
		`data:{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n" +
		empty + "event: content_block_stop\ndata:{\"type\":\"content_block_stop\",\"index\":0}\n\n"
	if got := streamThrough(t, s, up, nil, ""); got != "" {
		t.Fatalf("malformed thinking pair survived the heartbeat: %q", got)
	}
	// An event with no data payload at all is the same unparsable chunk to the
	// SDK: it reads "event: X" with no data line as data "". Drop it whole and
	// leave the rest byte-exact. A comment-only keepalive carries no data
	// field, and the SDK ignores it, so it is relayed unchanged.
	deltaCont := strings.TrimSuffix(delta, "\n") + "data:\n\n"
	thinkingStart := "event: content_block_start\ndata:{\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n"
	crDelta := "event: content_block_delta\rdata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\r\r"
	crStop := "event: message_stop\rdata:{\"type\":\"message_stop\"}\r\r"
	for _, tc := range []struct{ name, up, want string }{
		{"llmgate chunk", "event:content_block_delta\ndata:\n\n" + delta + stop, delta + stop},
		{"no data field", "event: content_block_delta\n\n" + delta + stop, delta + stop},
		{"bare data field", "event: content_block_delta\ndata\n\n" + delta + stop, delta + stop},
		{"crlf", "event:content_block_delta\r\ndata:\r\n\r\n" + delta + stop, delta + stop},
		{"two empty data lines", "event: content_block_delta\ndata:\ndata:\n\n" + delta + stop, delta + stop},
		{"empty data then comment", "event: content_block_delta\ndata:\n: x\n\n" + delta + stop, delta + stop},
		{"comment keepalive kept", ": ping\n\n" + delta + stop, ": ping\n\n" + delta + stop},
		{"continuation then empty event", deltaCont + "event: content_block_delta\ndata:\n\n" + stop, deltaCont + stop},
		{"dropped thinking stop with empty continuation", thinkingStart + "event: content_block_stop\ndata:{\"type\":\"content_block_stop\",\"index\":0}\ndata:\n\n" + delta + stop, delta + stop},
		{"terminal with empty continuation", delta + "event: message_stop\ndata:{\"type\":\"message_stop\"}\ndata:\n\n", delta + "event: message_stop\ndata:{\"type\":\"message_stop\"}\ndata:\n\n"},
		{"bare cr terminal data before its event line", crDelta + "data:{\"type\":\"message_stop\"}\revent: message_stop\r\r", crDelta + "data:{\"type\":\"message_stop\"}\revent: message_stop\r\r"},
		{"stream cut inside an empty event", delta + "event: content_block_delta\ndata:\n", delta},
		{"bare cr framing", crDelta + crStop, crDelta + crStop},
		{"bare cr empty event", "event: content_block_delta\rdata:\r\r" + crDelta + crStop, crDelta + crStop},
	} {
		got := streamThrough(t, s, tc.up, nil, "")
		if got != tc.want {
			t.Errorf("%s: got %q\nwant %q", tc.name, got, tc.want)
			continue
		}
		sseClientEvents(t, got)
	}
	if ev := sseClientEvents(t, deltaCont+stop); len(ev) != 2 {
		t.Fatalf("delta with continuation and stop must read as 2 events, got %d", len(ev))
	}
}

// An upstream that sends a terminal event and then nothing, the socket held
// open, still has its reply ended at once, in every SSE line framing (CRLF, LF
// or a bare CR): the relay forwards the part of the terminal event it has
// already read, fields after the data line included, writes the closing blank
// line if it has not arrived, and never waits on the upstream for more. A line
// read without its terminator is never ended as read (a cut "event:
// message_st" would rename the event): if it is the start of the event's own
// name, that name is written whole from the data's type, so the name already
// read reaches the client; any other cut line is dropped.
func TestTerminalEventEndsTheReplyWithoutWaiting(t *testing.T) {
	const stop = "data:{\"type\":\"message_stop\"}"
	for _, tc := range []struct{ name, up, want string }{
		{"lf", "event: message_stop\n" + stop + "\n", "event: message_stop\n" + stop + "\n\n"},
		{"crlf", "event: message_stop\r\n" + stop + "\r\n", "event: message_stop\r\n" + stop + "\r\n\r\n"},
		{"bare cr", "event: message_stop\r" + stop + "\r", "event: message_stop\r" + stop + "\r\r"},
		{"bare cr with its blank line", "event: message_stop\r" + stop + "\r\r", "event: message_stop\r" + stop + "\r\r"},
		{"bare cr event line after data", stop + "\revent: message_stop\r", stop + "\revent: message_stop\r\r"},
		{"crlf event line after data", stop + "\r\nevent: message_stop\r\n", stop + "\r\nevent: message_stop\r\n\r\n"},
		{"bare cr unterminated event line after data", stop + "\revent: message_stop", stop + "\revent: message_stop\r\r"},
		{"lf unterminated event line after data", stop + "\nevent: message_stop", stop + "\nevent: message_stop\n\n"},
		{"crlf unterminated event line after data", stop + "\r\nevent: message_stop", stop + "\r\nevent: message_stop\r\n\r\n"},
		{"cut name after data", stop + "\revent: message_st", stop + "\revent: message_stop\r\r"},
		{"cut name without a space", stop + "\nevent:message_st", stop + "\nevent:message_stop\n\n"},
		{"cut field name after data", stop + "\neve", stop + "\nevent: message_stop\n\n"},
		{"cut field after both event lines", "event: message_stop\n" + stop + "\nevent: message_st", "event: message_stop\n" + stop + "\nevent: message_stop\n\n"},
		{"cut error name", "data:{\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\nevent: err", "data:{\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\nevent: error\n\n"},
		{"other unterminated field after data is dropped", stop + "\nid: 7", stop + "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Write([]byte(tc.up))
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer srv.Close()
			defer close(release)
			s := NewServer(srv.URL)
			s.transport.Stall = 5 * time.Second
			s.setClients()
			front := httptest.NewServer(s)
			defer front.Close()
			start := time.Now()
			resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			var b bytes.Buffer
			b.ReadFrom(resp.Body)
			resp.Body.Close()
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("reply ended after %v, waiting on the upstream past message_stop", took)
			}
			if b.String() != tc.want {
				t.Fatalf("got %q\nwant %q", b.String(), tc.want)
			}
		})
	}
}

// The client reads the same events however the upstream's bytes are cut into
// reads. One byte per read, every CR is the last byte of its read: its line
// goes on at once, and the LF completing a CRLF arrives as the next read's
// first byte. SSE reads that CR alone as the same line end, so the LF is
// dropped, never taken for a blank line that would end the event early. The
// empty event is still dropped and the terminal event still ends the reply.
func TestSSEReadsOneByteAtATime(t *testing.T) {
	delta := "event: content_block_delta\ndata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	stop := "event: message_stop\ndata:{\"type\":\"message_stop\"}\n\n"
	up := "event: content_block_delta\ndata:\n\n" + delta + stop
	cr := func(s string) string { return strings.ReplaceAll(s, "\n", "\r") }
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	for _, tc := range []struct{ name, up, want string }{
		{"lf", up, delta + stop},
		{"bare cr", cr(up), cr(delta + stop)},
		{"crlf", crlf(up), cr(delta + stop)},
	} {
		w := httptest.NewRecorder()
		readErr, writeErr := relay(t, w, iotest.OneByteReader(strings.NewReader(tc.up)), nil)
		if readErr != nil || writeErr != nil {
			t.Errorf("%s: readErr %v writeErr %v", tc.name, readErr, writeErr)
		}
		got := w.Body.String()
		if got != tc.want {
			t.Errorf("%s: got %q\nwant %q", tc.name, got, tc.want)
			continue
		}
		if ev := sseClientEvents(t, got); len(ev) != 2 {
			t.Errorf("%s: client read %d events, want the delta and message_stop", tc.name, len(ev))
		}
	}
}

// heldOpenReader hands over its bytes, then blocks like an upstream that keeps
// the connection open and sends nothing more, until done is closed.
type heldOpenReader struct {
	r    io.Reader
	done chan struct{}
}

func (h *heldOpenReader) Read(p []byte) (int, error) {
	if n, err := h.r.Read(p); n > 0 || err != io.EOF {
		return n, err
	}
	<-h.done
	return 0, io.EOF
}

// With masking on, the reply still ends at its terminal event without waiting
// for the blank line closing it: the restore pass hands the event on at its
// terminal data line, and the fields already read follow it.
func TestTerminalEventEndsTheMaskedReplyWithoutWaiting(t *testing.T) {
	const stop = "data:{\"type\":\"message_stop\"}"
	for _, tc := range []struct{ name, up, want string }{
		{"lf", "event: message_stop\n" + stop + "\n", "event: message_stop\n" + stop + "\n\n"},
		{"bare cr", "event: message_stop\r" + stop + "\r", "event: message_stop\r" + stop + "\r\r"},
		{"bare cr event line after data", stop + "\revent: message_stop\r", stop + "\revent: message_stop\r\r"},
		{"bare cr unterminated event line after data", stop + "\revent: message_stop", stop + "\revent: message_stop\r\r"},
		{"lf unterminated event line after data", stop + "\nevent: message_stop", stop + "\nevent: message_stop\n\n"},
		{"cut name after data", stop + "\revent: message_st", stop + "\revent: message_stop\r\r"},
		{"cut field after both event lines", "event: message_stop\n" + stop + "\nevent: message_st", "event: message_stop\n" + stop + "\nevent: message_stop\n\n"},
		{"other unterminated field after data is dropped", stop + "\nid: 7", stop + "\n\n"},
		{"crlf with its blank line", "event: message_stop\r\n" + stop + "\r\n\r\n", "event: message_stop\r\n" + stop + "\r\n\r\n"},
	} {
		done := make(chan struct{})
		src := &unmaskStream{src: &thinkingStream{r: bufio.NewReader(&heldOpenReader{r: strings.NewReader(tc.up), done: done})}, m: testMasker(t, "")}
		w := httptest.NewRecorder()
		rq := &request{w: w, rc: http.NewResponseController(w)}
		ended := make(chan error, 1)
		go func() {
			readErr, writeErr := (&relayFlow{s: NewServer(""), rq: rq, relayRequest: relayRequest{requested: strp("m")}}).relayStream(src, nil)
			ended <- errors.Join(readErr, writeErr)
		}()
		select {
		case err := <-ended:
			if err != nil || w.Body.String() != tc.want {
				t.Errorf("%s: err %v, got %q\nwant %q", tc.name, err, w.Body.String(), tc.want)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: the masked reply waits on the upstream past message_stop", tc.name)
		}
		close(done)
	}
}

// A CRLF cut by the size of one read, its LF already buffered, stays whole:
// the reader takes the LF while it costs no read, so the bytes relay exact.
func TestBufferedCRLFAcrossOneReadStaysWhole(t *testing.T) {
	line := ": " + strings.Repeat("x", 4093) + "\r\n" // its CR is the 4096th byte
	up := line + "\r\nevent: message_stop\r\ndata:{\"type\":\"message_stop\"}\r\n\r\n"
	ts := &thinkingStream{r: bufio.NewReaderSize(strings.NewReader(up), 64<<10)}
	var got strings.Builder
	for {
		l, err := ts.readline()
		if err != nil {
			break
		}
		got.Write(l)
	}
	if got.String() != up {
		t.Fatalf("got %d bytes, want the %d upstream bytes exact; first line ends %q", got.Len(), len(up), got.String()[4090:4100])
	}
}

// errOnceReader returns err once where r ends, then r's own io.EOF: a read
// error the relay must report even when a clean end follows it.
type errOnceReader struct {
	r     io.Reader
	err   error
	fired bool
}

func (e *errOnceReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF && !e.fired {
		e.fired = true
		return n, e.err
	}
	return n, err
}

// A stall right after a bare-CR line is still a stall: the relay returns it, so
// streamSSE ends the reply with an error event instead of a silent clean end.
func TestStallAfterBareCRLineIsReported(t *testing.T) {
	for _, up := range []string{": ping\r\r", "event: ping\rdata: {\"type\":\"ping\"}\r\r", ": ping\r\n\r\n", ": ping\n\n"} {
		w := httptest.NewRecorder()
		readErr, writeErr := relay(t, w, &errOnceReader{r: strings.NewReader(up), err: errStall}, nil)
		if !errors.Is(readErr, errStall) || writeErr != nil {
			t.Errorf("%q: readErr %v writeErr %v, want errStall", up, readErr, writeErr)
		}
		if w.Body.String() != up {
			t.Errorf("%q: client got %q", up, w.Body.String())
		}
	}
}

func TestStallEndsStreamWithErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data:{\"type\":\"ping\"}\n\n"))
		w.(http.Flusher).Flush()
		time.Sleep(500 * time.Millisecond)
	}))
	defer srv.Close()
	s := NewServer(srv.URL)
	s.transport.Stall = 200 * time.Millisecond
	s.setClients()
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	want := "event: error\ndata: {\"type\": \"error\", \"error\": {\"type\": \"api_error\", \"message\": \"gateway sent nothing for 0s; ended by ccmorph so the session can retry\"}}\n\n"
	if !strings.HasSuffix(b.String(), want) {
		t.Fatalf("%q", b.String())
	}
}

func TestSilentUpstreamAnswers504(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(500 * time.Millisecond) }))
	defer srv.Close()
	s := NewServer(srv.URL)
	s.transport.Stall = 200 * time.Millisecond
	s.setClients()
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil || resp.StatusCode != 504 {
		t.Fatal(err, resp)
	}
}

// --- relay: retries, framing, redirects ----------------------------------------------

func front(t *testing.T, s *Server) string {
	t.Helper()
	s.transport.Sleep = func(time.Duration) {}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv.URL
}

func post(t *testing.T, url, path, body string, hdr ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url+path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestUnexpectedEOFIsReplayedOnceOnMessagesOnly(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.URL.Path]++
		n := calls[r.URL.Path]
		mu.Unlock()
		if n == 1 || r.URL.Path == "/v1/other" {
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"unexpected EOF"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()
	url := front(t, NewServer(up.URL))
	if r := post(t, url, "/v1/messages", "{}"); r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	if r := post(t, url, "/v1/other", "{}"); r.StatusCode != 500 || calls["/v1/other"] != 1 {
		t.Fatal("unrelated 500 must not be retried", r.StatusCode, calls)
	}
}

func TestRepeatedUnexpectedEOFIsBoundedAndTheFinalErrorIsRelayed(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(500)
		w.Write([]byte(`{"error":"unexpected EOF"}`))
	}))
	defer up.Close()
	r := post(t, front(t, NewServer(up.URL)), "/v1/messages", "{}")
	var b bytes.Buffer
	b.ReadFrom(r.Body)
	if r.StatusCode != 500 || !strings.Contains(b.String(), "unexpected EOF") || calls != 2 {
		t.Fatal(r.StatusCode, b.String(), calls)
	}
}

func TestTransportRetryAndBreaker(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(503)
	}))
	defer up.Close()
	s := NewServer(up.URL)
	s.policy.RetryTransport = true
	s.policy.Breaker = NewBreaker()
	var delays []time.Duration
	url := front(t, s)
	s.transport.Sleep = func(d time.Duration) { delays = append(delays, d) }
	for i := 0; i < breakerFailures; i++ {
		if r := post(t, url, "/v1/messages", "{}"); r.StatusCode != 503 {
			t.Fatal(r.StatusCode)
		}
	}
	if calls != breakerFailures*(transportRetries+1) || len(delays) != breakerFailures*transportRetries {
		t.Fatal(calls, delays)
	}
	for i, d := range delays {
		if i%2 == 0 && d > s.transport.RetryBase || i%2 == 1 && d > 2*s.transport.RetryBase {
			t.Fatal("full jitter bound", d)
		}
	}
	before := calls
	r := post(t, url, "/v1/messages", "{}")
	if r.StatusCode != 503 || calls != before {
		t.Fatal("open breaker must not call out")
	}
	var b bytes.Buffer
	b.ReadFrom(r.Body)
	if !strings.Contains(b.String(), "the provider failed 3 requests within 5 min") {
		t.Fatal(b.String())
	}
}

func TestDeadUpstreamIs502WithLength(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	r := post(t, front(t, NewServer(dead.URL)), "/v1/messages", "{}")
	if r.StatusCode != 502 || r.ContentLength != 0 {
		t.Fatal(r.StatusCode, r.ContentLength)
	}
}

func TestInvalidContentLengthRejected(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("up")) }))
	defer up.Close()
	url := strings.TrimPrefix(front(t, NewServer(up.URL)), "http://")
	for _, cl := range []string{"1_3", "-1", "", "\xb2", "abc", "+5", "0x10", "1 2"} {
		resp := rawRequest(t, url, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Length: "+cl+"\r\n\r\n{}")
		if !strings.HasPrefix(resp, "HTTP/1.1 400") {
			t.Errorf("Content-Length %q: %q", cl, resp)
		}
	}
}

func TestCrossOriginRedirectNeverCarriesTheKey(t *testing.T) {
	leaked := make(chan string, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked <- r.Header.Get("x-api-key") }))
	defer other.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", 302)
	}))
	defer up.Close()
	r := post(t, front(t, NewServer(up.URL)), "/v1/messages", "{}", "x-api-key", "secret")
	select {
	case k := <-leaked:
		t.Fatalf("key leaked: %q", k)
	default:
	}
	if r.StatusCode != 502 {
		t.Fatal(r.StatusCode)
	}
}

func TestInternalHeadersAndHooksNeverReachUpstream(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer up.Close()
	s := NewServer(up.URL)
	s.Hooks.UserAgent = func(c string) string { return "ua[" + c + "]" }
	s.Hooks.OutboundHeaders = func(h http.Header, session string) { h.Set("X-Affinity", session) }
	post(t, front(t, s), "/v1/messages", `{"metadata":{"user_id":"{\"session_id\":\"s1\"}"}}`,
		"x-ccmorph-task", "t", "X-CCMORPH-Other", "1", "User-Agent", "claude-cli/1", "accept-encoding", "gzip")
	if got.Get("x-ccmorph-task") != "" || got.Get("x-ccmorph-other") != "" ||
		got.Get("User-Agent") != "ua[claude-cli/1]" || got.Get("X-Affinity") != "s1" || got.Get("Accept-Encoding") != "identity" {
		t.Fatal(got)
	}
}

func TestShimSkipsDoubleModelMapWhenEdgeAlreadyMapped(t *testing.T) {
	stateHome(t)
	s := NewServer("http://up.invalid")
	var gotBody []byte
	var gotHdr http.Header
	s.transport.remote = &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
		if r.URL.Path == "/v1/messages" {
			gotBody, _ = io.ReadAll(r.Body)
			gotHdr = r.Header.Clone()
		}
		body := `{"id":"msg_1","type":"message","model":"upstream-echo","usage":{"input_tokens":1}}`
		return &http.Response{
			StatusCode: 200, Status: "200 OK",
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
		}
	})}
	sum := sha256.Sum256([]byte("k"))
	spec := `{"profile":"p","identity":"i","upstream":"http://up.invalid","timeout":1,"key_sha256":"` +
		hex.EncodeToString(sum[:]) + `","model_map":{"a":"b","b":"c","x":"y","y":"x"}}`
	routes, err := newModelRoutes(spec, s.transport.remote)
	if err != nil {
		t.Fatal(err)
	}
	routes.usage.prices = nil
	s.Routes = routes

	for _, tc := range []struct {
		name       string
		sentModel  string
		mappedFrom string
		wantUp     string
		wantResp   string
	}{
		{"chained map stays single hop", "b", "a", `"model":"b"`, `"model": "a"`},
		{"swapped map stays single hop", "y", "x", `"model":"y"`, `"model": "x"`},
		{"mismatched header falls back to normal map", "b", "x", `"model":"c"`, `"model": "b"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"`+tc.sentModel+`","messages":[]}`))
			req.Header.Set("x-api-key", "k")
			req.Header.Set(mappedFromHeader, tc.mappedFrom)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(string(gotBody), tc.wantUp) {
				t.Fatalf("upstream body = %s, want %s", gotBody, tc.wantUp)
			}
			if gotHdr.Get(mappedFromHeader) != "" {
				t.Fatalf("internal %s header leaked upstream: %v", mappedFromHeader, gotHdr)
			}
			if !strings.Contains(rec.Body.String(), tc.wantResp) {
				t.Fatalf("response body = %s, want %s", rec.Body.String(), tc.wantResp)
			}
		})
	}
}

func TestUnsupportedMethodIsAnsweredByTheShimAlone(t *testing.T) {
	// The direct route's readiness probe is a HEAD (issue #357): the shim
	// answers the methods it does not relay itself, so the probe needs no
	// credential and never travels upstream.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a %s reached the upstream", r.Method)
	}))
	defer up.Close()
	req, _ := http.NewRequest("HEAD", front(t, NewServer(up.URL))+"/", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 501 {
		t.Fatalf("HEAD answered %d, want the shim's own 501", resp.StatusCode)
	}
}

func TestInboundTokenSwap(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer up.Close()
	s := NewServer(up.URL)
	s.Inbound = &inbound{sha256: sha256Hex("token"), key: "real"}
	url := front(t, s)
	if r := post(t, url, "/x", "{}", "x-api-key", "wrong"); r.StatusCode != 401 {
		t.Fatal(r.StatusCode)
	}
	post(t, url, "/x", "{}", "Authorization", "Bearer token")
	if got.Get("x-api-key") != "real" || got.Get("Authorization") != "Bearer real" {
		t.Fatal(got)
	}
}

// --- sidecar --------------------------------------------------------------------------

func stateHome(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "") // a run inside a Remote Control session must not skip the hook
	return filepath.Join(dir, "ccmorph", "usage")
}

func rows(t *testing.T, dir string) []string {
	var out []string
	for _, f := range rowFilesOf(dir) {
		b, _ := os.ReadFile(f)
		out = append(out, string(b))
	}
	return out
}

// rowFilesOf is every row file under a usage store: the flat files at the top
// level and the day folders' — the layout the writer shards by day.
func rowFilesOf(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	entries, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, e := range entries {
		more, _ := filepath.Glob(filepath.Join(e, "*.json"))
		files = append(files, more...)
	}
	return files
}

func TestSidecarLifecycleAndModes(t *testing.T) {
	dir := stateHome(t)
	u := newSidecar("p", "identity").tagged(noTags)
	req := "claude-x"
	rec := u.observe(parseDoc([]byte(`{"type":"message_start","message":{"id":"msg_1","model":"served","usage":{"input_tokens":11,"service_tier":"standard"}}}`)), nil, &req)
	if rec == nil {
		t.Fatal("no record")
	}
	got := rows(t, dir)
	if len(got) != 1 || !strings.Contains(got[0], `"complete":false`) || !strings.Contains(got[0], `"usage":{"input_tokens":11}`) {
		t.Fatal(got)
	}
	u.observe(parseDoc([]byte(`{"type":"message_delta","usage":{"output_tokens":42}}`)), rec, &req)
	u.observe(parseDoc([]byte(`{"type":"message_stop"}`)), rec, &req)
	got = rows(t, dir)
	if len(got) != 1 || !strings.Contains(got[0], `"complete":true`) || !strings.Contains(got[0], `"usage":{"input_tokens":11,"output_tokens":42}`) {
		t.Fatal(got)
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		if st, _ := os.Stat(d); st.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %04o, want 0700", d, st.Mode().Perm())
		}
	}
	files := rowFilesOf(dir)
	if st, _ := os.Stat(files[0]); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*", "*.tmp")); len(m) != 0 {
		t.Fatal("temp file left", m)
	}
	for _, secret := range []string{"identity", "standard"} {
		if strings.Contains(got[0], secret) {
			t.Fatal("row leaks", secret)
		}
	}
}

func TestRecycledResponseIDKeepsEveryRow(t *testing.T) {
	dir := stateHome(t)
	start := `{"type":"message_start","message":{"id":"recycled","usage":{"output_tokens":1}}}`
	for i := 0; i < 6; i++ {
		u := newSidecar("p", "id")
		u.observe(parseDoc([]byte(start)), nil, nil)
	}
	// every turn has its own spill names, so recycled ids never cost a row
	if n := len(rows(t, dir)); n != 6 {
		t.Fatalf("%d rows", n)
	}
}

func TestLegacyRowWithoutTurnIDIsNotOwned(t *testing.T) {
	dir := stateHome(t)
	u := newSidecar("p", "id")
	rec := u.observe(parseDoc([]byte(`{"type":"message_start","message":{"id":"legacy"}}`)), nil, nil)
	files := rowFilesOf(dir) // the row sits in its UTC day folder (#227)
	if len(files) != 1 {
		t.Fatal(files)
	}
	os.WriteFile(files[0], []byte(`{"response_id":"legacy","usage":{"cost":9}}`), 0o600)
	u.observe(parseDoc([]byte(`{"type":"message_stop"}`)), rec, nil)
	if b, _ := os.ReadFile(files[0]); !strings.Contains(string(b), `"cost":9`) {
		t.Fatal("legacy row overwritten")
	}
	if len(rows(t, dir)) != 2 {
		t.Fatal("the new turn must spill to its own name")
	}
}

func TestNonStreamResponseRowAndUnwritableState(t *testing.T) {
	dir := stateHome(t)
	u := newSidecar("p", "id")
	u.response([]byte(`{"id":"msg_j","model":"m","usage":{"input_tokens":3,"cost":0.5}}`), nil)
	if r := rows(t, dir); len(r) != 1 || !strings.Contains(r[0], `"complete":true`) || !strings.Contains(r[0], `"cost":0.5`) {
		t.Fatal(r)
	}
	// an unwritable state directory changes nothing and never panics
	t.Setenv("XDG_STATE_HOME", "/dev/null/x")
	u.response([]byte(`{"id":"msg_k"}`), nil)
}

func TestOutcomeAndReport(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := recordOutcome("issue-42", "accepted"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(state, "ccmorph", "outcomes.jsonl"))
	if !regexp.MustCompile(`^\{"task":"issue-42","outcome":"accepted","timestamp":"[^"]+\+00:00"\}\n$`).Match(b) {
		t.Fatal(string(b))
	}
	if st, _ := os.Stat(filepath.Join(state, "ccmorph", "outcomes.jsonl")); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	for _, in := range []string{`{"task":"x","outcome":"great","timestamp":"2026-01-01T00:00:00+00:00"}`, `{"task":"a/b"}`} {
		if parseTimeRow(in) {
			t.Fatal(in)
		}
	}
}

func TestRecordOutcomeRefusesUnwritableLog(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	logPath := filepath.Join(state, "ccmorph", "outcomes.jsonl")
	if err := os.MkdirAll(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := recordOutcome("issue-42", "accepted"); err == nil || !strings.Contains(err.Error(), logPath) {
		t.Fatalf("recordOutcome error = %v, want refusal naming %s", err, logPath)
	}
}

func parseTimeRow(line string) bool {
	d := parseDoc([]byte(line))
	if d == nil {
		return false
	}
	task, _ := d.str("task")
	outcome, _ := d.str("outcome")
	return wire.ValidTaskTag(task) && (outcome == "accepted")
}

func TestParseTime(t *testing.T) {
	for _, s := range []string{"2026-10-27T01:02:03.456789+00:00", "2026-10-27T01:02:03Z", "2026-10-27T01:02:03", "2026-10-27 01:02:03+08:00", "2026-10-27"} {
		if _, ok := parseTime(s); !ok {
			t.Errorf("%s", s)
		}
	}
	if _, ok := parseTime("yesterday"); ok {
		t.Fatal()
	}
}

// --- catalogue --------------------------------------------------------------------------

func catalogueServer(t *testing.T, body string, hits *int) *Catalogue {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.Header.Get("x-api-key") != "k" || r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(up.Close)
	return newCatalogue(up.URL, "", NewServer("").transport.remote)
}

func TestCatalogueEndpointsAndTTL(t *testing.T) {
	hits := 0
	c := catalogueServer(t, `{"data":[{"id":"a","supported_endpoints":["/v1/responses"]},{"id":"a","supported_endpoints":["/v1/messages"]},
		{"id":"b","supported_endpoints":["/v1/messages/count_tokens","/v1/chat/completions"]},{"id":"c"},{"id":5},"x"]}`, &hits)
	served := c.served("k", "a")
	if len(served) != 3 || !served["a"] || !served["b"] || !served["c"] {
		t.Fatal(served)
	}
	if got := c.declared("a"); len(got) != 1 || got[0] != "/v1/responses" {
		// a later duplicate is ignored once the first declaration serves a dialect
		t.Fatal(got)
	}
	if c.declared("c") != nil {
		t.Fatal("no declaration is None")
	}
	c.served("k", "a")
	c.served("k", "b")
	if hits != 1 {
		t.Fatalf("a healthy catalogue is read once within its TTL, got %d", hits)
	}
	c.served("k", "missing") // a miss within MISS_TTL does not re-read either
	if hits != 1 {
		t.Fatal(hits)
	}
	c.readAt = c.readAt.Add(-catalogueMissTTL - time.Second)
	c.served("k", "missing")
	if hits != 2 {
		t.Fatal("a missing id re-reads after the miss TTL", hits)
	}
}

func TestCatalogueFailuresSendAsAsked(t *testing.T) {
	// The data-less rows are #558's replies: a proxy's error object on a 200, a
	// 3xx body curl -f passes through — no model ids either way, so the shim
	// sends the model as asked instead of ruling it out.
	for name, body := range map[string]string{"bad json": `{`, "not object": `[1]`, "data number": `{"data":1}`, "error object": `{"error":"rate limited"}`, "redirect body": `{"message":"Moved Permanently"}`, "oversize": `{"data":"` + strings.Repeat("x", catalogueMaxBytes) + `"}`} {
		hits := 0
		c := catalogueServer(t, body, &hits)
		if got := c.served("k", "claude-opus-5"); len(got) != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}
	hits := 0
	c := catalogueServer(t, `{}`, &hits)
	if len(c.served("wrong", "x")) != 0 {
		t.Fatal("401 is no catalogue")
	}
}

func TestCatalogueUsesTheProxyForRemoteTargets(t *testing.T) {
	// ProxyFromEnvironment reads the environment once per process, so assert the
	// wiring: the catalogue client honours it, the loopback client never does.
	s := NewServer("")
	if s.transport.remote.Transport.(*http.Transport).Proxy == nil || s.transport.loopback.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("remote must honour the proxy environment, loopback must not")
	}
}

func TestLoopbackTargetIgnoresProxy(t *testing.T) {
	proxied := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxied = true }))
	defer proxy.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("direct")) }))
	defer up.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	s := NewServer(up.URL)
	r := post(t, front(t, s), "/x", "{}")
	if r.StatusCode != 200 || proxied {
		t.Fatal("a loopback target must bypass http_proxy")
	}
}
