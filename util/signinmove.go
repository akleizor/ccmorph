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
	// find answers the item filed under exactly this service and account.
	// absent is true only where the keychain positively answered that no
	// such item exists; any other failure arrives as an error that forbids
	// the move, because "I cannot answer" is not "there is none".
	find(service, account string) (item signinItem, absent bool, err error)
	release()
}

// signinItem is one found item. mv touches only its service attribute; its
// data never crosses this interface, so no read, copy or restamp can leak or
// re-key it.
type signinItem interface {
	renameService(to string) error
	release()
}

// SigninMoved is one profile's Claude Code sign-in item whose service name
// mv changed in place. It holds the live keychain and item references until
// mv has finished with the rename: Commit releases them, Undo reverses the
// service change — but only while the old name is still vacant, so a rollback
// never replaces an item that arrived under the old name meanwhile. A nil
// *SigninMoved is a move with nothing to do, and its methods answer nil.
type SigninMoved struct {
	kc      signinKeychain
	item    signinItem
	account string
	oldSvc  string
	// restore re-enables the keychain interaction the whole held window
	// turned off, so mv's undo — a second modify — is non-interactive too.
	restore func()
	done    bool
}

// Commit releases the references the move held. mv calls it once the whole
// rename has landed.
func (m *SigninMoved) Commit() {
	if m == nil || m.done {
		return
	}
	m.done = true
	m.item.release()
	m.kc.release()
	if m.restore != nil {
		m.restore()
	}
}

// Undo reverses the service change and releases the references. It returns
// the refusal to roll back rather than overwrite a new occupant of the old
// name; mv's own line then names the state it could not restore.
func (m *SigninMoved) Undo() error {
	if m == nil || m.done {
		return nil
	}
	m.done = true
	defer func() {
		m.item.release()
		m.kc.release()
		if m.restore != nil {
			m.restore()
		}
	}()
	_, absent, err := m.kc.find(m.oldSvc, m.account)
	if err != nil {
		return fmt.Errorf("could not re-check the keychain: %v", err)
	}
	if !absent {
		return errors.New("the old sign-in name is taken again; the moved item was left where it is")
	}
	if err := m.item.renameService(m.oldSvc); err != nil {
		return fmt.Errorf("could not restore the item's sign-in name: %v", err)
	}
	return nil
}

// SigninMove renames a moved profile's Claude Code sign-in item in place:
// from the service hashed from oldDir to the one hashed from newDir, with
// the same payload and the same access, under the account a session would
// read it with. It is the darwin move; everywhere else a profile's sign-in
// is the .credentials.json that already travels with its directory, so this
// answers (nil, nil) and runs no external command.
func SigninMove(oldDir, newDir string) (*SigninMoved, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	return moveSignin(newSigninBackend, signinKeychainPaths, oldDir, newDir, signinAccount())
}

// moveSignin is the whole decision, on an injected backend and search list,
// so every refusal and every undo is testable off a Mac.
func moveSignin(newBackend func() (signinBackend, error), listPaths func() ([]string, error), oldDir, newDir, account string) (*SigninMoved, error) {
	oldSvc, newSvc := signinService(oldDir), signinService(newDir)
	if oldSvc == newSvc {
		return nil, errors.New("the two profile directories hash to one sign-in service name")
	}
	if account == "" {
		return nil, errors.New("no account name is available to find the sign-in item by")
	}
	paths, err := listPaths()
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil // a successful listing that named no keychain holds no items
	}
	be, err := newBackend()
	if err != nil {
		return nil, err
	}
	restore, err := be.enter()
	if err != nil {
		return nil, err
	}
	held := false
	defer func() {
		if !held {
			restore()
		}
	}()

	type openedKeychain struct {
		kc    signinKeychain
		items []signinItem
	}
	var opened []*openedKeychain
	keep := &openedKeychain{} // every reference the result does not adopt is released on the way out
	defer func() {
		for _, o := range opened {
			if o == keep {
				continue
			}
			for _, it := range o.items {
				it.release()
			}
			o.kc.release()
		}
	}()

	var source *openedKeychain
	var sourceItem signinItem
	for _, p := range paths {
		kc, err := be.open(p)
		if err != nil {
			return nil, fmt.Errorf("could not open a listed keychain: %v", err)
		}
		o := &openedKeychain{kc: kc}
		opened = append(opened, o)
		for _, svc := range []string{oldSvc, newSvc} {
			it, absent, err := kc.find(svc, account)
			if err != nil {
				return nil, fmt.Errorf("a listed keychain could not answer about its sign-in items: %v", err)
			}
			if absent {
				continue
			}
			o.items = append(o.items, it)
			if svc == newSvc {
				return nil, fmt.Errorf("the renamed profile's sign-in name is already taken in %s", p)
			}
			if source != nil {
				return nil, fmt.Errorf("more than one keychain holds an item under the profile's sign-in name; the search is ambiguous")
			}
			source, sourceItem = o, it
		}
	}
	if source == nil {
		return nil, nil // positively absent on both sides: the profile is signed out
	}
	if err := sourceItem.renameService(newSvc); err != nil {
		return nil, fmt.Errorf("could not move the sign-in item: %v", err)
	}
	keep = source
	held = true
	return &SigninMoved{kc: source.kc, item: sourceItem, account: account, oldSvc: oldSvc, restore: restore}, nil
}
