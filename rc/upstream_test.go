package rc

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestSidecarWrongUpstreamHostNeverProvesLiveness(t *testing.T) {
	const goodHostPort = "127.0.0.1:43117"
	var dialed []string
	dial := func(network, address string, _ time.Duration) (net.Conn, error) {
		dialed = append(dialed, network+" "+address)
		if network == "tcp" && address == goodHostPort {
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		}
		return nil, errors.New("refused")
	}
	goodURL := "http://" + goodHostPort
	wrongURL := "http://127.0.0.2:43117"
	if !upstreamListening(goodURL, dial) {
		t.Errorf("upstreamListening(%q) = false, want true for the live host:port", goodURL)
	}
	if upstreamListening(wrongURL, dial) {
		t.Errorf("upstreamListening(%q) = true, want false for a different host", wrongURL)
	}
	if len(dialed) != 2 || dialed[0] != "tcp "+goodHostPort || dialed[1] != "tcp 127.0.0.2:43117" {
		t.Errorf("dialed %v, want the exact host and port the URL names", dialed)
	}
	for _, bad := range []string{"http://127.0.0.1", "not a url", "http://127.0.0.1:0"} {
		dialed = nil
		if upstreamListening(bad, dial) {
			t.Errorf("upstreamListening(%q) = true, want false", bad)
		}
		if len(dialed) != 0 {
			t.Errorf("upstreamListening(%q) dialed %v, want no connection attempt", bad, dialed)
		}
	}
	// Exercise the real dialer too where the host permits loopback binding.
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Cleanup(func() { _ = ln.Close() })
		port := ln.Addr().(*net.TCPAddr).Port
		live := fmt.Sprintf("http://127.0.0.1:%d", port)
		wrong := fmt.Sprintf("http://127.0.0.2:%d", port)
		if !UpstreamListening(live) {
			t.Errorf("UpstreamListening(%q) = false, want true for the live listener", live)
		}
		if UpstreamListening(wrong) {
			t.Errorf("UpstreamListening(%q) = true, want false for a different host", wrong)
		}
	}
}
