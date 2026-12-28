package netroute

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func generateTestCA(t *testing.T) (pemBytes []byte, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "netroute-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return pemBytes, cert
}

func clearCAEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE"} {
		t.Setenv(k, "")
	}
}

func TestExtraCAs(t *testing.T) {
	dir := t.TempDir()
	pemBytes, caCert := generateTestCA(t)
	validPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(validPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(badPath, []byte("not a pem certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(dir, "missing.pem")

	t.Run("none configured", func(t *testing.T) {
		clearCAEnv(t)
		if cfg := ExtraCAs(); cfg != nil {
			t.Fatalf("ExtraCAs() = %v, want nil", cfg)
		}
	})

	t.Run("missing file returns nil", func(t *testing.T) {
		clearCAEnv(t)
		t.Setenv("NODE_EXTRA_CA_CERTS", missingPath)
		if cfg := ExtraCAs(); cfg != nil {
			t.Fatalf("ExtraCAs() = %v, want nil", cfg)
		}
	})

	t.Run("invalid PEM returns nil", func(t *testing.T) {
		clearCAEnv(t)
		t.Setenv("NODE_EXTRA_CA_CERTS", badPath)
		if cfg := ExtraCAs(); cfg != nil {
			t.Fatalf("ExtraCAs() = %v, want nil", cfg)
		}
	})

	for _, envVar := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE"} {
		t.Run("loads from "+envVar, func(t *testing.T) {
			clearCAEnv(t)
			if envVar != "NODE_EXTRA_CA_CERTS" {
				t.Setenv("NODE_EXTRA_CA_CERTS", missingPath)
			}
			t.Setenv(envVar, validPath)
			cfg := ExtraCAs()
			if cfg == nil || cfg.RootCAs == nil {
				t.Fatalf("ExtraCAs() = %v, want non-nil TLS config with RootCAs", cfg)
			}
			if _, err := caCert.Verify(x509.VerifyOptions{Roots: cfg.RootCAs}); err != nil {
				t.Fatalf("ExtraCAs RootCAs did not trust %s cert: %v", envVar, err)
			}
		})
	}
}
