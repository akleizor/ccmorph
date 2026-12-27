package rc

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// siblingPath returns path's sibling "." + basename + suffix without
// collapsing ".." in the parent, mirroring pathlib's Path.with_name.
func siblingPath(path, suffix string) string {
	p := newLogicalPath(path)
	_, parts := parseLogicalPath(string(p))
	if len(parts) == 0 {
		return ""
	}
	name := "." + parts[len(parts)-1] + suffix
	return p.parent().join(name).String()
}

// wordSeqPath is the ledger beside an inference word file, matching Python's
// _word_seq: <dir>/.<name>.seq.
func wordSeqPath(path string) string { return siblingPath(path, ".seq") }

// wordLockPath is the lock beside an inference word file, matching Python's
// _word_lock: <dir>/.<name>.lock.
func wordLockPath(path string) string { return siblingPath(path, ".lock") }

// retryFlock takes how on fd, retrying when the kernel interrupts the call.
// EINTR is asynchronous preemption, not an answer about the lock; callers pass
// the real syscall.Flock, while tests inject EINTR through the same argument.
func retryFlock(fd, how int, flock func(int, int) error) error {
	for {
		err := flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// openExclusiveLock creates lockPath owner-only and takes an exclusive flock
// on it, returning the open file whose close releases the lock.
func openExclusiveLock(lockPath string, flock func(int, int) error) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, PrivateFileMode)
	if err != nil {
		return nil, err
	}
	if err := retryFlock(int(f.Fd()), syscall.LOCK_EX, flock); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// lockWord creates path's parent directory and takes the exact per-word flock
// Python's _word_lock takes: <dir>/.<name>.lock held LOCK_EX. The caller closes
// the returned file to release it.
func lockWord(path string, flock func(int, int) error) (*os.File, error) {
	parent := newLogicalPath(path).parent().String()
	if err := os.MkdirAll(parent, PrivateDirMode); err != nil {
		return nil, err
	}
	return openExclusiveLock(wordLockPath(path), flock)
}

// wordLock is lockWord using the kernel flock for production callers.
func wordLock(path string) (*os.File, error) {
	return lockWord(path, syscall.Flock)
}

// readWordSeq reads the ledger beside path as Python's _read_word_seq does:
// JSON {"next": ..., "landed": ...}, with any read, decode, missing-key or
// conversion failure returning the fresh-ledger pair (1, 0). Python int()
// accepts JSON booleans, numeric strings and numbers with a fractional part
// (truncated toward zero), and this follows those coercions so a ledger written
// by either language stays readable by both.
func readWordSeq(path string) (int, int) {
	data, err := ReadRecordBytes(wordSeqPath(path), MaxRecordBytes)
	if err != nil {
		return 1, 0
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return 1, 0
	}
	nextRaw, ok := fields["next"]
	if !ok {
		return 1, 0
	}
	landedRaw, ok := fields["landed"]
	if !ok {
		return 1, 0
	}
	next, ok := pythonInt(nextRaw)
	if !ok {
		return 1, 0
	}
	landed, ok := pythonInt(landedRaw)
	if !ok {
		return 1, 0
	}
	return next, landed
}

// pythonInt converts one JSON value as Python's int(value) does for the JSON
// types json.loads produces: bool, number (truncated toward zero), and decimal
// string. Other values, malformed strings and out-of-range values return false
// so readWordSeq falls back to (1, 0) instead of crashing a live switch.
func pythonInt(raw json.RawMessage) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	switch s {
	case "true":
		return 1, true
	case "false":
		return 0, true
	}
	if strings.HasPrefix(s, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, false
		}
		return parsePythonIntString(text)
	}
	if !strings.ContainsAny(s, ".eE") {
		n, err := strconv.ParseInt(s, 10, strconv.IntSize)
		if err != nil {
			return 0, false
		}
		return int(n), true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	t := math.Trunc(f)
	limit := math.Ldexp(1, strconv.IntSize-1)
	if t < -limit || t >= limit {
		return 0, false
	}
	return int(int64(t)), true
}

