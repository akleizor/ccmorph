package adapter

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// fakeUpstream answers each path with its fixed status and body, counting the
// requests and keeping each body it was sent.
func fakeUpstream(t *testing.T, answers map[string][2]string) (*httptest.Server, map[string]int, map[string]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	hits, bodies := map[string]int{}, map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		hits[r.URL.Path]++
		bodies[r.URL.Path] = body
		mu.Unlock()
		a, ok := answers[r.URL.Path]
		if !ok {
			a = [2]string{"404", `{"error":{"message":"no route"}}`}
		}
		code := map[string]int{"200": 200, "400": 400, "403": 403, "404": 404, "429": 429}[a[0]]
		// An upstream that echoes the credential it was sent, as some do.
		w.WriteHeader(code)
		io.WriteString(w, strings.ReplaceAll(a[1], "$KEY", r.Header.Get("x-api-key")+r.Header.Get("Authorization")))
	}))
	t.Cleanup(srv.Close)
	return srv, hits, bodies
}

func TestCheckResultJSONIsTheContract(t *testing.T) {
	raw, _ := json.Marshal(CheckResult{OK: false, Route: "chat", Status: 403, MS: 12, Note: "denied"})
	if want := `{"ok":false,"route":"chat","status":403,"ms":12,"note":"denied"}`; string(raw) != want {
		t.Fatalf("got %s\nwant %s", raw, want)
	}
}

func TestCheckAsksEachRouteAtMostOnceAndStopsAtTheAnswer(t *testing.T) {
	srv, hits, bodies := fakeUpstream(t, map[string][2]string{
		"/v1/messages":         {"403", `{"error":{"message":"not on this route"}}`},
		"/v1/chat/completions": {"200", `{"choices":[]}`},
	})
	r := Check(srv.URL, "sk-test", "m", "", false, Routes)
	if !r.OK || r.Route != "chat" || r.Status != 200 || r.Note != "" {
		t.Fatalf("got %+v", r)
	}
	for _, p := range []string{"/v1/messages", "/v1/responses", "/v1/chat/completions"} {
		if hits[p] != 1 {
			t.Fatalf("%s asked %d times, want once: %v", p, hits[p], hits)
		}
	}
	chat := bodies["/v1/chat/completions"]
	if chat["max_tokens"] != float64(1) || chat["tools"] != nil {
		t.Fatalf("chat body is not the smallest request: %v", chat)
	}
	if bodies["/v1/responses"]["max_output_tokens"] != float64(16) {
		t.Fatalf("responses body: %v", bodies["/v1/responses"])
	}
}

func TestCheckStopsAtARefusalForEveryRoute(t *testing.T) {
	srv, hits, _ := fakeUpstream(t, map[string][2]string{"/v1/messages": {"429", `{"error":{"message":"slow down"}}`}})
	r := Check(srv.URL, "sk-test", "m", "", false, Routes)
	if r.OK || r.Status != 429 || r.Note != "slow down" || len(hits) != 1 {
		t.Fatalf("got %+v after %v", r, hits)
	}
}

func TestCheckReportsTheRelayedReasonOfTheRouteThatExists(t *testing.T) {
	srv, hits, _ := fakeUpstream(t, map[string][2]string{
		"/v1/messages": {"400", `{"error":{"message":"upstream said: {\"error\":{\"message\":\"model is retired\"}}"}}`},
	})
	r := Check(srv.URL, "sk-test", "m", "", false, Routes)
	if r.OK || r.Route != "anthropic" || r.Status != 400 || r.Note != "model is retired" {
		t.Fatalf("got %+v", r)
	}
	if hits["/v1/messages"] != 1 || hits["/v1/responses"] != 1 || hits["/v1/chat/completions"] != 1 {
		t.Fatalf("hits %v", hits)
	}
}

func TestCheckNeverPrintsTheSecret(t *testing.T) {
	const key = "sk-secret-0123456789abcdefghijklmnopqrstuvwxyz"
	// The key straddles the note's 150-rune cut: no prefix of it may survive.
	srv, _, _ := fakeUpstream(t, map[string][2]string{
		"/v1/messages": {"403", `{"error":{"message":"` + strings.Repeat("x", 140) + ` bad key $KEY"}}`},
	})
	for _, oauth := range []bool{false, true} {
		r := Check(srv.URL, key, "m", "", oauth, []string{"anthropic"})
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), key[:12]) {
			t.Fatalf("oauth=%v: the note carries the secret: %s", oauth, raw)
		}
	}
}

