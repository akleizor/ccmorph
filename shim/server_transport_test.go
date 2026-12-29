package shim

import (
	"net/http"
	"testing"
)

func TestServerTransportSelectsLoopbackClient(t *testing.T) {
	transport := &serverTransport{loopback: &http.Client{}, remote: &http.Client{}}
	for _, tc := range []struct {
		target string
		want   *http.Client
	}{
		{"http://LOCALHOST:8080", transport.loopback},
		{"http://localhost.:8080", transport.loopback},
		{"http://127.0.0.2:8080", transport.loopback},
		{"https://api.example.com", transport.remote},
	} {
		t.Run(tc.target, func(t *testing.T) {
			if got := transport.clientFor(tc.target); got != tc.want {
				t.Errorf("clientFor(%q) = %p, want %p", tc.target, got, tc.want)
			}
		})
	}
}
