package util

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type flockKey struct {
	fd, how int
}

// interruptFlock replaces flockSyscall for one test.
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

func TestOpenLockedFileRetriesInterruptedFlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	how := syscall.LOCK_EX | syscall.LOCK_NB

	t.Run("one interruption then the lock lands", func(t *testing.T) {
		injected := interruptFlock(t, func(_, _, attempt int) bool { return attempt == 1 })
		f, err := OpenLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if err != nil {
			t.Fatalf("one EINTR (injected=%d): %v", *injected, err)
		}
		defer f.Close()
		if *injected != 1 {
			t.Errorf("injected EINTRs = %d, want 1", *injected)
		}
		if err := probeFlock(path, how); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("probe flock = %v, want EWOULDBLOCK while the retried lock is held", err)
		}
	})

	t.Run("a burst of interruptions still lands", func(t *testing.T) {
		const burst = 100
		injected := interruptFlock(t, func(_, _, attempt int) bool { return attempt <= burst })
		f, err := OpenLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if err != nil {
			t.Fatalf("%d EINTRs then a lock (injected=%d): %v", burst, *injected, err)
		}
		defer f.Close()
		if *injected != burst {
			t.Errorf("injected EINTRs = %d, want %d", *injected, burst)
		}
	})

	t.Run("another error is returned without retrying", func(t *testing.T) {
		first := true
		old := flockSyscall
		flockSyscall = func(fd, how int) error {
			if first {
				first = false
				return syscall.EBADF
			}
			return syscall.Flock(fd, how)
		}
		t.Cleanup(func() { flockSyscall = old })
		f, err := OpenLockedFile(path, os.O_CREATE|os.O_RDWR, how)
		if f != nil {
			f.Close()
			t.Fatal("openLockedFile returned a file after flock failed")
		}
		if !errors.Is(err, syscall.EBADF) {
			t.Fatalf("err = %v, want EBADF", err)
		}
	})
}

func TestSharedDaemonReleaseRetriesInterruptedFlock(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "gw")
	mutexPath := base + ".lock"
	usersPath := base + ".users"
	if err := os.WriteFile(mutexPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := os.OpenFile(usersPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := testFlock(int(users.Fd()), syscall.LOCK_SH); err != nil {
		users.Close()
		t.Fatal(err)
	}
	d := SharedDaemon{State: base, Users: users}
	injected := interruptFlock(t, func(_, _, attempt int) bool { return attempt == 1 })
	var marked, lasted bool
	var markerErr, lastMutexErr, lastUsersErr error
	d.Release(func() {
		marked = true
		markerErr = probeFlock(usersPath, syscall.LOCK_EX)
	}, func() {
		lasted = true
		lastMutexErr = probeFlock(mutexPath, syscall.LOCK_EX)
		lastUsersErr = probeFlock(usersPath, syscall.LOCK_EX)
	})
	if !marked || !lasted {
		t.Fatalf("release marked=%v lasted=%v after injected EINTRs (injected=%d)", marked, lasted, *injected)
	}
	if markerErr != nil {
		t.Fatalf("users lock not released after EINTR on unlock: %v", markerErr)
	}
	if !errors.Is(lastMutexErr, syscall.EWOULDBLOCK) {
		t.Fatalf("mutex probe during release last = %v, want EWOULDBLOCK", lastMutexErr)
	}
	if !errors.Is(lastUsersErr, syscall.EWOULDBLOCK) {
		t.Fatalf("users probe during release last = %v, want EWOULDBLOCK", lastUsersErr)
	}
	if *injected != 3 {
		t.Errorf("injected EINTRs = %d, want 3", *injected)
	}
}
