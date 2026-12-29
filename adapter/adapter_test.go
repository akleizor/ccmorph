package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/translator"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

// --- helpers -------------------------------------------------------------------

// testStateRoot is the throwaway usage-ledger root TestMain pins for this
// test binary (GH-2181): the state guards refuse to serve a turn unless
// paths.StateDir() is exactly testStateRoot/ccmorph.
var testStateRoot string

// testStateRootEnv lets re-exec'd child test binaries reuse the parent
// TestMain's throwaway usage-ledger root instead of allocating a second
// ccmorph-test-state-* directory that os.Exit or a signal skips removing.
// Unlike XDG_STATE_HOME, nothing outside TestMain sets it (GH-2181).
const testStateRootEnv = "CCMORPH_TEST_STATE_ROOT"

// The tether re-executes the running binary, which here is the test binary:
// never spawn it from a test.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "translator" {
		os.Exit(translator.Main(os.Args[2:], func(int) error { return nil }))
	}
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	tether = func(string, *proc, string) {}
	os.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
	// The in-process shim appends usage rows at paths.StateDir():
	// $XDG_STATE_HOME/ccmorph, else ~/.local/state/ccmorph. Neither inherited
	// value is safe: unset, the shim appends to the operator's real ledger;
	// set, a runner's value is indistinguishable from a live root and the same
	// rows land there (GH-2181 and its review). Pin a fresh throwaway root for
	// this binary unconditionally — testStateRoot keeps it, and the state
	// guards refuse to run unless paths.StateDir() is exactly that root. A
	// test that wants another root still sets its own, because its t.Setenv
	// runs after this.
	root := os.Getenv(testStateRootEnv)
	ownsRoot := root == ""
	if ownsRoot {
		var err error
		root, err = os.MkdirTemp("", "ccmorph-test-state-")
		if err != nil {
			panic(err)
		}
		os.Setenv(testStateRootEnv, root)
	} else if !filepath.IsAbs(root) {
		panic(fmt.Sprintf("%s=%q must be an absolute directory path", testStateRootEnv, root))
	} else if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		panic(fmt.Sprintf("%s=%q is not an existing directory", testStateRootEnv, root))
	}
	testStateRoot = root
	os.Setenv("XDG_STATE_HOME", root)
	if ownsRoot {
		// Seed fresh empty price-book caches for loopback/fallback so adapter tests
		// never issue live HTTPS fetches to models.dev or block on pricesWait.
		stateDir := filepath.Join(root, "ccmorph")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			panic(err)
		}
		now := time.Now().Unix()
		for _, item := range [][2]string{
			{"prices-127.0.0.1.json", "127.0.0.1"},
			{"prices-owned-any.json", "owned:any"},
		} {
			doc := fmt.Sprintf(`{"host":%q,"fetched":%d,"models":{}}`, item[1], now)
			if err := os.WriteFile(filepath.Join(stateDir, item[0]), []byte(doc), 0o600); err != nil {
				panic(err)
			}
		}
	}
	code := m.Run()
	if ownsRoot {
		_ = os.RemoveAll(root)
	}
	os.Exit(code)
}

// exits runs fn with a private lifecycle and recovers its exit status.
func exits(t *testing.T, fn func(*adapterRun)) (code int, did bool) {
	t.Helper()
	run := &adapterRun{}
	defer run.runCleanups()
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(exitStatus)
			if !ok {
				panic(r)
			}
			code, did = int(e), true
		}
	}()
	fn(run)
	return 0, false
}

// swap sets a package variable for the test and restores it after.
func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func row(dialect string) Row {
	return Row{Model: "m", Dialect: dialect, Status: 200}
}

func writeFile(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
}

func writeCacheJSON(t *testing.T, path string, blob map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(blob)
	writeFile(t, path, string(raw), 0o600)
}

func rowJSON(r Row) map[string]any {
	return map[string]any{"model": r.Model, "dialect": r.Dialect, "note": r.Note, "status": r.Status,
		"cap": nil, "nothink": r.Nothink, "id_recycle": r.IDRecycle}
}

func jsonReply(w http.ResponseWriter, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("content-type", "application/json")
	w.Write(body)
}

// portOutsideTheEphemeralPool is a loopback port number for a test whose
// subject binds a port the test chose, where no parallel process can be
// handed the number while the test waits for that bind. A 127.0.0.1:0 draw
// comes from the OS's ephemeral range (49152-65535 on macOS, 32768-60999 on
// Linux), the pool every parallel gate process draws from, so between the
// draw and the bind another worker can take it and a full gate fails a test
// that is green alone (#176, #188). A number below every range's floor cannot
// be drawn by a bind-to-zero; the probe skips the fixed services that live
// down there, and a lost bind draws again.
func portOutsideTheEphemeralPool(t *testing.T) int {
	t.Helper()
	for range 64 {
		p := 1024 + rand.IntN(32768-1024)
		l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue // a fixed service holds the number
		}
		l.Close()
		return p
	}
	t.Fatal("no port below the ephemeral ranges is free on 127.0.0.1")
	return 0
}

// GH-830: the fixed-port guard in util/shared_identity_guard_test.go trusts
// this one helper's computed bind, because the guard cannot see a drawn number
// is drawn. That trust holds only while the helper really draws: a number
// inside 1024-32767, varying from call to call. Returning a constant here
// fails this test, and the guard's allowlist would be trusting a fixed port.
func TestPortOutsideTheEphemeralPoolDrawsInTheWindow(t *testing.T) {
	seen := map[int]bool{}
	for range 16 {
		p := portOutsideTheEphemeralPool(t)
		if p < 1024 || p > 32767 {
			t.Fatalf("drew %d, outside the 1024-32767 window no bind-to-zero hands out (#176, #188)", p)
		}
		seen[p] = true
	}
	if len(seen) < 12 {
		t.Fatalf("16 draws gave %d distinct ports; the helper is not drawing", len(seen))
	}
}

// decoy is a listener standing in for an ambient http_proxy; it counts hits.
func decoy(t *testing.T) (url string, hits func() int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	n := 0
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
			c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\ncontent-length: 0\r\n\r\n"))
			c.Close()
		}
	}()
	return "http://" + l.Addr().String(), func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// --- ports of tests/adapter_auto_test.py ----------------------------------------

// #563: the join this pin exercised is the one home now — these rows are
// what the adapter's probes rely on: a versioned base in either case gets
// no second /v1, a bare base gains its first.
func TestAPIURLVersionedBaseGetsNoSecondV1(t *testing.T) { // test_versioned_base_url_is_not_given_a_second_v1
	for base, want := range map[string]string{
		"https://provider.example/api/v4": "https://provider.example/api/v4/models",
		"https://provider.example/api/V4": "https://provider.example/api/V4/models",
		"https://provider.example":        "https://provider.example/v1/models",
	} {
		if got := ctxwindow.APIURL(base, "/v1/models"); got != want {
			t.Errorf("ctxwindow.APIURL(%q) = %q, want %q", base, got, want)
		}
	}
}

func TestDetectionUsesAnthropicClientsPath(t *testing.T) { // test_detection_uses_the_anthropic_clients_path_not_the_openai_path
	base := "https://provider.example/api/v4"
	var calls []string
	p := defaultProber()
	p.post = func(_ context.Context, u string, _ map[string]any, _ map[string]string) (int, string) {
		calls = append(calls, u)
		// A messages-shaped endpoint is not proof that the native client, which
		// appends /v1/messages, can reach it.
		if u == base+"/messages" || u == base+"/chat/completions" {
			return 200, ""
		}
		return 404, ""
	}
	dialect, _, _ := p.dialectOf(context.Background(), base, "test-key", "m", true)
	if dialect != "chat" || calls[0] != base+"/v1/messages" {
		t.Fatalf("dialect %q, first call %q", dialect, calls[0])
	}
	cfg := decodeRenderedConfig(t, render([]Row{row("anthropic")}, "test-key", 1234, base, "", nil))
	if cfg.Upstream != base {
		t.Fatalf("passthrough upstream %q, want %q", cfg.Upstream, base)
	}
	if cfg.OpenAIBase != base {
		t.Fatalf("openai_base %q, want %q", cfg.OpenAIBase, base)
	}
}

// GH-523: the profile root is spelled once. With HOME unset and no env rung
// to answer it, the adapter's profile dirs hang off the account home's
// .config/ccmorph/profiles — the root the launcher and the context probe
// resolve (their leg is pinned in cli) — and never off a path relative to
// the cwd, which is where the adapter's own home() used to answer.
func TestHomeUnsetDefaultProfileDirsAnswerTheAccountHomesRoot(t *testing.T) {
	for _, k := range []string{"HOME", "CCMORPH_STATE_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	u, err := user.Current()
	if err != nil {
		t.Skipf("no passwd entry to read the account home from: %v", err)
	}
	want := filepath.Join(u.HomeDir, ".config", "ccmorph", "profiles")
	got := defaultProfileDirs()
	if got != want {
		t.Fatalf("profile dirs = %q, want %q", got, want)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("profile dirs %q is relative to the cwd", got)
	}
}

func TestRenderUpstreamProxyOnlyWhenSet(t *testing.T) { // test_upstream_proxy_is_rendered_only_when_set
	// The route's exemptions read NO_PROXY, so the test's own answer must not
	// depend on whichever one this machine carries.
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	raw := render([]Row{row("anthropic")}, "k", 1234, "https://gw", "http://127.0.0.1:18480", nil)
	if cfg := decodeRenderedConfig(t, raw); cfg.ProxyURL != "http://127.0.0.1:18480" {
		t.Fatalf("proxy_url = %q, want http://127.0.0.1:18480", cfg.ProxyURL)
	}
	if noProxy := render([]Row{row("anthropic")}, "k", 1234, "https://gw", "", nil); strings.Contains(noProxy, "proxy_url") {
		t.Fatalf("proxy_url rendered without a proxy: %s", noProxy)
	}
	// An unusable knob names no route: the translator keeps the environment's
	// resolution, the same decision the probes and the shim take (GH-580).
	for _, knob := range []string{"http://proxy:bad-port", "not a url", "http://[::1"} {
		if got := render([]Row{row("anthropic")}, "k", 1234, "https://gw", knob, nil); strings.Contains(got, "proxy_url") {
			t.Fatalf("%q rendered proxy_url; the resolver leaves that call to the environment: %s", knob, got)
		}
	}
	// A pasted userinfo inside the authority still names the proxy: the
	// translator is rendered the resolver's canonical spelling.
	pasted := "http://alice:p^ss@proxy:3128?token=qq"
	raw = render([]Row{row("anthropic")}, "k", 1234, "https://gw", pasted, nil)
	cfg := decodeRenderedConfig(t, raw)
	if cfg.ProxyURL == "" {
		t.Fatal("proxy_url missing; a pasted userinfo inside the authority still names the proxy")
	}
	if u, err := url.Parse(cfg.ProxyURL); err != nil || u.Host != "proxy:3128" {
		t.Fatalf("proxy_url %q is not a parseable route to proxy:3128: %v", cfg.ProxyURL, err)
	}
	if cfg.ProxyURL == pasted {
		t.Fatalf("the translator was handed the knob's raw spelling, which Go cannot parse: %q", cfg.ProxyURL)
	}
	// An '@' after a path or query is ambiguous -- the resolver leaves it to the environment.
	queryAt := "http://proxy.invalid:bad-port/?tag=" + "someone" + "@" + "other.invalid:3128"
	if got := render([]Row{row("anthropic")}, "k", 1234, "https://gw", queryAt, nil); strings.Contains(got, "proxy_url") {
		t.Fatalf("%q rendered proxy_url; the resolver leaves an ambiguous '@' to the environment: %s", queryAt, got)
	}
}

// The knob is the session's explicit route, not a licence to hand this
// machine's own loopback to a remote proxy; an inherited NO_PROXY exemption
// does not bypass it. The translator reads the same promise the shim and the
// probes do (GH-580).
func TestRenderNeverProxiesAnExemptUpstream(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	for _, upstream := range []string{"http://127.0.0.1:4000", "http://localhost:4000", "http://[::1]:4000"} {
		if raw := render([]Row{row("anthropic")}, "k", 1234, upstream, "http://bridge.invalid:3128", nil); strings.Contains(raw, "proxy_url") {
			t.Fatalf("%s rendered proxy_url; a loopback upstream is dialed directly: %s", upstream, raw)
		}
	}
	for _, noProxy := range []string{"gateway.invalid", "192.0.2.0/24", "*"} {
		t.Setenv("NO_PROXY", noProxy)
		cfg := decodeRenderedConfig(t, render([]Row{row("anthropic")}, "k", 1234, "http://192.0.2.1", "http://bridge.invalid:3128", nil))
		if cfg.ProxyURL != "http://bridge.invalid:3128" {
			t.Fatalf("NO_PROXY=%q bypassed the profile's proxy in the translator config: %+v", noProxy, cfg)
		}
	}
}

func TestRenderUserAgentFromTheShimItRuns(t *testing.T) { // test_passthrough_user_agent_comes_from_the_shim_the_adapter_runs
	// The shim runs in this process, so its hooks are built from the profile's
	// CCMORPH_* env and the version comes from `claude --version` on PATH.
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho 9.9.9\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := append(os.Environ(), "CCMORPH_USER_AGENT=hook-ua/{version}")
	cfg := decodeRenderedConfig(t, render([]Row{row("anthropic")}, "k", 1234, "https://gw", "", env))
	if cfg.UserAgent != "hook-ua/9.9.9" {
		t.Fatalf("user_agent = %q, want %q", cfg.UserAgent, "hook-ua/9.9.9")
	}
	var unset []string
	for _, e := range env {
		if !strings.HasPrefix(e, "CCMORPH_USER_AGENT=") {
			unset = append(unset, e)
		}
	}
	if raw := render([]Row{row("anthropic")}, "k", 1234, "https://gw", "", unset); strings.Contains(raw, "user_agent") {
		t.Fatalf("user_agent rendered without a profile User-Agent: %s", raw)
	}
	if raw := render([]Row{row("anthropic")}, "k", 1234, "https://gw", "", nil); strings.Contains(raw, "user_agent") {
		t.Fatalf("user_agent rendered without shim env: %s", raw)
	}
	if raw := render([]Row{row("chat")}, "k", 1234, "https://gw", "", env); strings.Contains(raw, "user_agent") {
		t.Fatalf("user_agent rendered without an anthropic passthrough row: %s", raw)
	}
}

func TestRenderAffinityHeaderFromShimEnv(t *testing.T) {
	env := []string{"CCMORPH_AFFINITY_HEADER=X-Session-ID"}
	for _, dialect := range []string{"anthropic", "chat"} {
		cfg := decodeRenderedConfig(t, render([]Row{row(dialect)}, "k", 1234, "https://gw", "", env))
		if cfg.AffinityHeader != "X-Session-ID" {
			t.Fatalf("dialect %s: affinity_header = %q, want X-Session-ID", dialect, cfg.AffinityHeader)
		}
	}
	for _, off := range [][]string{
		nil,
		{"CCMORPH_AFFINITY_HEADER=X-Session-ID", "CCMORPH_QUIRKS=off"},
		{"CCMORPH_AFFINITY_HEADER=bad header!"},
	} {
		if raw := render([]Row{row("chat")}, "k", 1234, "https://gw", "", off); strings.Contains(raw, "affinity_header") {
			t.Fatalf("affinity_header rendered unexpectedly for %v: %s", off, raw)
		}
	}
}

func TestOutputCapUsesVersionedBase(t *testing.T) { // test_output_cap_uses_versioned_base_without_duplicate_v1
	var calls []string
	p := defaultProber()
	p.post = func(_ context.Context, u string, _ map[string]any, _ map[string]string) (int, string) {
		calls = append(calls, u)
		return 400, "supports at most 8192 completion tokens"
	}
	got := p.outputCap(context.Background(), "https://gateway/api/v4", "k", "m", "chat")
	if got == nil || *got != 8192 || !reflect.DeepEqual(calls, []string{"https://gateway/api/v4/chat/completions"}) {
		t.Fatalf("cap %v, calls %v", got, calls)
	}
}

func modelsServer(t *testing.T, data func() any) (string, *[]string) {
	t.Helper()
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		jsonReply(w, map[string]any{"data": data()})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &methods
}

func TestDialectAutoFollowsMetadata(t *testing.T) { // test_protocol_uses_metadata_or_openai_compatible_default
	for _, c := range []struct {
		endpoints any
		want      string
	}{{[]any{"/v1/messages"}, "anthropic"}, {[]any{"/v1/responses"}, "responses"},
		{[]any{"/v1beta/models/m:generateContent", "/v1/chat/completions"}, "gemini"},
		{[]any{"/v1beta/models/{model}:generateContent"}, "gemini"},
		{[]any{"/v1/chat/completions"}, "chat"}, {nil, "unusable"}} {
		base, methods := modelsServer(t, func() any {
			return []any{map[string]any{"id": "m", "supported_endpoints": c.endpoints}}
		})
		if got, _, _ := defaultProber().dialectAuto(context.Background(), base, "k", "m"); got != c.want {
			t.Errorf("%v: got %q, want %q", c.endpoints, got, c.want)
		}
		for _, m := range *methods {
			if m != "GET" {
				t.Errorf("auto detection sent %s", m)
			}
		}
	}
}

// bodyTransport answers every request with one 200 body, no socket involved.
type bodyTransport string

func (b bodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Status: "200 OK",
		Body:   io.NopCloser(strings.NewReader(string(b))),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}

// #767: a 200 that is not a listing is no endpoint's empty one. dialectAuto
// read data raw, so a proxy's error envelope declared "no per-model endpoint
// declaration" — a confident verdict from a body that said nothing. It now
// names the reply and stays cannot-tell; an empty data list keeps its own note.
func TestDialectAutoRefusesANonListingReply(t *testing.T) {
	for _, body := range []string{`{"error":"upstream down"}`, `{"data":{"id":"m"}}`} {
		swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: bodyTransport(body)} })
		dialect, note, status := defaultProber().dialectAuto(context.Background(), "https://gw.invalid", "k", "m")
		if dialect != "unusable" || !strings.Contains(note, "not a listing") || status != 0 {
			t.Errorf("%s: got (%q, %q, %d), want cannot-tell naming the reply", body, dialect, note, status)
		}
	}
	swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: bodyTransport(`{"data":[]}`)} })
	if dialect, note, _ := defaultProber().dialectAuto(context.Background(), "https://gw.invalid", "k", "m"); dialect != "unusable" || strings.Contains(note, "not a listing") {
		t.Errorf("an empty data list: got (%q, %q), want the declaration note", dialect, note)
	}
}

