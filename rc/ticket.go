package rc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

type wordSeqRecord struct {
	Next   *int `json:"next"`
	Landed *int `json:"landed"`
}

func wordPaths(path string) (lockPath, seqPath string, err error) {
	if path == "" {
		return "", "", errors.New("rc: empty inference path")
	}
	parent, base, ok := splitLogicalFile(path)
	if !ok {
		return "", "", fmt.Errorf("rc: invalid inference path %q", path)
	}
	// Append without filepath.Join so the OS follows symlinks before "..".
	prefix := parent + "/." + base
	switch parent {
	case "/":
		prefix = "/." + base
	case ".":
		prefix = "." + base
	}
	return prefix + ".lock", prefix + ".seq", nil
}

func openFlock(ctx context.Context, lockPath string) (*os.File, error) {
	parent, _, ok := splitLogicalFile(lockPath)
	if !ok {
		return nil, fmt.Errorf("rc: invalid lock path %q", lockPath)
	}
	if err := os.MkdirAll(parent, PrivateDirMode); err != nil {
		return nil, err
	}
	return paths.OpenLockedFileContext(ctx, lockPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, syscall.LOCK_EX)
}

func releaseFlock(f *os.File) error {
	uerr := paths.FlockFile(int(f.Fd()), syscall.LOCK_UN)
	cerr := f.Close()
	if uerr != nil {
		return uerr
	}
	return cerr
}

func withWordLock(ctx context.Context, path string, fn func(seqPath string) error) error {
	lockPath, seqPath, err := wordPaths(path)
	if err != nil {
		return err
	}
	f, err := openFlock(ctx, lockPath)
	if err != nil {
		return err
	}
	defer releaseFlock(f)
	return fn(seqPath)
}

func readWordSeq(seqPath string) (next, landed int) {
	data, err := ReadRecordBytes(seqPath, MaxRecordBytes)
	if err != nil {
		return 1, 0
	}
	var rec wordSeqRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Next == nil || rec.Landed == nil {
		return 1, 0
	}
	return *rec.Next, *rec.Landed
}

func writeWordSeq(seqPath string, next, landed int) error {
	data, err := json.Marshal(wordSeqRecord{Next: &next, Landed: &landed})
	if err != nil {
		return err
	}
	return AtomicWrite(seqPath, data, AtomicWriteOptions{
		MkdirMode: PrivateDirMode,
	})
}

// TakeTicket reserves the caller's sequence number for path's switch file when
// a shared switch begins (#595). A later switch that finishes first records its
// higher ticket as landed so an earlier, slower switch cannot overwrite it.
func TakeTicket(ctx context.Context, path string) (int, error) {
	var ticket int
	err := withWordLock(ctx, path, func(seqPath string) error {
		nxt, landed := readWordSeq(seqPath)
		if err := writeWordSeq(seqPath, nxt+1, landed); err != nil {
			return err
		}
		ticket = nxt
		return nil
	})
	return ticket, err
}

// Overtaken reports whether a switch that started after ticket has already
// landed its word in path.
func Overtaken(ctx context.Context, ticket int, path string) (bool, error) {
	var yes bool
	err := withWordLock(ctx, path, func(seqPath string) error {
		_, landed := readWordSeq(seqPath)
		yes = landed > ticket
		return nil
	})
	return yes, err
}

// LandWord atomically writes word to path unless a later ticket (> ticket) has
// already landed. When overtaken, path is left untouched and (false, nil) is
// returned.
func LandWord(ctx context.Context, word string, ticket int, path string) (bool, error) {
	var landedNow bool
	err := withWordLock(ctx, path, func(seqPath string) error {
		nxt, landed := readWordSeq(seqPath)
		if landed > ticket {
			return nil
		}
		if err := WriteInference(word, path); err != nil {
			return err
		}
		if ticket+1 > nxt {
			nxt = ticket + 1
		}
		if err := writeWordSeq(seqPath, nxt, ticket); err != nil {
			return err
		}
		landedNow = true
		return nil
	})
	return landedNow, err
}

// Land writes a shared word by ticket (LandWord) when ticket is non-nil, or
// directly writes a per-session word (WriteInference) when ticket is nil.
func Land(ctx context.Context, word string, ticket *int, path string) (bool, error) {
	if ticket == nil {
		if err := WriteInference(word, path); err != nil {
			return false, err
		}
		return true, nil
	}
	return LandWord(ctx, word, *ticket, path)
}

// SwitchLock acquires the bridge-wide .switch.lock held across handoff
// publication, proxy acknowledgement, and word landing (#595).
func SwitchLock(ctx context.Context, bridge string) (func() error, error) {
	if bridge == "" {
		return nil, errors.New("rc: empty bridge directory")
	}
	f, err := openFlock(ctx, SwitchLockPath(bridge))
	if err != nil {
		return nil, err
	}
	return func() error { return releaseFlock(f) }, nil
}
