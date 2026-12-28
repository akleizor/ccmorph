package agyadapter

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/acpbridge"
)

func fakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestACPChildDoesNotInheritCallerCredentialsOrClaudeState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "sk-caller-leak")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-caller-leak")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "aws-caller-leak")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SIMPLE", "1")
	t.Setenv("CCMORPH_AGY_KEY", "bridge-key-leak")

	dir := t.TempDir()
	envLog := filepath.Join(dir, "child.env")
	t.Setenv("AGY_TEST_ENV_LOG", envLog)
	script := `env > "$AGY_TEST_ENV_LOG"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done`
	s := NewServer(fakeAgy(t, script))
	s.WorkDir = dir
	defer s.Close()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/messages = %d: %s", rec.Code, rec.Body.String())
	}

	raw, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read child env: %v", err)
	}
	got := string(raw)
	for _, banned := range []string{
		"sk-caller-leak",
		"oauth-caller-leak",
		"aws-caller-leak",
		"CLAUDECODE=",
		"CLAUDE_CODE_SIMPLE=",
		"bridge-key-leak",
	} {
		if strings.Contains(got, banned) {
			t.Errorf("agy acp child inherited %q", banned)
		}
	}
	if !strings.Contains(got, "PATH=") || !strings.Contains(got, "HOME=") {
		t.Errorf("agy acp child missing PATH or HOME: %s", got)
	}
}

func TestAgyModelsSynthesizesBareEffortBase(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	agy := fakeAgy(t, `printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\nclaude-sonnet-5-5-low\tClaude Sonnet 5.5 (Low)\n'`)
	s := NewServer(agy)
	defer s.Close()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Data []acpbridge.Model `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	foundBase := false
	for _, m := range list.Data {
		if m.ID == "claude-sonnet-5-5" {
			foundBase = true
		}
	}
	if !foundBase {
		t.Fatalf("missing synthesized bare base model in %+v", list.Data)
	}
}

func TestClassifyAgyStructuredError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		status int
		kind   string
		ok     bool
	}{
		{errors.New(`AGY_ERROR:{"short_error":"RESOURCE_EXHAUSTED"}`), http.StatusTooManyRequests, "rate_limit_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"UNAUTHENTICATED"}`), http.StatusUnauthorized, "authentication_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"PERMISSION_DENIED"}`), http.StatusForbidden, "permission_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"UNAVAILABLE"}`), 529, "overloaded_error", true},
		{errors.New("plain error"), 0, "", false},
	}
	for _, tc := range cases {
		st, kind, ok := classifyAgyStructuredError(tc.err)
		if st != tc.status || kind != tc.kind || ok != tc.ok {
			t.Errorf("classifyAgyStructuredError(%q) = (%d, %s, %v), want (%d, %s, %v)", tc.err, st, kind, ok, tc.status, tc.kind, tc.ok)
		}
	}
}

func TestSyncAuthSymlinkMirrorsNewerRegularFileBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	dst := filepath.Join(dir, "dst.json")

	oldTime := time.Now().Add(-time.Hour)
	if err := os.WriteFile(src, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(src, oldTime, oldTime)
	if err := os.WriteFile(dst, []byte(`{"token":"refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	changed, err := syncAuthSymlink(src, dst)
	if err != nil || !changed {
		t.Fatalf("syncAuthSymlink = (%v, %v)", changed, err)
	}
	gotSrc, _ := os.ReadFile(src)
	if string(gotSrc) != `{"token":"refreshed"}` {
		t.Fatalf("src not updated: %q", gotSrc)
	}
	target, err := os.Readlink(dst)
	if err != nil || target != src {
		t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
	}
}
