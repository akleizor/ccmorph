package ctxwindow

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildOpenerUsesNodeExtraCA(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "trusted")
	}))
	t.Cleanup(upstream.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("CURL_CA_BUNDLE", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", caPath)

	op := BuildOpener().(*sameOriginClient)
	// Keep the real TLS transport but don't initialize net/http's process-wide proxy cache.
	op.client.Transport.(*http.Transport).Proxy = nil
	t.Cleanup(op.client.CloseIdleConnections)
	body, err := op.Open(t.Context(), Request{Method: http.MethodGet, URL: upstream.URL}, listTimeout*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "trusted" {
		t.Fatalf("opener body = %q, want trusted", body)
	}
}
