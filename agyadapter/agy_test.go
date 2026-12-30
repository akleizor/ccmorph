package agyadapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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
		{nil, 0, "", false},
		{errors.New(`AGY_ERROR:{"short_error":"RESOURCE_EXHAUSTED"}`), http.StatusTooManyRequests, "rate_limit_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"resource_exhausted"}`), http.StatusTooManyRequests, "rate_limit_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"UNAUTHENTICATED"}`), http.StatusUnauthorized, "authentication_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"PERMISSION_DENIED"}`), http.StatusForbidden, "permission_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"NOT_FOUND"}`), http.StatusNotFound, "not_found_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"INVALID_ARGUMENT"}`), http.StatusBadRequest, "invalid_request_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"UNAVAILABLE"}`), 529, "overloaded_error", true},
		{errors.New(`AGY_ERROR:{"short_error":"UNKNOWN_CODE"}`), 0, "", false},
		{errors.New(`AGY_ERROR:{not-json`), 0, "", false},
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
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mirrored src mode = %04o, want 0600", perm)
	}
	target, err := os.Readlink(dst)
	if err != nil || target != src {
		t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
	}
}

func TestSyncAuthSymlinkCases(t *testing.T) {
	t.Parallel()

	t.Run("missing source with no dst is no-op", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		changed, err := syncAuthSymlink(filepath.Join(dir, "missing.json"), filepath.Join(dir, "dst.json"))
		if err != nil || changed {
			t.Fatalf("syncAuthSymlink(missing) = (%v, %v), want (false, nil)", changed, err)
		}
	})

	t.Run("dangling symlink pointing to missing source is removed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "missing.json")
		dst := filepath.Join(dir, "dst.json")
		if err := os.Symlink(src, dst); err != nil {
			t.Fatal(err)
		}
		changed, err := syncAuthSymlink(src, dst)
		if err != nil || !changed {
			t.Fatalf("syncAuthSymlink(dangling) = (%v, %v), want (true, nil)", changed, err)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dangling symlink still present: err=%v", err)
		}
	})

	t.Run("already linked is idempotent no-op", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "src.json")
		dst := filepath.Join(dir, "dst.json")
		if err := os.WriteFile(src, []byte(`{"ok":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(src, dst); err != nil {
			t.Fatal(err)
		}
		changed, err := syncAuthSymlink(src, dst)
		if err != nil || changed {
			t.Fatalf("syncAuthSymlink(already linked) = (%v, %v), want (false, nil)", changed, err)
		}
	})

	t.Run("newer invalid JSON does not overwrite source", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "oauth_creds.json")
		dst := filepath.Join(dir, "dst_oauth_creds.json")
		oldTime := time.Now().Add(-time.Hour)
		if err := os.WriteFile(src, []byte(`{"token":"valid"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(src, oldTime, oldTime)
		if err := os.WriteFile(dst, []byte(`{truncated`), 0o600); err != nil {
			t.Fatal(err)
		}

		changed, err := syncAuthSymlink(src, dst)
		if err != nil || !changed {
			t.Fatalf("syncAuthSymlink(invalid json) = (%v, %v), want (true, nil)", changed, err)
		}
		gotSrc, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotSrc) != `{"token":"valid"}` {
			t.Fatalf("src was corrupted by invalid JSON: %q", gotSrc)
		}
		if target, err := os.Readlink(dst); err != nil || target != src {
			t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
		}
	})

	t.Run("newer whitespace-only file does not overwrite source", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "installation_id")
		dst := filepath.Join(dir, "dst_installation_id")
		oldTime := time.Now().Add(-time.Hour)
		if err := os.WriteFile(src, []byte("install-123"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(src, oldTime, oldTime)
		if err := os.WriteFile(dst, []byte("   \n\t "), 0o600); err != nil {
			t.Fatal(err)
		}

		changed, err := syncAuthSymlink(src, dst)
		if err != nil || !changed {
			t.Fatalf("syncAuthSymlink(whitespace) = (%v, %v), want (true, nil)", changed, err)
		}
		gotSrc, _ := os.ReadFile(src)
		if string(gotSrc) != "install-123" {
			t.Fatalf("src overwritten by whitespace: %q", gotSrc)
		}
	})

	t.Run("source newer than destination preserves source", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "oauth_creds.json")
		dst := filepath.Join(dir, "dst_oauth_creds.json")
		oldTime := time.Now().Add(-time.Hour)
		if err := os.WriteFile(dst, []byte(`{"token":"stale"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(dst, oldTime, oldTime)
		if err := os.WriteFile(src, []byte(`{"token":"fresh-src"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		changed, err := syncAuthSymlink(src, dst)
		if err != nil || !changed {
			t.Fatalf("syncAuthSymlink(src newer) = (%v, %v), want (true, nil)", changed, err)
		}
		gotSrc, _ := os.ReadFile(src)
		if string(gotSrc) != `{"token":"fresh-src"}` {
			t.Fatalf("newer src was overwritten: %q", gotSrc)
		}
		if target, err := os.Readlink(dst); err != nil || target != src {
			t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
		}
	})

	t.Run("mirror enforces 0600 permissions even when source was 0644", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "oauth_creds.json")
		dst := filepath.Join(dir, "dst_oauth_creds.json")
		oldTime := time.Now().Add(-time.Hour)
		if err := os.WriteFile(src, []byte(`{"token":"old"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(src, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(src, oldTime, oldTime)
		if err := os.WriteFile(dst, []byte(`{"token":"new-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		changed, err := syncAuthSymlink(src, dst)
		if err != nil || !changed {
			t.Fatalf("syncAuthSymlink = (%v, %v), want (true, nil)", changed, err)
		}
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("mirrored src mode = %04o, want 0600", perm)
		}
		gotSrc, _ := os.ReadFile(src)
		if string(gotSrc) != `{"token":"new-token"}` {
			t.Fatalf("src content = %q, want refreshed token", gotSrc)
		}
	})
}

