package util

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// mv moves a profile whose sign-in Claude Code keeps as a generic password
// named for the profile's config dir. The item's payload belongs to Claude
// Code, not to ccmorph: mv changes only the service attribute of the exact
// item in place (INTENT 3, 5 and 6; the architecture's ownership rule), and
// every question the move cannot answer with a name — a locked keychain, an
// ambiguous search, a destination already holding an item — is a refusal,
// never a rename into somebody else's login (INTENT 8).

// signinListTimeout bounds the one child the macOS move starts: `security
// list-keychains`, which names the keychains to search in their search order.
// A listing that cannot answer in time is a refusal, not an empty search.
const signinListTimeout = 5 * time.Second

// signinKeychainPaths reads the ordered keychain search list. Apple prints
// each path raw between quotes, so a path with a space survives as spelled.
func signinKeychainPaths() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), signinListTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "security", "list-keychains").Output()
	if err != nil {
		return nil, errors.New("security could not list the keychain search paths")
	}
	return parseSigninKeychainListing(string(out))
}

// parseSigninKeychainListing accepts only quoted absolute paths, ignores
// blank lines and repeats of one path, and answers no items at all (a nil
// list, no error) for a listing that succeeded and named none. Any other
// shape is a listing this move must not read: a half-parsed search could
// reach the wrong keychain.
func parseSigninKeychainListing(out string) ([]string, error) {
	var paths []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		if len(line) < 2 || line[0] != '"' || line[len(line)-1] != '"' {
			return nil, errors.New("the keychain search list named a line that is not a quoted path")
		}
		path := line[1 : len(line)-1]
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\"\x00\r\n") {
			return nil, errors.New("the keychain search list named a path that is not absolute")
		}
		if !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// signinBackend is the keychain store a move runs on: Apple's Security
// framework on a Mac (signinmove_darwin.go, and nothing else may name its
// symbols), and a fake in the unit tests.
type signinBackend interface {
	// enter turns keychain interaction off for the move and returns the
	// func that restores the previous setting.
	enter() (func(), error)
	// open opens the keychain file at path.
	open(path string) (signinKeychain, error)
}

// signinKeychain is one opened keychain.
type signinKeychain interface {
	// find returns owned item references for the service, or an empty slice
	// only when the search positively reports absence. On error it owns cleanup.
	find(service string) ([]signinItem, error)
	release()
}

// signinItem is one found item. mv touches only its service attribute; its
// data never crosses this interface, so no read, copy or restamp can leak or
// re-key it.
type signinItem interface {
	renameService(to string) error
	release()
}

// SigninMoved holds the keychains and the items moved for one profile until
// the filesystem move commits or rolls back. A nil move has nothing to undo.
type SigninMoved struct {
	keychains []signinKeychain
	items     []signinItem
	oldSvc    string
	restore   func()
	done      bool
}

func releaseSigninItems(items []signinItem) {
	for _, item := range items {
		item.release()
	}
}

// Commit releases the references without changing any service names.
func (m *SigninMoved) Commit() {
	if m == nil || m.done {
		return
	}
	m.done = true
	releaseSigninItems(m.items)
	for _, kc := range m.keychains {
		kc.release()
	}
	m.restore()
}

// Undo checks the old name across all accounts before restoring any item.
func (m *SigninMoved) Undo() error {
	if m == nil || m.done {
		return nil
	}
	defer m.Commit()
	for _, kc := range m.keychains {
		items, err := kc.find(m.oldSvc)
		if err != nil {
			return fmt.Errorf("could not re-check the keychain: %w", err)
		}
		releaseSigninItems(items)
		if len(items) != 0 {
			return errors.New("the old sign-in name is taken again; the moved items were left where they are")
		}
	}
	return restoreSigninItems(m.items, m.oldSvc)
}

// Restore every changed item, even if one restore is denied. The native
// modify refuses duplicate items rather than replacing them.
func restoreSigninItems(items []signinItem, service string) error {
	var failure error
	for i := len(items) - 1; i >= 0; i-- {
		if err := items[i].renameService(service); err != nil && failure == nil {
			failure = fmt.Errorf("could not restore an item's sign-in name: %w", err)
		}
	}
	return failure
}

// SigninMove retitles every Claude Code item under the profile's old
// service, without reading payloads or changing access. Off macOS the profile's
// .credentials.json travels with the directory and no command is needed.
func SigninMove(oldDir, newDir string) (*SigninMoved, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	return moveSignin(newSigninBackend, signinKeychainPaths, oldDir, newDir)
}

func moveSignin(newBackend func() (signinBackend, error), listPaths func() ([]string, error), oldDir, newDir string) (*SigninMoved, error) {
	oldSvc, newSvc := signinService(oldDir), signinService(newDir)
	if oldSvc == newSvc {
		return nil, errors.New("the two profile directories hash to one sign-in service name")
	}
	paths, err := listPaths()
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	be, err := newBackend()
	if err != nil {
		return nil, err
	}
	restore, err := be.enter()
	if err != nil {
		return nil, err
	}
	move := &SigninMoved{oldSvc: oldSvc, restore: restore}
	held := false
	defer func() {
		if !held {
			move.Commit()
		}
	}()
	for _, path := range paths {
		kc, err := be.open(path)
		if err != nil {
			return nil, fmt.Errorf("could not open a listed keychain: %w", err)
		}
		move.keychains = append(move.keychains, kc)
		src, err := kc.find(oldSvc)
		if err != nil {
			return nil, fmt.Errorf("a listed keychain could not answer about its sign-in items: %w", err)
		}
		if len(src) != 0 {
			if len(move.items) != 0 {
				releaseSigninItems(src)
				return nil, errors.New("more than one keychain holds items under the profile's sign-in name; the search is ambiguous")
			}
			move.items = src
		}
		dst, err := kc.find(newSvc)
		if err != nil {
			return nil, fmt.Errorf("a listed keychain could not answer about its sign-in items: %w", err)
		}
		releaseSigninItems(dst)
		if len(dst) != 0 {
			return nil, fmt.Errorf("the renamed profile's sign-in name is already taken in %s", path)
		}
	}
	if len(move.items) == 0 {
		return nil, nil
	}
	for i, item := range move.items {
		if err := item.renameService(newSvc); err != nil {
			return nil, errors.Join(fmt.Errorf("could not move the sign-in item: %w", err), restoreSigninItems(move.items[:i], oldSvc))
		}
	}
	held = true
	return move, nil
}
