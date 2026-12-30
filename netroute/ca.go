package netroute

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"os"
	"syscall"
)

// ExtraCAs is the TLS config that also trusts the extra CA a Claude Code
// session trusts (NODE_EXTRA_CA_CERTS): inside a Remote Control session the
// route to Anthropic is a local proxy signing with that CA. A corporate
// bundle named by SSL_CERT_FILE or CURL_CA_BUNDLE is trusted the same way.
// nil when none names a readable certificate, which keeps Go's own default.
func ExtraCAs() *tls.Config {
	return ExtraCAsFrom(os.Getenv)
}

// ExtraCAsFrom returns a TLS config that adds the first nonempty CA bundle
// found via NODE_EXTRA_CA_CERTS, SSL_CERT_FILE, or CURL_CA_BUNDLE, in that order.
// A nil getenv uses os.Getenv. A missing or invalid bundle leaves the default
// trust configuration in place by returning nil.
func ExtraCAsFrom(getenv func(string) string) *tls.Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	var pem []byte
	for _, name := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE"} {
		path := getenv(name)
		if path == "" {
			continue
		}
		if b, err := readRegularCAFile(path); err == nil && len(b) > 0 {
			pem = b
			break
		}
	}
	if len(pem) == 0 {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil
	}
	return &tls.Config{RootCAs: pool}
}

func readRegularCAFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return io.ReadAll(f)
}
