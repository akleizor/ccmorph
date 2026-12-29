package util

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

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

func TestSharedDaemonReleaseLocks(t *testing.T) {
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
	if err := paths.FlockFile(int(users.Fd()), syscall.LOCK_SH); err != nil {
		users.Close()
		t.Fatal(err)
	}
	d := SharedDaemon{State: base, Users: users}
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
		t.Fatalf("release marked=%v lasted=%v", marked, lasted)
	}
	if markerErr != nil {
		t.Fatalf("users lock not released before marker: %v", markerErr)
	}
	if !errors.Is(lastMutexErr, syscall.EWOULDBLOCK) {
		t.Fatalf("mutex probe during release last = %v, want EWOULDBLOCK", lastMutexErr)
	}
	if !errors.Is(lastUsersErr, syscall.EWOULDBLOCK) {
		t.Fatalf("users probe during release last = %v, want EWOULDBLOCK", lastUsersErr)
	}
}
