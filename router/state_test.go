package router

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestUpdateReportsHeldStateLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	lockPath := path + ".lock"
	lock, err := paths.OpenLockedFile(lockPath, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	const wait = 40 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- updateWithin(path, wait, func(map[string]record) error { return nil }) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), lockPath+": lock busy") {
			t.Fatalf("update error = %v; want busy error for %s", err, lockPath)
		}
	case <-time.After(10 * wait):
		lock.Close()
		<-done
		t.Fatalf("update blocked on %s", lockPath)
	}
}
