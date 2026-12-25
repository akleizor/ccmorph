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
	"sync"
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
		reply := `{"domain":"design","tier":"top"}`
		if len(body.Messages) > 0 && body.Messages[0].Content == "write notes" {
			reply = `{"domain":"writing"}`
		}
		if len(body.Messages) > 0 && strings.HasPrefix(body.Messages[0].Content, "Model ID:") {
			reply = "```json\n{\"family\":\"deepseek\",\"tier\":\"mid\",\"vision\":false,\"image_gen\":false}\n```"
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
	if note != "" || task.Domain != "design" || task.Tier != "" || task.Source != "classifier" {
		t.Fatalf("classifyTask = %+v note=%q, want flat design/classifier", task, note)
	}
	flat, note := classifyTask("write notes", nil, cls, 3*time.Second)
	if note != "" || flat.Domain != "writing" || flat.Tier != "" || flat.Source != "classifier" {
		t.Fatalf("classifyTask = %+v note=%q, want flat writing/classifier", flat, note)
	}
	if gotKey != "test-cls-key" || gotPath != "/v1/messages" || gotModel != "claude-haiku-4-5" {
		t.Fatalf("request mismatch: key=%q path=%q model=%q", gotKey, gotPath, gotModel)
	}

	// Unknown model labeling calls the profile classifier once, then serves from disk cache.
	lbl1 := labelModel("opaque-custom-v9", nil, cls, 3*time.Second, false)
	if lbl1.Family != "deepseek" || lbl1.Tier != "mid" || lbl1.Vision == nil || *lbl1.Vision || lbl1.ImageGen {
		t.Fatalf("labelModel = %+v, want deepseek/mid/vision=false/image_gen=false", lbl1)
	}
	before := calls
	lbl2 := labelModel("opaque-custom-v9", nil, cls, 3*time.Second, false)
	if lbl2.Family != lbl1.Family || lbl2.Tier != lbl1.Tier || lbl2.Vision == nil || *lbl2.Vision != *lbl1.Vision || calls != before {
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
	if task.Source != "default" || task.Domain != "code" || task.Tier != "mid" || note == "" {
		t.Fatalf("expected neutral default fallback with note, got task=%+v note=%q", task, note)
	}
	if strings.Contains(note, canary) {
		t.Fatalf("classifier note leaked API key: %q", note)
	}
}

func TestClassifierTargetRequiresConfiguredModelWithoutHardcodedDefault(t *testing.T) {
	// Even on the default Anthropic base URL, a profile with no model configured
	// must fail loudly instead of silently pinning an outdated hardcoded model ID.
	_, err := classifierTargetFromFields("bare", "", map[string]string{
		"type":    "apikey",
		"api_key": "sk-test",
	}, false)
	if err == nil || !strings.Contains(err.Error(), "has no model configured") {
		t.Fatalf("bare Anthropic profile error = %v, want missing model error", err)
	}
	// env.ANTHROPIC_SMALL_FAST_MODEL is honoured as a configured classifier model.
	got, err := classifierTargetFromFields("bare", "", map[string]string{
		"type":                           "apikey",
		"api_key":                        "sk-test",
		"env.ANTHROPIC_SMALL_FAST_MODEL": "my-fast-model[1m]",
	}, false)
	if err != nil || got.model != "my-fast-model" {
		t.Fatalf("SMALL_FAST_MODEL target = %+v err=%v, want my-fast-model", got, err)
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
			"content": []map[string]string{{"type": "text", "text": `{"domain":"code","tier":"small"}`}},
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
	if note != "" || task.Domain != "code" || task.Tier != "small" {
		t.Fatalf("keychain classifier failed: task=%+v note=%q", task, note)
	}
	if gotKey != "resolved-kc-value" {
		t.Fatalf("sent header %q, want resolved keychain value", gotKey)
	}
}

func TestClassifierKeychainLookupMemoizesConcurrentCalls(t *testing.T) {
	classifierKeyMemo.mu.Lock()
	classifierKeyMemo.values = nil
	classifierKeyMemo.mu.Unlock()
	t.Cleanup(func() {
		classifierKeyMemo.mu.Lock()
		classifierKeyMemo.values = nil
		classifierKeyMemo.mu.Unlock()
	})

	var calls atomic.Int32
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	origKC := keychainGet
	keychainGet = func(ref string) (string, error) {
		if calls.Add(1) == 1 {
			entered <- struct{}{}
			<-gate
		}
		return "secret-from-keychain", nil
	}
	t.Cleanup(func() { keychainGet = origKC })

	fields := map[string]string{
		"type":    "apikey",
		"api_key": "keychain:memo.api_key",
		"model":   "haiku",
	}

	// Dry validation (resolveKey=false) must never touch the keychain.
	if _, err := classifierTargetFromFields("memo", "", fields, false); err != nil {
		t.Fatalf("dry validation failed: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("dry validation called keychainGet %d times, want 0", calls.Load())
	}

	// Eight concurrent lookups share one keychainGet call.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tgt, err := classifierTargetFromFields("memo", "", fields, true)
			if err != nil || tgt.headerVal != "secret-from-keychain" {
				errs <- err
			}
		}()
	}
	<-entered
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lookup failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("8 concurrent lookups called keychainGet %d times, want 1", calls.Load())
	}

	// Subsequent lookup hits the process memo.
	tgt, err := classifierTargetFromFields("memo", "", fields, true)
	if err != nil || tgt.headerVal != "secret-from-keychain" {
		t.Fatalf("memoized lookup: tgt=%+v err=%v", tgt, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("subsequent lookup called keychainGet %d times, want 1", calls.Load())
	}
}
