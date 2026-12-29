package util

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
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
	d.ReleaseContext(t.Context(), func() {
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

func TestSharedDaemonReleaseContextDropsHoldOnMutexDeadlineAudit21(t *testing.T) {
	d := SharedDaemon{State: filepath.Join(t.TempDir(), "gw")}
	peer, users, _, err := d.Acquire(t.Context(), false)
	if peer != nil {
		defer peer.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	d.Users = users
	t.Cleanup(func() { _ = users.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	var marked, lasted bool
	go func() {
		defer close(done)
		d.ReleaseContext(ctx, func() { marked = true }, func() { lasted = true })
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = peer.Close()
		<-done
		t.Fatal("release did not return while the peer held the mutex")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("release returned before the mutex wait expired: %v", ctx.Err())
	}
	if !marked || lasted || d.Users != nil || OthersHold(d.UsersPath()) {
		t.Fatalf("release: marker ran=%v, last ran=%v, users file=%v, users locked=%v", marked, lasted, d.Users, OthersHold(d.UsersPath()))
	}
}

func TestRouteHoldSIGQUITExitsCleanlyAndReleasesLock(t *testing.T) {
	if p := os.Getenv("CCMORPH_ROUTE_HOLD_HELPER"); p != "" {
		os.Exit(routeHold([]string{p}, nil, os.Stdout, os.Stderr))
	}
	usersPath := filepath.Join(t.TempDir(), "prov.users")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRouteHoldSIGQUITExitsCleanlyAndReleasesLock$")
	cmd.Env = append(os.Environ(), "CCMORPH_ROUTE_HOLD_HELPER="+usersPath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	one := make([]byte, 1)
	if _, err := io.ReadFull(stdout, one); err != nil || one[0] != '1' {
		t.Fatalf("route-hold readiness read = %q, err=%v", one, err)
	}
	if err := probeFlock(usersPath, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("users lock while route-hold alive = %v, want EWOULDBLOCK", err)
	}
	if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("route-hold exited non-zero on SIGQUIT: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("route-hold did not exit on SIGQUIT")
	}
	if err := probeFlock(usersPath, syscall.LOCK_EX); err != nil {
		t.Fatalf("users lock still held after route-hold SIGQUIT: %v", err)
	}
}
