package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkOutput runs `ccmorph check` and returns its stdout, stderr and status.
func checkOutput(t *testing.T, l *launcher, args ...string) (string, string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out, rc := captureStdout(t, func() int { return l.verb(append([]string{"check"}, args...)) })
	os.Stderr = old
	w.Close()
	errText, _ := io.ReadAll(r)
	return out, string(errText), rc
}

func TestCheckPrintsTheContractAndNeverTheKey(t *testing.T) {
	const key = "sk-check-0123456789abcdefghijklmnop"
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(403)
		io.WriteString(w, `{"error":{"message":"key `+r.Header.Get("x-api-key")+r.Header.Get("Authorization")+` may not use this model"}}`)
	}))
	defer srv.Close()
	state, profiles := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte("type=apikey\napi_key="+key+"\nbase_url="+srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles}

	out, errText, rc := checkOutput(t, l, "gw", "some-model", "--json")
	if rc != 1 {
		t.Fatalf("rc %d, want 1 for a refusal; stderr %s", rc, errText)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %q", out)
	}
	if len(got) != 5 || got["ok"] != false || got["route"] != "chat" || got["status"] != float64(403) {
		t.Fatalf("got %v", got)
	}
	if _, ok := got["ms"].(float64); !ok || !strings.HasSuffix(got["note"].(string), "may not use this model") {
		t.Fatalf("got %v", got)
	}
	if hits != 3 {
		t.Fatalf("%d requests, want one per route", hits)
	}
	if strings.Contains(out+errText, key) {
		t.Fatalf("the key was printed:\n%s%s", out, errText)
	}

	out, errText, rc = checkOutput(t, l, "gw", "some-model")
	if rc != 1 || !strings.HasPrefix(out, "gw some-model: refused on chat (HTTP 403, ") || strings.Contains(out+errText, key) {
		t.Fatalf("rc %d, plain line %q, stderr %q", rc, out, errText)
	}
}

func TestCheckRefusesAnUnknownProfileAsUsage(t *testing.T) {
	l := &launcher{dir: t.TempDir(), profileDirs: t.TempDir()}
	for _, args := range [][]string{{"nope", "m"}, {"only-one"}} {
		if out, _, rc := checkOutput(t, l, args...); rc != 2 || out != "" {
			t.Fatalf("%v: rc %d, stdout %q", args, rc, out)
		}
	}
}

// closedLoopbackPort binds an ephemeral 127.0.0.1:0 listener and closes it
// immediately, so a dial to the returned port is refused without a hardcoded
// port (Gate Rule 3).
func closedLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// TestCheckConnectionFailureNamesTheRedactedEndpoint is #1332: an unreachable
// endpoint printed `refused on anthropic (HTTP 0, ...): dial tcp ...`, naming
// the wire protocol like a provider and leaking the dial machinery. The line
// must name the redacted endpoint and the plain cause, and --json keeps its
// exact five keys with the translated note.
func TestCheckConnectionFailureNamesTheRedactedEndpoint(t *testing.T) {
	hideRouteEnv(t)
	port := closedLoopbackPort(t)
	state, profiles := t.TempDir(), t.TempDir()
	conf := fmt.Sprintf("type=apikey\napi_key=sk-test\nbase_url=http://user:s3cr3t@127.0.0.1:%d/anthropic?k=v#frag\n", port)
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles}

	want := fmt.Sprintf("gw some-model: couldn't connect to http://127.0.0.1:%d/anthropic (connection refused)", port)
	out, errText, rc := checkOutput(t, l, "gw", "some-model")
	if rc != 1 {
		t.Fatalf("rc %d, want 1; stderr %s", rc, errText)
	}
	if !strings.Contains(out, want) {
		t.Fatalf("stdout %q, want %q", out, want)
	}
	for _, banned := range []string{"dial tcp", "HTTP 0", "on anthropic", "user:s3cr3t", "k=v", "frag"} {
		if strings.Contains(out+errText, banned) {
			t.Fatalf("output carries %q:\n%s%s", banned, out, errText)
		}
	}

	out, errText, rc = checkOutput(t, l, "gw", "some-model", "--json")
	if rc != 1 {
		t.Fatalf("json rc %d, want 1; stderr %s", rc, errText)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %q", out)
	}
	if len(got) != 5 || got["ok"] != false || got["status"] != float64(0) || got["note"] != "connection refused" {
		t.Fatalf("got %v", got)
	}
}

// TestCheckPreDialFailureKeepsItsOwnWords is the other half of #1332: a failure
// read before any dial — here a sub profile with no sign-in — keeps its own
// sentence and never claims an endpoint could not be reached.
func TestCheckPreDialFailureKeepsItsOwnWords(t *testing.T) {
	state, profiles := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "claude.conf"), []byte("type=sub\nemail=a@b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles}
	out, errText, rc := checkOutput(t, l, "claude", "some-model")
	if rc != 1 {
		t.Fatalf("rc %d, want 1; stderr %s", rc, errText)
	}
	if !strings.HasPrefix(out, "claude some-model: not signed in") {
		t.Fatalf("stdout %q, want the local refusal", out)
	}
	if strings.Contains(out, "couldn't connect to") || strings.Contains(out, "HTTP 0") {
		t.Fatalf("a pre-dial failure claimed a connection failure: %q", out)
	}
}
