package paths

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func writerNB(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }

func TestTakeWriterLockRetriesAnUnlinkedInode(t *testing.T) {
	path := WriterLockPath(filepath.Join(t.TempDir(), "work.conf"))
	opens := 0
	f, err := takeWriterLock(path, WriterOpenOrCreate, nil, writerNB, func() {
		opens++
		if opens == 1 {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if opens != 2 || !LockNamesPath(f, path) {
		t.Fatalf("acquisition did not retry the detached inode: opens=%d", opens)
	}
	if _, err := TakeWriterLock(path, WriterOpenExisting, nil, writerNB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("nonblocking take did not see the holder: %v", err)
	}
}

func TestTakeWriterLockBoundsReplacementRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "work.lock")
	attempts := 0
	_, err := takeWriterLock(path, WriterOpenOrCreate, nil, writerNB, func() {
		attempts++
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, ErrWriterReplaced) || attempts != LiveLockTries {
		t.Fatalf("attempts=%d, err=%v", attempts, err)
	}
}

func TestTakeWriterLockVerifiesAnAliasBeforeSkippingFlock(t *testing.T) {
	root := t.TempDir()
	path, alias := filepath.Join(root, "a.lock"), filepath.Join(root, "b.lock")
	f, err := TakeWriterLock(path, WriterOpenOrCreate, nil, writerNB)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	b, err := TakeWriterLock(alias, WriterOpenExisting, []*os.File{f}, writerNB)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	if _, err := takeWriterLock(alias, WriterOpenExisting, []*os.File{f}, writerNB, func() {
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
	}); !errors.Is(err, ErrWriterReplaced) {
		t.Fatalf("detached alias accepted: %v", err)
	}
}

func TestTakeWriterLockRefusesLinksAndNonregularFiles(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link.lock")
	if err := os.Symlink(filepath.Join(root, "sentinel"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := TakeWriterLock(link, WriterOpenOrCreate, nil, writerNB); !IsLinkErr(err) {
		t.Fatalf("link: %v", err)
	}
	fifo := filepath.Join(root, "pipe.lock")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TakeWriterLock(fifo, WriterOpenOrCreate, nil, writerNB); err == nil {
		t.Fatal("FIFO accepted")
	}
}