func TestDialectAutoDuplicateRowsUseFirstMatch(t *testing.T) { // test_duplicate_endpoint_declarations_use_first_matching_row
	for _, c := range []struct {
		first, second any
		want          string
	}{
		{[]any{"/v1/messages"}, []any{"/v1/chat/completions"}, "anthropic"},
		{[]any{"/v1/chat/completions"}, []any{"/v1/messages"}, "chat"},
		{nil, []any{"/v1/chat/completions"}, "unusable"},
		{[]any{}, []any{"/v1/chat/completions"}, "chat"},
		{[]any{"/v1/messages/count_tokens"}, []any{"/v1/chat/completions"}, "chat"},
		{[]any{"/unknown"}, []any{"/v1/responses"}, "responses"},
	} {
		base, _ := modelsServer(t, func() any {
			return []any{map[string]any{"id": "m", "supported_endpoints": c.first},
				map[string]any{"id": "m", "supported_endpoints": c.second}}
		})
		if got, _, _ := defaultProber().dialectAuto(context.Background(), base, "k", "m"); got != c.want {
			t.Errorf("%v / %v: got %q, want %q", c.first, c.second, got, c.want)
		}
	}
}

// The listing walk is the one read of a /v1/models listing (#479): the id
// list's filters and the per-model endpoint lookup were each spelled twice —
// inventory/listedModels and dialectAuto/declaredDialect — and the pairs
// could drift. Pinned here once, over one listing holding every row shape,
// including the asymmetry the walk must keep: a capabilities denial drops a
// row from the id list but hides nothing from the endpoint lookup, and an
// unsafe id is still findable by its raw spelling.
func TestTheListingWalkReadsEveryRowShapeOnceIssue479(t *testing.T) {
	data := []any{
		"not an object",
		map[string]any{"id": 7},
		map[string]any{"id": ""},
		map[string]any{"id": "m-evil ok:"},
		map[string]any{"id": "m-denied", "capabilities": map[string]any{"chat_completion": false},
			"supported_endpoints": []any{"/v1/chat/completions"}},
		map[string]any{"id": "m-a"},
		map[string]any{"id": "m-dup"},
		map[string]any{"id": "m-dup", "supported_endpoints": []any{"/v1/messages"}},
		map[string]any{"id": "m-scan", "supported_endpoints": []any{}},
		map[string]any{"id": "m-scan", "supported_endpoints": []any{"/v1/responses", "/v1/chat/completions"}},
		map[string]any{"id": "m-notarray", "supported_endpoints": "no"},
	}
	want := []string{"m-a", "m-dup", "m-dup", "m-notarray", "m-scan", "m-scan"}
	if got := listedModels(data, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("listedModels = %v, want %v", got, want)
	}
	dialects := declaredDialects(data)
	for _, tc := range []struct{ model, want string }{
		{"m-denied", "chat"},    // a capabilities denial hides no declaration
		{"m-evil ok:", ""},      // an unsafe id is still matched as written
		{"m-a", ""},             // no supported_endpoints: declares nothing
		{"m-notarray", ""},      // supported_endpoints that is not an array declares nothing
		{"m-dup", ""},           // the first row naming the model ends the search
		{"m-scan", "responses"}, // an empty declaration is read past, and responses outranks chat
	} {
		if got := declaredDialect(data, tc.model); got != tc.want {
			t.Errorf("declaredDialect(%q) = %q, want %q", tc.model, got, tc.want)
		}
		if got := dialects[tc.model]; got != tc.want {
			t.Errorf("declaredDialects[%q] = %q, want %q", tc.model, got, tc.want)
		}
	}
	// The unsafe-id log is the walk's own, so inventory and the quiet readers
	// share one filter chain.
	output := captureStdio(t)
	walkListing(data, true)
	if text := output(); !strings.Contains(text, "unsafe characters") || !strings.Contains(text, "m-evil ok:") {
		t.Fatalf("the walk did not log the unsafe id: %s", text)
	}
}

// The #562 chat denial is one rule with two remaining spellings, each shaped
// for its package's JSON decoder: util.DeniedForChat over ordjson rows and
// this walk over encoding/json rows. Pinned into equality here — every
// capabilities shape takes the same verdict through both, and only an
// explicit chat_completion: false denies. The walk once denied on a mere
// absence (a truthy test, so a row publishing any other capability dropped
// out of the adapter's inventory while every other surface still served it).
func TestTheListingWalkAndDeniedForChatDenyTheSameRowsIssue617(t *testing.T) {
	for _, c := range []struct {
		caps string // the row's capabilities value as written; "" means no key
		chat bool   // the one rule's verdict: the row is chat-capable
	}{
		{"", true},
		{"{}", true},
		{"null", true},
		{`{"vision":true}`, true},
		{`{"chat_completion":true}`, true},
		{`{"chat_completion":0}`, true},
		{`{"chat_completion":false}`, false},
	} {
		row := `{"id":"m"}`
		if c.caps != "" {
			row = `{"id":"m","capabilities":` + c.caps + `}`
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(row), &decoded); err != nil {
			t.Fatalf("capabilities %s: %v", c.caps, err)
		}
		parsed, err := ordjson.Parse([]byte(row))
		if err != nil {
			t.Fatalf("capabilities %s: %v", c.caps, err)
		}
		obj, ok := parsed.(*ordjson.Obj)
		if !ok {
			t.Fatalf("capabilities %s: the row parsed as %T, not an object", c.caps, parsed)
		}
		if denied := ops.DeniedForChat(obj); denied != !c.chat {
			t.Errorf("capabilities %s: DeniedForChat = %v, want chat=%v", c.caps, denied, c.chat)
		}
		rows := walkListing([]any{decoded}, false)
		if len(rows) != 1 {
			t.Fatalf("capabilities %s: the walk returned %d rows, want 1", c.caps, len(rows))
		}
		if rows[0].chat != c.chat {
			t.Errorf("capabilities %s: the walk said chat=%v, want %v — DeniedForChat's verdict",
				c.caps, rows[0].chat, c.chat)
		}
	}
}

// usableNative is the one fold over classified rows that doctor's verdict and
// serve's fast path read (#479); it was spelled in both places before, and a
// new Row field remembered in only one of them is how doctor and launch
// disagreed in #412 and #475. Every term is pinned here once.
func TestUsableNativeFoldsEveryRowTermOnceIssue479(t *testing.T) {
	cap8192 := 8192
	cases := []struct {
		name        string
		rows        []Row
		usable      []string
		native      bool
		recyclesIDs bool
	}{
		{"no rows at all", nil, nil, true, false},
		{"an unusable row serves nothing", []Row{row("unusable")}, nil, true, false},
		{"an unusable row contributes nothing, even its flags", []Row{{Model: "m", Dialect: "unusable", IDRecycle: true}}, nil, true, false},
		{"plain anthropic is native", []Row{row("anthropic")}, []string{"m"}, true, false},
		{"another dialect needs the translator", []Row{row("responses")}, []string{"m"}, false, false},
		{"a capped row needs the translator", []Row{{Model: "m", Dialect: "anthropic", Status: 200, Cap: &cap8192}}, []string{"m"}, false, false},
		{"a reason-by-default row needs the translator", []Row{{Model: "m", Dialect: "anthropic", Status: 200, Nothink: true}}, []string{"m"}, false, false},
		{"an id-recycling row needs the translator and fresh ids", []Row{{Model: "m", Dialect: "anthropic", Status: 200, IDRecycle: true}}, []string{"m"}, false, true},
		{"one workaround row among native ones breaks native", []Row{{Model: "m-plain", Dialect: "anthropic", Status: 200}, {Model: "m-think", Dialect: "anthropic", Status: 200, Nothink: true}}, []string{"m-plain", "m-think"}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			usable, native, recyclesIDs := usableNative(tc.rows)
			var models []string
			for _, r := range usable {
				models = append(models, r.Model)
			}
			if !reflect.DeepEqual(models, tc.usable) || native != tc.native || recyclesIDs != tc.recyclesIDs {
				t.Fatalf("usableNative = (%v, native=%v, recyclesIDs=%v), want (%v, %v, %v)",
					models, native, recyclesIDs, tc.usable, tc.native, tc.recyclesIDs)
			}
		})
	}
}

func TestClassifyProbesOnlySelectedModelOnce(t *testing.T) { // test_missing_declaration_probes_only_selected_model_once
	cache := filepath.Join(t.TempDir(), "cache.json")
	calls := 0
	p := defaultProber()
	p.dialectAuto = func(_ context.Context, _, _, _ string) (string, string, int) { return "unusable", noInference, 0 }
	p.dialectOf = func(_ context.Context, _, _, _ string, bounded bool) (string, string, int) {
		if !bounded {
			t.Error("selected-model probe is not bounded")
		}
		calls++
		return "chat", "", 200
	}
	p.inventory = func(context.Context, string, string, *http.Client) ([]any, []string, error) {
		panic("unrelated model scan")
	}
	for range 2 {
		if _, err := p.classifyWith(context.Background(), "https://gateway", "k", cache, "m", true); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("probed %d times, want 1", calls)
	}
}

