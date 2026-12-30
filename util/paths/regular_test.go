package paths

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO under a receipt's name is refused at once, never waited on: a plain
// open would block until a writer appeared, holding whatever lock the reader
// holds (INTENT 8, #654). A regular file still reads whole.
func TestReadRegularFileRefusesAFIFOWithoutWaiting(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "unusable.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadRegularFile(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("a FIFO was not refused as not regular: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opening a FIFO under a receipt's name hung")
	}
	plain := filepath.Join(dir, "a.json")
	if err := os.WriteFile(plain, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadRegularFile(plain); err != nil || string(data) != `{"a":1}` {
		t.Fatalf("a regular receipt did not read: %q %v", data, err)
	}
	if _, err := ReadRegularFile(filepath.Join(dir, "gone.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing name must stay ErrNotExist for the readers' skip: %v", err)
	}
}

func TestOpenLogOrNull(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "child.log")
	if err := os.WriteFile(plain, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, want string }{
		{"regular", plain, plain},
		{"directory", dir, os.DevNull},
		{"fifo", fifo, os.DevNull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := OpenLogOrNull(tc.path)
			if f == nil {
				t.Fatalf("no log descriptor: %v", err)
			}
			defer f.Close()
			if f.Name() != tc.want || (err != nil) != (tc.want == os.DevNull) {
				t.Fatalf("opened %q, error %v; want %q", f.Name(), err, tc.want)
			}
			if _, err := f.WriteString("second\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Read(make([]byte, 1)); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("read on write-only descriptor: %v", err)
			}
		})
	}
	if got, err := os.ReadFile(plain); err != nil || string(got) != "first\nsecond\n" {
		t.Fatalf("log contents = %q, %v; want both lines", got, err)
	}
}

func TestOpenDir(t *testing.T) {
	dir := t.TempDir()
	f, err := OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadDir(-1); err != nil {
		t.Fatal(err)
	}

	plain, fifo := filepath.Join(dir, "file"), filepath.Join(dir, "fifo")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want error
	}{
		{plain, syscall.ENOTDIR},
		{fifo, syscall.ENOTDIR},
		{filepath.Join(dir, "missing"), syscall.ENOENT},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				f, err := OpenDir(tc.path)
				if f != nil {
					f.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				var pe *os.PathError
				if !errors.As(err, &pe) || pe.Path != tc.path || !errors.Is(err, tc.want) {
					t.Fatalf("OpenDir(%q) = %v, want a path error wrapping %v", tc.path, err, tc.want)
				}
			case <-time.After(LockWait):
				t.Fatalf("OpenDir(%q) blocked", tc.path)
			}
		})
	}
}