// parsePythonIntString accepts the base-10 decimal grammar of Python's
// int(str): surrounding whitespace, an optional sign, and underscores only
// between digits.
func parsePythonIntString(text string) (int, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0, false
	}
	sign := ""
	if s[0] == '+' || s[0] == '-' {
		sign = s[:1]
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	var digits strings.Builder
	lastUnderscore := false
	for i, r := range s {
		if r == '_' {
			if i == 0 || lastUnderscore {
				return 0, false
			}
			lastUnderscore = true
			continue
		}
		if r < '0' || r > '9' {
			return 0, false
		}
		lastUnderscore = false
		digits.WriteRune(r)
	}
	if lastUnderscore || digits.Len() == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(sign+digits.String(), 10, strconv.IntSize)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

// writeWordSeq atomically publishes the ledger using Python json.dumps bytes
// (spaces after ':' and ',', key order next then landed, no trailing newline).
func writeWordSeq(path string, next, landed int) error {
	body := fmt.Sprintf(`{"next": %d, "landed": %d}`, next, landed)
	return AtomicWrite(wordSeqPath(path), []byte(body), AtomicWriteOptions{})
}

// TakeTicket claims this writer's place in line for path's shared word:
// under the per-word flock it reads the ledger and publishes next+1, returning
// the claimed ticket. A missing or malformed ledger starts at ticket 1.
func TakeTicket(path string) (int, error) {
	return takeTicket(path, syscall.Flock)
}

func takeTicket(path string, flock func(int, int) error) (int, error) {
	lock, err := lockWord(path, flock)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	next, landed := readWordSeq(path)
	if err := writeWordSeq(path, next+1, landed); err != nil {
		return 0, err
	}
	return next, nil
}

// Overtaken reports whether a switch that took a ticket after this one has
// already landed its word for path.
func Overtaken(ticket int, path string) (bool, error) {
	return overtaken(ticket, path, syscall.Flock)
}

func overtaken(ticket int, path string, flock func(int, int) error) (bool, error) {
	lock, err := lockWord(path, flock)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	_, landed := readWordSeq(path)
	return landed > ticket, nil
}

// LandWord writes word to path only if no switch with a later ticket has
// already landed. The check and write run under the per-word flock; a refused
// write leaves both the word file and ledger untouched and returns false.
func LandWord(word string, ticket int, path string) (bool, error) {
	return landWord(word, ticket, path, syscall.Flock)
}

func landWord(word string, ticket int, path string, flock func(int, int) error) (bool, error) {
	lock, err := lockWord(path, flock)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	next, landed := readWordSeq(path)
	if landed > ticket {
		return false, nil
	}
	if err := WriteInference(path, word); err != nil {
		return false, err
	}
	highest := next
	if ticket+1 > highest {
		highest = ticket + 1
	}
	if err := writeWordSeq(path, highest, ticket); err != nil {
		return false, err
	}
	return true, nil
}

// Land applies the shared-versus-session distinction Python's _land keeps: a
// nil ticket is a session's own override and is written directly with no
// ledger entry, while a non-nil ticket lands through LandWord so an earlier
// shared switch can never replace a later landed choice.
func Land(word string, ticket *int, path string) (bool, error) {
	if ticket == nil {
		if err := WriteInference(path, word); err != nil {
			return false, err
		}
		return true, nil
	}
	return LandWord(word, *ticket, path)
}

// SwitchLock creates bridgeDir and takes the exclusive flock on
// bridgeDir/.switch.lock that serializes shared switches across publishing a
// handoff, waiting for its proxy and landing the word. The returned file is
// locked until closed. This is Python's STATE / ".switch.lock" protocol.
func SwitchLock(bridgeDir string) (*os.File, error) {
	return switchLock(bridgeDir, syscall.Flock)
}

func switchLock(bridgeDir string, flock func(int, int) error) (*os.File, error) {
	p := newLogicalPath(bridgeDir)
	if err := os.MkdirAll(p.String(), PrivateDirMode); err != nil {
		return nil, err
	}
	return openExclusiveLock(p.join(".switch.lock").String(), flock)
}
