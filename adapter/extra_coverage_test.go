package adapter

import (
	"errors"
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"

	pidstate "github.com/akleizor/ccmorph/util/proc"

	"github.com/akleizor/ccmorph/util/bridge"
)

func TestPortReservationAndTokenHelpers(t *testing.T) {
	t.Parallel()

	p, err := bridge.FreePort()
	if err != nil || p <= 0 {
		t.Fatalf("bridge.FreePort() = (%d, %v)", p, err)
	}
	fd, err := reservePort(p)
	if err != nil {
		t.Fatalf("reservePort(%d): %v", p, err)
	}
	_ = syscall.Close(fd)

	// A port already actively listening must be refused by reservePort.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busyPort := ln.Addr().(*net.TCPAddr).Port
	if fd2, err := reservePort(busyPort); err == nil {
		syscall.Close(fd2)
		t.Fatalf("reservePort(%d) succeeded on an active listener", busyPort)
	}

	tok1 := newToken()
	tok2 := newToken()
	if len(tok1) < 32 || tok1 == tok2 {
		t.Fatalf("newToken produced weak/duplicate tokens: %q %q", tok1, tok2)
	}

	if got := pyOSError(&os.PathError{Op: "open", Path: "/no/such", Err: syscall.ENOENT}); got == "" {
		t.Fatal("pyOSError returned empty string")
	}
	if got := pyOSError(errors.New("plain")); got != "plain" {
		t.Fatalf("pyOSError(plain) = %q", got)
	}
}

func TestTruthy(t *testing.T) {
	t.Parallel()

	if !truthy(true) || !truthy("1") || !truthy(float64(1)) || !truthy([]any{"x"}) || !truthy(map[string]any{"a": 1}) {
		t.Fatal("truthy expected true")
	}
	if truthy(nil) || truthy(false) || truthy("") || truthy(float64(0)) || truthy([]any{}) || truthy(map[string]any{}) {
		t.Fatal("truthy expected false")
	}
}

func TestParseArgsValueOptionsAndErrors(t *testing.T) {
	t.Parallel()

	a, rc := parseArgs([]string{
		"gw",
		"--parent-pid", "123",
		"--model", "claude-sonnet-5",
		"--inbound-token-file", "/tmp/tok",
		"--ensure-config", "/tmp/cfg",
		"--ensure-port", "18080",
		"--ensure-identity", "id-1",
		"--port", "19090",
	})
	if rc != 0 || a.profile != "gw" || a.parentPID != 123 || a.model != "claude-sonnet-5" ||
		a.tokenFile == nil || *a.tokenFile != "/tmp/tok" || a.ensureConfig != "/tmp/cfg" ||
		a.ensurePort != 18080 || a.ensureIdentity != "id-1" || a.port == nil || *a.port != 19090 {
		t.Fatalf("parseArgs valid = (%+v, %d)", a, rc)
	}

	for _, bad := range [][]string{
		{"gw", "--parent-pid", "notanint"},
		{"gw", "--model"},
		{"gw", "--inbound-token-file"},
		{"gw", "--ensure-config"},
		{"gw", "--ensure-port", "bad"},
		{"gw", "--ensure-identity"},
		{"gw", "--port", "bad"},
		{"gw", "--unknown-flag"},
		{"gw", "--inbound-token", "--inbound-token-file", "/tmp/tok"},
	} {
		if _, rc := parseArgs(bad); rc == 0 {
			t.Errorf("parseArgs(%v) succeeded, want non-zero", bad)
		}
	}
}

func TestAdapterRejectsReusedParentPID(t *testing.T) {
	pid := os.Getpid()
	start, ok := pidstate.StartToken(pid)
	if !ok || start == "" {
		t.Fatal("own PID has no start token")
	}
	a, code := parseArgs([]string{"profile", "--parent-pid", strconv.Itoa(pid)})
	if code != 0 || a == nil || a.parentStart != start {
		t.Fatalf("startup did not capture parent's start token: %+v, status %d", a, code)
	}
	a.checkParent(func(int) { t.Error("adapter stopped with the original parent alive") })
	a.parentStart += "-stale"
	shutdownCode := -1
	a.checkParent(func(code int) { shutdownCode = code })
	if shutdownCode != 0 {
		t.Fatalf("adapter shutdown code = %d, want 0 after parent identity changed", shutdownCode)
	}
}