func seededCache(t *testing.T, endpoint string, withPath bool, rows ...map[string]any) string {
	t.Helper()
	cache := filepath.Join(t.TempDir(), "cache.json")
	blob := map[string]any{"endpoint": endpoint, "thinking_probe": thinkingProbeVersion, "rows": rows}
	if withPath {
		blob["anthropic_path"] = "/v1/messages"
	}
	writeCacheJSON(t, cache, blob)
	return cache
}

func TestClassifyLockedSkipsInventoryWhenSelectedModelCached(t *testing.T) { // test_selected_model_cached_while_waiting_on_lock_skips_inventory
	cache := seededCache(t, "https://gateway", true, rowJSON(row("anthropic")))
	p := defaultProber()
	p.inventory = func(context.Context, string, string, *http.Client) ([]any, []string, error) {
		return nil, []string{"m", "uncached"}, nil
	}
	p.dialectAuto = func(_ context.Context, _, _, _ string) (string, string, int) { panic("probe") }
	p.dialectOf = func(_ context.Context, _, _, _ string, _ bool) (string, string, int) { panic("probe") }
	rows, err := p.classifyLockedContext(context.Background(), "https://gateway", "k", cache, "m", true, nil, &classifyFallback)
	if err != nil || len(rows) != 1 || rows[0].Model != "m" {
		t.Fatalf("rows %v err %v", rows, err)
	}
}

func TestBoundedCompatibilityRequestsHaveOutputBounds(t *testing.T) { // test_compatibility_requests_have_output_bounds
	var bodies []map[string]any
	p := defaultProber()
	p.post = func(_ context.Context, _ string, b map[string]any, _ map[string]string) (int, string) {
		bodies = append(bodies, b)
		return 400, "unsupported"
	}
	p.dialectOf(context.Background(), "https://gateway", "k", "m", true)
	if len(bodies) != 4 {
		t.Fatalf("%d requests, want 4", len(bodies))
	}
	for _, b := range bodies {
		n, ok := b["max_tokens"].(int)
		if !ok {
			n, ok = b["max_output_tokens"].(int)
		}
		if b["model"] != "m" || !ok || n <= 0 || n > 16 {
			t.Errorf("unbounded request: %v", b)
		}
	}
}

func TestTransientCompatibilityFailureIsNotCached(t *testing.T) { // test_failed_compatibility_does_not_cache_transient_result
	cache := filepath.Join(t.TempDir(), "cache.json")
	p := defaultProber()
	p.dialectAuto = func(_ context.Context, _, _, _ string) (string, string, int) { return "unusable", "no metadata", 0 }
	p.dialectOf = func(_ context.Context, _, _, _ string, _ bool) (string, string, int) { return "unusable", "timeout", 0 }
	_, err := p.classifyWith(context.Background(), "https://gateway", "k", cache, "m", true)
	var fatal classifyFatalError
	if !errors.As(err, &fatal) || fatal.msg != "model 'm' is unusable on https://gateway (timeout)" {
		t.Fatalf("classification error = %v, want fatal timeout", err)
	}
	if _, err := os.Stat(cache); err == nil {
		t.Fatal("a transient result was cached")
	}
}

func TestDeclaredRowsSkipPaidFollowUpProbes(t *testing.T) { // test_declared_rows_skip_paid_follow_up_probes
	p := defaultProber()
	p.dialectAuto = func(_ context.Context, _, _, _ string) (string, string, int) { return "chat", "declared", 200 }
	p.outputCap = func(_ context.Context, _, _, _, _ string) *int { panic("paid probe") }
	p.reasons = func(_ context.Context, _, _, _ string) bool { panic("paid probe") }
	p.recycles = func(_ context.Context, _, _, _ string) bool { panic("paid probe") }
	rows, err := p.classifyWith(context.Background(), "https://gateway", "k", filepath.Join(t.TempDir(), "cache.json"), "m", true)
	if err != nil || rows[0].Dialect != "chat" {
		t.Fatalf("rows %v err %v", rows, err)
	}
}

func TestOldDefaultChatCacheRowIsReclassified(t *testing.T) { // test_old_default_chat_cache_row_is_reclassified
	chat := rowJSON(row("chat"))
	chat["note"] = "default OpenAI-compatible protocol"
	cache := seededCache(t, "https://gateway", false, chat)
	calls := 0
	p := defaultProber()
	p.inventory = func(context.Context, string, string, *http.Client) ([]any, []string, error) { panic("inventory") }
	p.dialectAuto = func(_ context.Context, _, _, _ string) (string, string, int) { return "unusable", "no metadata", 0 }
	p.dialectOf = func(_ context.Context, _, _, _ string, bounded bool) (string, string, int) {
		calls++
		return "anthropic", "", 200
	}
	rows, err := p.classifyWith(context.Background(), "https://gateway", "k", cache, "m", true)
	if err != nil || rows[0].Dialect != "anthropic" || calls != 1 {
		t.Fatalf("rows %v err %v calls %d", rows, err, calls)
	}
}

func TestWatchSignalsHandlesSIGQUIT(t *testing.T) {
	if os.Getenv("ADAPTER_WATCH_SIGQUIT_HELPER") == "1" {
		ctx, stop := watchAdapterSignals()
		defer stop()
		fmt.Println("READY")
		<-ctx.Done()
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWatchSignalsHandlesSIGQUIT$")
	cmd.Env = append(os.Environ(), "ADAPTER_WATCH_SIGQUIT_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	buf := make([]byte, 6)
	if _, err := io.ReadFull(stdout, buf); err != nil || string(buf) != "READY\n" {
		t.Fatalf("watchSignals helper ready read = %q, err=%v", buf, err)
	}
	if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watchSignals helper exited non-zero on SIGQUIT: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("watchSignals helper did not exit on SIGQUIT")
	}
}

func TestPreFixCacheIsDroppedPostFixKept(t *testing.T) { // test_old_versioned_anthropic_verdicts_are_rechecked_once
	chat, failed := rowJSON(row("chat")), rowJSON(row("unusable"))
	chat["model"], failed["model"], failed["status"] = "chat-model", "failed-model", 404
	endpoint := "https://gateway/api/v4"
	cache := seededCache(t, endpoint, false, rowJSON(row("anthropic")), chat, failed)
	if got := cachedRows(endpoint, cache); len(got) != 0 {
		t.Fatalf("pre-fix cache served %d rows", len(got))
	}
	cache = seededCache(t, endpoint, true, rowJSON(row("anthropic")), chat, failed)
	if got := cachedRows(endpoint, cache); len(got) != 3 {
		t.Fatalf("post-fix cache served %d rows, want 3", len(got))
	}
}

func stubProfile(t *testing.T, env map[string]string) {
	t.Helper()
	swap(t, &profileEnvFn, func(*adapterRun, context.Context, string) map[string]string { return env })
	swap(t, &detachStdin, false)
}

func TestSelectedModelMapIsClassifiedAndForwarded(t *testing.T) { // test_selected_model_map_is_classified_and_forwarded_to_the_native_edge
	// The wire rule: Claude Code sends the bare id however the picker row was
	// spelled, and the shim routes on that same bare id, so preparation reads the
	// map on it too -- never on the [1m] spelling.
	for _, c := range []struct {
		mapping  map[string]any
		expected string
	}{
		{map[string]any{"claude-sonnet-5-5": "gpt-6.1-sol", "gpt-6.1-sol": "do-not-chain"}, "gpt-6.1-sol"},
		{map[string]any{"claude-sonnet-5-5[1m]": "gpt-6.1-sol", "claude-sonnet-5-5": "gpt-6.1-sol-bare"}, "gpt-6.1-sol-bare"},
	} {
		raw, _ := json.Marshal(c.mapping)
		var required string
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				jsonReply(w, map[string]any{"data": []any{}})
				return
			}
			var payload map[string]any
			json.NewDecoder(r.Body).Decode(&payload)
			if r.URL.Path == "/v1/messages" {
				required, _ = payload["model"].(string)
				jsonReply(w, map[string]any{"id": "msg_ok", "type": "message", "role": "assistant",
					"model": required, "content": []any{}, "usage": map[string]any{}})
				return
			}
			http.NotFound(w, r)
		}))
		defer gw.Close()
		stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL, "CCMORPH_MODEL_MAP": string(raw)})
		swap(t, &profileDirs, t.TempDir())
		var gotMap map[string]any
		swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, m map[string]any) int {
			gotMap = m
			return 0
		})
		if got := Main([]string{"demo", "--auto", "--model", "claude-sonnet-5-5[1m]"}); got != 0 {
			t.Fatalf("Main = %d", got)
		}
		if required != c.expected || !reflect.DeepEqual(gotMap, c.mapping) {
			t.Errorf("required %q (want %q), map %v", required, c.expected, gotMap)
		}
	}
}

func TestNativeLaunchRejectsMappedChatBeforeUpstreamPost(t *testing.T) { // test_native_launch_rejects_later_mapped_chat_request_before_upstream_post + the versioned variant
	for _, prefix := range []string{"", "/api/v4"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					want := prefix + "/v1/models"
					if prefix != "" {
						want = prefix + "/models"
					}
					// the shim relays its own readiness probe to <prefix>/v1/models
					if r.URL.Path != want && r.URL.Path != prefix+"/v1/models" {
						http.NotFound(w, r)
						return
					}
					jsonReply(w, map[string]any{"data": []any{
						map[string]any{"id": "m", "supported_endpoints": []any{"/v1/messages"}},
						map[string]any{"id": "chat-only", "supported_endpoints": []any{"/v1/chat/completions"}}}})
					return
				}
				var payload map[string]any
				json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				seen = append(seen, r.URL.Path+" "+payload["model"].(string))
				mu.Unlock()
				jsonReply(w, map[string]any{"id": "msg_native", "type": "message", "role": "assistant",
					"model": payload["model"], "content": []any{}, "usage": map[string]any{}})
			}))
			defer gateway.Close()
			upstream := gateway.URL + prefix
			mapping := map[string]any{"claude-sonnet-5-5": "chat-only[1m]"}
			raw, _ := json.Marshal(mapping)
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_STATE_HOME", dir)
			stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": upstream, "CCMORPH_MODEL_MAP": string(raw)})
			swap(t, &profileDirs, dir)
			required := "m"
			edge := portOutsideTheEphemeralPool(t)
			swap(t, &freePortFn, func() (int, error) { return edge, nil })
			swap(t, &parentPoll, 100*time.Millisecond)
			parent := exec.Command("sleep", "120")
			parent.Start()
			defer parent.Process.Kill()
			done := make(chan struct{})
			go func() {
				defer close(done)
				Main([]string{"demo", "--auto", "--model", "m", "--parent-pid", strconv.Itoa(parent.Process.Pid)})
			}()
			// A cold macOS runner can take well over 10 s to start the shim; the
			// adapter itself allows readyTimeout (90 s).
			ready := false
			for end := time.Now().Add(60 * time.Second); !ready && time.Now().Before(end); {
				ready = serving(edge, "k")
				time.Sleep(50 * time.Millisecond)
			}
			if !ready {
				t.Fatal("the native edge never served")
			}
			if d, _, _ := defaultProber().dialectAuto(context.Background(), upstream, "k", "m"); d != "anthropic" {
				t.Fatalf("dialect %q", d)
			}
			send := func(model, path string) (int, map[string]any) {
				body, _ := json.Marshal(map[string]any{"model": model, "max_tokens": 1,
					"messages": []any{map[string]any{"role": "user", "content": "hello"}}})
				req, _ := http.NewRequest("POST", "http://127.0.0.1:"+strconv.Itoa(edge)+path, bytes.NewReader(body))
				req.Header.Set("content-type", "application/json")
				req.Header.Set("x-api-key", "k")
				resp, err := loopback.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var out map[string]any
				json.NewDecoder(resp.Body).Decode(&out)
				return resp.StatusCode, out
			}
			if code, out := send("m", "/v1/messages"); code != 200 || out["model"] != "m" {
				t.Fatalf("native request: %d %v", code, out)
			}
			want := []string{prefix + "/v1/messages m"}
			for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				code, out := send("claude-sonnet-5-5[1m]", path)
				e, _ := out["error"].(map[string]any)
				msg, _ := e["message"].(string)
				if code != 400 || e["type"] != "invalid_request_error" || !strings.Contains(msg, "chat-only") || !strings.Contains(msg, "translation") {
					t.Fatalf("%s: %d %v", path, code, out)
				}
				mu.Lock()
				if !reflect.DeepEqual(seen, want) {
					t.Fatalf("rejected request reached upstream: %v", seen)
				}
				mu.Unlock()
			}
			parent.Process.Kill() // the parent dies: the adapter shuts the shim down and exits
			parent.Wait()         // a zombie still answers kill(pid, 0)
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("adapter did not stop with its parent")
			}
			if required != "m" {
				t.Errorf("classified %q, want m", required)
			}
		})
	}
}

func TestCachedNativeMainNeedsNoTranslator(t *testing.T) { // test_cached_native_main_needs_no_translator
	dir := t.TempDir()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("network")
	}))
	defer gw.Close()
	cache := filepath.Join(dir, ".adapter-cache", hashHex(gw.URL)[:16]+".json")
	os.MkdirAll(filepath.Dir(cache), 0o755)
	writeCacheJSON(t, cache, map[string]any{"endpoint": gw.URL, "anthropic_path": "/v1/messages",
		"thinking_probe": thinkingProbeVersion, "rows": []any{rowJSON(row("anthropic"))}})
	swap(t, &profileDirs, dir)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
	swap(t, &freePortFn, func() (int, error) { panic("translator state") })
	upstream := ""
	swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, up, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
		upstream = up
		return 0
	})
	if got := Main([]string{"demo", "--auto", "--model", "m"}); got != 0 || upstream != gw.URL {
		t.Fatalf("Main = %d, upstream %q", got, upstream)
	}
}

