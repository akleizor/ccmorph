package paths

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// ErrNotRegular is a store name that is not a regular file: a FIFO, socket or
// device someone left under a receipt's name. It is damage to name, never a
// read to wait on.
var ErrNotRegular = errors.New("not a regular file")

// OpenRegular opens a store file for reading without ever waiting on the open:
// O_NONBLOCK keeps a FIFO or device under a receipt's name from blocking a hot
// path that holds the store lock (INTENT 8, #654), and anything but a regular
// file is refused with ErrNotRegular before a byte is read. On a regular file
// O_NONBLOCK changes nothing, so the read is the ordinary one.
func OpenRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	return f, info, nil
}

// OpenRegularFile opens path with flags|O_NONBLOCK and verifies it is a regular
// file before returning, so lock and append paths never hang on a FIFO or device.
func OpenRegularFile(path string, flags int, perm os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	return f, nil
}

// OpenLogOrNull opens path as a regular append-only log file (mode 0600),
// falling back to write-only os.DevNull when path cannot be opened so child
// stdout/stderr always receive a writable descriptor. The returned error is
// non-nil when the fallback was used.
func OpenLogOrNull(path string) (*os.File, error) {
	f, err := OpenRegularFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		return f, nil
	}
	devNull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	return devNull, err
}

// OpenDir opens a directory without waiting on a FIFO in its place.
func OpenDir(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.IsDir() {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOTDIR}
	}
	return f, nil
}

// ReadRegularFile is os.ReadFile through OpenRegular: a store file's bytes, or
// a named refusal for a name that is not a regular file.
func ReadRegularFile(path string) ([]byte, error) {
	f, _, err := OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// OpenOwnedRegular opens a non-symlink regular file owned by owner without
// blocking on FIFOs. When private is true, group/other write bits are refused.
func OpenOwnedRegular(path string, owner int, private bool) (*os.File, int64, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != owner || (private && fi.Mode().Perm()&0o022 != 0) {
		f.Close()
		return nil, 0, false
	}
	return f, fi.Size(), true
}

// ReadPrivateRegular refuses non-regular files, final symlinks, different owners,
// and group or other write bits. A positive limit bounds the body read.
func ReadPrivateRegular(path string, limit int64, owner int) ([]byte, bool) {
	f, size, ok := OpenOwnedRegular(path, owner, true)
	if !ok {
		return nil, false
	}
	defer f.Close()
	var r io.Reader = f
	if limit > 0 {
		if size > limit {
			return nil, false
		}
		r = io.LimitReader(f, limit)
	}
	b, err := io.ReadAll(r)
	return b, err == nil
}
