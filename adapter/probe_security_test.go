package adapter

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeBoundsOversizedResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[{"id":"` + strings.Repeat("a", 512) + `"}]}`))
	}))
	defer srv.Close()

	oldClient := probeClient
	oldProbeMax := maxProbeBodyBytes
	oldListingMax := maxListingBodyBytes
	probeClient = func() *http.Client { return srv.Client() }
	maxProbeBodyBytes = 64
	maxListingBodyBytes = 64
	t.Cleanup(func() {
		probeClient = oldClient
		maxProbeBodyBytes = oldProbeMax
		maxListingBodyBytes = oldListingMax
	})

	p := defaultProber()
	if status, note := p.postImpl(context.Background(), srv.URL+"/v1/messages", map[string]any{"model": "m"}, nil); status != 0 || !strings.Contains(note, "exceeded 64 bytes") {
		t.Fatalf("postImpl oversized = (%d, %q), want (0, exceeded 64 bytes)", status, note)
	}
	if got := postJSONContext(context.Background(), srv.URL+"/v1/messages", map[string]any{"model": "m"}, nil); got != nil {
		t.Fatalf("postJSON oversized = %v, want nil", got)
	}
	if _, _, err := p.inventoryListing(context.Background(), srv.URL, "k", srv.Client()); err == nil || !strings.Contains(err.Error(), "exceeded 64 bytes") {
		t.Fatalf("inventoryListing oversized err = %v, want exceeded 64 bytes", err)
	}
	if dialect, note, status := p.dialectAuto(context.Background(), srv.URL, "k", "m"); dialect != "unusable" || status != 0 || !strings.Contains(note, "exceeded 64 bytes") {
		t.Fatalf("dialectAuto oversized = (%q, %q, %d), want unusable + exceeded 64 bytes", dialect, note, status)
	}
}

func TestClassifyAndProbeRedactBaseURLUserinfo(t *testing.T) {
	rawBase := "https://alice:top-pass@example.invalid/anthropic"

	// 1. Probe transport error redacts basic-auth userinfo in *url.Error.
	oldClient := probeClient
	probeClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		})}
	}
	t.Cleanup(func() { probeClient = oldClient })

	if _, _, err := defaultProber().inventoryListing(context.Background(), rawBase, "k", nil); err == nil {
		t.Fatal("expected inventoryListing transport error")
	} else if strings.Contains(err.Error(), "top-pass") || strings.Contains(err.Error(), "alice") {
		t.Fatalf("inventoryListing error leaked userinfo: %v", err)
	} else if !strings.Contains(err.Error(), "https://example.invalid/anthropic") {
		t.Fatalf("inventoryListing error lost redacted host/path: %v", err)
	}

	// 2. Classify logs redact base_url userinfo on fallback/known paths.
	cache := filepath.Join(t.TempDir(), "cls.json")
	if err := writeCache(cache, rawBase, []Row{{Model: "m1", Dialect: "anthropic", ProbedAt: nowFn().Unix()}}); err != nil {
		t.Fatal(err)
	}

	boom := defaultProber()
	boom.inventory = func(_ context.Context, base, _ string, _ *http.Client) ([]any, []string, error) {
		return nil, nil, errors.New("inventory boom")
	}

	var stderr bytes.Buffer
	oldOut := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	_, clsErr := boom.classifyLockedContext(context.Background(), rawBase, "k", cache, "", true, nil, &classifyFallback)
	w.Close()
	os.Stderr = oldOut
	_, _ = stderr.ReadFrom(r)
	r.Close()

	if clsErr != nil {
		t.Fatalf("classifyLocked fallback err = %v", clsErr)
	}
	logged := stderr.String()
	if strings.Contains(logged, "top-pass") || strings.Contains(logged, "alice") {
		t.Fatalf("classify stderr leaked userinfo: %s", logged)
	}
	if !strings.Contains(logged, "https://example.invalid/anthropic") {
		t.Fatalf("classify stderr missing redacted URL: %s", logged)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
