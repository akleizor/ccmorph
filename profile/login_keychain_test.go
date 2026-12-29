package profile

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginKeychainPathCacheSharesOnlySuccessfulReadsForTheSameHome(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("keychain unavailable")
	home := t.TempDir()
	const want = "/keychains/fixture.keychain-db"
	if _, err := cachedLoginKeychainPath(home, func() (string, error) { return "", unavailable }); !errors.Is(err, unavailable) {
		t.Fatalf("first lookup error = %v, want %v", err, unavailable)
	}
	var successfulReads atomic.Int32
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		readers.Go(func() {
			<-start
			path, err := cachedLoginKeychainPath(home, func() (string, error) {
				successfulReads.Add(1)
				return want, nil
			})
			if err != nil || path != want {
				t.Errorf("login keychain = %q, %v; want %q", path, err, want)
			}
		})
	}
	close(start)
	readers.Wait()
	if calls := successfulReads.Load(); calls != 1 {
		t.Errorf("same HOME resolved %d times, want 1", calls)
	}
	otherHome := t.TempDir()
	const other = "/keychains/other.keychain-db"
	if path, err := cachedLoginKeychainPath(otherHome, func() (string, error) { return other, nil }); err != nil || path != other {
		t.Errorf("login keychain for another HOME = %q, %v; want %q", path, err, other)
	}
}

func TestReadLoginKeychainPathTimesOut(t *testing.T) {
	security := filepath.Join(t.TempDir(), "security")
	if err := os.WriteFile(security, []byte("#!/bin/sh\nexec /bin/sleep 10\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := keychainTimeout
	keychainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { keychainTimeout = old })

	start := time.Now()
	if got, err := readLoginKeychainPath(security); err == nil || got != "" {
		t.Fatalf("hung security returned (%q, %v), want an error", got, err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("hung security took %v, want under 1s", elapsed)
	}
}