func TestAModelMustBeNamedWhenTheGatewayOffersNoList(t *testing.T) { // issue #357
	// The headless launch can discover no model without a listing, so it must
	// refuse — and the refusal must carry the cause and the one step to the
	// ready-file reader, not end as a bare process death.
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
	swap(t, &profileDirs, dir)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			http.NotFound(w, r)
			return
		}
		panic("no probe can name a model")
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
	swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
		panic("nothing is served")
	})
	stdio := captureStdio(t)
	var status int
	exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto"}) })
	if status != 1 {
		t.Fatalf("Main = %d, want 1 (a launch without a model on a listless gateway must refuse)", status)
	}
	out := stdio()
	if !strings.Contains(out, "EXIT=") || !strings.Contains(out, "offers no model list (HTTP 404)") {
		t.Fatalf("the refusal must say why in plain words, got: %s", out)
	}
	if !strings.Contains(out, "ccmorph set demo model <model-id>") {
		t.Fatalf("the refusal must name the step, got: %s", out)
	}
}

// GH-862: a launch with no saved model and no known protocol must name what is
// missing in plain words and both commands, not internal terms.
func TestAutoLaunchWithNoModelAndNoKnownProtocolNamesTheFixIssue862(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
	swap(t, &profileDirs, dir)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"data": []any{}})
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
	swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
		panic("nothing is served")
	})
	stdio := captureStdio(t)
	var status int
	exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto"}) })
	if status != 1 {
		t.Fatalf("Main = %d, want 1", status)
	}
	out := stdio()
	if !strings.Contains(out, "EXIT="+util.NoModelReason("demo")) {
		t.Fatalf("the refusal must be util.NoModelReason, got: %s", out)
	}
	for _, never := range []string{"declared", "compatibility check"} {
		if strings.Contains(out, never) {
			t.Fatalf("the refusal still says %q: %s", never, out)
		}
	}
}

func TestARefusedListingNamesItsTrueCause(t *testing.T) { // issues #357, #374
	// A rejected key is not an absent model list: the refusal must name the
	// credential and its repair, never a model-setting step that cannot fix it —
	// on whichever path the launch met the listing, and without spending
	// inference requests a rejected key answers the same way (#374).
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"no model named", []string{"demo", "--auto"}},
		{"a model is named", []string{"demo", "--auto", "--model", "m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					mu.Lock()
					calls++
					mu.Unlock()
				}
				http.Error(w, "HTTP Error 401", http.StatusUnauthorized)
			}))
			defer gw.Close()
			dir := t.TempDir()
			os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
			swap(t, &profileDirs, dir)
			stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
			inferences := func() int {
				mu.Lock()
				defer mu.Unlock()
				return calls
			}
			swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
				panic("nothing is served")
			})
			stdio := captureStdio(t)
			// The refusal must be Main's own return, never a death on the way:
			// exits discards the intercepted code, so a die leaves status 0.
			var status int
			exits(t, func(run *adapterRun) { status = run.runMain(tc.argv) })
			if status != 1 {
				t.Fatalf("Main = %d, want 1", status)
			}
			out := stdio()
			if !strings.Contains(out, "EXIT=") || !strings.Contains(out, "rejected the API key (HTTP 401)") || !strings.Contains(out, "replace it: ccmorph config demo") {
				t.Fatalf("the refusal must be the structured EXIT= line naming the rejected key and its repair, got: %s", out)
			}
			if strings.Contains(out, "offers no model list") || strings.Contains(out, "set demo model") {
				t.Fatalf("a rejected key is not an absent model list, so the refusal must not say it is; got: %s", out)
			}
			if strings.Contains(out, "model m is unusable") {
				t.Fatalf("a rejected key is not a verdict about the model, so the refusal must not say it is; got: %s", out)
			}
			if n := inferences(); n != 0 {
				t.Fatalf("%d inference request(s) spent on a key the endpoint had already rejected", n)
			}
		})
	}
}

func TestAWarmCacheIsNotAModelChoice(t *testing.T) { // issue #357
	// Cached rows are endpoint knowledge, not the profile's model choice: with
	// no model named and no listing offered, the launch must refuse and name
	// the step, not front a session that never picked a model.
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
	swap(t, &profileDirs, dir)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
	cache := filepath.Join(dir, ".adapter-cache", hashHex(gw.URL)[:16]+".json")
	os.WriteFile(cache, []byte(`{"endpoint":"`+gw.URL+`","anthropic_path":"/v1/messages","thinking_probe":2,`+
		`"rows":[{"model":"delta-1","dialect":"anthropic","note":"","cap":null,"nothink":false,"id_recycle":false,"status":200}]}`), 0o600)
	served := false
	swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
		served = true
		return 0
	})
	stdio := captureStdio(t)
	var status int
	exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto"}) })
	if served {
		t.Fatal("a warm cache fronted a session with no model chosen")
	}
	if status != 1 {
		t.Fatalf("Main = %d, want 1", status)
	}
	out := stdio()
	if !strings.Contains(out, "EXIT=") || !strings.Contains(out, "offers no model list (HTTP 404)") {
		t.Fatalf("the refusal must say why in plain words, got: %s", out)
	}
	if !strings.Contains(out, "ccmorph set demo model <model-id>") {
		t.Fatalf("the refusal must name the step, got: %s", out)
	}
}

// refusingTransport is the issue's stand-in gateway as an HTTP transport: it
// answers the model list (HTTP 200) but refuses every /v1/messages request with
// the given status and body, and answers every other message path with the 404
// of a route it does not implement. Swapped in as the probe client, the
// whole launch path runs for real over it with no socket.
type refusingTransport struct {
	status int
	body   string
	calls  []string
}

func (f *refusingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	code, body := 200, `{"data":[{"id":"eta-opus-1","object":"model"}]}`
	if r.Method == "POST" {
		if r.URL.Path == "/v1/messages" {
			code, body = f.status, f.body
		} else {
			code, body = 404, `{"error":"no route"}`
		}
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}

// refuseMessages stands the refusing gateway up for the test and guards the
// launch: a refused message must never front a session.
func refuseMessages(t *testing.T, status int, body string) *refusingTransport {
	t.Helper()
	gw := &refusingTransport{status: status, body: body}
	swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: gw} })
	swap(t, &frontDirectlyFn, func(_ *adapterRun, _ *cliArgs, _, _, _ string, _ []Row, _ map[string]string, _ bool, _ map[string]any) int {
		panic("a refused message must not front a session")
	})
	return gw
}

func TestARefusedMessageEndsTheLaunchWithItsStatusAndText(t *testing.T) { // issue #375
	// The issue's three stand-ins: a gateway that lists its models (HTTP 200)
	// but refuses every message — an empty balance, a rate limit, a broken
	// upstream. The refusal is the launch's true cause: it must reach the
	// ready-file reader with the status and the gateway's own words, never as
	// an adapter death, and one refused answer must be enough to end it. The
	// launcher passes a REFUSED line through untouched, so the repair its
	// siblings carry has to be on this line too (#448): a balance or a rate
	// limit is the provider's own account and names the endpoint this profile
	// reaches, and any other refusal is the gateway's own failure, where
	// doctor is the one command that checks the route.
	for _, standIn := range []struct {
		name        string
		status      int
		body        string
		explanation string
		repair      string
	}{
		{"eta-billing", 402,
			`{"type":"error","error":{"type":"billing_error","message":"Insufficient balance: top up your account to continue"}}`,
			"Insufficient balance: top up your account to continue",
			"top up the provider account, then retry; or change the route: ccmorph config demo"},
		{"theta-rate-limit", 429,
			`{"type":"error","error":{"type":"rate_limit_error","message":"Rate limit reached: 3 requests per minute"}}`,
			"Rate limit reached: 3 requests per minute",
			"wait for the provider's rate limit to reset, then retry; or change the route: ccmorph config demo"},
		{"eps-server-error", 500,
			`{"error":{"message":"mock gateway exploded"}}`,
			"mock gateway exploded",
			"retry, or check the route: ccmorph doctor demo"},
	} {
		t.Run(standIn.name, func(t *testing.T) {
			dir := t.TempDir()
			os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
			swap(t, &profileDirs, dir)
			stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://standin"})
			gw := refuseMessages(t, standIn.status, standIn.body)
			stdio := captureStdio(t)
			var status int
			exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto", "--model", "eta-opus-1"}) })
			if status != 1 {
				t.Fatalf("Main = %d, want 1 (a refused message must not start a session)", status)
			}
			out := stdio()
			for _, want := range []string{"EXIT=", fmt.Sprintf("HTTP %d", standIn.status), standIn.explanation, standIn.repair} {
				if !strings.Contains(out, want) {
					t.Errorf("the refusal must say %q, got: %s", want, out)
				}
			}
			// Not an adapter problem, and not a different error than the one the
			// gateway answered: the old wording called the model unusable and
			// carried the 404 of a path the stand-in does not implement.
			for _, stale := range []string{"unusable", "no route", "exited before readiness"} {
				if strings.Contains(out, stale) {
					t.Errorf("the refusal must not say %q, got: %s", stale, out)
				}
			}
			// One refused answer ends the launch: the remaining dialect probes
			// would ask the same gateway the same refused question.
			if want := []string{"GET /v1/models", "POST /v1/messages"}; !slices.Equal(gw.calls, want) {
				t.Errorf("the gateway was asked %v, want exactly %v", gw.calls, want)
			}
		})
	}
}

func TestARefusedMessageIsNotSettledAgainstTheNextLaunch(t *testing.T) { // issue #375
	// A refusal the gateway answered is account or gateway state, not a
	// property of the model: no launch may cache it as settled knowledge, or
	// the next one would die on the stale verdict instead of reporting the
	// gateway's fresh answer.
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".adapter-cache"), 0o755)
	swap(t, &profileDirs, dir)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://standin"})
	refuseMessages(t, 402, `{"error":{"message":"Insufficient balance: top up your account to continue"}}`)
	for launch := 1; launch <= 2; launch++ {
		stdio := captureStdio(t)
		var status int
		exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto", "--model", "eta-opus-1"}) })
		out := stdio()
		if status != 1 || !strings.Contains(out, "EXIT=") || !strings.Contains(out, "HTTP 402") ||
			!strings.Contains(out, "Insufficient balance: top up your account to continue") ||
			!strings.Contains(out, "or change the route: ccmorph config demo") {
			t.Fatalf("launch %d: the refusal must reach the reader with its status, text and repair (status %d): %s", launch, status, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".adapter-cache", hashHex("https://standin")[:16]+".json")); !os.IsNotExist(err) {
		t.Fatalf("a refused message must not be cached as settled knowledge: %v", err)
	}
}

func TestALegacyCachedRefusalIsReaskedNotServed(t *testing.T) { // issue #375
	// A version before the fix settled a refused message as a cached unusable
	// verdict — and the row it actually wrote carried the LAST probe's 404 and
	// its "no route" note, with status 404, because the refusal's own 402 was
	// overwritten by the later probes. The cache must not stand between the
	// person and the gateway's fresh answer.
	dir := t.TempDir()
	cache := filepath.Join(dir, ".adapter-cache", hashHex("https://standin")[:16]+".json")
	os.MkdirAll(filepath.Dir(cache), 0o755)
	writeCacheJSON(t, cache, map[string]any{"endpoint": "https://standin", "anthropic_path": "/v1/messages",
		"thinking_probe": thinkingProbeVersion,
		"rows": []any{rowJSON(Row{Model: "eta-opus-1", Dialect: "unusable",
			Note: `{"error":"no route"}`, Status: 404})}})
	swap(t, &profileDirs, dir)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://standin"})
	gw := refuseMessages(t, 402, `{"error":{"message":"Insufficient balance: top up your account to continue"}}`)
	stdio := captureStdio(t)
	var status int
	exits(t, func(run *adapterRun) { status = run.runMain([]string{"demo", "--auto", "--model", "eta-opus-1"}) })
	out := stdio()
	if status != 1 || !strings.Contains(out, "EXIT=") || !strings.Contains(out, "HTTP 402") ||
		!strings.Contains(out, "Insufficient balance: top up your account to continue") {
		t.Fatalf("the fresh refusal must reach the reader (status %d): %s", status, out)
	}
	if strings.Contains(out, "cached as unusable") || strings.Contains(out, "no route") {
		t.Fatalf("a cached refusal must not be served as knowledge: %s", out)
	}
	if want := []string{"GET /v1/models", "POST /v1/messages"}; !slices.Equal(gw.calls, want) {
		t.Errorf("the gateway was asked %v, want exactly %v", gw.calls, want)
	}
}

// chatOnlyTransport is a chat-only gateway as an HTTP transport: it lists its
// models, answers the Messages API with a 501 that says to use chat
// completions, has no /v1/responses route, and serves /v1/chat/completions.
type chatOnlyTransport struct{ calls []string }

