package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProfileClassifierClassifiesTaskAndLabelsUnknownModel(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	var gotKey, gotPath, gotModel string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotKey = r.Header.Get("x-api-key")
		gotPath = r.URL.Path
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		reply := `{"kind":"design","tier":"top"}`
		if len(body.Messages) > 0 && strings.HasPrefix(body.Messages[0].Content, "Model ID:") {
			reply = "```json\n{\"family\":\"deepseek\",\"tier\":\"mid\"}\n```"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": reply}},
		})
	}))
	defer srv.Close()

	key := "test-cls-key"
	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=" + key + "\nmodel=claude-haiku-4-5\n"
	if err := os.WriteFile(filepath.Join(root, "cls.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cls := &ClassifierConfig{Profile: "cls"}
	task, note := classifyTask("redesign our onboarding flow", nil, cls, 3*time.Second)
	if note != "" || task.Kind != "design" || task.Tier != "top" || task.Source != "classifier" {
		t.Fatalf("classifyTask = %+v note=%q, want design/top/classifier", task, note)
	}
	if gotKey != "test-cls-key" || gotPath != "/v1/messages" || gotModel != "claude-haiku-4-5" {
		t.Fatalf("request mismatch: key=%q path=%q model=%q", gotKey, gotPath, gotModel)
	}

	// Unknown model labeling calls the profile classifier once, then serves from disk cache.
	lbl1 := labelModel("opaque-custom-v9", nil, cls, 3*time.Second, false)
	if lbl1.Family != "deepseek" || lbl1.Tier != "mid" {
		t.Fatalf("labelModel = %+v, want deepseek/mid", lbl1)
	}
	before := calls
	lbl2 := labelModel("opaque-custom-v9", nil, cls, 3*time.Second, false)
	if lbl2 != lbl1 || calls != before {
		t.Fatalf("cached label called network again: before=%d after=%d lbl=%+v", before, calls, lbl2)
	}
}

func TestProfileClassifierRefusesRedirectsAndNeverLeaksKey(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	canary := "canary-key-never-leak-999"
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	conf := "type=apikey\nbase_url=" + redirector.URL + "\napi_key=" + canary + "\nmodel=haiku\n"
	if err := os.WriteFile(filepath.Join(root, "redir.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	task, note := classifyTask("rename every file", nil, &ClassifierConfig{Profile: "redir"}, 2*time.Second)
	if targetHit {
		t.Fatal("classifier followed a 3xx redirect with an API key")
	}
	if task.Source != "heuristic" || note == "" {
		t.Fatalf("expected heuristic fallback with note, got task=%+v note=%q", task, note)
	}
	if strings.Contains(note, canary) {
		t.Fatalf("classifier note leaked API key: %q", note)
	}
}

// GH-1347: the classifier reads a profile's Messages endpoint, so it takes the
// route every other profile reader takes: the profile's own
// CCMORPH_UPSTREAM_PROXY knob through netroute, and loopback always direct.
// At 1cfa2157 the knob case stalled on a direct dial to an unroutable gateway
// and silently degraded to keyword rules while the knob's serving proxy saw
// zero requests.
func TestProfileClassifierRoutesThroughProfileProxyKnob(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)
	// netroute's exemption reads the exemption environment fresh; pin it so
	// the machine running the test cannot exempt the route the test decides.
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}

	// 192.0.2.1 is TEST-NET-1: nothing routes there, so a call can only be
	// served if it reaches a named proxy first.
	const testNet = "http://192.0.2.1:9"

	proxyCalls, directCalls := 0, 0
	var gotKey string
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": `{"kind":"code","tier":"small"}`}},
		})
	})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls++
		serve.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls++
		serve.ServeHTTP(w, r)
	}))
	defer direct.Close()

	cases := []struct {
		name        string
		knob        string // env.CCMORPH_UPSTREAM_PROXY in the profile conf
		baseURL     string
		wantProxies int
		wantDirect  int
	}{
		{"profile knob reaches gateway", proxy.URL, testNet, 1, 0},
		{"loopback stays direct under knob", proxy.URL, direct.URL, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := "type=apikey\nbase_url=" + tc.baseURL + "\nmodel=haiku\napi_key=route-test-key\n"
			if tc.knob != "" {
				conf += "env.CCMORPH_UPSTREAM_PROXY=" + tc.knob + "\n"
			}
			if err := os.WriteFile(filepath.Join(root, "routeprof.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			beforeP, beforeD := proxyCalls, directCalls
			task, note := classifyTask("rename variable", nil, &ClassifierConfig{Profile: "routeprof"}, 2*time.Second)
			if note != "" || task.Source != "classifier" || task.Kind != "code" {
				t.Fatalf("classification not served by the route: task=%+v note=%q", task, note)
			}
			if gotKey != "route-test-key" {
				t.Fatalf("served without the profile key: %q", gotKey)
			}
			if proxyCalls-beforeP != tc.wantProxies || directCalls-beforeD != tc.wantDirect {
				t.Fatalf("route served %d proxy + %d direct calls, want %d + %d",
					proxyCalls-beforeP, directCalls-beforeD, tc.wantProxies, tc.wantDirect)
			}
		})
	}
}

