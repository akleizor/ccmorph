package util

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// interruptFlock replaces flockSyscall for one test. answer reports whether
// the numbered call is interrupted; every other call goes to syscall.Flock.
func interruptFlock(t *testing.T, answer func(call int) bool) *int {
	t.Helper()
	calls := 0
	old := flockSyscall
	flockSyscall = func(fd, how int) error {
		calls++
		if answer(calls) {
			return syscall.EINTR
		}
		return syscall.Flock(fd, how)
	}
	t.Cleanup(func() { flockSyscall = old })
	return &calls
}

func TestOpenLockedFileRetriesInterruptedFlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	how := syscall.LOCK_EX | syscall.LOCK_NB

	t.Run("one interruption then the lock lands", func(t *testing.T) {
		calls := interruptFlock(t, func(call int) bool { return call == 1 })
		f, err := openLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if err != nil {
			t.Fatalf("one EINTR: %v", err)
		}
		defer f.Close()
		if *calls != 2 {
			t.Errorf("flock calls = %d, want 2", *calls)
		}
		probe, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		if err := syscall.Flock(int(probe.Fd()), how); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("probe flock = %v, want EWOULDBLOCK while the retried lock is held", err)
		}
	})

	t.Run("a burst of interruptions still lands", func(t *testing.T) {
		const burst = 100
		calls := interruptFlock(t, func(call int) bool { return call <= burst })
		f, err := openLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if err != nil {
			t.Fatalf("%d EINTRs then a lock: %v", burst, err)
		}
		defer f.Close()
		if *calls != burst+1 {
			t.Errorf("flock calls = %d, want %d", *calls, burst+1)
		}
	})

	t.Run("another error is returned without retrying", func(t *testing.T) {
		calls := 0
		old := flockSyscall
		flockSyscall = func(int, int) error {
			calls++
			return syscall.EBADF
		}
		t.Cleanup(func() { flockSyscall = old })
		f, err := openLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if f != nil {
			f.Close()
			t.Fatal("openLockedFile returned a file after flock failed")
		}
		if !errors.Is(err, syscall.EBADF) {
			t.Fatalf("err = %v, want EBADF", err)
		}
		if calls != 1 {
			t.Errorf("flock calls = %d, want 1", calls)
		}
	})
}

func TestSharedAdapterIdleRetriesInterruptedFlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		call int
	}{
		{"mutex lock interrupted", 1},
		{"users lock interrupted", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := AdapterBase(t.TempDir(), "gw", "k")
			if err := os.WriteFile(base+".lock", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(base, []byte("4242 9"), 0o600); err != nil {
				t.Fatal(err)
			}
			calls := interruptFlock(t, func(call int) bool { return call == tc.call })
			if !SharedAdapterIdle(base, 4242) {
				t.Fatalf("an adapter nobody holds must read as idle after EINTR (calls=%d)", *calls)
			}
			if *calls != 3 {
				t.Errorf("flock calls = %d, want 3", *calls)
			}
			if _, err := os.Stat(base); !os.IsNotExist(err) {
				t.Fatalf("idle adapter record remains: %v", err)
			}
		})
	}
}

func TestUtilFlockCallSitesRetryInterruptedFlock(t *testing.T) {
	t.Run("setupSerialize", func(t *testing.T) {
		profiles := filepath.Join(t.TempDir(), "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		calls := interruptFlock(t, func(call int) bool { return call == 1 })
		unlock, ok := setupSerialize(profiles, "gw")
		if !ok {
			t.Fatalf("setupSerialize failed after one EINTR (calls=%d)", *calls)
		}
		if *calls != 2 {
			t.Errorf("flock calls after taking the lock = %d, want 2", *calls)
		}
		unlock()
		if *calls != 3 {
			t.Errorf("flock calls after unlock = %d, want 3", *calls)
		}
	})

	t.Run("guardLiveRemoval", func(t *testing.T) {
		root := t.TempDir()
		profiles := filepath.Join(root, "profiles")
		if err := os.MkdirAll(filepath.Join(root, ".locks"), 0o700); err != nil {
			t.Fatal(err)
		}
		calls := interruptFlock(t, func(call int) bool { return call == 1 })
		release, err := guardLiveRemoval(profiles)
		if err != nil {
			t.Fatalf("guardLiveRemoval failed after one EINTR (calls=%d): %v", *calls, err)
		}
		release()
		if *calls != 2 {
			t.Errorf("flock calls = %d, want 2", *calls)
		}
	})

	t.Run("MigrateProfileHome", func(t *testing.T) {
		root := t.TempDir()
		calls := interruptFlock(t, func(call int) bool { return call == 1 })
		moved, err := MigrateProfileHome(filepath.Join(root, "legacy"), filepath.Join(root, "target"))
		if err != nil {
			t.Fatalf("MigrateProfileHome failed after one EINTR (calls=%d): %v", *calls, err)
		}
		if moved {
			t.Fatal("a missing legacy home must not report a move")
		}
		if *calls != 2 {
			t.Errorf("flock calls = %d, want 2", *calls)
		}
	})
}
