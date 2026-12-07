package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func WriterLockPath(conf string) string {
	dir, name := filepath.Split(conf)
	return filepath.Join(dir, ".locks", strings.TrimSuffix(name, ".conf")+".lock")
}

var ErrWriterReplaced = errors.New("the writer lock file was replaced while it was being taken")

type WriterLockMode int

const (
	WriterOpenOrCreate WriterLockMode = iota
	WriterOpenExisting
	WriterCreateExclusive
)

// TakeWriterLock uses take for the caller's wait policy. An alias in held
// needs no second flock, but must still name the already locked inode.
func TakeWriterLock(path string, mode WriterLockMode, held []*os.File, take func(*os.File) error) (*os.File, error) {
	return takeWriterLock(path, mode, held, take, nil)
}

func takeWriterLock(path string, mode WriterLockMode, held []*os.File, take func(*os.File) error, afterOpen func()) (*os.File, error) {
	flags := os.O_WRONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if mode != WriterOpenExisting {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE
	}
	if mode == WriterCreateExclusive {
		flags |= os.O_EXCL
	}
	for attempt := 0; attempt < LiveLockTries; attempt++ {
		f, err := os.OpenFile(path, flags, 0o600)
		if err != nil {
			return nil, err
		}
		fi, err := f.Stat()
		if err == nil {
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || !fi.Mode().IsRegular() || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0o077 != 0 {
				err = fmt.Errorf("%s is not an owner-only regular writer lock", path)
			}
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		if afterOpen != nil {
			afterOpen()
		}
		alias := false
		for _, prev := range held {
			if pi, err := prev.Stat(); err == nil && os.SameFile(fi, pi) {
				alias = true
				break
			}
		}
		if !alias {
			if err := take(f); err != nil {
				f.Close()
				return nil, err
			}
		}
		if LockNamesPath(f, path) {
			return f, nil
		}
		f.Close()
		if mode != WriterOpenOrCreate {
			break // do not take a replacement in a cleanup of an observed file
		}
	}
	return nil, ErrWriterReplaced
}