func TestCheckOAuthSendsTheSubscriptionHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	if r := Check(srv.URL, "tok", "claude-x", "", true, []string{"anthropic"}); !r.OK {
		t.Fatalf("got %+v", r)
	}
	if got.Get("Authorization") != "Bearer tok" || got.Get("x-api-key") != "" || got.Get("anthropic-beta") != "oauth-2025-04-20" {
		t.Fatalf("headers %v", got)
	}
}

func TestCachedRouteReadsTheClassificationCache(t *testing.T) {
	dir, base := t.TempDir(), "https://gw.example"
	cap0 := 0
	rows := []Row{{Model: "g", Dialect: "chat-noreason", Cap: &cap0}, {Model: "c", Dialect: "anthropic", Cap: &cap0},
		{Model: "u", Dialect: "unusable", Cap: &cap0}}
	if err := writeCache(cachePath(dir, base), base, rows); err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]string{"g": "chat", "c": "anthropic", "u": "", "missing": ""} {
		if got := CachedRoute(base+"/", dir, model); got != want {
			t.Fatalf("%s: got %q, want %q", model, got, want)
		}
	}
}

// A check run inside a Remote Control session reaches its upstream through a
// proxy that signs with the session's extra CA: the check must trust it, as
// quota's reads do.
func TestCheckTrustsTheSessionsExtraCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }))
	defer srv.Close()
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	if r := Check(srv.URL, "k", "m", "", false, []string{"anthropic"}); r.OK || r.Status != 0 {
		t.Fatalf("an untrusted certificate answered: %+v", r)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, block, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_EXTRA_CA_CERTS", ca)
	if r := Check(srv.URL, "k", "m", "", false, []string{"anthropic"}); !r.OK {
		t.Fatalf("the session's CA was not trusted: %+v", r)
	}
}

// timeoutError is a net.Error with no syscall underneath, as a transport
// deadline reports itself.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

// TestPlainNetErrSpeaksPlainly is #1332: a check's note carried the raw Go
// transport error (`dial tcp 127.0.0.1:59999: connect: connection refused`)
// beside an endpoint the caller names. Each cause gets a short phrase, no note
// names the dial machinery or an address, and an errno with no phrase of its
// own still unwraps to the syscall's cause.
func TestPlainNetErrSpeaksPlainly(t *testing.T) {
	dialErr := func(errno syscall.Errno) error {
		return &url.Error{Op: "Post", URL: "http://user:pw@127.0.0.1:59999/anthropic?k=v",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: errno}}}
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"refused", dialErr(syscall.ECONNREFUSED), "connection refused"},
		{"reset", dialErr(syscall.ECONNRESET), "connection reset"},
		{"host unreachable", dialErr(syscall.EHOSTUNREACH), "host unreachable"},
		{"network unreachable", dialErr(syscall.ENETUNREACH), "network unreachable"},
		{"deadline", &url.Error{Op: "Post", URL: "http://gw.example", Err: context.DeadlineExceeded}, "timed out"},
		{"canceled", context.Canceled, "canceled"},
		{"dns not found", &net.DNSError{Err: "no such host", Name: "nope.invalid", IsNotFound: true}, "host not found"},
		{"dns timeout", &net.DNSError{Err: "timeout", Name: "nope.invalid", IsTimeout: true}, "DNS lookup timed out"},
		{"dns other", &net.DNSError{Err: "server misbehaving", Name: "nope.invalid"}, "DNS lookup failed"},
		{"eof", io.EOF, "connection closed"},
		{"unexpected eof", io.ErrUnexpectedEOF, "connection closed"},
		{"unknown authority", x509.UnknownAuthorityError{}, "TLS certificate not trusted"},
		{"invalid certificate", x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: x509.Expired}, "TLS certificate invalid"},
		{"hostname", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "gw.example"}, "TLS certificate hostname mismatch"},
		{"record header", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "TLS handshake failed"},
		{"net timeout", timeoutError{}, "timed out"},
		{"unlisted errno", dialErr(syscall.EACCES), "permission denied"},
	}
	for _, c := range cases {
		got := plainNetErr(c.err)
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		if strings.Contains(got, "dial tcp") || strings.Contains(got, "59999") {
			t.Errorf("%s: leaked the dial machinery: %q", c.name, got)
		}
	}
}

// TestCheckReportsAConnectionRefusedInPlainWords is #1332 end to end: a
// closed loopback port is a connection failure whose note is the cause alone.
func TestCheckReportsAConnectionRefusedInPlainWords(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // no listener: every dial is refused
	r := Check("http://"+addr, "sk-test", "m", "", false, []string{"anthropic"})
	if r.OK || r.Status != 0 || r.Note != "connection refused" {
		t.Fatalf("got %+v", r)
	}
	if strings.Contains(r.Note, "dial tcp") || strings.Contains(r.Note, addr) {
		t.Fatalf("the note still carries the dial machinery: %q", r.Note)
	}
}
