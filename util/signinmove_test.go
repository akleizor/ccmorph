package util

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The fake answers the same questions the Security framework does — one item,
// more than one, none, or "I cannot answer" — and records every call, so the
// whole decision of moveSignin is testable off a Mac. What the macOS pytest
// (tests/mv_signin_test.py) proves separately is that the real binding in
// signinmove_darwin.go drives these same calls against a real keychain.

type fakeItem struct {
	svc        string
	renamed    []string
	released   bool
	renameFail error
}

func (i *fakeItem) renameService(to string) error {
	if i.renameFail != nil {
		return i.renameFail
	}
	i.renamed = append(i.renamed, to)
	i.svc = to
	return nil
}

func (i *fakeItem) release() { i.released = true }

type fakeKeychain struct {
	name     string
	items    map[string]*fakeItem
	findFail error
	released bool
}

func (k *fakeKeychain) find(service string) ([]signinItem, error) {
	if k.findFail != nil {
		return nil, k.findFail
	}
	keys := make([]string, 0, len(k.items))
	for key := range k.items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var found []signinItem
	for _, key := range keys {
		if item := k.items[key]; item.svc == service {
			found = append(found, item)
		}
	}
	return found, nil
}

func (k *fakeKeychain) release() { k.released = true }

func fakeKC(items map[string]*fakeItem) *fakeKeychain { return &fakeKeychain{items: items} }

type fakeBackend struct {
	kcs      map[string]*fakeKeychain
	opens    []string
	entered  int
	restored int
	enterErr error
	openErr  error
}

func (b *fakeBackend) enter() (func(), error) {
	if b.enterErr != nil {
		return nil, b.enterErr
	}
	b.entered++
	return func() { b.restored++ }, nil
}

func (b *fakeBackend) open(path string) (signinKeychain, error) {
	b.opens = append(b.opens, path)
	if b.openErr != nil {
		return nil, b.openErr
	}
	kc, ok := b.kcs[path]
	if !ok {
		return nil, errors.New("no keychain file at " + path)
	}
	return kc, nil
}

const (
	fakeDirA = "/spelled root/profiles/a"
	fakeDirB = "/spelled root/profiles/b"
)

func fakeMove(b *fakeBackend, paths []string, oldDir, newDir string) (*SigninMoved, error) {
	return moveSignin(func() (signinBackend, error) { return b, nil },
		func() ([]string, error) { return paths, nil }, oldDir, newDir)
}

// TestSigninMoveSignedOutProfileMovesNothing: both names are positively
// absent, so the profile is signed out — no change, no refusal, and every
// opened keychain released.
func TestSigninMoveSignedOutProfileMovesNothing(t *testing.T) {
	kc := fakeKC(map[string]*fakeItem{})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if err != nil || moved != nil {
		t.Fatalf("a signed-out profile must answer no move and no error, got %v, %v", moved, err)
	}
	if kc.released != true {
		t.Fatal("the opened keychain was not released")
	}
	if b.entered != b.restored || b.entered != 1 {
		t.Fatalf("interaction was turned off %d times and restored %d times", b.entered, b.restored)
	}
}

// TestSigninMoveEmptyListingIsSignedOut: a successful `list-keychains` that
// named no keychain answers no items; the backend is not even loaded.
func TestSigninMoveEmptyListingIsSignedOut(t *testing.T) {
	loaded := false
	_, err := moveSignin(func() (signinBackend, error) { loaded = true; return nil, errors.New("must not load") },
		func() ([]string, error) { return nil, nil }, fakeDirA, fakeDirB)
	if err != nil {
		t.Fatalf("an empty successful listing is signed out, not a refusal: %v", err)
	}
	if loaded {
		t.Fatal("an empty listing must not load a backend")
	}
}

