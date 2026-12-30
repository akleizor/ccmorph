package ops

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubReply is one scripted HTTP answer a stub server sends.
type stubReply struct {
	status int
	body   string
	// headers are added to the response.
	headers map[string]string
	// hang writes the status and headers (and any body), then holds the
	// connection open until the client closes it.
	hang bool
	// truncate advertises a longer Content-Length than it sends and closes
	// the connection after the body prefix.
	truncate bool
}

// stubRequest is what a stub proxy saw.
type stubRequest struct {
	method string
	url    string
	header http.Header
}

// stubProxy is a loopback HTTP proxy that also terminates CONNECT tunnels with
// a test certificate trusted through SSL_CERT_FILE. It answers plain proxy
// requests and tunnelled ones through one reply function.
type stubProxy struct {
	URL   string
	srv   *httptest.Server
	leaf  tls.Certificate
	mu    sync.Mutex
	reqs  []stubRequest
	hits  int
	reply func(req *http.Request) stubReply
}

func (p *stubProxy) Requests() []stubRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]stubRequest(nil), p.reqs...)
}

func (p *stubProxy) Hits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits
}

// newStubProxy starts a proxy answering every request with reply (a nil reply
// answers 200 with an empty listing body).
func newStubProxy(t *testing.T, reply func(*http.Request) stubReply) *stubProxy {
	t.Helper()
	leaf, caPEM := testLeafCert(t)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	t.Setenv("CURL_CA_BUNDLE", "")
	for _, k := range []string{"NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	if reply == nil {
		reply = func(*http.Request) stubReply { return stubReply{status: 200, body: `{"data":[]}`} }
	}
	p := &stubProxy{leaf: leaf, reply: reply}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	p.URL = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

func (p *stubProxy) record(r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hits++
	p.reqs = append(p.reqs, stubRequest{method: r.Method, url: r.URL.String(), header: r.Header.Clone()})
}

func (p *stubProxy) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		p.record(r)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		writeStubReply(conn, buf, r, p.reply(r))
		return
	}
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	if buf.Reader.Buffered() > 0 {
		// Nothing should precede the tunnel payload; keep it in a reader.
		conn = &testBufferedConn{Conn: conn, r: buf.Reader}
	}
	var inner net.Conn = conn
	if strings.HasSuffix(r.Host, ":443") {
		tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{p.leaf}})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		inner = tlsConn
	}
	br := bufio.NewReader(inner)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	defer req.Body.Close()
	req.URL.Scheme = "http"
	req.URL.Host = r.Host
	p.record(req)
	writeStubReply(inner, &bufio.ReadWriter{Reader: br, Writer: bufio.NewWriter(inner)}, req, p.reply(req))
}

func writeStubReply(conn net.Conn, buf *bufio.ReadWriter, req *http.Request, rep stubReply) {
	if rep.status == 0 {
		rep.status = 200
	}
	reason := http.StatusText(rep.status)
	if reason == "" {
		reason = "Status"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", rep.status, reason)
	for k, v := range rep.headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if rep.hang || rep.truncate {
		length := len(rep.body)
		if rep.truncate {
			length += 42
		}
		fmt.Fprintf(&b, "Content-Length: %d\r\n", length)
	}
	if !rep.hang && !rep.truncate {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(rep.body))
	}
	b.WriteString("Connection: close\r\n\r\n")
	b.WriteString(rep.body)
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return
	}
	if rep.hang {
		// Hold until the client goes away.
		_, _ = io.Copy(io.Discard, conn)
	}
}

// testLeafCert builds a self-signed CA and a leaf for every test host name,
// returning the leaf and the CA PEM.
func testLeafCert(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ccmorph test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "api.anthropic.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{
			"api.anthropic.com", "gateway.invalid", "gw.example", "gw.test",
			"mapped.invalid", "proxy.invalid", "gateway.example.invalid",
			"alternate.invalid", "unreachable.invalid", "gw.example.invalid",
			"gw862.test", "gw412.test",
		},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	leaf, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return leaf, caPEM
}

// closedLoopbackURL returns a loopback URL on a port that was just free and is
// now closed, so a dial to it is refused at once.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

// useProxyEnv points the plain HTTP and HTTPS proxy variables at proxyURL and
// clears every exemption.
func useProxyEnv(t *testing.T, proxyURL string) {
	t.Helper()
	t.Setenv("HTTP_PROXY", proxyURL)
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", proxyURL)
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// lateStop forwards a timer fire after the injected delay. The unbuffered
// send must complete before we sample the delivery time, so the sample is an
// upper bound on when the probe took the fire, not the timer's scheduled time.
func lateStop(fire <-chan time.Time, stop func() bool, inject time.Duration) (<-chan time.Time, func() bool, <-chan time.Time) {
	forward := make(chan time.Time)
	quit := make(chan struct{})
	delivered := make(chan time.Time, 1)
	go func() {
		defer close(delivered)
		var firedAt time.Time
		select {
		case firedAt = <-fire:
		case <-quit:
			return
		}
		if inject > 0 {
			timer := time.NewTimer(inject)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-quit:
				return
			}
		}
		select {
		case forward <- firedAt:
			delivered <- time.Now()
		case <-quit:
		}
	}()
	return forward, func() bool {
		close(quit)
		return stop()
	}, delivered
}

func newLineReader(conn net.Conn) *bufio.Reader { return bufio.NewReader(conn) }

type testBufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *testBufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
