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

	// A query or fragment holding `@` stays private without hiding the dialed
	// endpoint behind `<redacted>`.
	qState, qProfiles := t.TempDir(), t.TempDir()
	qBase := fmt.Sprintf("http://bob:%s@127.0.0.1:%d/anthropic?x=a@b#c@d", "check-canary", port)
	qConf := "type=apikey\napi_key=test-key\nbase_url=" + qBase + "\n"
	if err := os.WriteFile(filepath.Join(qState, "gw.conf"), []byte(qConf), 0o600); err != nil {
		t.Fatal(err)
	}
	ql := &launcher{dir: qState, profileDirs: qProfiles}
	out, errText, rc = checkOutput(t, ql, "gw", "some-model")
	if rc != 1 {
		t.Fatalf("query-@ rc %d, want 1; stderr %s", rc, errText)
	}
	if !strings.Contains(out, want) {
		t.Fatalf("query-@ stdout %q, want %q", out, want)
	}
	for _, banned := range []string{"<redacted>", "check-canary", "x=a@b", "a@b", "c@d", "dial tcp", "HTTP 0", "on anthropic"} {
		if strings.Contains(out+errText, banned) {
			t.Fatalf("query-@ output carries %q:\n%s%s", banned, out, errText)
		}
	}
}

// TestCheckConnectionFailureIdentifiesEndpointWithQueryAt exercises the full
// check connection-failure path against an unbindable loopback port (127.0.0.1:0,
// which fails immediately without net.Listen) so a query or fragment carrying
// `@` stays private while the diagnostic still names the dialed endpoint.
func TestCheckConnectionFailureIdentifiesEndpointWithQueryAt(t *testing.T) {
	hideRouteEnv(t)
	cases := []struct {
		name   string
		base   string
		want   string
		banned []string
	}{
		{
			name:   "query with @",
			base:   "http://127.0.0.1:0/anthropic?x=a@b",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0/anthropic (",
			banned: []string{"<redacted>", "x=a@b", "a@b", "dial tcp", "HTTP 0", "on anthropic"},
		},
		{
			name:   "userinfo and @ in query and fragment",
			base:   "http://bob:" + "check-canary" + "@127.0.0.1:0/anthropic?x=a@b#c@d",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0/anthropic (",
			banned: []string{"<redacted>", "check-canary", "x=a@b", "a@b", "c@d", "dial tcp", "HTTP 0", "on anthropic"},
		},
		{
			name:   "fragment with @",
			base:   "http://127.0.0.1:0/anthropic#x=a@b",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0/anthropic (",
			banned: []string{"<redacted>", "x=a@b", "a@b", "dial tcp", "HTTP 0", "on anthropic"},
		},
		{
			name:   "host-shaped @ in query on bare host:port",
			base:   "http://127.0.0.1:0?x=a@other:8080",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0 (",
			banned: []string{"<redacted>", "other:8080", "x=a@other", "dial tcp", "HTTP 0", "on anthropic"},
		},
		{
			name:   "percent-encoded path with @ in query",
			base:   "http://bob:" + "check-canary" + "@127.0.0.1:0/team%2Fone?x=a@b",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0/team%2Fone (",
			banned: []string{"<redacted>", "check-canary", "team/one", "x=a@b", "a@b", "dial tcp", "HTTP 0", "on anthropic"},
		},
		{
			name:   "plain query and fragment",
			base:   "http://127.0.0.1:0/anthropic?k=v#frag",
			want:   "gw some-model: couldn't connect to http://127.0.0.1:0/anthropic (",
			banned: []string{"<redacted>", "k=v", "frag", "dial tcp", "HTTP 0", "on anthropic"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, profiles := t.TempDir(), t.TempDir()
			conf := "type=apikey\napi_key=test-key\nbase_url=" + tc.base + "\n"
			if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			l := &launcher{dir: state, profileDirs: profiles}
			out, errText, rc := checkOutput(t, l, "gw", "some-model")
			if rc != 1 {
				t.Fatalf("rc %d, want 1; stderr %s", rc, errText)
			}
			if !strings.HasPrefix(out, tc.want) {
				t.Fatalf("stdout %q, want prefix %q", out, tc.want)
			}
			for _, banned := range tc.banned {
				if strings.Contains(out+errText, banned) {
					t.Fatalf("output carries %q:\n%s%s", banned, out, errText)
				}
			}
		})
	}
	// Valid URLs without a local port (including profile/redact_test.go's
	// query-@ shape) and malformed credentials stay redacted without touching
	// external DNS.
	for _, tc := range []struct{ raw, want string }{
		{"https://gw.internal/api?x=a@b", "https://gw.internal/api"},
		{"https://gw.internal/api#x=a@b", "https://gw.internal/api"},
		{"https://gw.internal:8443/api?x=a@b:8080", "https://gw.internal:8443/api"},
		{"http://alice:pa?ss@proxy:3128", "http://proxy:3128"},
	} {
		if got := checkEndpoint(tc.raw); got != tc.want {
			t.Errorf("checkEndpoint(%q) = %q, want %q", tc.raw, got, tc.want)
		}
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