// TestSigninMoveMovesOneItemInPlace: exactly one source item gets its service
// changed to the new name's hash, the undo reverses exactly that, and the
// references live until one or the other releases them.
func TestSigninMoveMovesOneItemInPlace(t *testing.T) {
	oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
	item := &fakeItem{svc: oldSvc}
	kc := fakeKC(map[string]*fakeItem{oldSvc: item})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if err != nil || moved == nil {
		t.Fatalf("the one eligible item must move: %v, %v", moved, err)
	}
	if item.svc != newSvc {
		t.Fatalf("the item is filed under %q, not the new name %q", item.svc, newSvc)
	}
	if item.released || kc.released {
		t.Fatal("the references must outlive the move until mv finishes with it")
	}
	if err := moved.Undo(); err != nil {
		t.Fatalf("the undo failed: %v", err)
	}
	if item.svc != oldSvc {
		t.Fatalf("the undo left the item under %q", item.svc)
	}
	if !item.released || !kc.released {
		t.Fatal("the undo must release the references")
	}
	if b.entered != b.restored || b.entered != 1 {
		t.Fatalf("interaction on %d, restored %d — the held window must open and close once", b.entered, b.restored)
	}
}

// TestSigninMoveCommitKeepsTheMove: after the rename lands, Commit releases
// the references and no further change is possible.
func TestSigninMoveCommitKeepsTheMove(t *testing.T) {
	oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
	item := &fakeItem{svc: oldSvc}
	kc := fakeKC(map[string]*fakeItem{oldSvc: item})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if err != nil || moved == nil {
		t.Fatalf("move failed: %v, %v", err, moved)
	}
	moved.Commit()
	if item.svc != newSvc || !item.released || !kc.released {
		t.Fatal("Commit must leave the move in place and release the references")
	}
	if err := moved.Undo(); err != nil || item.svc != newSvc {
		t.Fatal("an undo after Commit must change nothing")
	}
}

// TestSigninMoveRefusesADuplicateSource: the same sign-in name in two
// keychains is an ambiguous search — neither item is touched and both are
// released.
func TestSigninMoveRefusesADuplicateSource(t *testing.T) {
	oldSvc := signinService(fakeDirA)
	it1 := &fakeItem{svc: oldSvc}
	it2 := &fakeItem{svc: oldSvc}
	kc1 := fakeKC(map[string]*fakeItem{oldSvc: it1})
	kc2 := fakeKC(map[string]*fakeItem{oldSvc: it2})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/a": kc1, "/kc/b": kc2}}
	moved, err := fakeMove(b, []string{"/kc/a", "/kc/b"}, fakeDirA, fakeDirB)
	if err == nil || moved != nil {
		t.Fatal("two sources must be a refusal")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("the refusal must name the ambiguity: %v", err)
	}
	for _, it := range []*fakeItem{it1, it2} {
		if it.svc != oldSvc || len(it.renamed) != 0 {
			t.Fatal("a refusal must not rename either item")
		}
	}
	if !kc1.released || !kc2.released || !it1.released || !it2.released {
		t.Fatal("a refusal must release every reference it opened")
	}
	if b.entered != b.restored {
		t.Fatal("a refusal must restore keychain interaction")
	}
}

// TestSigninMoveRefusesAnOccupiedDestination: an item under the new name is
// somebody's login — with a source beside it and on its own alike. mv must
// refuse, never read or overwrite it.
func TestSigninMoveRefusesAnOccupiedDestination(t *testing.T) {
	for _, withSource := range []bool{true, false} {
		oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
		dst := &fakeItem{svc: newSvc}
		items := map[string]*fakeItem{newSvc: dst}
		var src *fakeItem
		if withSource {
			src = &fakeItem{svc: oldSvc}
			items[oldSvc] = src
		}
		kc := fakeKC(items)
		b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
		moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
		if err == nil || moved != nil {
			t.Fatalf("an occupied destination (source present: %v) must be a refusal", withSource)
		}
		if dst.svc != newSvc || len(dst.renamed) != 0 {
			t.Fatal("the existing item's filing must not change")
		}
		if src != nil && (src.svc != oldSvc || len(src.renamed) != 0) {
			t.Fatal("the source item must not change either")
		}
		if !kc.released {
			t.Fatal("the keychain must be released on the refusal")
		}
	}
}

