package bridge

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayHooksAndCoreIdentity(t *testing.T) {
	prevVer := currentCoreVersion()
	prevHooks := gateway
	defer func() {
		SetCoreVersion(prevVer)
		gateway = prevHooks
	}()

	SetCoreVersion("1.2.3-test")
	if got := CurrentCoreIdentity(); !strings.HasPrefix(got, "1.2.3-test|") {
		t.Fatalf("CurrentCoreIdentity = %q, want prefix 1.2.3-test|", got)
	}

	SetGatewayHooks(GatewayHooks{})
	if gatewayBanner("/x") != "" || gatewayBelow("1.0.0", 2, 0, 0) || gatewayInstallStep() != "" {
		t.Fatal("unset GatewayHooks should return zero values")
	}

	SetGatewayHooks(GatewayHooks{
		Banner:      func(p string) string { return "banner:" + p },
		Below:       func(out string, maj, min, pat int) bool { return maj == 8 },
		InstallStep: func() string { return "brew install cliproxyapi" },
	})
	if got := gatewayBanner("/bin/x"); got != "banner:/bin/x" {
		t.Fatalf("gatewayBanner = %q", got)
	}
	if !gatewayBelow("7.0.0", 8, 0, 0) || gatewayBelow("9.0.0", 7, 0, 0) {
		t.Fatal("gatewayBelow hook mismatch")
	}
	if got := gatewayInstallStep(); got != "brew install cliproxyapi" {
		t.Fatalf("gatewayInstallStep = %q", got)
	}
}

func TestBridgePrereqProbeAndSanitize(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeClip := filepath.Join(binDir, "cliproxyapi")
	if err := os.WriteFile(fakeClip, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	conf := filepath.Join(dir, "demo.conf")
	if err := os.WriteFile(conf, []byte("type=provider\nprovider=codex\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing auth dir -> refusal
	if why := BridgeRefusal(dir, "demo"); !strings.Contains(why, "no auth directory") {
		t.Fatalf("BridgeRefusal missing auth = %q", why)
	}
	// Symlinked auth subdir -> refusal
	authRoot := filepath.Join(dir, "auth")
	if err := os.MkdirAll(authRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	realTarget := t.TempDir()
	if err := os.Symlink(realTarget, filepath.Join(authRoot, "demo")); err != nil {
		t.Fatal(err)
	}
	if why := BridgeRefusal(dir, "demo"); !strings.Contains(why, "symlink") {
		t.Fatalf("BridgeRefusal symlink auth = %q", why)
	}
	// Real auth dir -> passes
	_ = os.Remove(filepath.Join(authRoot, "demo"))
	if err := os.MkdirAll(filepath.Join(authRoot, "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if why := BridgeRefusal(dir, "demo"); why != "" {
		t.Fatalf("BridgeRefusal valid auth = %q, want empty", why)
	}

	// Symlinked auth root -> refusal
	dir2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir2, "demo.conf"), []byte("type=provider\nprovider=codex\n"), 0o600)
	_ = os.Symlink(realTarget, filepath.Join(dir2, "auth"))
	if why := BridgeRefusal(dir2, "demo"); !strings.Contains(why, "symlink") {
		t.Fatalf("BridgeRefusal symlink auth root = %q", why)
	}

	// SanitizeAntigravityText rewrites sensitive Claude Code lines
	if got := SanitizeAntigravityText("plain text"); got != "plain text" {
		t.Fatalf("SanitizeAntigravityText plain = %q", got)
	}

	// probeHealth against local test server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":"1.0.0"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	if coreID, ok := probeHealth(port); !ok || coreID != "1.0.0" {
		t.Fatalf("probeHealth(%s) = (%q, %v), want (1.0.0, true)", port, coreID, ok)
	}
	if _, ok := probeHealthPath(port, "/nope"); ok {
		t.Fatalf("probeHealthPath(/nope) = true, want false")
	}
}
