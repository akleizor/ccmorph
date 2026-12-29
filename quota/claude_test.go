package quota

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeClientTrustsNodeExtraCA(t *testing.T) {
	const reply = `{"five_hour":{"utilization":17}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/oauth/usage" {
			t.Errorf("unexpected usage path: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("CURL_CA_BUNDLE", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", ca)

	client := httpClient()
	t.Cleanup(client.CloseIdleConnections)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, upstream.URL+"/api/oauth/usage", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, status, err := fetch(client, req)
	if err != nil || status != http.StatusOK || string(body) != reply {
		t.Fatalf("usage response: status=%d body=%q err=%v", status, body, err)
	}
}
