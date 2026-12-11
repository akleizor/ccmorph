package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// A spent budget is not a fresh wait: with timeout <= 0 the classifier endpoint
// receives nothing and classifyTask names the keyword fallback. The same
// classifier still answers a live timeout, so the guard stops spent work only.
func TestProfileClassifierSpentBudgetMakesNoCall(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"{\"kind\":\"design\",\"tier\":\"top\"}"}]}`))
	}))
	defer srv.Close()

	conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=" + "test-cls-key" + "\nmodel=claude-haiku-4-5\n"
	if err := os.WriteFile(filepath.Join(root, "cls.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cls := &ClassifierConfig{Profile: "cls"}
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{"negative", -time.Second},
		{"zero", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			task, note := classifyTask("rename every file", nil, cls, tc.timeout)
			if got := calls.Load(); got != before {
				t.Fatalf("classifier timeout %v made %d request(s) — a spent budget became a fresh network call, so a hook runs past its deadline; fix: fail at once when the caller's timeout is <= 0 and let the heuristic answer", tc.timeout, got-before)
			}
			if task.Source != "heuristic" || task.Kind != "mechanical" || task.Tier != "small" || note == "" {
				t.Fatalf("timeout %v: task=%+v note=%q, want the heuristic mechanical/small fallback with its note", tc.timeout, task, note)
			}
		})
	}

	before := calls.Load()
	task, note := classifyTask("rename every file", nil, cls, 2*time.Second)
	if note != "" || task.Source != "classifier" || task.Kind != "design" || task.Tier != "top" || calls.Load() != before+1 {
		t.Fatalf("a live timeout must still classify: task=%+v note=%q calls=%d", task, note, calls.Load()-before)
	}

	// A spent budget fails before the profile and its key are resolved: the
	// keychain is not read for a call that cannot happen.
	t.Run("no key resolution", func(t *testing.T) {
		origKeychain := keychainGet
		t.Cleanup(func() { keychainGet = origKeychain })
		reads := 0
		keychainGet = func(string) (string, error) { reads++; return "resolved-key", nil }
		conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=" + "keychain:spentkc.api_key" + "\nmodel=claude-haiku-4-5\n"
		if err := os.WriteFile(filepath.Join(root, "spentkc.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		before := calls.Load()
		_, note := classifyTask("rename every file", nil, &ClassifierConfig{Profile: "spentkc"}, -time.Second)
		if reads != 0 {
			t.Fatalf("a spent budget read the keychain credential %d time(s) before failing; the guard must come before the profile is resolved", reads)
		}
		if calls.Load() != before || note == "" {
			t.Fatalf("a spent budget must fall back without a request: calls=%d note=%q", calls.Load()-before, note)
		}
	})
}

// The decider and the profile classifier share one bounded sender: neither
// starts a request once its caller's timeout is spent, both refuse redirects,
// and the decider keeps its headers. The decider used to turn a <= 0 timeout
// into an unbounded Client{Timeout}, so the sender closes that hole too.
func TestBoundedSenderFailsSpentBudgetForBothCallers(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", root)
	t.Setenv("XDG_STATE_HOME", state)

	t.Run("decider", func(t *testing.T) {
		var calls atomic.Int64
		var got http.Header
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			got = r.Header.Clone()
			_, _ = w.Write([]byte(`{"answers":{"kind":{"choice":"code"},"tier":{"choice":"mid"}}}`))
		}))
		defer srv.Close()
		t.Setenv("CCMORPH_TEST_DECIDER_KEY", "test-decider-key")
		d := &Decider{URL: srv.URL, KeyEnv: "CCMORPH_TEST_DECIDER_KEY"}
		questions := map[string]any{"kind": map[string]any{"type": "choice"}}
		for _, timeout := range []time.Duration{-time.Second, 0} {
			if _, err := d.ask(nil, questions, timeout); err == nil {
				t.Fatalf("decider timeout %v returned no error; a spent budget must fail now", timeout)
			}
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("decider with a spent budget made %d request(s) — Client{Timeout: <=0} meant no timeout, so the call ran unbounded; fix: one sender that fails before the call", n)
		}
		if _, err := d.ask(nil, questions, 2*time.Second); err != nil {
			t.Fatalf("a live timeout must still ask: %v", err)
		}
		if got.Get("content-type") != "application/json" || got.Get("authorization") != "Bearer test-decider-key" {
			t.Fatalf("decider headers = %v, want its content-type and bearer key kept", got)
		}

		targetHits := 0
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits++
		}))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()
		if _, err := (&Decider{URL: redirector.URL}).ask(nil, questions, 2*time.Second); err == nil {
			t.Fatal("decider accepted a 3xx answer")
		}
		if targetHits != 0 {
			t.Fatal("decider followed a redirect with its key")
		}
	})

	t.Run("classifier", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"{\"kind\":\"code\",\"tier\":\"mid\"}"}]}`))
		}))
		defer srv.Close()
		conf := "type=apikey\nbase_url=" + srv.URL + "\napi_key=" + "test-spent-key" + "\nmodel=claude-haiku-4-5\n"
		if err := os.WriteFile(filepath.Join(root, "spent.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		cls := &ClassifierConfig{Profile: "spent"}
		for _, timeout := range []time.Duration{-time.Second, 0} {
			var dst struct {
				Kind string `json:"kind"`
				Tier string `json:"tier"`
			}
			if err := cls.askJSON(taskClassifierSystem, "rename every file", timeout, &dst); err == nil {
				t.Fatalf("classifier timeout %v returned no error; a spent budget must fail now", timeout)
			}
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("classifier with a spent budget made %d request(s) — a spent budget became a fresh call; fix: the one sender fails at once when the caller's timeout is <= 0", n)
		}
	})
}

// A live caller timeout bounds the shared sender: a server that waits for the
// client to give up ends the call instead of holding it.
func TestBoundedSenderEndsAtTheCallersTimeout(t *testing.T) {
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer blocked.Close()
	if _, err := (&Decider{URL: blocked.URL}).ask(nil, nil, time.Nanosecond); err == nil {
		t.Fatal("a live timeout must end the decider call")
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
