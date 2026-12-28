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

func TestContextPolicyAndLaunchWindow(t *testing.T) {
	dir := t.TempDir()
	pol := filepath.Join(dir, "policy.json")
	_ = os.WriteFile(pol, []byte(`{"schemaVersion":1,"autoCompactAtPercent":82}`), 0o600)
	if got, ok := PolicyPct(pol); !ok || got != 82 {
		t.Fatalf("PolicyPct = %d %v, want 82 true", got, ok)
	}
	if _, ok := PolicyPct(filepath.Join(dir, "missing.json")); ok {
		t.Fatal("missing PolicyPct should be false")
	}
	badPol := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badPol, []byte(`{"schemaVersion":2,"autoCompactAtPercent":82}`), 0o600)
	if _, ok := PolicyPct(badPol); ok {
		t.Fatal("bad schemaVersion should be false")
	}

	s1 := filepath.Join(dir, "s1.json")
	_ = os.WriteFile(s1, []byte(`{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"75"}}`), 0o600)
	if got, ok := EffectivePct("90", []string{s1}); !ok || got != "90" {
		t.Fatalf("EffectivePct conf = %q %v", got, ok)
	}
	if got, ok := EffectivePct("", []string{s1}); !ok || got != "75" {
		t.Fatalf("EffectivePct file = %q %v", got, ok)
	}
	if _, ok := EffectivePct("bad", nil); ok {
		t.Fatal("EffectivePct bad without layer should be false")
	}

	conf := filepath.Join(dir, "gw.conf")
	_ = os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.example\ncontext_window=300000\n"), 0o600)
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", conf)
	settings := filepath.Join(dir, "settings.json")
	_ = os.WriteFile(settings, []byte(`{"availableModels":["m1","m2"],"autoCompactWindow":200000}`), 0o600)
	fields, _ := LaunchWindow("gw", "m1", []string{settings}, true)
	if fields[5] != "200000" || fields[3] != "m1" {
		t.Fatalf("LaunchWindow = %v", fields)
	}
}

func TestDoctorRouteGatewayAndNativeBranches(t *testing.T) {
	noProxy(t)
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "ok":
			_, _ = io.WriteString(w, `{"data":[{"id":"m1"},{"id":"m2"}]}`)
		case "empty":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case "badjson":
			_, _ = io.WriteString(w, `not-json`)
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
		case "404":
			w.WriteHeader(http.StatusNotFound)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	noNeed := func(string) TranslatorNeed { return TranslatorNeed{Known: true, Needed: false} }

	// Gateway 200 with served model
	rows, failed, rej, listed := DoctorRoute("gw", "apikey", srv.URL, "m1", "", noNeed, "k", t.TempDir(), false)
	if failed || rej || listed == "" || len(rows) == 0 {
		t.Fatalf("ok route: failed=%v rej=%v rows=%+v", failed, rej, rows)
	}
	// Gateway 200 with unserved model
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "nope", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("unserved model should fail")
	}
	// Gateway empty listing with model
	mode = "empty"
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "nope", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("empty listing with model should fail")
	}
	// Malformed listing
	mode = "badjson"
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "m1", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("malformed listing should fail")
	}
	// 401 rejected key
	mode = "401"
	_, failed, rej, _ = DoctorRoute("gw", "apikey", srv.URL, "m1", "", noNeed, "k", t.TempDir(), false)
	if !failed || !rej {
		t.Fatalf("401: failed=%v rej=%v", failed, rej)
	}
	// 404 with model -> OK; without model -> FAIL
	mode = "404"
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "m1", "", noNeed, "k", t.TempDir(), false)
	if failed {
		t.Fatal("404 with saved model should not fail")
	}
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("404 without saved model should fail")
	}
	// 500 -> FAIL
	mode = "500"
	_, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "m1", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("500 should fail")
	}
	// Invalid URL & empty key
	_, failed, _, _ = DoctorRoute("gw", "apikey", "ftp://bad?x=1", "", "", noNeed, "k", t.TempDir(), false)
	if !failed {
		t.Fatal("invalid URL should fail")
	}
	rows, failed, _, _ = DoctorRoute("gw", "apikey", srv.URL, "", "", noNeed, "", t.TempDir(), false)
	if failed || len(rows) == 0 {
		t.Fatalf("empty key: failed=%v rows=%+v", failed, rows)
	}
	// Native branches (provider, apikey without key, unknown type)
	for _, typ := range []string{"provider", "apikey", "other"} {
		rows, failed, _, _ := DoctorRoute("nat", typ, "", "", "", nil, "", t.TempDir(), false)
		if failed || len(rows) != 1 {
			t.Fatalf("native %s: failed=%v rows=%+v", typ, failed, rows)
		}
	}
	// doctorAdapterListeners branches
	var lrows []DoctorRow
	rec := func(kind, msg string, fix ...string) { lrows = append(lrows, DoctorRow{Kind: kind, Msg: msg}) }
	doctorAdapterListeners(rec, "__UNKNOWN__")
	doctorAdapterListeners(rec, "999999\t999999:shim")
	if len(lrows) < 2 {
		t.Fatalf("listener rows = %+v", lrows)
	}
}