func (f *chatOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	code, body := 200, `{"data":[{"id":"chat-only-1","object":"model"}]}`
	if r.Method == "POST" {
		switch r.URL.Path {
		case "/v1/messages":
			code, body = 501, `{"error":{"message":"Messages API not implemented; use chat completions"}}`
		case "/v1/responses":
			code, body = 404, `{"error":"no route"}`
		case "/v1/chat/completions":
			code, body = 200, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}]}`
		}
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}

func TestAnUnimplementedPathIsNotARefusalOfEveryDialect(t *testing.T) { // issue #375
	// The merge gate's finding: a 501 answers "this gateway does not implement
	// that operation" — a property of the path, not a refusal of the model. A
	// chat-only gateway must classify through its working dialect instead of
	// dying on the Messages API's 501 (INTENT: any provider's model can run).
	gw := &chatOnlyTransport{}
	swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: gw} })
	dir := t.TempDir()
	rows, err := classify("https://standin", "k", filepath.Join(dir, "cache.json"), "chat-only-1", true)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if len(rows) != 1 || rows[0].Model != "chat-only-1" || rows[0].Dialect != "chat" {
		t.Fatalf("rows %v, want chat-only-1 speaking chat", rows)
	}
	// The sweep walked past the 501 to the working dialect.
	if want := []string{"GET /v1/models", "POST /v1/messages", "POST /v1/responses",
		"POST /v1/chat/completions"}; !slices.Equal(gw.calls, want) {
		t.Errorf("the gateway was asked %v, want %v", gw.calls, want)
	}
}

func TestOnlyTheDirectRouteRetriesInTheShim(t *testing.T) { // test_only_the_direct_route_retries_in_the_shim
	// The in-process shim takes the same Options: the direct route retries transport.
	opts, _ := spawnedDirect(t, map[string]string{"CCMORPH_USER_AGENT": "ua/{version}"}, false)
	if !opts.RetryTransport {
		t.Fatalf("direct route shim options lack RetryTransport: %+v", opts)
	}
}

func TestDirectRouteHandsProfileKeysToTheShimEnv(t *testing.T) { // test_the_direct_route_hands_profile_keys_to_the_shim_env
	extras := map[string]string{"CCMORPH_USER_AGENT": "ua/{version}"}
	// The identifier opt-in is a plain bool on the direct route (#480): on,
	// the shim re-identifies the device; off, it forwards the client's
	// metadata as sent. Every assertion runs for both values: a regression
	// that dropped the extras only while the opt-in is off must fail here
	// too, not just for the last invocation.
	for _, randomDeviceID := range []bool{false, true} {
		opts, env := spawnedDirect(t, extras, randomDeviceID)
		if opts.RandomDeviceID != randomDeviceID {
			t.Errorf("opt-in %v: shim RandomDeviceID = %v", randomDeviceID, opts.RandomDeviceID)
		}
		if env["CCMORPH_USER_AGENT"] != "ua/{version}" {
			t.Errorf("opt-in %v: shim env lacks CCMORPH_USER_AGENT=ua/{version}: %v", randomDeviceID, env)
		}
		if !strings.Contains(env["CCMORPH_MODEL_ROUTE"], `"models_url":"https://gateway/v1/models"`) {
			t.Errorf("opt-in %v: route lacks the gateway's model list: %v", randomDeviceID, env["CCMORPH_MODEL_ROUTE"])
		}
	}
}

func TestDirectRouteReadinessNeedsNoModelList(t *testing.T) { // issue #357
	// A gateway whose /v1/models answers 404 still fronts directly: readiness
	// asks the shim itself and never the gateway's model list, so the wait
	// sends the gateway nothing and cannot spin on an answer that never comes.
	swap(t, &readyTimeout, 2*time.Second) // the refusal path must fail fast, not in 90s
	done := make(chan struct{})
	var once sync.Once
	shut := func() { once.Do(func() { close(done) }) }
	swap(t, &freePortFn, func() (int, error) { return 45999, nil })
	swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
		return &proc{done: done, stop: shut}, nil // a shim that stays up until told
	})
	swap(t, &servingFn, func(port int, key string) bool {
		t.Error("readiness asked the gateway's model list (a relayed GET /v1/models)")
		return false
	})
	probes := 0
	swap(t, &answeredFn, func(port int) bool { probes++; shut(); return true })
	stdio := captureStdio(t)
	code, did := exits(t, func(run *adapterRun) {
		run.frontDirectly(&cliArgs{profile: "demo", reserved: -1}, "https://gateway", "k", "id",
			[]Row{row("anthropic")}, map[string]string{"CCMORPH_USER_AGENT": "ua/{version}"}, false, nil)
	})
	if !did || code != 1 { // the fake shim's exit must be what stops the loop
		t.Fatalf("frontDirectly = (%d, exited=%v); the fake shim's exit must end it", code, did)
	}
	if out := stdio(); !strings.Contains(out, "PORT=45999") {
		t.Fatalf("no PORT= line for a gateway without a model list; stdio:\n%s", out)
	}
	if probes != 1 {
		t.Errorf("readiness probed %d time(s); the first answer must end the wait", probes)
	}
}

// spawnedDirect records the options and env frontDirectly would start the shim
// with, then abandons it.
func spawnedDirect(t *testing.T, extras map[string]string, randomDeviceID bool) (shim.Options, map[string]string) {
	t.Helper()
	var gotOpts shim.Options
	var gotEnv map[string]string
	swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
		gotOpts, gotEnv = o, env
		return nil, fmt.Errorf("abandoned")
	})
	swap(t, &freePortFn, func() (int, error) { return 45999, nil })
	exits(t, func(run *adapterRun) {
		run.frontDirectly(&cliArgs{profile: "demo", reserved: -1}, "https://gateway", "k", "id", []Row{row("anthropic")}, extras, randomDeviceID, nil)
	})
	if gotEnv == nil {
		t.Fatal("the shim was never started")
	}
	return gotOpts, gotEnv
}

// --- #480: the shim launch ritual, spelled once for both paths -------------------

// The ritual frontDirectly and serve duplicated block for block is one
// definition each now (#480); pinned at the helpers' own seams so the two
// paths cannot drift apart again.
func TestShimEnvAssemblesRouteQuirksAndInbound(t *testing.T) {
	route := map[string]any{"profile": "demo", "models": []string{"m"}}
	env := shimEnv(route, map[string]string{"CCMORPH_USER_AGENT": "ua/{version}"},
		"tok", "k")
	if got := env["CCMORPH_MODEL_ROUTE"]; !strings.Contains(got, `"profile":"demo"`) || !strings.Contains(got, `"models":["m"]`) {
		t.Errorf("the route did not reach the env as JSON: %s", got)
	}
	if env["CCMORPH_USER_AGENT"] != "ua/{version}" {
		t.Error("the profile's quirks were not folded over the route")
	}
	if inbound := env["CCMORPH_INBOUND"]; !strings.Contains(inbound, hashHex("tok")) || !strings.Contains(inbound, `"key":"k"`) {
		t.Errorf("a minted token must swap in the endpoint key: %s", inbound)
	}
	if _, ok := shimEnv(route, nil, "", "k")["CCMORPH_INBOUND"]; ok {
		t.Error("no token minted, yet CCMORPH_INBOUND appeared")
	}
}

func TestWaitReadyEndsOnTheProbeTheChildOrTheDeadline(t *testing.T) {
	// An answer on the first probe ends the wait: no failure, no shutdown.
	probes := 0
	waitReady(context.Background(), &cliArgs{}, func(int) { t.Error("an answered endpoint must not shut the launch down") },
		&proc{}, func() bool { probes++; return true },
		func(bool) { t.Error("an answered endpoint is not a failure") })
	if probes != 1 {
		t.Fatalf("the probe ran %d time(s); the first answer must end the wait", probes)
	}

	// A dead child is reported as such and ends the launch non-zero, before
	// the probe can vouch for a listener that may not be our own.
	dead := make(chan struct{})
	close(dead)
	var reported = true
	code, did := exits(t, func(run *adapterRun) {
		waitReady(context.Background(), &cliArgs{}, run.exit, &proc{done: dead},
			func() bool { t.Error("the probe ran after the child had exited"); return true },
			func(exited bool) { reported = exited })
	})
	if !did || code != 1 || !reported {
		t.Fatalf("a dead child must be reported and exit 1: exit %d, exited %v, reported %v", code, did, reported)
	}

	// A deadline that passes without an answer is a failure too: never a
	// launch that pretends to be healthy.
	swap(t, &readyTimeout, time.Duration(0)) // the deadline is born passed; no clock is waited on
	reported = true
	code, did = exits(t, func(run *adapterRun) {
		waitReady(context.Background(), &cliArgs{}, run.exit, &proc{},
			func() bool { return false },
			func(exited bool) { reported = exited })
	})
	if !did || code != 1 || reported {
		t.Fatalf("a passed deadline must be reported as a timeout and exit 1: exit %d, exited %v, reported %v", code, did, reported)
	}
}

func TestPrintContractPrintsOnlyAMintedTokenThenThePort(t *testing.T) {
	minted := "tok"
	for _, tc := range []struct {
		name string
		a    *cliArgs
		want string
	}{
		{"a minted token", &cliArgs{inboundToken: true, token: minted}, "TOKEN=" + minted + "\nPORT=45999\n"},
		{"a file token", &cliArgs{token: minted}, "PORT=45999\n"},
		{"no token", &cliArgs{}, "PORT=45999\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdio := captureStdio(t)
			printContract(tc.a, 45999)
			if got := stdio(); got != tc.want {
				t.Fatalf("contract = %q, want %q", got, tc.want)
			}
		})
	}
}

// One function owns the ritual's order (#480): arm the shutdown, run the
// route's earlier wait, start the shim with the env this route builds, wait
// for it, print the contract, then supervise it. The two paths pass different
// shimLaunch values and nothing else; this pin runs one and reads the order,
// the env that reached the process, and the contract that followed readiness.
func TestLaunchShimOwnsTheOrderAndTheEnv(t *testing.T) {
	var steps []string
	port := 45999
	a := &cliArgs{profile: "demo", reserved: -1, port: &port, token: "tok", inboundToken: true}
	done := make(chan struct{})
	shimProc := &proc{done: done}
	var startedOpts shim.Options
	var startedEnv map[string]string
	swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
		steps = append(steps, "start")
		startedOpts, startedEnv = o, env
		return shimProc, nil
	})
	stdio := captureStdio(t)
	var shimSlot atomic.Pointer[proc]
	code, did := exits(t, func(run *adapterRun) {
		run.launchShim(a, shimLaunch{
			opts:   shim.Options{Port: port},
			route:  map[string]any{"profile": "demo"},
			extras: map[string]string{"CCMORPH_USER_AGENT": "ua"},
			key:    "k",
			shutdown: func(status int) {
				steps = append(steps, "shutdown")
				run.exit(status)
			},
			shim:   &shimSlot,
			before: func() { steps = append(steps, "before") },
			probe: func() bool {
				steps = append(steps, "probe")
				close(done) // a shim that dies the moment it is pronounced ready
				return true
			},
			fail:       func(*proc, bool) { t.Error("an answered endpoint is not a failure") },
			interposed: "shim interposed (test)",
			serving:    "serving test",
		})
	})
	if !did || code != 1 {
		t.Fatalf("launchShim = (%d, exited=%v); a dead shim must end the launch non-zero", code, did)
	}
	if want := []string{"before", "start", "probe", "shutdown"}; !slices.Equal(steps, want) {
		t.Fatalf("ritual order = %v, want %v", steps, want)
	}
	if startedEnv == nil {
		t.Fatal("the shim was never started")
	}
	if startedOpts.Port != port {
		t.Errorf("shim started with port %d, want %d", startedOpts.Port, port)
	}
	for k, want := range map[string]string{
		"CCMORPH_MODEL_ROUTE": `{"profile":"demo"}`,
		"CCMORPH_USER_AGENT":  "ua",
	} {
		if startedEnv[k] != want {
			t.Errorf("the shim env %s = %q, want %q", k, startedEnv[k], want)
		}
	}
	if _, ok := startedEnv["CCMORPH_INBOUND"]; !ok {
		t.Error("the shim env lacks CCMORPH_INBOUND")
	}
	if shimSlot.Load() != shimProc {
		t.Error("the started shim was not handed to the caller's shutdown")
	}
	wantContract := "TOKEN=" + a.token + "\nPORT=" + strconv.Itoa(port) + "\n"
	if out := stdio(); !strings.Contains(out, wantContract) {
		t.Errorf("the contract did not follow readiness in the one ritual: %q", out)
	}
}

// --- ports of the white-box tests in tests/adapter_test.py -----------------------

func TestCredentialIsNeverForwardedAcrossARedirect(t *testing.T) { // test_credential_is_never_forwarded_across_a_redirect
	var mu sync.Mutex
	var seen []http.Header
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		jsonReply(w, map[string]any{"data": []any{}})
	}))
	defer sink.Close()
	// A different port is a different origin; "localhost" also makes the host differ.
	target := "http://localhost:" + sink.URL[strings.LastIndex(sink.URL, ":")+1:] + "/v1/models"
	bounce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, target, http.StatusTemporaryRedirect) // 307 preserves method and body
	}))
	defer bounce.Close()

	if _, _, err := inventoryListing(context.Background(), bounce.URL, "SECRET-KEY", nil); err == nil {
		t.Error("a cross-origin redirect was followed")
	}
	// A refused redirect reads as a transport error: indeterminate, never cached.
	status, _ := defaultProber().postImpl(context.Background(), bounce.URL+"/v1/messages", map[string]any{}, map[string]string{"x-api-key": "SECRET-KEY"})
	if status != 0 || !indeterminate(status) {
		t.Errorf("status %d", status)
	}
	if postJSONContext(context.Background(), bounce.URL+"/v1/messages", map[string]any{}, map[string]string{"x-api-key": "SECRET-KEY"}) != nil {
		t.Error("postJSON followed the redirect")
	}
	mu.Lock()
	if len(seen) != 0 {
		t.Fatalf("a credential-bearing request reached another origin: %v", seen)
	}
	mu.Unlock()

	// A same-origin redirect is still followed.
	same := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			http.Redirect(w, r, "/moved", http.StatusFound)
			return
		}
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "same-origin-ok"}}})
	}))
	defer same.Close()
	if _, ids, err := inventoryListing(context.Background(), same.URL, "k", nil); err != nil || !reflect.DeepEqual(ids, []string{"same-origin-ok"}) {
		t.Fatalf("same-origin redirect: %v %v", ids, err)
	}
}

func TestStopProcessesWaitsThenKillsAStubbornChild(t *testing.T) { // test_shutdown_waits_then_kills_a_stubborn_child
	// stopProcesses's bounded contract: TERM every live process, wait each its
	// own grace, SIGKILL the survivors (GH-880). No real child is asked to run
	// between its TERM and its KILL, since a loaded scheduler can outrun any
	// window the test gives it. Each ask is witnessed where it cannot be late:
	//   - the kernel records the TERM sent to the stubborn child, which ignores
	//     it: Linux in the child's pending set (it is born with TERM blocked, so
	//     the signal waits there until its KILL), macOS as a NOTE_SIGNAL event
	//     on an EVFILT_PROC kqueue attached to the child. recA follows it in the
	//     same stop: stopProcesses asks recA after the stubborn child and before
	//     any grace starts, and recA reads the record then;
	//   - recA and recB, in-process procs, log inside stopProcesses's own
	//     goroutine which of terminate and kill reached them, and when;
	//   - the stubborn child must die by SIGKILL;
	//   - the obedient child keeps TERM's default disposition, so the kernel
	//     records SIGTERM as its death when the TERM is sent.
	grace := 400 * time.Millisecond
	swap(t, &stopGrace, grace)
	ready := filepath.Join(t.TempDir(), "ready")
	stubborn, err := startStubborn(exec.Command("sh", "-c", fmt.Sprintf(`trap '' TERM; : > %s; exec sleep 60`, ready)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killIfLive(stubborn) })
	obedient, err := start(exec.Command("sh", "-c", "exec sleep 30"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killIfLive(obedient) })
	// The ready file is written after the trap installs: setting SIG_IGN
	// drops a TERM already pending, so a TERM that raced the trap would leave
	// no record. This times the child starting, never the stop.
	booted := false
	for i := 0; i < 500 && !booted; i++ {
		if _, err := os.Stat(ready); err == nil {
			booted = true
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !booted {
		t.Fatal("the stubborn child never installed its trap")
	}
	watch, err := watchChildSignals(stubborn.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watch.close)
	if sigRecordSupported {
		if sigBlockSupported {
			if blocked, err := watch.blocked(); err != nil || blocked&sigBit(syscall.SIGTERM) == 0 {
				t.Fatalf("the stubborn child was not born with SIGTERM blocked: SigBlk %#x, %v", blocked, err)
			}
		}
		if pending, err := watch.pending(); err != nil || pending&sigBit(syscall.SIGTERM) != 0 {
			t.Fatalf("the stubborn child holds a SIGTERM before the stop: pending %#x, %v", pending, err)
		}
	}

	recA, callsA := recordingProc(watch)
	began := time.Now()
	stopProcesses(stubborn, recA)
	if time.Since(began) < grace {
		t.Error("SIGKILL came before the grace period ended")
	}
	checkAskedThenKilled(t, *callsA, grace)
	checkHeldTERM(t, *callsA)
	if !stubborn.exited() {
		t.Fatal("the stubborn child outlived stopProcesses")
	}
	if !diedBy(stubborn, syscall.SIGKILL) {
		t.Errorf("the stubborn child was not escalated to SIGKILL: %v", stubborn.cmd.ProcessState)
	}

	recB, callsB := recordingProc(nil)
	stopProcesses(recB, obedient)
	checkAskedThenKilled(t, *callsB, grace)
	if !obedient.exited() {
		t.Fatal("the obedient child outlived stopProcesses")
	}
	if !diedBy(obedient, syscall.SIGTERM) {
		t.Errorf("the child was never asked to terminate first: %v", obedient.cmd.ProcessState)
	}
}

func TestStopProcessesOverlapsGraceAcrossStubbornChildren(t *testing.T) {
	grace := 150 * time.Millisecond
	swap(t, &stopGrace, grace)

	procs := make([]*proc, 4)
	logs := make([]*[]stopCall, 4)
	for i := range procs {
		procs[i], logs[i] = recordingProc(nil)
	}
	began := time.Now()
	stopProcesses(procs...)
	elapsed := time.Since(began)

	for i, calls := range logs {
		checkAskedThenKilled(t, *calls, grace)
		if !procs[i].exited() {
			t.Fatalf("proc %d outlived stopProcesses", i)
		}
	}
	// Serial waits across 4 stubborn procs would take >= 4*grace (600ms);
	// overlapping per-process deadlines finish in ~1*grace.
	if elapsed >= 3*grace {
		t.Fatalf("stopProcesses waited serially (%v for 4 procs with %v grace)", elapsed, grace)
	}
}

// stopCall is one call stopProcesses made on a recordingProc.
type stopCall struct {
	method  string // "terminate", "kill" or "unknown"
	at      time.Time
	pending uint64 // at a terminate: the watched child's pending signals
	err     error  // reading them failed
}

func (c stopCall) String() string { return c.method }

// recordingProc is an in-process proc (cmd nil) that ignores the TERM ask and
// ends only at the kill. proc.terminate and proc.kill both call stop for such a
// proc, so stop reads its own call stack to log which method asked, and when.
// The log is written inside stopProcesses's own goroutine: no scheduler can
// make it late. With a watch, each terminate also reads the watched child's
// kernel signal record.
func recordingProc(watch *sigWatch) (*proc, *[]stopCall) {
	calls := &[]stopCall{}
	p := &proc{done: make(chan struct{})}
	p.stop = func() {
		method := "unknown"
		pcs := make([]uintptr, 16)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
		for {
			f, more := frames.Next()
			if strings.HasSuffix(f.Function, ".(*proc).terminate") {
				method = "terminate"
				break
			}
			if strings.HasSuffix(f.Function, ".(*proc).kill") {
				method = "kill"
				break
			}
			if !more {
				break
			}
		}
		c := stopCall{method: method, at: time.Now()}
		if watch != nil && method == "terminate" && sigRecordSupported {
			c.pending, c.err = watch.pending()
		}
		*calls = append(*calls, c)
		if method == "kill" && !p.exited() {
			close(p.done)
		}
	}
	return p, calls
}

// checkAskedThenKilled requires a recordingProc's log to be exactly one
// terminate, then one kill at least grace later.
func checkAskedThenKilled(t *testing.T, calls []stopCall, grace time.Duration) {
	t.Helper()
	if len(calls) == 0 || calls[0].method != "terminate" {
		t.Errorf("the child was never asked to terminate first: stop calls %v", calls)
		return
	}
	if len(calls) != 2 || calls[1].method != "kill" {
		t.Errorf("the stubborn child was not killed once after the ask: stop calls %v", calls)
		return
	}
	if gap := calls[1].at.Sub(calls[0].at); gap < grace {
		t.Errorf("SIGKILL came before the grace period ended: %v after the ask, grace %v", gap, grace)
	}
}

// checkHeldTERM requires the signal record a recordingProc read at its
// terminate (after the stubborn child's own ask, before any grace or kill)
// to hold SIGTERM: the kernel's record that the stubborn child was asked.
func checkHeldTERM(t *testing.T, calls []stopCall) {
	t.Helper()
	if !sigRecordSupported {
		t.Logf("%s records no signal ask for another process: the stubborn child's TERM is checked on Linux and macOS only", runtime.GOOS)
		return
	}
	if len(calls) == 0 || calls[0].method != "terminate" {
		return // checkAskedThenKilled names it
	}
	if calls[0].err != nil {
		t.Errorf("reading the stubborn child's pending signals: %v", calls[0].err)
		return
	}
	if calls[0].pending&sigBit(syscall.SIGTERM) == 0 {
		t.Errorf("the stubborn child was never asked to terminate first: its pending signals %#x hold no SIGTERM", calls[0].pending)
	}
}

// sigBit is sig's bit in a kernel signal set.
func sigBit(sig syscall.Signal) uint64 { return 1 << (sig - 1) }

// killIfLive SIGKILLs and reaps a child a failed test left running.
func killIfLive(p *proc) {
	if p != nil && !p.exited() {
		p.kill()
		<-p.done
	}
}

// diedBy reports whether a stopped child the test ran was killed by the
// given signal, the kernel's own record of which ask reached it first.
func diedBy(p *proc, sig syscall.Signal) bool {
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == sig
}

func TestTetherWatchesEveryChildOfOneAdapter(t *testing.T) { // test_sigkilled_adapter_does_not_leak_its_children
	// One tether per adapter (#29): the first child starts it with the state
	// dir, and every later child arrives as one more pid on the same stdin.
	// Two starts here would mean two processes watching one adapter, the
	// per-child cost this test exists to keep down.
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-tether")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+
		"printf '%s\\n' \"$*\" >> \"$TETHER_OUT.argv\"\n"+
		"cat >> \"$TETHER_OUT.stdin\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TETHER_OUT", filepath.Join(dir, "out"))
	tetherMu.Lock()
	prev := tetherIn
	tetherIn = nil
	tetherMu.Unlock()
	t.Cleanup(func() {
		tetherMu.Lock()
		if tetherIn != nil {
			tetherIn.Close()
		}
		tetherIn = prev
		tetherMu.Unlock()
	})

	var kids []*proc
	startSleep := func() *proc {
		p, err := start(exec.Command("sleep", "30"))
		if err != nil {
			t.Fatal(err)
		}
		kids = append(kids, p)
		return p
	}
	first, second := startSleep(), startSleep()
	t.Cleanup(func() {
		for _, p := range kids {
			if !p.exited() {
				p.kill()
			}
		}
	})
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	tetherImpl(script, first, state)
	tetherImpl(script, second, "")

	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, "out."+name))
		return string(b)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && strings.Count(read("stdin"), "\n") < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := strings.Split(strings.TrimSpace(read("argv")), "\n"); len(got) != 1 {
		t.Fatalf("one tether per adapter: started %d: %q", len(got), read("argv"))
	} else if want := fmt.Sprintf("tether %d %s", os.Getpid(), state); got[0] != want {
		t.Fatalf("tether argv %q, want %q", got[0], want)
	}
	var want []string
	for _, p := range kids {
		pid := p.cmd.Process.Pid
		line := strconv.Itoa(pid)
		if started, ok := pidstate.StartToken(pid); ok && started != "" {
			line += " " + started
		}
		want = append(want, line)
	}
	if got := strings.Split(strings.TrimSuffix(read("stdin"), "\n"), "\n"); !slices.Equal(got, want) {
		t.Fatalf("tether registrations = %q, want %q", got, want)
	}
}

func TestProfileEnvRunsThePackagedCommand(t *testing.T) { // test_profile_env_sources_the_packaged_ccmorph_script
	var argv []string
	var path string
	swap(t, &runCommandContext, func(_ context.Context, _ time.Duration, cmd *exec.Cmd) (string, string, int) {
		path, argv = cmd.Path, cmd.Args
		return "ANTHROPIC_API_KEY=k\n", "", 0
	})
	got := (&adapterRun{}).profileEnv(context.Background(), "p; nope")
	if !reflect.DeepEqual(got, map[string]string{"ANTHROPIC_API_KEY": "k"}) {
		t.Fatalf("env %v", got)
	}
	// The install's core, as the `ccmorph` command, with the profile one argument.
	if path != paths.Core() || !reflect.DeepEqual(argv, []string{"ccmorph", "_env", "p; nope"}) {
		t.Fatalf("path %q argv %q", path, argv)
	}
}

func TestEnsureConfigArmsDeadlineBeforeProfileEnv(t *testing.T) {
	stubProfile(t, nil)
	swap(t, &profileEnvFn, (*adapterRun).profileEnv)
	swap(t, &selectTimeout, 50*time.Millisecond)
	swap(t, &runCommandContext, func(ctx context.Context, limit time.Duration, cmd *exec.Cmd) (string, string, int) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > selectTimeout {
			t.Errorf("_env context deadline = %v (%v), want select deadline", deadline, ok)
			return "", "no select deadline", -1
		}
		<-ctx.Done()
		return "", "timed out", -1
	})
	output := captureStdio(t)
	if got := Main([]string{"demo", "--ensure-config", "unused"}); got != 1 {
		t.Fatalf("exit = %d, want deadline failure", got)
	}
	if got := output(); !strings.Contains(got, "selected model routing timed out") {
		t.Fatalf("adapter output = %q, want selected-model deadline message", got)
	}
}

func TestServingBypassesAmbientProxy(t *testing.T) { // ServingNoProxyTest.test_serving_bypasses_ambient_proxy
	proxy, hits := decoy(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") == "k" {
			return
		}
		w.WriteHeader(401)
	}))
	defer fixture.Close()
	t.Setenv("http_proxy", proxy)
	t.Setenv("HTTP_PROXY", proxy)
	port, _ := strconv.Atoi(fixture.URL[strings.LastIndex(fixture.URL, ":")+1:])
	if !serving(port, "k") || serving(port, "wrong") {
		t.Fatal("serving did not reflect the endpoint's answer")
	}
	if hits() != 0 {
		t.Fatal("serving went through the ambient proxy")
	}
}

// A 200 that parses is still not a listing when "data" is absent or not a
// JSON list — a proxy's error object on a 200, a wrapped reply whose data is
// an object — and the reader must say so instead of answering "serves
// nothing" (#695, the guard #558 added to util's reader four days before this
// one shipped). Only a real data list, empty or not, is the endpoint's answer.
func TestInventoryListingRejectsRepliesThatAreNotListings(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    bool
		wantIDs    []string
	}{
		{"absent data — proxy error object", `{"error":"upstream down"}`, true, nil},
		{"object data — wrapped reply", `{"data":{"id":"m"}}`, true, nil},
		{"null data", `{"data":null}`, true, nil},
		{"string data", `{"data":"none"}`, true, nil},
		{"number data", `{"data":7}`, true, nil},
		{"empty list — the endpoint's own answer", `{"data":[]}`, false, []string{}},
		{"normal list", `{"data":[{"id":"m1"}]}`, false, []string{"m1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			data, ids, err := inventoryListing(context.Background(), srv.URL, "k", nil)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("reply %s read as a listing: data %v, ids %v, want an error", tc.body, data, ids)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(ids, tc.wantIDs) {
				t.Fatalf("reply %s: ids %v err %v, want %v with no error", tc.body, ids, err, tc.wantIDs)
			}
			if data == nil {
				t.Errorf("reply %s: data rows nil for a real list", tc.body)
			}
		})
	}
}

func inventoryFixture(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" {
			w.WriteHeader(401)
			return
		}
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m1"}}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestLoopbackInventoryBypassesAmbientProxy(t *testing.T) { // InventoryLoopbackNoProxyTest.test_loopback_inventory_bypasses_ambient_proxy
	proxy, hits := decoy(t)
	t.Setenv("http_proxy", proxy)
	t.Setenv("HTTP_PROXY", proxy)
	_, ids, err := inventoryListing(context.Background(), inventoryFixture(t), "k", loopback)
	if err != nil || !reflect.DeepEqual(ids, []string{"m1"}) || hits() != 0 {
		t.Fatalf("ids %v err %v proxy hits %d", ids, err, hits())
	}
}

func TestEnsureConfigPollBypassesAmbientProxy(t *testing.T) { // InventoryLoopbackNoProxyTest.test_ensure_config_poll_bypasses_ambient_proxy
	proxy, hits := decoy(t)
	t.Setenv("http_proxy", proxy)
	t.Setenv("HTTP_PROXY", proxy)
	translator := inventoryFixture(t)
	conf := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, conf, "old", 0o600)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m1", "supported_endpoints": []any{"/v1/messages"}}}})
	}))
	defer gw.Close()
	up, key := gw.URL, "k"
	cache := filepath.Join(t.TempDir(), "cache.json")
	port, _ := strconv.Atoi(translator[strings.LastIndex(translator, ":")+1:])
	identity := hashHex("[" + q(up) + ", " + q(key) + "]")
	a := &cliArgs{profile: "p", ensureConfig: conf, ensurePort: port, ensureIdentity: identity}
	if got := (&adapterRun{}).ensureConfig(context.Background(), a, "m1", up, key, identity, cache, "", map[string]string{}); got != 0 {
		t.Fatalf("ensureConfig = %d", got)
	}
	b, _ := os.ReadFile(conf)
	if string(b) == "old" {
		t.Fatalf("config not replaced: %q", b)
	}
	if cfg := decodeRenderedConfig(t, string(b)); cfg.Port != port {
		t.Fatalf("config port = %d, want %d: %q", cfg.Port, port, b)
	}
	if hits() != 0 {
		t.Fatal("the --ensure-config poll went through the ambient proxy")
	}
}

func TestLoopbackInventoryRefusesCrossOriginRedirect(t *testing.T) { // InventoryLoopbackNoProxyTest.test_loopback_inventory_refuses_cross_origin_redirect
	var mu sync.Mutex
	var hits []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Header.Get("x-api-key"))
		mu.Unlock()
		w.Write([]byte("{}"))
	}))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/models", http.StatusFound)
	}))
	defer redir.Close()
	if _, _, err := inventoryListing(context.Background(), redir.URL, "k", loopback); err == nil {
		t.Error("LOOPBACK followed a cross-origin redirect")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 0 {
		t.Fatalf("the key reached another origin: %v", hits)
	}
}

func TestTranslatorCommand(t *testing.T) {
	t.Run("defaults to self translator subcommand", func(t *testing.T) {
		t.Setenv("CCMORPH_TRANSLATOR", "")
		bin, args := translatorCommand("/tmp/config.json")
		if bin != selfPath() {
			t.Fatalf("bin = %q, want %q", bin, selfPath())
		}
		if want := []string{"translator", "-config", "/tmp/config.json"}; !slices.Equal(args, want) {
			t.Fatalf("args = %v, want %v", args, want)
		}
	})
	t.Run("CCMORPH_TRANSLATOR overrides binary path", func(t *testing.T) {
		stub := filepath.Join(t.TempDir(), "stub-translator")
		t.Setenv("CCMORPH_TRANSLATOR", stub)
		bin, args := translatorCommand("/tmp/config.json")
		if bin != stub {
			t.Fatalf("bin = %q, want %q", bin, stub)
		}
		if want := []string{"-config", "/tmp/config.json"}; !slices.Equal(args, want) {
			t.Fatalf("args = %v, want %v", args, want)
		}
	})
}

func TestTranslatorOverrideStartsStubWithConfigJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	seenArgs := filepath.Join(dir, "args")
	seenConf := filepath.Join(dir, "seen.json")
	seenDone := filepath.Join(dir, "done")
	stub := filepath.Join(dir, "stub-translator")
	writeFile(t, stub, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncp \"$2\" %q\n: > %q\nexec sleep 30\n", seenArgs, seenConf, seenDone), 0o755)
	t.Setenv("CCMORPH_TRANSLATOR", stub)
	swap(t, &servingFn, func(int, string) bool { return true })
	ports := 45980
	swap(t, &freePortFn, func() (int, error) { ports++; return ports, nil })
	var (
		gotEnv  map[string]string
		rawArgs []byte
		rawConf []byte
		readErr error
	)
	swap(t, &startShimFn, func(o shim.Options, env map[string]string) (*proc, error) {
		gotEnv = env
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(seenDone); err == nil {
				rawArgs, _ = os.ReadFile(seenArgs)
				rawConf, readErr = os.ReadFile(seenConf)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil, fmt.Errorf("abandoned")
	})
	rows := []Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-chat", Dialect: "chat", Status: 200},
	}
	captureStdio(t)
	exits(t, func(run *adapterRun) {
		run.serve(&cliArgs{profile: "demo", reserved: -1}, rows, "", "https://gateway", "k", "id", "",
			map[string]string{"CCMORPH_USER_AGENT": "ua/{version}"}, map[string]string{}, nil)
	})
	var argv []string
	if s := strings.TrimSpace(string(rawArgs)); s != "" {
		argv = strings.Split(s, "\n")
	}
	if len(argv) != 2 || argv[0] != "-config" || filepath.Base(argv[1]) != "config.json" {
		t.Fatalf("stub argv = %v, want [-config .../config.json]", argv)
	}
	if readErr != nil || len(rawConf) == 0 {
		t.Fatalf("stub did not capture config.json: %v", readErr)
	}
	cfg := decodeRenderedConfig(t, string(rawConf))
	if cfg.APIKey != "k" || cfg.Upstream != "https://gateway" || len(cfg.Models) != 2 {
		t.Fatalf("unexpected captured config: %+v", cfg)
	}
	if envText := strings.Join(kvs(gotEnv), "\n"); strings.Contains(envText, "CCMORPH_TRANSLATOR_CHAT_MODELS") {
		t.Fatalf("shim env still carries chat models file wiring: %s", envText)
	}
}

func TestEnsureConfigRollbackOnFailure(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, conf, `{"port":1}`+"\n", 0o600)
	writeFile(t, activeRowsFile(conf), `[{"model":"prev","dialect":"chat","status":200}]`, 0o600)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m-chat", "supported_endpoints": []any{"/v1/chat/completions"}}}})
	}))
	defer gw.Close()
	cache := filepath.Join(t.TempDir(), "cache.json")
	captureStdio(t)
	if code, did := exits(t, func(run *adapterRun) {
		run.ensureConfig(context.Background(), &cliArgs{ensureConfig: conf, ensurePort: 45999, ensureIdentity: "id"},
			"m-chat", gw.URL, "k", "id", cache, "", nil)
	}); !did || code != 1 {
		t.Fatalf("ensureConfig exited %d (exited %v), want 1", code, did)
	}
	if b, _ := os.ReadFile(conf); string(b) != "{\"port\":1}\n" {
		t.Fatalf("config %q, want previous config restored", b)
	}
	if b, _ := os.ReadFile(activeRowsFile(conf)); string(b) != `[{"model":"prev","dialect":"chat","status":200}]` {
		t.Fatalf("active rows %q, want previous sidecar restored", b)
	}
}

// --- Go-only checks of what the port had to reimplement --------------------------

func TestQMatchesPythonJSONDumps(t *testing.T) {
	got := q("a\"b\\c\n\té\U0001F600\x7f")
	want := "\"a\\\"b\\\\c\\n\\t\\u00e9\\ud83d\\ude00\\u007f\""
	if got != want {
		t.Errorf("q = %s, want %s", got, want)
	}
}

func TestRouteIdentityMatchesPython(t *testing.T) {
	// sha256(json.dumps(["http://x", "ké"])) -- the shim echoes this back, so
	// both implementations must produce the same bytes.
	if got, want := hashHex("["+q("http://x")+", "+q("k\u00e9")+"]"), hashHex("[\"http://x\", \"k\\u00e9\"]"); got != want {
		t.Errorf("identity %s != %s", got, want)
	}
}

// Ported from tests/product_defaults_test.py: the fixed defaults are constants, not tuning knobs.
func TestFixedDefaults(t *testing.T) {
	if lockWait != 120*time.Second || jobs != 8 {
		t.Fatalf("lockWait %v jobs %d", lockWait, jobs)
	}
}

// --- GH-47: the Go port's lost deadline, redaction and tool-id panic -----------

// captureStdio points os.Stdout and os.Stderr at one temp file; the returned
// func reads what either wrote so far.
func captureStdio(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdio-")
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	t.Cleanup(func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		f.Close()
	})
	return func() string {
		raw, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
}

func TestAutoLaunchWithoutModelIsBoundedBySelectDeadline(t *testing.T) {
	// The launcher always passes --auto and adds --model only for a picked model,
	// so both forms must fail fast like the Python's `required_model or args.auto`.
	if os.Getenv("CCMORPH_TEST_SELECT_DEADLINE") == "1" {
		stalled := make(chan struct{})
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-stalled
		}))
		defer func() { close(stalled); gw.Close() }()
		stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": gw.URL})
		swap(t, &profileDirs, os.Getenv("CCMORPH_TEST_PROFILE_DIR"))
		swap(t, &selectTimeout, 50*time.Millisecond)
		os.Exit(Main([]string{"demo", "--auto"}))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAutoLaunchWithoutModelIsBoundedBySelectDeadline$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_SELECT_DEADLINE=1",
		"CCMORPH_TEST_PROFILE_DIR="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("--auto without --model armed no select deadline: %s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("exit err %v, want exit 1 (output: %q)", err, out)
	}
	if text := string(out); !strings.Contains(text, "classifying") || !strings.Contains(text, "exceeded") {
		t.Fatalf("no deadline message on stderr: %q", text)
	}
}

func TestPrintConfigNeverPrintsTheProxyPassword(t *testing.T) {
	// Go's url.Parse refuses these passwords where Python's urlsplit took them;
	// the fallback must still cut the userinfo rather than echo the raw URL.
	// A space, '^', '%' or a brace inside the password is re-encoded inside the
	// authority, so the proxy is rendered and redaction must cut it to its host
	// (GH-65). A /, ? or # before the '@' is ambiguous -- the '@' may belong to
	// a path or query value -- so the resolver refuses to guess and the
	// translator gets no proxy-url; no part of the knob may print either way
	// (GH-580 review).
	// A digit or empty head before the first /?# reads as a port, so url.Parse
	// accepts the URL and the success path must not print the secret either.
	// The knob also carries a query token: redaction must drop it, and a key
	// that itself spells part of the proxy must not cut the spelling first.
	for name, c := range map[string]struct {
		secret   string
		rendered bool
	}{
		"caret": {"p^ss", true}, "percent": {"50%off", true}, "space": {"p ss", true},
		"digit-slash": {"12/ss", true}, "digit-question": {"12?ss", true}, "empty-head-slash": {"/ss", true},
		"slash": {"pa/ss", false}, "question": {"pa?ss", false}, "hash": {"pa#ss", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			swap(t, &probeClient, func() *http.Client {
				return &http.Client{Transport: bodyTransport(`{"data":[{"id":"m","supported_endpoints":["/v1/messages"]}]}`)}
			})
			stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://gateway",
				"CCMORPH_UPSTREAM_PROXY": "http://alice:" + c.secret + "@proxy:3128?token=qq"})
			swap(t, &profileDirs, t.TempDir())
			// Neutral state dir: t.TempDir() puts the subtest name in the path,
			// and a secret spelled "p^ss" must not be excused for that.
			state, err := os.MkdirTemp("", "ccmorph-print-config-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(state) })
			t.Setenv("TMPDIR", state)
			swap(t, &freePortFn, func() (int, error) { return 1234, nil })
			output := captureStdio(t)
			if got := Main([]string{"demo", "--auto", "--print-config"}); got != 0 {
				t.Fatalf("Main = %d", got)
			}
			text := output()
			if strings.Contains(text, c.secret) || strings.Contains(text, "alice") || strings.Contains(text, "token=qq") {
				t.Fatalf("--print-config printed the proxy credentials or its query: %q", text)
			}
			if c.rendered {
				if !strings.Contains(text, `"proxy_url": "http://proxy:3128"`) {
					t.Fatalf("proxy_url not redacted to its host: %q", text)
				}
				if !strings.Contains(text, `"api_key": "<redacted>"`) {
					t.Fatalf("api_key not redacted: %q", text)
				}
				return
			}
			if strings.Contains(text, "proxy_url") {
				t.Fatalf("an ambiguous '@' rendered proxy_url; the resolver leaves that call to the environment: %q", text)
			}
		})
	}
}

// GH-65: a password holding /, ? or # ends the authority inside the password,
// or leaves a digit or empty head that Go reads as a port. Whether url.Parse
// refuses the URL or accepts it, the output must carry no part of the userinfo:
// the host behind the last @, or <redacted> when nothing host-shaped survives.

func TestRecyclesToolIDsNonStringIDsAnswerFalse(t *testing.T) {
	// A tool_use id decoded as a JSON object or array is uncomparable with ==
	// and used to panic the classify goroutine; the probe's contract is that a
	// shaky reading answers false.
	for _, id := range []any{map[string]any{"k": "v"}, []any{1.0}} {
		t.Run(fmt.Sprintf("%T", id), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				jsonReply(w, map[string]any{"content": []any{
					map[string]any{"type": "tool_use", "id": id, "name": "probe_tool", "input": map[string]any{}},
				}})
			}))
			t.Cleanup(srv.Close)
			if defaultProber().recycles(context.Background(), srv.URL, "k", "m") {
				t.Fatal("a non-string tool id must answer false")
			}
		})
	}
}

// --- GH-592: --print-config against an unreachable profile proxy --------------

// deadProxyPW is the dead proxy's password in the GH-592 tests: no output may
// carry it.
const deadProxyPW = "pw592dead"

func TestPrintConfigPrintsDespiteAProbeFailure(t *testing.T) { // test_print_config_redacts_upstream_proxy_credentials, offline half (GH-592)
	// --print-config is the offline way to confirm masking (#47, #65, #139,
	// #164), so when the profile's proxy is not listening the probe failure is
	// a note, never a preemption of the print: exit 0, the redacted config on
	// stdout, the refused dial named on stderr.
	noAmbientProxy(t) // this machine's own exemptions would route past the dead proxy (GH-774)
	swap(t, &probeVia, nil)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "abc123", "ANTHROPIC_BASE_URL": "https://gateway",
		"CCMORPH_UPSTREAM_PROXY": "http://alice:" + deadProxyPW + "@127.0.0.1:8118"})
	dir := t.TempDir()
	cache := filepath.Join(dir, ".adapter-cache", hashHex("https://gateway")[:16]+".json")
	swap(t, &profileDirs, dir)
	t.Setenv("TMPDIR", t.TempDir())
	swap(t, &freePortFn, func() (int, error) { return 1234, nil })

	// Cold cache first: a fresh profile is the state GH-592 shipped for.
	// The redacted config still prints with proxy_url redacted to its host
	// and api_key redacted.
	output := captureStdio(t)
	var got int
	code, died := exits(t, func(run *adapterRun) { got = run.runMain([]string{"demo", "--print-config"}) })
	text := output()
	if died || got != 0 {
		t.Fatalf("the dead proxy preempted the cold print: died=%v code=%d exit=%d, output %q", died, code, got, text)
	}
	for _, want := range []string{`"api_key": "<redacted>"`, `"proxy_url": "http://127.0.0.1:8118"`,
		"compatibility probes failed", "dial tcp 127.0.0.1:8118: connect: connection refused", "0 cached model(s)"} {
		if !strings.Contains(text, want) {
			t.Errorf("cold --print-config output lacks %q: %q", want, text)
		}
	}
	for _, secret := range []string{"alice", deadProxyPW, "abc123"} {
		if strings.Contains(text, secret) {
			t.Errorf("cold --print-config leaked %q after a probe failure: %q", secret, text)
		}
	}

	// A cached row, as after a real first launch.
	os.MkdirAll(filepath.Dir(cache), 0o755)
	writeCacheJSON(t, cache, map[string]any{"endpoint": "https://gateway", "anthropic_path": "/v1/messages",
		"thinking_probe": thinkingProbeVersion, "rows": []any{rowJSON(row("anthropic"))}})
	output = captureStdio(t)
	code, died = exits(t, func(run *adapterRun) { got = run.runMain([]string{"demo", "--print-config"}) })
	text = output()
	if died || got != 0 {
		t.Fatalf("the dead proxy preempted the cached print: died=%v code=%d exit=%d, output %q", died, code, got, text)
	}
	for _, want := range []string{`"proxy_url": "http://127.0.0.1:8118"`, `"api_key": "<redacted>"`,
		"compatibility probes failed", "dial tcp 127.0.0.1:8118: connect: connection refused", "1 cached model(s)"} {
		if !strings.Contains(text, want) {
			t.Errorf("cached --print-config output lacks %q: %q", want, text)
		}
	}
	for _, secret := range []string{"alice", deadProxyPW, "abc123"} {
		if strings.Contains(text, secret) {
			t.Errorf("cached --print-config leaked %q after a probe failure: %q", secret, text)
		}
	}
}

func TestPrintConfigPrintsThroughADeadProfileProxy(t *testing.T) { // test_print_config_prints_through_a_dead_profile_proxy (GH-592)
	// No classify stub: the real probe dials the profile's proxy, where nothing
	// listens. --print-config prints with the failure named; a launch on the
	// same profile still dies on it, naming the same dial.
	noAmbientProxy(t) // a NO_PROXY from this machine exempts the gateway and the probe never dials the proxy (GH-774)
	swap(t, &probeVia, nil)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "abc123", "ANTHROPIC_BASE_URL": "http://gateway.invalid",
		"CCMORPH_UPSTREAM_PROXY": "http://alice:" + deadProxyPW + "@127.0.0.1:1/p?token=qq"})
	dir := t.TempDir()
	cache := filepath.Join(dir, ".adapter-cache", hashHex("http://gateway.invalid")[:16]+".json")
	swap(t, &profileDirs, dir)
	t.Setenv("TMPDIR", t.TempDir())
	swap(t, &freePortFn, func() (int, error) { return 1234, nil })

	// Cold cache first: a fresh profile with a dead proxy still prints its
	// redacted config, names the dial and exits 0.
	output := captureStdio(t)
	var got int
	code, died := exits(t, func(run *adapterRun) { got = run.runMain([]string{"demo", "--print-config"}) })
	text := output()
	if died || got != 0 {
		t.Fatalf("the dead proxy preempted the cold print: died=%v code=%d exit=%d, output %q", died, code, got, text)
	}
	for _, want := range []string{`"api_key": "<redacted>"`, `"proxy_url": "http://127.0.0.1:1/p"`,
		"compatibility probes failed", "proxyconnect tcp: dial tcp 127.0.0.1:1", "0 cached model(s)"} {
		if !strings.Contains(text, want) {
			t.Errorf("cold --print-config output lacks %q: %q", want, text)
		}
	}
	for _, secret := range []string{"alice", deadProxyPW, "token=qq", "abc123"} {
		if strings.Contains(text, secret) {
			t.Errorf("cold --print-config leaked %q through a dead proxy: %q", secret, text)
		}
	}

	// With a cached row, as after a real first launch.
	os.MkdirAll(filepath.Dir(cache), 0o755)
	writeCacheJSON(t, cache, map[string]any{"endpoint": "http://gateway.invalid", "anthropic_path": "/v1/messages",
		"thinking_probe": thinkingProbeVersion, "rows": []any{rowJSON(row("anthropic"))}})
	output = captureStdio(t)
	code, died = exits(t, func(run *adapterRun) { got = run.runMain([]string{"demo", "--print-config"}) })
	text = output()
	if died || got != 0 {
		t.Fatalf("the dead proxy preempted the cached print: died=%v code=%d exit=%d, output %q", died, code, got, text)
	}
	for _, want := range []string{`"proxy_url": "http://127.0.0.1:1/p"`, `"api_key": "<redacted>"`,
		"compatibility probes failed", "proxyconnect tcp: dial tcp 127.0.0.1:1"} {
		if !strings.Contains(text, want) {
			t.Errorf("cached --print-config output lacks %q: %q", want, text)
		}
	}
	for _, secret := range []string{"alice", deadProxyPW, "token=qq", "abc123"} {
		if strings.Contains(text, secret) {
			t.Errorf("cached --print-config leaked %q through a dead proxy: %q", secret, text)
		}
	}

	// A fresh profile again for the launch half: the cached row would
	// otherwise hand it a model to launch instead of the dead dial.
	os.Remove(cache)

	// A launch is not a print: it dies on the same refused dial. No --auto and
	// no --model: either arms abortAfter, whose timer outlives exits.
	output = captureStdio(t)
	code, died = exits(t, func(run *adapterRun) { run.runMain([]string{"demo"}) })
	text = output()
	if !died || code != 1 {
		t.Fatalf("a launch through the dead proxy did not die with 1: died=%v code=%d, output %q", died, code, text)
	}
	if !strings.Contains(text, "proxyconnect tcp: dial tcp 127.0.0.1:1") || strings.Contains(text, "compatibility probes failed") {
		t.Fatalf("the launch's refusal does not name the dead proxy plainly: %q", text)
	}
}

func TestPrintConfigStillRefusesAnEndpointWithNothingUsable(t *testing.T) { // GH-592: only a failed probe degrades the print
	swap(t, &probeVia, nil)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			jsonReply(w, map[string]any{"data": []any{map[string]any{"id": "m"}}})
			return
		}
		http.NotFound(w, r)
	}))
	defer gw.Close()
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "abc123", "ANTHROPIC_BASE_URL": gw.URL})
	swap(t, &profileDirs, t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	swap(t, &freePortFn, func() (int, error) { return 1234, nil })
	output := captureStdio(t)
	code, died := exits(t, func(run *adapterRun) { run.runMain([]string{"demo", "--print-config"}) })
	if text := output(); !died || code != 1 || !strings.Contains(text, "no usable models on this endpoint") {
		t.Fatalf("a reachable endpoint with nothing usable printed instead of refusing: died=%v code=%d, output %q", died, code, text)
	}
}

func TestPrintConfigPrintsWhenTheInventoryFallsBackToAnUnusableCache(t *testing.T) { // GH-592: a fallback keeps the failed-inventory signal
	// With the proxy dead and only a settled unusable row on disk, classify
	// logs the inventory failure, falls back to that cache and returns no
	// error. The print must still survive, carrying the failure as its note --
	// and a launch on the same profile must still refuse to serve nothing.
	noAmbientProxy(t) // this machine's own exemptions would route the inventory past the dead proxy (GH-774)
	swap(t, &probeVia, nil)
	stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "abc123", "ANTHROPIC_BASE_URL": "http://gateway.invalid",
		"CCMORPH_UPSTREAM_PROXY": "http://alice:" + deadProxyPW + "@127.0.0.1:1"})
	dirs := t.TempDir()
	swap(t, &profileDirs, dirs)
	t.Setenv("TMPDIR", t.TempDir())
	cache := filepath.Join(dirs, ".adapter-cache", hashHex("http://gateway.invalid")[:16]+".json")
	if err := os.MkdirAll(filepath.Dir(cache), 0o777); err != nil {
		t.Fatal(err)
	}
	writeFile(t, cache, `{"endpoint":"http://gateway.invalid","anthropic_path":"/v1/messages","thinking_probe":2,"refusal_verdicts":1,`+
		`"rows":[{"model":"m-dead","dialect":"unusable","note":"HTTP 404","cap":null,"nothink":false,"id_recycle":false,"status":404}]}`, 0o600)
	swap(t, &freePortFn, func() (int, error) { return 1234, nil })

	output := captureStdio(t)
	var got int
	code, died := exits(t, func(run *adapterRun) { got = run.runMain([]string{"demo", "--print-config"}) })
	text := output()
	if died || got != 0 {
		t.Fatalf("the failed inventory preempted the print: died=%v code=%d exit=%d, output %q", died, code, got, text)
	}
	for _, want := range []string{"<redacted>", "compatibility probes failed",
		"proxyconnect tcp: dial tcp 127.0.0.1:1", "falling back to 1 cached model(s)"} {
		if !strings.Contains(text, want) {
			t.Errorf("--print-config output lacks %q: %q", want, text)
		}
	}
	for _, secret := range []string{"alice", deadProxyPW} {
		if strings.Contains(text, secret) {
			t.Errorf("--print-config leaked %q: %q", secret, text)
		}
	}

	output = captureStdio(t)
	code, died = exits(t, func(run *adapterRun) { run.runMain([]string{"demo"}) })
	text = output()
	if !died || code != 1 || !strings.Contains(text, "no usable models on this endpoint") {
		t.Fatalf("a launch served, or died unnamed, on an unusable cache: died=%v code=%d, output %q", died, code, text)
	}
	if strings.Contains(text, "compatibility probes failed") {
		t.Fatalf("a launch printed the --print-config note: %q", text)
	}
}

func TestMainClassifyFatalPreservesStandaloneExit(t *testing.T) {
	for _, printConfig := range []bool{false, true} {
		t.Run(fmt.Sprintf("print-config=%t", printConfig), func(t *testing.T) {
			stubProfile(t, map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://gateway"})
			swap(t, &profileDirs, t.TempDir())
			cache := cachePath(profileDirs, "https://gateway")
			if err := writeCache(cache, "https://gateway", []Row{{Model: "bad", Dialect: "unusable", Status: 404, Note: "unsupported"}}); err != nil {
				t.Fatal(err)
			}
			output := captureStdio(t)
			args := []string{"demo", "--auto", "--model", "bad"}
			if printConfig {
				args = append(args, "--print-config")
			}
			code, did := exits(t, func(run *adapterRun) { run.runMain(args) })
			if !did || code != 1 {
				t.Fatalf("exit = %d, did exit = %t", code, did)
			}
			want := fmt.Sprintf("ccmorph-adapter: model 'bad' is cached as unusable on https://gateway (unsupported); choose another model. Cache: %s\n", cache)
			if got := output(); got != want {
				t.Fatalf("output = %q, want %q", got, want)
			}
		})
	}
}