// With no usable knob the environment keeps its own resolution, exactly as
// net/http resolves it (netroute's fallback is http.ProxyFromEnvironment).
// That resolver reads the proxy environment once per process, so the rows run
// in a fresh test binary each, as netroute's parity table does: an unusable
// knob (no scheme and host to it) is no knob, and a named proxy that answers
// is the one that serves.
func TestProfileClassifierNoUsableKnobKeepsEnvironmentResolution(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	proxyCalls := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls++
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": `{"kind":"code","tier":"small"}`}},
		})
	}))
	defer proxy.Close()

	rows := []struct {
		profile string
		knob    string // env.CCMORPH_UPSTREAM_PROXY in the profile conf, "" for none
	}{
		{"envproxynone", ""},
		{"envproxybad", "not a url"},
	}
	for _, row := range rows {
		t.Run(row.profile, func(t *testing.T) {
			conf := "type=apikey\nbase_url=http://192.0.2.1:9\nmodel=haiku\napi_key=route-test-key\n"
			if row.knob != "" {
				conf += "env.CCMORPH_UPSTREAM_PROXY=" + row.knob + "\n"
			}
			if err := os.WriteFile(filepath.Join(root, row.profile+".conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			before := proxyCalls
			cmd := exec.Command(os.Args[0], "-test.run=^TestProfileClassifierEnvironmentProxyChild$", "-test.count=1")
			child := make([]string, 0, len(os.Environ())+6)
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				switch k {
				case "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
					"REQUEST_METHOD", "CCMORPH_CLS_ROUTE_CHILD", "CCMORPH_STATE_DIR", "XDG_STATE_HOME":
					continue // this row's environment decides these; REQUEST_METHOD would arm CGI proxy refusal
				}
				child = append(child, kv)
			}
			cmd.Env = append(child,
				"CCMORPH_CLS_ROUTE_CHILD="+row.profile,
				"CCMORPH_STATE_DIR="+root, "XDG_STATE_HOME="+state,
				"HTTP_PROXY="+proxy.URL)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("env-resolution child failed: %v (output %q)", err, out)
			}
			if !strings.Contains(string(out), "ccmorph-cls-route: served kind=code") {
				t.Fatalf("the environment's proxy did not serve the classification: %q", out)
			}
			if proxyCalls-before != 1 {
				t.Fatalf("the named proxy served %d requests, want the classifier call through it", proxyCalls-before)
			}
		})
	}
}

// TestProfileClassifierEnvironmentProxyChild classifies once under the
// environment its parent spelled, answering through the proxy named there.
// A fresh process is required because net/http freezes the proxy environment
// on first use; run on its own it does nothing.
func TestProfileClassifierEnvironmentProxyChild(t *testing.T) {
	profile := os.Getenv("CCMORPH_CLS_ROUTE_CHILD")
	if profile == "" {
		return
	}
	var dst map[string]string
	err := (&ClassifierConfig{Profile: profile}).askJSON(taskClassifierSystem, "rename variable", 2*time.Second, &dst)
	if err != nil {
		fmt.Printf("ccmorph-cls-route: %v\n", err)
		return
	}
	fmt.Printf("ccmorph-cls-route: served kind=%s\n", dst["kind"])
}

func TestProfileClassifierTransportKeepsDefaultTimeouts(t *testing.T) {
	tr, ok := classifierHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("classifierHTTPClient.Transport = %T, want *http.Transport", classifierHTTPClient.Transport)
	}
	def, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport = %T, want *http.Transport", http.DefaultTransport)
	}
	if tr == def {
		t.Fatal("classifierHTTPClient.Transport aliases http.DefaultTransport instead of cloning it")
	}
	if tr.DialContext == nil {
		t.Fatal("classifier transport dropped http.DefaultTransport.DialContext")
	}
	if tr.TLSHandshakeTimeout != def.TLSHandshakeTimeout || tr.TLSHandshakeTimeout <= 0 {
		t.Fatalf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, def.TLSHandshakeTimeout)
	}
	if tr.IdleConnTimeout != def.IdleConnTimeout || tr.IdleConnTimeout <= 0 {
		t.Fatalf("IdleConnTimeout = %v, want %v", tr.IdleConnTimeout, def.IdleConnTimeout)
	}
	if tr.ExpectContinueTimeout != def.ExpectContinueTimeout || tr.ExpectContinueTimeout <= 0 {
		t.Fatalf("ExpectContinueTimeout = %v, want %v", tr.ExpectContinueTimeout, def.ExpectContinueTimeout)
	}
	if tr.MaxIdleConns != def.MaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, def.MaxIdleConns)
	}
	if tr.ForceAttemptHTTP2 != def.ForceAttemptHTTP2 {
		t.Fatalf("ForceAttemptHTTP2 = %v, want %v", tr.ForceAttemptHTTP2, def.ForceAttemptHTTP2)
	}
}