// TestSigninMoveRefusesWhereTheKeychainCannotAnswer: a locked or denied
// search and a denied modify are refusals naming their operation, with the
// state left as it was — "cannot answer" is never "there is none".
func TestSigninMoveRefusesWhereTheKeychainCannotAnswer(t *testing.T) {
	oldSvc := signinService(fakeDirA)
	t.Run("search", func(t *testing.T) {
		kc := &fakeKeychain{findFail: errors.New("SecKeychainSearchCopyNext: OSStatus -25308")}
		b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
		if moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB); err == nil || moved != nil {
			t.Fatal("a keychain that cannot answer must refuse the move")
		}
		if !kc.released || b.entered != b.restored {
			t.Fatal("the refusal must still release and restore")
		}
	})
	t.Run("modify", func(t *testing.T) {
		it := &fakeItem{svc: oldSvc, renameFail: errors.New("SecKeychainItemModifyAttributesAndData: OSStatus -25293")}
		kc := fakeKC(map[string]*fakeItem{oldSvc: it})
		b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
		moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
		if err == nil || moved != nil {
			t.Fatal("a denied modify must refuse")
		}
		if !strings.Contains(err.Error(), "could not move the sign-in item") {
			t.Fatalf("the refusal must name its operation: %v", err)
		}
		if it.svc != oldSvc || !it.released || !kc.released {
			t.Fatal("the refused item keeps its name and every reference is released")
		}
		if b.entered != b.restored {
			t.Fatal("the refusal must restore interaction")
		}
	})
	t.Run("enter", func(t *testing.T) {
		b := &fakeBackend{kcs: map[string]*fakeKeychain{}, enterErr: errors.New("SecKeychainSetUserInteractionAllowed: OSStatus -25299")}
		if moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB); err == nil || moved != nil {
			t.Fatal("a keychain that will not go quiet must refuse")
		}
		if len(b.opens) != 0 {
			t.Fatal("nothing may be opened when interaction cannot be turned off")
		}
	})
}

// TestSigninMoveRefusesOneServiceForBothDirs: if the two directories hashed
// to one service name, the "move" would be a no-op dressed as a rename — or
// worse, an in-place argument. It is refused before any keychain opens.
func TestSigninMoveRefusesOneServiceForBothDirs(t *testing.T) {
	b := &fakeBackend{kcs: map[string]*fakeKeychain{}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirA)
	if err == nil || moved != nil {
		t.Fatal("two spellings hashing to one service name must be a refusal")
	}
	if len(b.opens) != 0 {
		t.Fatal("the collision must be caught before any keychain opens")
	}
}

func TestSigninMoveRollsBackEarlierItemsWhenALaterModifyFails(t *testing.T) {
	oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
	first := &fakeItem{svc: oldSvc}
	second := &fakeItem{svc: oldSvc, renameFail: errors.New("modify denied")}
	kc := fakeKC(map[string]*fakeItem{"first": first, "second": second})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if moved != nil || err == nil || !strings.Contains(err.Error(), "modify denied") {
		t.Fatalf("expected a refused move, got %v, %v", moved, err)
	}
	if strings.Join(first.renamed, ",") != newSvc+","+oldSvc || second.svc != oldSvc {
		t.Fatal("did not undo the first item after the second modify failed")
	}
	if !first.released || !second.released || !kc.released || b.entered != b.restored {
		t.Fatal("a partial failure left handles or interaction state behind")
	}
}

// TestSigninMoveUndoNeverReplacesAnOccupant: if something took the old name
// while mv's disk moves ran, rolling back would overwrite it — the undo
// refuses, leaving the moved item where it is, and says so.
func TestSigninMoveUndoNeverReplacesAnOccupant(t *testing.T) {
	oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
	movedItem := &fakeItem{svc: oldSvc}
	kc := fakeKC(map[string]*fakeItem{oldSvc: movedItem})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if err != nil || moved == nil {
		t.Fatalf("move failed: %v, %v", err, moved)
	}
	foreign := &fakeItem{svc: oldSvc}
	kc.items["another account"] = foreign // a new item took the old name
	if err := moved.Undo(); err == nil {
		t.Fatal("the undo must refuse to overwrite the new occupant")
	}
	if foreign.renamed != nil || foreign.svc != oldSvc {
		t.Fatal("the new occupant's filing must not change")
	}
	if movedItem.svc != newSvc {
		t.Fatalf("the moved item stays under the new name, not %q", movedItem.svc)
	}
	if !foreign.released || !movedItem.released || !kc.released {
		t.Fatal("the failed undo still releases the references")
	}
}

