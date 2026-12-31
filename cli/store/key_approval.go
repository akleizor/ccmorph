package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// Claude Code asks "Do you want to use this API key?" on a profile's first
// launch and stores the answer in the profile config dir's .claude.json under
// customApiKeyResponses. It records the key's last 20 characters, never the
// key itself (the shape the issue's evidence shows: a rejected entry
// "ateway-test-key-0001" for a 21-character key).
const keyTailLen = 20

// keyTail is the form Claude Code compares a key against its stored answers in.
func keyTail(key string) string {
	if len(key) > keyTailLen {
		return key[len(key)-keyTailLen:]
	}
	return key
}

// KeyState is Claude Code's stored answer for one profile's API key.
type KeyState int

const (
	// KeyUnanswered: no answer is stored (or the file cannot be read). Claude
	// Code would ask the question, with No highlighted.
	KeyUnanswered KeyState = iota
	// KeyApproved: Claude Code will use the key without asking.
	KeyApproved
	// KeyRefused: Claude Code was told No and opens its login menu instead.
	KeyRefused
)

func stringList(o *ordjson.Obj, k string) ([]any, bool) {
	v, ok := o.Get(k)
	if !ok {
		return nil, true
	}
	if v == nil {
		return nil, true
	}
	list, ok := v.([]any)
	return list, ok
}

func hasString(list []any, s string) bool {
	for _, e := range list {
		if v, ok := e.(string); ok && v == s {
			return true
		}
	}
	return false
}

// keyResponses returns the customApiKeyResponses object of a decoded
// .claude.json, or nil when it is absent or not an object.
func keyResponses(doc *ordjson.Obj) *ordjson.Obj {
	if doc == nil {
		return nil
	}
	v, ok := doc.Get("customApiKeyResponses")
	if !ok {
		return nil
	}
	return ordjson.AsObj(v)
}

// KeyResponse reads the answer Claude Code stored for key in the profile home's
// .claude.json. It never writes, so doctor can call it.
func KeyResponse(home, key string) KeyState {
	path := filepath.Join(home, ".claude.json")
	if paths.IsSymlink(path) {
		return KeyUnanswered
	}
	doc, err := loadObj(path, nil)
	if err != nil || doc == nil {
		return KeyUnanswered
	}
	responses := keyResponses(doc)
	if responses == nil {
		return KeyUnanswered
	}
	tail := keyTail(key)
	approved, okA := stringList(responses, "approved")
	rejected, okR := stringList(responses, "rejected")
	// A refused key wins: it is the answer that sends Claude Code to its login menu.
	if okR && hasString(rejected, tail) {
		return KeyRefused
	}
	if okA && hasString(approved, tail) {
		return KeyApproved
	}
	return KeyUnanswered
}

// ApproveKey records key as approved in the profile's .claude.json, so Claude
// Code never asks the first-launch question. An earlier refusal for the same
// key is cleared. Every other key in the file keeps its place and value, and
// the file is rewritten only when the answer actually changes. The rewrite is
// RewriteProfileJSON's: the profile's live lock is held exclusively from the
// read to the rename, so no session, launch, picker or second approval writes
// the file under it and no write is lost (#299, #861). When the lock cannot be
// taken within the bounded wait, nothing is written and the error wraps
// ErrProfileInUse, so the caller can keep the approval for the next launch
// with SaveApproval. A symlinked or unparsable file, or a customApiKeyResponses
// that is not an object, is an error: the caller must not guess and clobber
// what Claude Code wrote.
func ApproveKey(profiles, name, key string) error {
	return ApproveKeyWithin(profiles, name, key, paths.LockWait)
}

// ApproveKeyWithin is ApproveKey with an explicit live-lock contention wait budget.
func ApproveKeyWithin(profiles, name, key string, wait time.Duration) error {
	if !profile.ValidName(name) {
		return errors.New("invalid profile name: " + name)
	}
	path := filepath.Join(profiles, name, ".claude.json")
	if paths.IsSymlink(path) {
		return errors.New(path + ": symbolic links are not allowed")
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return errors.New(path + ": not a regular file")
	}
	return RewriteProfileJSONWithin(profiles, name, path, wait, func(doc *ordjson.Obj) (bool, error) {
		return updateKeyApproval(doc, path, keyTail(key))
	}, atomicJSON)
}

func updateKeyApproval(doc *ordjson.Obj, path, tail string) (bool, error) {
	responses := keyResponses(doc)
	created := false
	if responses == nil {
		if _, ok := doc.Get("customApiKeyResponses"); ok {
			if v, _ := doc.Get("customApiKeyResponses"); v != nil {
				return false, errors.New(path + ": customApiKeyResponses is not a JSON object")
			}
		}
		responses = ordjson.New()
		doc.Set("customApiKeyResponses", responses)
		created = true
	}
	approved, okA := stringList(responses, "approved")
	if !okA {
		return false, errors.New(path + ": customApiKeyResponses.approved is not a JSON array")
	}
	rejected, okR := stringList(responses, "rejected")
	if !okR {
		return false, errors.New(path + ": customApiKeyResponses.rejected is not a JSON array")
	}
	changed := created
	if !hasString(approved, tail) {
		responses.Set("approved", append(append([]any{}, approved...), tail))
		changed = true
	}
	if hasString(rejected, tail) {
		kept := make([]any, 0, len(rejected))
		for _, e := range rejected {
			if v, ok := e.(string); ok && v == tail {
				continue
			}
			kept = append(kept, e)
		}
		responses.Set("rejected", kept)
		changed = true
	}
	if !responses.Has("rejected") {
		responses.Set("rejected", []any{})
		changed = true
	}
	return changed, nil
}

// approvalMarker names the file an approval waiting for an open session lives
// in: beside the profile's other locks, never inside the profile's own dir
// (a session's private view symlinks every entry of it). It holds no key
// material — its name is a digest of the key's last 20 characters, the part
// Claude Code itself stores in plain text (#299, promise 5).
func approvalMarker(profiles, name, key string) string {
	sum := sha256.Sum256([]byte(keyTail(key)))
	return paths.LockFilePath(filepath.Dir(profiles), name+".approve-"+hex.EncodeToString(sum[:8]))
}

// SaveApproval keeps an approval that cannot be recorded now — the profile's
// config is held by an open session or launch — for the next launch to record
// before Claude Code starts (#299). The marker is empty and owner-only.
func SaveApproval(profiles, name, key string) error {
	if !profile.ValidName(name) {
		return errors.New("invalid profile name: " + name)
	}
	p := approvalMarker(profiles, name, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := paths.OpenRegularFile(p, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// ApprovalSaved reports whether an approval is saved for key, waiting for the
// profile's open session or launch to end (#299).
func ApprovalSaved(profiles, name, key string) bool {
	if !profile.ValidName(name) {
		return false
	}
	fi, err := os.Lstat(approvalMarker(profiles, name, key))
	return err == nil && fi.Mode().IsRegular()
}

// DropApproval forgets a saved approval: it has been recorded, or Claude Code
// holds the person's own answer (#299).
func DropApproval(profiles, name, key string) {
	if !profile.ValidName(name) {
		return
	}
	os.Remove(approvalMarker(profiles, name, key))
}

// DropApprovals removes every saved approval marker of the profile, whatever
// key each was saved for — rm's cleanup, which cannot know the key (#299).
func DropApprovals(profiles, name string) {
	if !profile.ValidName(name) {
		return
	}
	dir := paths.LocksDir(filepath.Dir(profiles))
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	// ReadDir, not Glob: the state path may hold glob metacharacters.
	prefix := name + ".approve-"
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