func TestOpsSmallHelpersAndClaudeSessionVerb(t *testing.T) {
	// MaskOn / Maskable / Advise / ProbeVerdict
	for _, tc := range []struct {
		v       string
		on, bad bool
	}{
		{"1", true, false}, {"on", true, false}, {"", false, false}, {"0", false, false}, {"off", false, false}, {"maybe", false, true},
	} {
		on, bad := MaskOn(tc.v)
		if on != tc.on || bad != tc.bad {
			t.Errorf("MaskOn(%q) = %v,%v want %v,%v", tc.v, on, bad, tc.on, tc.bad)
		}
	}
	if !Maskable("apikey", "https://gw.example") || Maskable("apikey", "") || Maskable("sub", "https://gw.example") {
		t.Fatal("Maskable mismatch")
	}
	if got := Advise("hi"); !strings.Contains(got, `"systemMessage":"hi"`) {
		t.Fatalf("Advise = %q", got)
	}
	if ProbeVerdict("200") != ProbeAccepted || ProbeVerdict("401") != ProbeRejected || ProbeVerdict("000") != ProbeSilent || ProbeVerdict("500") != ProbeOther {
		t.Fatal("ProbeVerdict mismatch")
	}

	// Hop helpers: ProcessTable / IsRelayChild / RelayAncestor
	tab := ProcessTable()
	if len(tab) == 0 {
		t.Fatal("ProcessTable returned empty")
	}
	syn := ProcTable{
		100: {ppid: 1, comm: "ccmorph-core", args: "ccmorph-core launch demo"},
		101: {ppid: 100, comm: "zsh"},
		102: {ppid: 101, comm: "claude"},
	}
	if !IsRelayChild(syn, 100, 102) || IsRelayChild(syn, 0, 102) || IsRelayChild(syn, 999, 102) {
		t.Fatal("IsRelayChild mismatch")
	}
	if pid, args := RelayAncestor(syn, 102); pid != 100 || !strings.Contains(args, "demo") {
		t.Fatalf("RelayAncestor = %d, %q", pid, args)
	}
	if pid, _ := RelayAncestor(syn, 999); pid != 0 {
		t.Fatalf("RelayAncestor absent = %d", pid)
	}

	// LaunchListing against local server
	noProxy(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-x-dd-1m"}]}`)
	}))
	defer srv.Close()
	if body, ok := LaunchListing(srv.URL, "k", 2); !ok || !strings.Contains(body, `"m1"`) {
		t.Fatalf("LaunchListing = %q %v", body, ok)
	}

	// AdapterFiles
	files := AdapterFiles(t.TempDir(), "gw")
	if len(files) != 0 {
		t.Fatalf("AdapterFiles empty dir = %+v", files)
	}

	// Session helpers & ClaudeSessionVerb argument/PATH guards
	if !IsEnvName("FOO_1") || IsEnvName("1BAD") || IsEnvName("") {
		t.Fatal("IsEnvName mismatch")
	}
	if !envAssignment("A=1") || envAssignment("1BAD=1") || envAssignment("/tmp/file") {
		t.Fatal("envAssignment mismatch")
	}
	var out, errw bytes.Buffer
	if rc := ClaudeSessionVerb([]string{"a"}, nil, &out, &errw); rc != 2 {
		t.Fatalf("short args rc=%d", rc)
	}
	if rc := ClaudeSessionVerb([]string{"", "", "", "", "A=1"}, nil, &out, &errw); rc != 2 {
		t.Fatalf("no -- rc=%d", rc)
	}
	t.Setenv("PATH", t.TempDir())
	if rc := ClaudeSessionVerb([]string{"TUNE", "PROF", "LAUNCH", "BACK", "FOO=bar", "--"}, nil, &out, &errw); rc != 127 || !strings.Contains(errw.String(), ClaudeMissing) {
		t.Fatalf("missing claude rc=%d err=%q", rc, errw.String())
	}
	// Bad env file path -> exit 1
	errw.Reset()
	if rc := ClaudeSessionVerb([]string{"", "", "", "", filepath.Join(t.TempDir(), "missing"), "--"}, nil, &out, &errw); rc != 1 {
		t.Fatalf("missing env file rc=%d", rc)
	}
}