func TestHeuristicHandlesChinesePrompts(t *testing.T) {
	if got := Heuristic("寫一篇關於緩存設計嘅短文"); got.Kind != "writing" {
		t.Fatalf("chinese writing: got %+v", got)
	}
	if got := Heuristic("批量重新命名全部檔案"); got.Kind != "mechanical" {
		t.Fatalf("chinese mechanical: got %+v", got)
	}
	if got := Heuristic("設計一個分散式併發架構設計"); got.Tier != "top" {
		t.Fatalf("chinese hard task: got %+v", got)
	}
}

func TestRouterSetUpdatesClassReservedAndClassifier(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	gwConf := "type=apikey\nbase_url=https://gw.test\napi_key=" + "test-gw-key" + "\nmodel=claude-haiku-4-5\n"
	if err := os.WriteFile(filepath.Join(root, "freegw.conf"), []byte(gwConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.conf"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// GH-1211: mark custom gateway as free without hand-editing router.json.
	if code := Main([]string{"set", "freegw", "--class", "free"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --class free failed (%d): %s", code, errBuf.String())
	}
	if code := Main([]string{"set", "main", "--reserved"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --reserved failed (%d): %s", code, errBuf.String())
	}
	if code := Main([]string{"set", "--classifier", "freegw:claude-haiku-4-5"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --classifier failed (%d): %s", code, errBuf.String())
	}

	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles["freegw"].Class != "free" || !c.Profiles["main"].Reserved {
		t.Fatalf("config profiles = %+v", c.Profiles)
	}
	if c.Classifier == nil || c.Classifier.Profile != "freegw" || c.Classifier.Model != "claude-haiku-4-5" {
		t.Fatalf("classifier = %+v", c.Classifier)
	}

	// Clearing class back to auto, unreserving, and turning classifier off.
	if code := Main([]string{"set", "freegw", "--class", "auto"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --class auto failed (%d): %s", code, errBuf.String())
	}
	if code := Main([]string{"set", "main", "--no-reserved"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --no-reserved failed (%d): %s", code, errBuf.String())
	}
	if code := Main([]string{"set", "--classifier", "off"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("set --classifier off failed (%d): %s", code, errBuf.String())
	}
	c, _ = LoadConfig()
	if c.Profiles["freegw"].Class != "" || c.Profiles["main"].Reserved || c.Classifier != nil {
		t.Fatalf("expected cleared overrides, got profiles=%+v classifier=%+v", c.Profiles, c.Classifier)
	}

	// Validation errors: invalid class, subscription as classifier, unknown profile.
	for _, args := range [][]string{
		{"set", "freegw", "--class", "bogus"},
		{"set", "--classifier", "main"},
		{"set", "nope", "--class", "free"},
	} {
		errBuf.Reset()
		if code := Main(args, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Errorf("args %v succeeded unexpectedly", args)
		}
	}
}

func TestRouterSetupInteractiveAndNonInteractive(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	// Zero profiles fails cleanly with guidance.
	var out, errBuf bytes.Buffer
	if code := Main([]string{"setup", "--yes"}, strings.NewReader(""), &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "ccmorph add") {
		t.Fatalf("setup with no profiles: code=%d stderr=%q", code, errBuf.String())
	}

	gwConf := "type=apikey\nbase_url=https://gw.test\napi_key=" + "test-gw-key" + "\nmodel=claude-haiku-4-5\n"
	if err := os.WriteFile(filepath.Join(root, "freegw.conf"), []byte(gwConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.conf"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Interactive flow: freegw -> free, main -> reserved, classifier -> 1 (freegw).
	origTTY := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return true }
	defer func() { stdinIsTerminal = origTTY }()

	out.Reset()
	errBuf.Reset()
	answers := "free\nreserved\n1\n"
	if code := Main([]string{"setup"}, strings.NewReader(answers), &out, &errBuf); code != 0 {
		t.Fatalf("interactive setup failed (%d): stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Enabled {
		t.Fatal("setup did not enable router")
	}
	if c.Profiles["freegw"].Class != "free" || !c.Profiles["main"].Reserved {
		t.Fatalf("unexpected profile settings after setup: %+v", c.Profiles)
	}
	if c.Classifier == nil || c.Classifier.Profile != "freegw" {
		t.Fatalf("unexpected classifier after setup: %+v", c.Classifier)
	}
}

func TestProfileClassifierResolvesKeychainReference(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": `{"kind":"code","tier":"small"}`}},
		})
	}))
	defer srv.Close()

	origKC := keychainGet
	keychainGet = func(ref string) (string, error) {
		if ref != "keychain:kcprof.api_key" {
			t.Fatalf("unexpected keychain ref %q", ref)
		}
		return "resolved-kc-value", nil
	}
	defer func() { keychainGet = origKC }()

	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=" + "keychain:kcprof.api_key" + "\nmodel=haiku\n"
	if err := os.WriteFile(filepath.Join(root, "kcprof.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	task, note := classifyTask("rename variable", nil, &ClassifierConfig{Profile: "kcprof"}, 2*time.Second)
	if note != "" || task.Kind != "code" || task.Tier != "small" {
		t.Fatalf("keychain classifier failed: task=%+v note=%q", task, note)
	}
	if gotKey != "resolved-kc-value" {
		t.Fatalf("sent header %q, want resolved keychain value", gotKey)
	}
}
