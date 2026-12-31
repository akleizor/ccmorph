package acpbridge

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestACPClientBoundsCloseWithDetachedPipeHolder(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "detached.pid")
	driver := fakeCLI(t, `python3 -I -c '
import pathlib, subprocess, sys
child = subprocess.Popen(["/bin/sleep", "15"], stdin=subprocess.DEVNULL, start_new_session=True)
pathlib.Path(sys.argv[1]).write_text(str(child.pid))
' `+paths.ShellQuote(pidFile)+` || exit 1
`+acpFakeScript("", "", false))
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(string(raw)); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	const limit = 3 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	start := time.Now()
	c, err := startACPClient(ctx, testBackend(), driver, "")
	if err != nil {
		t.Fatal(err)
	}
	c.close(false)
	if elapsed := time.Since(start); elapsed >= limit {
		t.Fatalf("ACP startup and close took %s; want under %s", elapsed, limit)
	}
}

func TestSetEffortFailsLoudWithoutSilentClamping(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "rpc.log")
	t.Setenv("ACP_TEST_LOG", logPath)
	driver := fakeCLI(t, `while IFS= read -r line; do
  printf '%s\n' "$line" >> "$ACP_TEST_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1"}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"thought_level medium is not offered for model"}}\n' "$id"
      ;;
  esac
done`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := startACPClient(ctx, testBackend(), driver, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close(true)

	err = c.setEffort(ctx, "s1", "medium")
	if err == nil {
		t.Fatal("setEffort succeeded on unsupported effort, want error")
	}
	raw, _ := os.ReadFile(logPath)
	if calls := len(bytes.Split(bytes.TrimSpace(raw), []byte("\n"))); calls != 2 {
		t.Fatalf("expected exactly 2 RPC calls (initialize + 1 set_config_option, no silent retry), got %d:\n%s", calls, raw)
	}

	// A backend with empty EffortConfigID does not send set_config_option.
	noEffort := testBackend()
	noEffort.EffortConfigID = ""
	c.backend = noEffort
	if err := c.setEffort(ctx, "s1", "medium"); err != nil {
		t.Fatalf("empty EffortConfigID should no-op, got %v", err)
	}
}