func TestSyncAuthSymlinkConcurrentRefreshSafety(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	userGemini := filepath.Join(home, ".gemini")
	isoGemini := filepath.Join(userGemini, acpIsolatedGeminiDirName)
	if err := os.MkdirAll(filepath.Join(userGemini, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(isoGemini, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(userGemini, "oauth_creds.json")
	dst := filepath.Join(isoGemini, "oauth_creds.json")
	oldTime := time.Now().Add(-time.Hour)
	if err := os.WriteFile(src, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(src, oldTime, oldTime)
	if err := os.WriteFile(dst, []byte(`{"token":"rotated"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := prepareStrictACPDir(); err != nil && !errors.Is(err, os.ErrExist) {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent prepareStrictACPDir error: %v", err)
	}

	// Final state must be converged: valid rotated JSON with 0600 mode and dst symlinked to src.
	if _, err := prepareStrictACPDir(); err != nil {
		t.Fatalf("post-race prepareStrictACPDir: %v", err)
	}
	gotSrc, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotSrc) != `{"token":"rotated"}` {
		t.Fatalf("src content after concurrent refresh = %q, want rotated", gotSrc)
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("src mode after concurrent refresh = %04o, want 0600", perm)
	}
	if target, err := os.Readlink(dst); err != nil || target != src {
		t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
	}
}

func TestPrepareStrictACPDirRewritesTamperedSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	geminiDir, err := prepareStrictACPDir()
	if err != nil {
		t.Fatalf("prepareStrictACPDir: %v", err)
	}
	settingsPath := filepath.Join(geminiDir, "antigravity-cli", acpStrictCLIDirName, "settings.json")
	const want = "{\"toolPermission\":\"strict\"}\n"

	got, err := os.ReadFile(settingsPath)
	if err != nil || string(got) != want {
		t.Fatalf("initial settings.json = (%q, %v), want %q", got, err, want)
	}
	if info, err := os.Stat(settingsPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("settings.json mode = (%v, %v), want 0600", info.Mode().Perm(), err)
	}

	// Tamper with settings.json and verify prepareStrictACPDir restores strict policy.
	if err := os.WriteFile(settingsPath, []byte(`{"toolPermission":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareStrictACPDir(); err != nil {
		t.Fatalf("prepareStrictACPDir after tamper: %v", err)
	}
	got, err = os.ReadFile(settingsPath)
	if err != nil || string(got) != want {
		t.Fatalf("rewritten settings.json = (%q, %v), want %q", got, err, want)
	}
}

func TestPrepareStrictACPDirAndSyncExistingHelpers(t *testing.T) {
	t.Run("syncExistingStrictAuthSymlinks skips absent dir and syncs existing dir", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		userGemini := filepath.Join(home, ".gemini")
		isoGemini := filepath.Join(userGemini, acpIsolatedGeminiDirName)
		if err := os.MkdirAll(userGemini, 0o700); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(userGemini, "oauth_creds.json")
		if err := os.WriteFile(src, []byte(`{"token":"abc"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// When ccmorph-acp does not exist, syncExistingStrictAuthSymlinks does not create it.
		syncExistingStrictAuthSymlinks()
		if _, err := os.Stat(isoGemini); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to remain absent, got err=%v", isoGemini, err)
		}

		// Once ccmorph-acp exists, syncExistingStrictAuthSymlinks links auth files into it.
		if err := os.MkdirAll(isoGemini, 0o700); err != nil {
			t.Fatal(err)
		}
		syncExistingStrictAuthSymlinks()
		target, err := os.Readlink(filepath.Join(isoGemini, "oauth_creds.json"))
		if err != nil || target != src {
			t.Fatalf("synced link = (%q, %v), want %q", target, err, src)
		}
	})

	t.Run("prepareAgyCommand surfaces error when .gemini is blocked by a file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.WriteFile(filepath.Join(home, ".gemini"), []byte("blocker"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareAgyCommand("agy", ""); err == nil {
			t.Fatal("prepareAgyCommand succeeded with .gemini as regular file, want error")
		}
	})
}

func TestAgySystemPromptHelpersAndListModelsError(t *testing.T) {
	t.Run("agyCanSysAppend and agySessionNewMeta", func(t *testing.T) {
		if !agyCanSysAppend(json.RawMessage(`{"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}`)) {
			t.Error("agyCanSysAppend(true) = false, want true")
		}
		if agyCanSysAppend(json.RawMessage(`{"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":false}}}}}`)) {
			t.Error("agyCanSysAppend(false) = true, want false")
		}
		if agyCanSysAppend(json.RawMessage(`{bad`)) {
			t.Error("agyCanSysAppend(bad json) = true, want false")
		}

		noAppend := agySessionNewMeta("sys", false)
		if noAppend["disableBuiltInTools"] != true || noAppend["antigravity"] != nil {
			t.Errorf("agySessionNewMeta(false) = %v", noAppend)
		}
		emptyAppend := agySessionNewMeta("", true)
		if emptyAppend["antigravity"] != nil {
			t.Errorf("agySessionNewMeta(empty) = %v", emptyAppend)
		}
		withAppend := agySessionNewMeta("be concise", true)
		ag, _ := withAppend["antigravity"].(map[string]any)
		sp, _ := ag["systemPrompt"].(map[string]any)
		if sp["append"] != "be concise" {
			t.Errorf("agySessionNewMeta(append) = %v", withAppend)
		}
	})

	t.Run("listAgyModels returns error on failing cli", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		badBin := fakeAgy(t, `exit 1`)
		if _, err := listAgyModels(context.Background(), badBin); err == nil {
			t.Fatal("listAgyModels succeeded for failing binary, want error")
		}
	})
}

func TestServeEndToEnd(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_BRIDGE_KEY", "e2e-bridge-key")
	t.Setenv("CCMORPH_AGY_KEY", "")
	t.Setenv("AGY_SYSTEM_PROMPT", "append")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")

	if rc := Serve([]string{"--no-such-flag"}, ""); rc != 2 {
		t.Fatalf("Serve(bad flag) = %d, want 2", rc)
	}

	agy := fakeAgy(t, `if [ "$1" = "models" ]; then
  printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\nclaude-sonnet-5-5-low\tClaude Sonnet 5.5 (Low)\n'
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello from fake agy"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done`)

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	exitCh := make(chan int, 1)
	tmp := t.TempDir()
	go func() {
		exitCh <- Serve([]string{"--port", "0", "--tmp", tmp, "--agy", agy}, "0.6.76-test")
	}()

	portCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(r)
		if sc.Scan() {
			portCh <- sc.Text()
			return
		}
		if err := sc.Err(); err != nil {
			errCh <- err
			return
		}
		errCh <- errors.New("serve closed stdout before PORT=")
	}()

	var port string
	select {
	case line := <-portCh:
		os.Stdout = origStdout
		_ = w.Close()
		_ = r.Close()
		var ok bool
		port, ok = strings.CutPrefix(line, "PORT=")
		if !ok || port == "" {
			t.Fatalf("expected PORT=<n>, got %q", line)
		}
	case err := <-errCh:
		os.Stdout = origStdout
		_ = w.Close()
		_ = r.Close()
		t.Fatalf("read PORT: %v", err)
	case rc := <-exitCh:
		os.Stdout = origStdout
		_ = w.Close()
		_ = r.Close()
		t.Fatalf("Serve exited early with code %d", rc)
	case <-time.After(10 * time.Second):
		os.Stdout = origStdout
		_ = w.Close()
		_ = r.Close()
		t.Fatal("timed out waiting for Serve PORT=")
	}

	baseURL := "http://127.0.0.1:" + port
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	shutdown := func() int {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		select {
		case rc := <-exitCh:
			return rc
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Serve shutdown on SIGTERM")
			return -1
		}
	}

	// 1. /health (also ensures srv.Serve and signal.NotifyContext are active).
	resp, err := client.Get(baseURL + "/health")
	if err != nil {
		shutdown()
		t.Fatalf("GET /health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		shutdown()
		t.Fatalf("GET /health = %d, want 200", resp.StatusCode)
	}

	var shutOnce sync.Once
	t.Cleanup(func() {
		shutOnce.Do(func() { _ = shutdown() })
	})

	// 2. /v1/models
	modelsReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/models", nil)
	modelsReq.Header.Set("x-api-key", "e2e-bridge-key")
	modelsResp, err := client.Do(modelsReq)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	modelsBody, _ := io.ReadAll(modelsResp.Body)
	_ = modelsResp.Body.Close()
	if modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models = %d: %s", modelsResp.StatusCode, modelsBody)
	}
	if !strings.Contains(string(modelsBody), `"claude-sonnet-5-5"`) {
		t.Fatalf("/v1/models missing synthesized base model: %s", modelsBody)
	}

	// 3. /v1/messages (batch)
	batchReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","system":"be terse","messages":[{"role":"user","content":"hi"}]}`))
	batchReq.Header.Set("x-api-key", "e2e-bridge-key")
	batchResp, err := client.Do(batchReq)
	if err != nil {
		t.Fatalf("POST /v1/messages (batch): %v", err)
	}
	batchBody, _ := io.ReadAll(batchResp.Body)
	_ = batchResp.Body.Close()
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/messages (batch) = %d: %s", batchResp.StatusCode, batchBody)
	}
	if !strings.Contains(string(batchBody), "hello from fake agy") {
		t.Fatalf("batch response missing expected text: %s", batchBody)
	}

	// 4. /v1/messages (SSE stream)
	sseReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	sseReq.Header.Set("x-api-key", "e2e-bridge-key")
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("POST /v1/messages (SSE): %v", err)
	}
	sseBody, _ := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/messages (SSE) = %d: %s", sseResp.StatusCode, sseBody)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("SSE Content-Type = %q, want text/event-stream", ct)
	}
	sseText := string(sseBody)
	for _, want := range []string{"event: message_start", "hello from fake agy", "event: message_stop"} {
		if !strings.Contains(sseText, want) {
			t.Errorf("SSE stream missing %q:\n%s", want, sseText)
		}
	}

	// 5. Clean shutdown on SIGTERM.
	var exitCode int
	shutOnce.Do(func() { exitCode = shutdown() })
	if exitCode != 0 {
		t.Fatalf("Serve exit code = %d, want 0", exitCode)
	}
}
