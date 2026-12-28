package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

type flockKey struct {
	fd, how int
}

func interruptFlock(t *testing.T, answer func(fd, how, attempt int) bool) *int {
	t.Helper()
	attempts := make(map[flockKey]int)
	injected := 0
	old := flockSyscall
	flockSyscall = func(fd, how int) error {
		key := flockKey{fd: fd, how: how}
		attempts[key]++
		if answer(fd, how, attempts[key]) {
			injected++
			return syscall.EINTR
		}
		return syscall.Flock(fd, how)
	}
	t.Cleanup(func() { flockSyscall = old })
	return &injected
}

func testFlock(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func probeFlock(path string, how int) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return testFlock(int(f.Fd()), how|syscall.LOCK_NB)
}

func TestLiveExclusiveLockSkipsASecondSharedHolder(t *testing.T) {
	t.Cleanup(setLockWait(time.Second))
	profiles := filepath.Join(t.TempDir(), "profiles")
	if _, err := HoldLive(profiles, "p", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ReleaseLive(profiles, "p") })
	lock := paths.LiveLockPath(profiles, "p")
	other, err := paths.TakeLive(lock, syscall.LOCK_SH, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	start := time.Now()
	release, err := liveExclusiveLock(profiles, "p", "")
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
	if err := testFlock(int(other.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := probeFlock(lock, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("exclusive probe after failed upgrade = %v, want EWOULDBLOCK", err)
	}
}

func TestStoreFlockCallSitesRetryInterruptedFlock(t *testing.T) {
	t.Run("setupSerialize", func(t *testing.T) {
		profiles := filepath.Join(t.TempDir(), "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		unlockAttempts := 0
		injected := interruptFlock(t, func(fd, how, attempt int) bool {
			if how == syscall.LOCK_UN {
				unlockAttempts++
			}
			return attempt == 1
		})
		unlock, ok := setupSerialize(profiles, "gw")
		if !ok {
			t.Fatalf("setupSerialize failed after injected EINTR (injected=%d)", *injected)
		}
		if *injected != 1 {
			t.Errorf("injected EINTRs after taking the lock = %d, want 1", *injected)
		}
		lockPath := filepath.Join(filepath.Dir(profiles), ".locks", "gw.lock")
		if err := probeFlock(lockPath, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
			unlock()
			t.Fatalf("setupSerialize lock probe = %v, want EWOULDBLOCK after retry", err)
		}
		unlock()
		if *injected != 2 {
			t.Errorf("injected EINTRs after unlock = %d, want 2", *injected)
		}
		if unlockAttempts < 2 {
			t.Errorf("unlock attempts = %d, want a retry after the injected EINTR", unlockAttempts)
		}
	})

	t.Run("guardLiveRemoval", func(t *testing.T) {
		root := t.TempDir()
		profiles := filepath.Join(root, "profiles")
		if err := os.MkdirAll(filepath.Join(root, ".locks"), 0o700); err != nil {
			t.Fatal(err)
		}
		injected := interruptFlock(t, func(_, _, attempt int) bool { return attempt == 1 })
		release, err := guardLiveRemoval(profiles)
		if err != nil {
			t.Fatalf("guardLiveRemoval failed after injected EINTR (injected=%d): %v", *injected, err)
		}
		if *injected != 1 {
			release()
			t.Fatalf("injected EINTRs = %d, want 1", *injected)
		}
		if err := probeFlock(liveRemovalGuardPath(profiles), syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
			release()
			t.Fatalf("guard probe during hold = %v, want EWOULDBLOCK", err)
		}
		release()
	})

	t.Run("RemoveLive", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		profiles := filepath.Join(home, ".config/ccmorph/profiles")
		lock := paths.LiveLockPath(profiles, "p")
		if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		injected := interruptFlock(t, func(fd, how, attempt int) bool {
			return how == syscall.LOCK_EX|syscall.LOCK_NB && attempt == 1
		})
		if err := RemoveLive(profiles, "p"); err != nil {
			t.Fatalf("RemoveLive failed after EINTR on the live lock (injected=%d): %v", *injected, err)
		}
		if *injected != 1 {
			t.Errorf("injected EINTRs = %d, want 1", *injected)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("RemoveLive left the lock behind: %v", err)
		}
	})

	t.Run("historyLock", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "history.jsonl")
		unlockAttempts := 0
		injected := interruptFlock(t, func(fd, how, attempt int) bool {
			if how == syscall.LOCK_UN {
				unlockAttempts++
			}
			return how == syscall.LOCK_UN && attempt == 1
		})
		unlock, ok := historyLock(target)
		if !ok {
			t.Fatalf("historyLock failed (injected=%d)", *injected)
		}
		if *injected != 0 {
			t.Errorf("injected EINTRs before unlock = %d, want 0", *injected)
		}
		unlock()
		if *injected != 1 {
			t.Errorf("injected EINTRs after unlock = %d, want 1", *injected)
		}
		if unlockAttempts < 2 {
			t.Errorf("unlock attempts = %d, want a retry after the injected EINTR", unlockAttempts)
		}
	})

	t.Run("liveExclusiveLock", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		profiles := filepath.Join(home, ".config/ccmorph/profiles")
		live, why := HoldLive(profiles, "p", nil)
		if live == nil {
			t.Fatalf("HoldLive: %v", why)
		}
		t.Cleanup(func() { ReleaseLive(profiles, "p") })
		restore := setLockWait(0)
		defer restore()
		injected := interruptFlock(t, func(fd, how, attempt int) bool {
			return fd == int(live.Fd()) && how == syscall.LOCK_SH && attempt == 1
		})
		release, err := liveExclusiveLock(profiles, "p", "")
		if err != nil {
			t.Fatalf("liveExclusiveLock: %v", err)
		}
		lock := paths.LiveLockPath(profiles, "p")
		if err := probeFlock(lock, syscall.LOCK_SH); !errors.Is(err, syscall.EWOULDBLOCK) {
			release()
			t.Fatalf("shared probe during exclusive write = %v, want EWOULDBLOCK", err)
		}
		release()
		if *injected != 1 {
			t.Errorf("injected EINTRs = %d, want 1 on the shared re-take", *injected)
		}
		if err := probeFlock(lock, syscall.LOCK_SH); err != nil {
			t.Fatalf("live lock not shared after EINTR on re-share: %v", err)
		}
		if err := probeFlock(lock, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("exclusive probe after release = %v, want EWOULDBLOCK", err)
		}
	})

	t.Run("setupProfile live lock", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		profiles := filepath.Join(home, ".config/ccmorph/profiles")
		if err := os.MkdirAll(filepath.Join(profiles, "p"), 0o700); err != nil {
			t.Fatal(err)
		}
		live, why := HoldLive(profiles, "p", nil)
		if live == nil {
			t.Fatalf("HoldLive: %v", why)
		}
		t.Cleanup(func() { ReleaseLive(profiles, "p") })
		liveFD := int(live.Fd())
		injected := interruptFlock(t, func(fd, how, attempt int) bool {
			if fd != liveFD {
				return false
			}
			if how != syscall.LOCK_EX|syscall.LOCK_NB && how != syscall.LOCK_SH {
				return false
			}
			return attempt == 1
		})
		var notes, errs []string
		if !SetupProfile(profiles, "p", "gateway",
			func(s string) { notes = append(notes, s) },
			func(s string) { errs = append(errs, s) }) {
			t.Fatalf("SetupProfile failed after EINTR on the live lock: %v", errs)
		}
		if len(errs) != 0 {
			t.Fatalf("SetupProfile reported errors: %v", errs)
		}
		joined := strings.Join(notes, "\n")
		if strings.Contains(joined, "another launch of 'p' is live or starting") {
			t.Fatalf("setupProfile lost the exclusive live lock after EINTR: %s", joined)
		}
		if *injected != 2 {
			t.Errorf("injected EINTRs on the live lock = %d, want upgrade and re-share (2)", *injected)
		}
		if err := probeFlock(paths.LiveLockPath(profiles, "p"), syscall.LOCK_SH); err != nil {
			t.Fatalf("live lock not shared after setupProfile re-share EINTR: %v", err)
		}
	})
}