// TestSigninMoveUndoRefusesWhenTheCheckFails: the vacancy check is part of
// the rollback; when the keychain cannot answer it, nothing is renamed back.
func TestSigninMoveUndoRefusesWhenTheCheckFails(t *testing.T) {
	oldSvc, newSvc := signinService(fakeDirA), signinService(fakeDirB)
	item := &fakeItem{svc: oldSvc}
	kc := fakeKC(map[string]*fakeItem{oldSvc: item})
	b := &fakeBackend{kcs: map[string]*fakeKeychain{"/kc/login": kc}}
	moved, err := fakeMove(b, []string{"/kc/login"}, fakeDirA, fakeDirB)
	if err != nil || moved == nil {
		t.Fatalf("move failed: %v, %v", err, moved)
	}
	kc.findFail = errors.New("SecKeychainSearchCopyNext: OSStatus -25308")
	if err := moved.Undo(); err == nil {
		t.Fatal("a keychain that cannot re-check must refuse the rollback")
	}
	if item.svc != newSvc {
		t.Fatalf("the item must stay put on a failed check, not %q", item.svc)
	}
}

// TestSigninKeychainListingReadsQuotedPaths: spaces survive, repeats and
// blank lines drop out, an empty successful listing names no keychain, and a
// listing that is not quoted absolute paths is a refusal, not a shorter list.
func TestSigninKeychainListingReadsQuotedPaths(t *testing.T) {
	got, err := parseSigninKeychainListing("    \"/Users/me/Keychains/login.keychain-db\"\n\n  \"/Library/Keychains/System.keychain\"\n\"/Users/me/Keychains/login.keychain-db\"\n")
	if err != nil {
		t.Fatalf("a well-formed listing must parse: %v", err)
	}
	want := []string{"/Users/me/Keychains/login.keychain-db", "/Library/Keychains/System.keychain"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d: got %q, want %q", i, got[i], want[i])
		}
	}
	if got, err := parseSigninKeychainListing("\n \n"); err != nil || len(got) != 0 {
		t.Fatalf("an empty listing must answer no items: %q, %v", got, err)
	}
	for _, bad := range []string{"/Users/me/login.keychain\n", "\"relative/keychain\"\n", "\"/a/uneven\n"} {
		if _, err := parseSigninKeychainListing(bad); err == nil {
			t.Fatalf("malformed output %q must be refused", bad)
		}
	}
}

// TestSigninKeychainListingFromTheTool: the search list comes from
// `security list-keychains` on PATH, and a tool that fails or hangs its
// refusal stands — the runner must not read a partial answer as an empty one.
func TestSigninKeychainListingFromTheTool(t *testing.T) {
	bin := t.TempDir()
	stub := filepath.Join(bin, "security")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got, err := signinKeychainPaths(); err != nil || len(got) != 0 {
		t.Fatalf("an empty successful listing must answer no items: %q, %v", got, err)
	}
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '    \"%s\"\\n' \"/tmp/one keychain\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := signinKeychainPaths()
	if err != nil || len(got) != 1 || got[0] != "/tmp/one keychain" {
		t.Fatalf("a quoted path with a space must survive as spelled: %q, %v", got, err)
	}
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 'keychain database unavailable' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := signinKeychainPaths(); err == nil {
		t.Fatal("a failing listing must be a named refusal")
	}
}

// TestSigninMoveOffDarwinRunsNoCommand: the exported entry answers its no-op
// everywhere else, without the listing or the framework.
func TestSigninMoveOffDarwinRunsNoCommand(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("the no-op branch belongs to non-macOS hosts")
	}
	moved, err := SigninMove(fakeDirA, fakeDirB)
	if moved != nil || err != nil {
		t.Fatalf("off macOS the move is a no-op: %v, %v", moved, err)
	}
}
