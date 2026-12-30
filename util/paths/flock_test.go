package paths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

const lockCreateFlags = os.O_CREATE | os.O_RDWR

func openTestLock(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := OpenLockedFile(path, lockCreateFlags, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestOpenLockedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.lock")
	if f, err := OpenLockedFile(path, os.O_RDWR, syscall.LOCK_EX); f != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing lock: file=%v err=%v", f, err)
	}
	holder := openTestLock(t, path)
	info, err := holder.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("lock mode = %04o, want 0600", mode)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // an explicit LOCK_NB must still try the syscall
	if f, err := OpenLockedFileContext(ctx, path, os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB); f != nil || !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("contended nonblocking lock: file=%v err=%v", f, err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	openTestLock(t, path)
}

func TestFlockContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		endWait func(*os.File, context.CancelFunc) error
		want    error
	}{
		{"acquired after unlock", func(f *os.File, _ context.CancelFunc) error { return f.Close() }, nil},
		{"canceled while waiting", func(_ *os.File, cancel context.CancelFunc) error { cancel(); return nil }, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "file.lock")
				holder := openTestLock(t, path)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					f, err := OpenLockedFileContext(ctx, path, os.O_RDWR, syscall.LOCK_EX)
					if f != nil {
						f.Close()
					}
					result <- err
				}()
				synctest.Wait()
				select {
				case err := <-result:
					t.Fatalf("returned before contention ended: %v", err)
				default:
				}
				if err := tc.endWait(holder, cancel); err != nil {
					t.Fatal(err)
				}
				if err := <-result; !errors.Is(err, tc.want) {
					t.Fatalf("lock error = %v, want %v", err, tc.want)
				}
			})
		})
	}
}

func TestFlockContextBeforeWaiting(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"nil", nil, syscall.EBADF},
		{"background", context.Background(), syscall.EBADF},
		{"already canceled", canceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := FlockContext(tc.ctx, -1, syscall.LOCK_EX); !errors.Is(err, tc.want) {
				t.Errorf("FlockContext(%s, -1, LOCK_EX) = %v, want %v", tc.name, err, tc.want)
			}
		})
	}
}

func TestOpenLockedFileContextBoundsDeadlineFreeAcquire(t *testing.T) {
	for _, name := range []string{"background", "cancelable"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file.lock")
			openTestLock(t, path)
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				if name == "cancelable" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
				}
				f, err := OpenLockedFileContext(ctx, path, os.O_RDWR, syscall.LOCK_EX)
				if f != nil {
					f.Close()
				}
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), path) {
					t.Fatalf("contended lock: file=%v err=%v, want deadline error naming %s", f, err, path)
				}
			})
		})
	}
}
