package profile

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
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
