package adapter

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/util/paths"
)

const (
	translatorLogMaxBytes    int64 = 8 << 20
	translatorLogGenerations       = 1
)

// rotatingLog is an io.Writer over one log file and a fixed number of older
// generations. Every file stays at or below limit: a write that would cross it
// first rotates the current file out, and a single oversized write keeps only
// the tail that fits.
type rotatingLog struct {
	mu      sync.Mutex
	path    string
	limit   int64
	backups int
	f       *os.File
	size    int64
}

func openRotatingLog(path string, limit int64, backups int) (*rotatingLog, error) {
	if backups < 0 {
		backups = 0
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		f.Close()
		return nil, err
	}
	return &rotatingLog{path: path, limit: limit, backups: backups, f: f}, nil
}

func (l *rotatingLog) backupPath(n int) string {
	return fmt.Sprintf("%s.%d", l.path, n)
}

func (l *rotatingLog) rotateLocked() error {
	var firstErr error
	if err := l.f.Close(); err != nil {
		firstErr = err
	}
	l.f = nil
	l.size = 0
	if l.backups == 0 {
		if err := os.Remove(l.path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	} else {
		if err := os.Remove(l.backupPath(l.backups)); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
		for i := l.backups; i > 1; i-- {
			if err := os.Rename(l.backupPath(i-1), l.backupPath(i)); err != nil && !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
		}
		if err := os.Rename(l.path, l.backupPath(1)); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := os.Chmod(l.path, 0o600); err != nil && firstErr == nil {
		firstErr = err
	}
	l.f = f
	return firstErr
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	payload := p
	dropped := 0
	if l.limit > 0 && int64(len(payload)) > l.limit {
		dropped = len(payload) - int(l.limit)
		payload = payload[dropped:]
	}
	if l.limit > 0 && l.size > 0 && l.size+int64(len(payload)) > l.limit {
		if err := l.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(payload)
	l.size += int64(n)
	if err != nil {
		return dropped + n, err
	}
	return len(p), nil
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// adapterStateRoot is the persistent directory for per-adapter runtime state
// and logs, so an OS temp cleanup cannot unlink files a running adapter uses.
func adapterStateRoot() string {
	stateRoot := paths.StateDir()
	if !filepath.IsAbs(stateRoot) {
		stateRoot = filepath.Join(paths.Home(), ".local", "state", "ccmorph")
	}
	return filepath.Join(stateRoot, "adapters")
}

func safeLogName(name string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, name)
	if clean == "" {
		return "adapter"
	}
	return clean
}

func newAdapterStateDir(profile string) (string, error) {
	root := adapterStateRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	prefix := fmt.Sprintf("%s-%d-", safeLogName(profile), os.Getpid())
	for attempt := 0; attempt < 5; attempt++ {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", err
		}
		dir := filepath.Join(root, prefix+hex.EncodeToString(random[:]))
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			if err := os.Chmod(dir, 0o700); err != nil {
				os.RemoveAll(dir)
				return "", err
			}
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("cannot allocate a unique adapter state directory")
}
