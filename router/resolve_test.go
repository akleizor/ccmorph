package router

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	const otherHost = "classifier.invalid"
	firstParty := netroute.AnthropicHost
	local := classifierTLS(t, ca, firstParty, reply)
	other := classifierTLS(t, ca, otherHost, reply)
	rewrite := classifierTLS(t, ca, firstParty, func(w http.ResponseWriter, req *http.Request) {
		req.Header.Set("x-api-key", "edge-key")
		req.Body = io.NopCloser(strings.NewReader(`{"model":"edge-model"}`))
		reply(w, req)
	})
	firstPartyTarget, otherTarget := firstParty+":443", otherHost+":443"
	var edgeHits, hostHits atomic.Int32
	edge := classifierProxy(t, map[string]string{firstPartyTarget: rewrite, otherTarget: other}, &edgeHits)
	host := classifierProxy(t, map[string]string{firstPartyTarget: local}, &hostHits)
	t.Setenv("HTTPS_PROXY", edge)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("CCMORPH_STATE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "local.sh"), []byte("export HTTPS_PROXY="+host+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "classifier.conf")
	t.Setenv("MODEL_WINDOW_PROFILE_CONF", conf)
	cfg := Config{Classifier: &judge{Profile: "classifier", Model: "classifier-model"}}
	for _, tc := range []struct {
		name, host, edge   string
		want               identity
		edgeHits, hostHits int32
	}{
		{"ordinary first-party proxy", firstParty, "", identity{"edge-key", "edge-model"}, 1, 0},
		{"audit-28 third-party classifier needs the edge tunnel", otherHost, "ANTHROPIC_MODEL=edge-model", identity{"classifier-key", "classifier-model"}, 1, 0},
		{"audit-28 first-party classifier needs host egress", firstParty, "ANTHROPIC_MODEL=edge-model", identity{"classifier-key", "classifier-model"}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edgeHits.Store(0)
			hostHits.Store(0)
			t.Setenv("CCMORPH_EDGE_ROUTE_ENV", tc.edge)
			if err := os.WriteFile(conf, []byte("type=apikey\n"+"base_url=https://"+tc.host+"\n"+"api_key="+"classifier-key"), 0o600); err != nil {
				t.Fatal(err)
			}
			var got identity
			if err := ask(t.Context(), cfg, "task", "classify", &got); err != nil {
				t.Fatalf("ask: %v (edge CONNECTs: %d, host CONNECTs: %d)", err, edgeHits.Load(), hostHits.Load())
			}
			if got != tc.want {
				t.Errorf("upstream identity = %+v, want %+v", got, tc.want)
			}
			if e, h := edgeHits.Load(), hostHits.Load(); e != tc.edgeHits || h != tc.hostHits {
				t.Errorf("CONNECT counts (edge, host) = (%d, %d), want (%d, %d)", e, h, tc.edgeHits, tc.hostHits)
			}
		})
	}
}

func classifierTLS(t *testing.T, ca *agentproxy.CA, host string, handler http.HandlerFunc) string {
	t.Helper()
	leaf, err := ca.Leaf(host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*leaf}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func classifierProxy(t *testing.T, targets map[string]string, hits *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		target, ok := targets[r.Host]
		if r.Method != http.MethodConnect || !ok {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
			http.Error(w, "unexpected CONNECT target", http.StatusBadRequest)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", target)
		if err != nil {
			t.Error(err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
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
		done := make(chan struct{})
		go func() {
			defer close(done)
			io.Copy(upstream, buf.Reader)
			upstream.(*net.TCPConn).CloseWrite()
		}()
		io.Copy(conn, upstream)
		conn.Close()
		<-done
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestClassifyTaskRequestsOnlyDomain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			State     map[string]string `json:"state"`
			Questions map[string]struct {
				Type     string            `json:"type"`
				Criteria map[string]string `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode decider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		domain := request.Questions["domain"]
		if len(request.Questions) != 1 || domain.Type != "choice" || len(domain.Criteria) != 7 || request.State["task"] != "design a protocol" {
			t.Errorf("unexpected decider request: %+v", request)
		}
		for _, name := range []string{"mechanical", "code", "architecture", "design", "writing", "vision", "search"} {
			if domain.Criteria[name] != name {
				t.Errorf("domain choices missing %q: %v", name, domain.Criteria)
			}
		}
		_, _ = io.WriteString(w, `{"answers":{"domain":{"choice":"architecture"}}}`)
	}))
	t.Cleanup(srv.Close)
	r := Request{prompt: "design a protocol"}
	if err := classifyTask(t.Context(), Config{Decider: &judge{URL: srv.URL}}, &r); err != nil || r.domain != "architecture" || r.effort != "" {
		t.Fatalf("classified domain=%q effort=%q error=%v, want architecture and automatic effort", r.domain, r.effort, err)
	}
}
