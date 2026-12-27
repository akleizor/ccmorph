package rc

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRouteWatcherFixtureAvoidsShellAndFIFO guards the macOS-stable route
// watcher fixture: it must run the compiled test binary rather than /bin/sh
// wrapper scripts, and report poll/stop events through regular files rather
// than named FIFOs.
func TestRouteWatcherFixtureAvoidsShellAndFIFO(t *testing.T) {
	fx := newRouteWatchFixture(t, "owner-start")

	t.Run("core is compiled", func(t *testing.T) {
		core, err := os.ReadFile(fx.core)
		if err != nil {
			t.Fatalf("read fixture core %s: %v", fx.core, err)
		}
		if bytes.HasPrefix(core, []byte("#!")) {
			t.Fatalf("fixture core %s is an interpreted script, want compiled Go helper", fx.core)
		}
	})

	t.Run("signals are regular files", func(t *testing.T) {
		for name, path := range map[string]string{"poll": fx.poll.path, "stop": fx.stop.path} {
			info, err := os.Lstat(path)
			if err == nil && info.Mode()&os.ModeNamedPipe != 0 {
				t.Fatalf("fixture %s signal %s is a FIFO; use regular-file signals", name, path)
			}
			if err == nil && strings.HasSuffix(path, ".fifo") {
				t.Fatalf("fixture %s signal %s still names a FIFO", name, path)
			}
		}
	})

	t.Run("env carries no legacy shell poll", func(t *testing.T) {
		for _, entry := range fx.env() {
			for _, banned := range []string{"ROUTE_POLL_FIFO=", "ROUTE_STOP_FIFO=", "ROUTE_POLL_FLAG="} {
				if strings.HasPrefix(entry, banned) {
					t.Fatalf("fixture env still carries legacy shell-poll variable %s", entry)
				}
			}
		}
	})

	t.Run("PATH has no shell sleep wrapper", func(t *testing.T) {
		for _, entry := range fx.env() {
			if !strings.HasPrefix(entry, "PATH=") {
				continue
			}
			for _, dir := range filepath.SplitList(strings.TrimPrefix(entry, "PATH=")) {
				if dir == "" {
					continue
				}
				sleep := filepath.Join(dir, "sleep")
				data, err := os.ReadFile(sleep)
				if err == nil && bytes.HasPrefix(data, []byte("#!")) {
					t.Fatalf("fixture PATH dir %s shadows sleep with an interpreted script: %s", dir, sleep)
				}
			}
		}
	})

	t.Run("source has no legacy fixture helper", func(t *testing.T) {
		src, err := os.ReadFile("route_watcher_test.go")
		if err != nil {
			t.Fatalf("read route_watcher_test.go: %v", err)
		}
		for _, banned := range []string{"writeAdapterTestCore", "newTestFIFOSignal", "testFIFOSignal"} {
			if bytes.Contains(src, []byte(banned)) {
				t.Fatalf("route_watcher_test.go still references %s; use the compiled test binary and file signals", banned)
			}
		}
	})

	t.Run("source wires file signals and compiled exec owner", func(t *testing.T) {
		src, err := os.ReadFile("route_watcher_test.go")
		if err != nil {
			t.Fatalf("read route_watcher_test.go: %v", err)
		}
		for _, want := range []string{
			"ROUTE_POLL_FILE",
			"ROUTE_STOP_FILE",
			"ROUTE_EXEC_OWNER",
			"routeExecPostArg",
			"CCMORPH_TEST_ROUTE_POLL_FILE",
			"CCMORPH_TEST_ROUTE_STOP_FILE",
		} {
			if !bytes.Contains(src, []byte(want)) {
				t.Errorf("route_watcher_test.go does not wire %s", want)
			}
		}
	})
}
