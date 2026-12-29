package router

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/netroute"
)

func TestAskKeepsClassifierIdentityInsideRCEdge(t *testing.T) {
	// net/http caches proxy env on first use; start a fresh test process.
	const child = "CCMORPH_TEST_CLASSIFIER_EDGE_CHILD"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAskKeepsClassifierIdentityInsideRCEdge$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("classifier test child: %v\n%s", err, out)
		}
		return
	}

	dir := t.TempDir()
	ca, err := agentproxy.LoadCA(filepath.Join(dir, "edge-ca"))
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Leaf("localhost")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS := &tls.Config{Certificates: []tls.Certificate{*leaf}}
	t.Setenv("NODE_EXTRA_CA_CERTS", filepath.Join(dir, "edge-ca", "ca.pem"))

	type identity struct{ Key, Model string }
	reply := func(w http.ResponseWriter, r *http.Request) {
		got := identity{Key: r.Header.Get("x-api-key")}
		if r.URL.Path != "/v1/messages" || json.NewDecoder(r.Body).Decode(&got) != nil {
			http.Error(w, "unexpected classifier request", http.StatusBadRequest)
			return
		}
		text, _ := json.Marshal(got)
		_ = json.NewEncoder(w).Encode(object{"content": []object{{"text": string(text)}}})
	}
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(reply))
	upstream.TLS = serverTLS
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	// A trailing dot prevents net/http from exempting the target from proxying.
	base := strings.Replace(upstream.URL, "127.0.0.1", "localhost.", 1)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || !strings.HasPrefix(r.Host, "localhost.:") {
			http.Error(w, "unexpected CONNECT target", http.StatusBadRequest)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		tunnel := tls.Server(netroute.WithBufferedRead(conn, buf.Reader), serverTLS)
		req, err := http.ReadRequest(bufio.NewReader(tunnel))
		if err != nil {
			t.Error(err)
			return
		}
		defer req.Body.Close()
		// Stand in for the edge's selected route after its HTTPS rewrite.
		req.Header.Set("x-api-key", "edge-key")
		req.Body = io.NopCloser(strings.NewReader(`{"model":"edge-model"}`))
		rec := httptest.NewRecorder()
		reply(rec, req)
		res := rec.Result()
		defer res.Body.Close()
		if err := res.Write(tunnel); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	conf := filepath.Join(dir, "classifier.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\nbase_url="+base+"\napi_key=classifier-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", conf)
	cfg := Config{Classifier: &judge{Profile: "classifier", Model: "classifier-model"}}
	for _, tc := range []struct {
		name, edge string
		want       identity
	}{
		{"ordinary proxy", "", identity{"edge-key", "edge-model"}},
		{"RC edge", "ANTHROPIC_MODEL=edge-model", identity{"classifier-key", "classifier-model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CCMORPH_EDGE_ROUTE_ENV", tc.edge)
			var got identity
			if err := ask(t.Context(), cfg, "task", "classify", &got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("upstream identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}
