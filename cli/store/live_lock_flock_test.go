package store

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func probeFlock(path string, how int) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return paths.FlockFile(int(f.Fd()), how|syscall.LOCK_NB)
}

func TestLiveExclusiveLockSkipsASecondSharedHolder(t *testing.T) {
	profiles := filepath.Join(t.TempDir(), "profiles")
	if _, err := HoldLive(profiles, "p", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ReleaseLive(profiles, "p") })
	lock := paths.LiveLockPath(profiles, "p")
	other, err := paths.TakeLiveWithin(lock, syscall.LOCK_SH, paths.LockWait, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	start := time.Now()
	release, err := liveExclusiveLock(profiles, "p", "", paths.LockWait)
	elapsed := time.Since(start)
	if release != nil {
		release()
	}
	if !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("upgrade = %v, want ErrProfileInUse", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Errorf("upgrade took %v with LockWait %v; want under 200ms", elapsed, paths.LockWait)
	}
	if err := paths.FlockFile(int(other.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := probeFlock(lock, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("exclusive probe after failed upgrade = %v, want EWOULDBLOCK", err)
	}
}
