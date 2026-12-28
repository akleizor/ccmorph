package agyadapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
  esac
done`
	agy := fakeAgy(t, script)

	client, err := startACPClient(context.Background(), agy, dir)
	if err != nil {
		t.Fatalf("startACPClient: %v", err)
	}
	defer client.close(true)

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
