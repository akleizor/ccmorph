package ops

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestContextPolicyAndLaunchWindow(t *testing.T) {
	dir := t.TempDir()
	_, missOK := PolicyPct(filepath.Join(dir, "missing.json"))
	_, badOK := PolicyPct(putFile(t, dir, "bad.json", `{"schemaVersion":2,"autoCompactAtPercent":82}`))
	if got, ok := PolicyPct(putFile(t, dir, "policy.json", `{"schemaVersion":1,"autoCompactAtPercent":82}`)); !ok || got != 82 || missOK || badOK {
		t.Fatalf("PolicyPct = %d/%v miss=%v bad=%v", got, ok, missOK, badOK)
	}
	s1 := putFile(t, dir, "s1.json", `{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"75"}}`)
	g1, ok1 := EffectivePct("90", []string{s1})
	g2, ok2 := EffectivePct("", []string{s1})
	if _, ok3 := EffectivePct("bad", nil); !ok1 || g1 != "90" || !ok2 || g2 != "75" || ok3 {
		t.Fatalf("EffectivePct = %q/%v %q/%v bad=%v", g1, ok1, g2, ok2, ok3)
	}
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", putFile(t, dir, "gw.conf", "type=apikey\nbase_url=https://gw.example\ncontext_window=300000\n"))
	if f, _ := LaunchWindow("gw", "m1", []string{putFile(t, dir, "s.json", `{"availableModels":["m1","m2"],"autoCompactWindow":200000}`)}, true); f[5] != "200000" || f[3] != "m1" {
		t.Fatalf("LaunchWindow = %v", f)
	}
}

func TestDoctorRouteAndLaunchListing(t *testing.T) {
	noProxy(t)
	var mode string
	body := map[string]string{"ok": `{"data":[{"id":"m1"},{"id":"m2"}]}`, "empty": `{"data":[]}`, "badjson": "not-json", "claude": `{"data":[{"id":"claude-x-dd-1m"}]}`}
	code := map[string]int{"401": 401, "404": 404, "500": 500}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st := code[mode]; st != 0 {
			w.WriteHeader(st)
			return
		}
		_, _ = io.WriteString(w, body[mode])
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name, url, mode, model, key string
		fail, rej, list             bool
	}{
		{"ok", srv.URL, "ok", "m1", "k", false, false, true},
		{"unserved", srv.URL, "ok", "nope", "k", true, false, false},
		{"empty", srv.URL, "empty", "nope", "k", true, false, false},
		{"badjson", srv.URL, "badjson", "m1", "k", true, false, false},
		{"401", srv.URL, "401", "m1", "k", true, true, false},
		{"404-model", srv.URL, "404", "m1", "k", false, false, false},
		{"404-nomodel", srv.URL, "404", "", "k", true, false, false},
		{"500", srv.URL, "500", "m1", "k", true, false, false},
		{"bad-url", "ftp://bad?x=1", "ok", "", "k", true, false, false},
		{"no-key", srv.URL, "ok", "", "", false, false, false},
	} {
		mode = tc.mode
		rows, failed, rej, listed := DoctorRoute("gw", "apikey", tc.url, tc.model, "", func(string) TranslatorNeed { return TranslatorNeed{Known: true} }, tc.key, t.TempDir(), false)
		if failed != tc.fail || rej != tc.rej || (tc.list && listed == "") || len(rows) == 0 {
			t.Errorf("%s: failed=%v rej=%v listed=%q rows=%+v", tc.name, failed, rej, listed, rows)
		}
	}
	mode = "claude"
	if got, ok := LaunchListing(srv.URL, "k", "", nil, 2); !ok || !strings.Contains(got, `"m1"`) {
		t.Fatalf("LaunchListing = %q %v", got, ok)
	}
}

func TestClaudeSessionVerbGuards(t *testing.T) {
	var out, errw bytes.Buffer
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		args []string
		rc   int
		err  string
	}{
		{[]string{"a"}, 2, ""},
		{[]string{"", "", "", "", "A=1"}, 2, ""},
		{[]string{"TUNE", "PROF", "LAUNCH", "BACK", "FOO=bar", "--"}, 127, ClaudeMissing},
		{[]string{"", "", "", "", filepath.Join(t.TempDir(), "missing"), "--"}, 1, ""},
	} {
		errw.Reset()
		if rc := ClaudeSessionVerb(tc.args, nil, &out, &errw); rc != tc.rc || !strings.Contains(errw.String(), tc.err) {
			t.Errorf("ClaudeSessionVerb(%v) = %d err=%q", tc.args, rc, errw.String())
		}
	}
}
