package acpbridge

import (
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
