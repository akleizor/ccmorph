package rc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

const (
	// PrivateFileMode is the owner-only mode RC state records land with by
	// default, matching the tempfile.mkstemp files the Python RC writes.
	PrivateFileMode os.FileMode = 0o600

	// PrivateDirMode is the owner-only mode callers pass to AtomicWriteOptions
	// when creating a record's directory with the write.
	PrivateDirMode os.FileMode = 0o700

	// MaxRecordBytes bounds a state-record read. RC records are small JSON
	// documents; a corrupt or hostile file cannot make a reader allocate
	// without bound.
	MaxRecordBytes int64 = 1 << 20
)

// AtomicWriteOptions configures AtomicWrite. Its zero value is the Python
// write_json default: a 0600 file, a temp named "<target base>.<random>.tmp"
// in the target's directory, no directory creation and no guard.
type AtomicWriteOptions struct {
	// Mode is the final file's mode. Zero selects PrivateFileMode (0600).
	// Non-zero modes must stay owner-only (no bits outside PrivateFileMode);
	// AtomicWrite refuses anything else before creating a temp or directory.
	Mode os.FileMode
	// TempPrefix replaces the temp file's leading name; AtomicWrite appends
	// "*.tmp". It must be a file name, not a path. The edge publisher uses
	// "." + target base + "." to match its Python prefix.
	TempPrefix string
	// MkdirMode creates the parent directory first when non-zero. It must stay
	// owner-only (no bits outside PrivateDirMode); AtomicWrite refuses anything
	// else before creating the directory.
	MkdirMode os.FileMode
	// Guard runs after the temp is written and synced and before the rename.
	// Returning an error refuses the publication and removes the temp.
	Guard func() error
}

// validatePrivateFileMode enforces owner-only record files. The Python RC
// creates temp files with mkstemp (0600) and never widens their permissions;
// a caller-supplied mode that grants group, other or execution/special bits
// must not reach util/paths.AtomicWrite's pre-write chmod.
func validatePrivateFileMode(mode os.FileMode) error {
	if mode&^PrivateFileMode != 0 {
		return fmt.Errorf("rc: file mode %#o must be owner-only (at most %#o)", mode, PrivateFileMode)
	}
	return nil
}

// validatePrivateDirMode enforces owner-only directories when AtomicWrite
// creates a record's parent directory.
func validatePrivateDirMode(mode os.FileMode) error {
	if mode == 0 {
		return nil
	}
	if mode&^PrivateDirMode != 0 {
		return fmt.Errorf("rc: directory mode %#o must be owner-only (at most %#o)", mode, PrivateDirMode)
	}
	return nil
}

// AtomicWrite writes data to path through a unique temp file in the same
// directory, syncs and closes the temp, then atomically renames it over path.
// Any error removes the temp and leaves path untouched.
//
// The temp-in-place dance itself belongs to util/paths.AtomicWrite; this
// wrapper supplies the RC policy (owner-only default, Python temp naming,
// fsync before publication) without spelling a second implementation.
func AtomicWrite(path string, data []byte, opts AtomicWriteOptions) error {
	if path == "" {
		return errors.New("rc: empty atomic write path")
	}
	parentLP, base, ok := splitLogicalFile(path)
	if !ok {
		return fmt.Errorf("rc: invalid atomic write path %q", path)
	}
	parent := parentLP.String()
	mode := opts.Mode
	if mode == 0 {
		mode = PrivateFileMode
	}
	if err := validatePrivateFileMode(mode); err != nil {
		return err
	}
	if err := validatePrivateDirMode(opts.MkdirMode); err != nil {
		return err
	}
	prefix := opts.TempPrefix
	if prefix == "" {
		prefix = base + "."
	}
	if strings.ContainsAny(prefix, `/\`) {
		return errors.New("rc: temp prefix must be a file name in the target directory")
	}
	// Resolve the parent through the OS rather than filepath.Dir so paths
	// containing "link/.." follow symlinks before ".." (matching Python's
	// pathlib and os.OpenFile): util/paths.AtomicWrite calls filepath.Dir,
	// which would otherwise collapse "link/.." lexically into another directory.
	if opts.MkdirMode != 0 {
		if err := os.MkdirAll(parent, opts.MkdirMode); err != nil {
			return err
		}
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{
		Path:  filepath.Join(realParent, base),
		Temp:  prefix + "*.tmp",
		Data:  data,
		Mode:  mode,
		Sync:  true,
		Guard: opts.Guard,
	})
}

// RecordTooLargeError reports a record bigger than the reader's byte bound.
// It is returned from the opened file's metadata before the body is read, or
// if a file grows past the bound while it is read.
type RecordTooLargeError struct {
	Path  string
	Limit int64
	Size  int64
}

func (e *RecordTooLargeError) Error() string {
	return fmt.Sprintf("rc: record %s is %d bytes, limit is %d", e.Path, e.Size, e.Limit)
}

// ReadRecordBytes reads a state record through paths.OpenRegular: a FIFO,
// socket or device under the name is refused without blocking, and a regular
// file is read only up to limit bytes. A limit <= 0 selects MaxRecordBytes.
func ReadRecordBytes(path string, limit int64) ([]byte, error) {
	f, info, err := paths.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, info, path, limit)
}

func readBounded(f *os.File, info os.FileInfo, path string, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = MaxRecordBytes
	}
	if info.Size() > limit {
		return nil, &RecordTooLargeError{Path: path, Limit: limit, Size: info.Size()}
	}
	readLimit := limit
	if readLimit < 1<<62 {
		readLimit++
	}
	data, err := io.ReadAll(io.LimitReader(f, readLimit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, &RecordTooLargeError{Path: path, Limit: limit, Size: int64(len(data))}
	}
	return data, nil
}
