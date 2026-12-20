package cli

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeHelpAnswersWithoutProvisioningState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "missing-state")
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "missing-profiles")}
	out, errText, rc := dispatchOutput(t, l, "serve", "--help")
	if rc != 0 {
		t.Fatalf("serve --help rc=%d stderr=%q", rc, errText)
	}
	if !strings.HasPrefix(out, "Usage: ccmorph serve ") {
		t.Fatalf("serve --help stdout=%q", out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("serve --help provisioned state dir %s", state)
	}
}

func TestServeEndToEndAndConfReload(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	tokFile := filepath.Join(t.TempDir(), "gw.token")
	if err := os.WriteFile(tokFile, []byte("test-gw-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	// Use a token profile pointed at our local test server via anthropicURL swap
	// so we exercise the real cli resolver without spawning external adapters.
	oldAnthropic := anthropicURL
	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	anthropicURL = upURL
	defer func() { anthropicURL = oldAnthropic }()

	confPath := filepath.Join(state, "tokprof.conf")
	writeConf := func(tok string) {
		t.Helper()
		if err := os.WriteFile(confPath, []byte("type=token\ntoken="+tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Ensure mtime advances on fast filesystems so confStamp changes deterministically.
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(confPath, future, future)
	}
	writeConf("sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa")

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- l.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
		pw.Close()
	}()

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY line: %v (stderr=%q)", err, stderr.String())
	}
	if !strings.HasPrefix(readyLine, "READY pid=") {
		t.Fatalf("unexpected READY line: %q", readyLine)
	}
	_, addr, ok := strings.Cut(strings.TrimSpace(readyLine), "addr=")
	if !ok || addr == "" {
		t.Fatalf("missing addr in READY line: %q", readyLine)
	}

	call := func(path string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(`{"model":"claude-sonnet-5-5"}`))
		req.Header.Set("Authorization", "Bearer test-gw-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Initial token resolves and forwards cleanly.
	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("first call status=%d stderr=%q", st, stderr.String())
	}
	if gotAuth != "Bearer sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("gotAuth=%q", gotAuth)
	}

	// Editing tokprof.conf on disk reloads immediately without restarting serve.
	writeConf("sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb")
	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("reload call status=%d", st)
	}
	if gotAuth != "Bearer sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("reloaded gotAuth=%q", gotAuth)
	}

	// Deleting tokprof.conf evicts the cached target and returns 404.
	if err := os.Remove(confPath); err != nil {
		t.Fatal(err)
	}
	if st := call("/p/tokprof/v1/messages"); st != http.StatusNotFound {
		t.Fatalf("deleted profile status=%d, want 404", st)
	}

	close(stopCh)
	if rc := <-done; rc != 0 {
		t.Fatalf("serve exit code=%d stderr=%q", rc, stderr.String())
	}
}
