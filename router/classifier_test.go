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
	// The consent guard precedes any profile read: without --yes and a
	// terminal, the refusal names --yes even when there are no profiles.
	errBuf.Reset()
	if code := Main([]string{"setup"}, strings.NewReader(""), &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "--yes") {
		t.Fatalf("non-tty setup with no profiles and no --yes: code=%d stderr=%q", code, errBuf.String())
	}
	// --help is parsed before the guard and still answers on a pipe.
	if code := Main([]string{"setup", "--help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("setup --help failed (%d): stderr=%s", code, errBuf.String())
	}

	gwConf := "type=apikey\nbase_url=https://gw.test\napi_key=" + "test-gw-key" + "\nmodel=claude-haiku-4-5\n"
	if err := os.WriteFile(filepath.Join(root, "freegw.conf"), []byte(gwConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.conf"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-interactive without consent: the router is opt-in (INTENT.md), so a
	// setup with no terminal and no --yes must refuse, name the repair, and
	// leave router.json exactly as it was (#1345).
	rawBefore, errBefore := os.ReadFile(ConfigPath())
	out.Reset()
	errBuf.Reset()
	if code := Main([]string{"setup"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("non-tty setup without --yes exited 0: stdout=%s stderr=%s", out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "--yes") {
		t.Errorf("non-tty refusal does not name the repair --yes: %q", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "usage: ccmorph router setup") {
		t.Errorf("non-tty refusal does not print SetupHelp: %q", errBuf.String())
	}
	if c, err := LoadConfig(); err != nil || c.Enabled {
		t.Fatalf("refused setup left the router enabled: %+v err=%v", c, err)
	}
	rawAfter, errAfter := os.ReadFile(ConfigPath())
	if !bytes.Equal(rawBefore, rawAfter) || (errBefore == nil) != (errAfter == nil) {
		t.Errorf("refused setup modified %s: before=%q after=%q", ConfigPath(), rawBefore, rawAfter)
	}

	// The --yes half the test name promises: consent given, no terminal —
	// enables without prompting and skips every prompt, including the
	// classifier choice (keyword rules stay).
	out.Reset()
	errBuf.Reset()
	if code := Main([]string{"setup", "--yes"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("non-tty setup --yes failed (%d): stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	if c, err := LoadConfig(); err != nil || !c.Enabled {
		t.Fatalf("setup --yes did not enable the router: %+v err=%v", c, err)
	} else if c.Classifier != nil {
		t.Errorf("setup --yes set a classifier without asking: %+v", c.Classifier)
	}
	if strings.Contains(out.String(), "Enter to keep") {
		t.Errorf("setup --yes printed a prompt anyway: %s", out.String())
	}

	// Turn consent back off before the interactive run: its Enabled check must
	// keep witnessing that interactive setup turns routing on from off, not
	// that routing merely stays on after the --yes case above (#1345 review).
	out.Reset()
	errBuf.Reset()
	if code := Main([]string{"off"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("router off failed (%d): stderr=%s", code, errBuf.String())
	}
	if c, err := LoadConfig(); err != nil || c.Enabled {
		t.Fatalf("router off left enabled set before the interactive run: %+v err=%v", c, err)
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
