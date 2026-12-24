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
	"time"

	"github.com/akleizor/ccmorph/util"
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

// adapterStateRoot is the persistent directory for per-adapter translator
// logs. The unredacted runtime config never lands here: it is ephemeral and
// lives under TMPDIR so an OS temp cleanup removes it even after power loss.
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

// tetherLinkedState is written inside the ephemeral adapter directory and
// names the persistent log directory beside it, so the existing two-argument
// tether contract (`tether <adapter-pid> <state-dir>`) removes both after a
// SIGKILL without changing its argv.
const tetherLinkedState = "tether-linked-state"

// newAdapterConfigDir creates the per-launch ephemeral directory holding the
// rendered unredacted config and its active rows sidecar. It sits under
// TMPDIR; the adapter removes it on exit, the tether after a SIGKILL, and an
// OS temp purge owns it after power loss.
func newAdapterConfigDir() (string, error) {
	dir, err := os.MkdirTemp("", fmt.Sprintf("ccmorph-adapter-%d-", os.Getuid()))
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// newAdapterLogDir allocates the private persistent directory holding only the
// rotating translator log and its owner record. It records this adapter's pid
// and kernel start mark before returning, so a later sweep can reap a log
// directory whose adapter died without its exit handler or tether (power loss)
// without ever taking a live adapter's directory.
func newAdapterLogDir(profile string) (string, error) {
	root := adapterStateRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return "", err
	}
	util.SweepOwnedStateDirs(root, time.Minute)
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
			if err := util.WriteOwnerRecord(dir, os.Getpid()); err != nil {
				os.RemoveAll(dir)
				return "", err
			}
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("cannot allocate a unique adapter log directory")
}

func linkTetherState(configDir, logDir string) error {
	return os.WriteFile(filepath.Join(configDir, tetherLinkedState), []byte(logDir), 0o600)
}

// persistentLogDir reports whether path is an adapter log directory strictly
// under adapterStateRoot, so the tether never removes an arbitrary path from a
// linked-state file.
func persistentLogDir(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	clean := filepath.Clean(path)
	if clean == string(filepath.Separator) {
		return false
	}
	root := filepath.Clean(adapterStateRoot())
	rel, err := filepath.Rel(root, clean)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeAdapterDirs removes the ephemeral config directory and any persistent
// log directory linked beside it. It is idempotent and used by exit cleanup
// and by the tether after a SIGKILL.
func removeAdapterDirs(state string) {
	if state == "" {
		return
	}
	if b, err := os.ReadFile(filepath.Join(state, tetherLinkedState)); err == nil {
		if linked := strings.TrimSpace(string(b)); persistentLogDir(linked) {
			_ = os.RemoveAll(linked)
		}
	}
	_ = os.RemoveAll(state)
}
