//go:build darwin

package util

import (
	"path/filepath"
	"testing"

	"github.com/ebitengine/purego"
)

func TestSigninMoveSecurityFramework(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disposable.keychain-db")
	lib, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_LAZY)
	if err != nil {
		t.Fatal(err)
	}
	defer purego.Dlclose(lib)
	bind := func(name string, fn any) {
		t.Helper()
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			t.Fatal(err)
		}
		purego.RegisterFunc(fn, sym)
	}
	var create func(string, uint32, string, uint8, uintptr, *uintptr) int32
	var remove func(uintptr) int32
	var seed func(uintptr, uint32, string, uint32, string, uint32, string, *uintptr) int32
	bind("SecKeychainCreate", &create)
	bind("SecKeychainDelete", &remove)
	bind("SecKeychainAddGenericPassword", &seed)
	old, new := signinService(fakeDirA), signinService(fakeDirB)
	backend, err := newSigninBackend()
	if err != nil {
		t.Fatal(err)
	}
	var disposable uintptr
	const password = "dummy-test-only"
	if st := create(path, uint32(len(password)), password, 0, 0, &disposable); st != 0 {
		t.Fatal(signinStatus("SecKeychainCreate", st))
	}
	defer func() {
		if st := remove(disposable); st != 0 {
			t.Error(signinStatus("SecKeychainDelete", st))
		}
		fnRelease(disposable)
	}()
	const account, payload = "test-only", "dummy-payload"
	if st := seed(disposable, uint32(len(old)), old, uint32(len(account)), account, uint32(len(payload)), payload, nil); st != 0 {
		t.Fatal(signinStatus("SecKeychainAddGenericPassword", st))
	}
	interaction := func() uint8 {
		t.Helper()
		var value uint8
		if st := fnGetInteract(&value); st != 0 {
			t.Fatal(signinStatus("SecKeychainGetUserInteractionAllowed", st))
		}
		return value
	}
	previous := interaction()
	moved, err := moveSignin(func() (signinBackend, error) { return backend, nil },
		func() ([]string, error) { return []string{path}, nil }, fakeDirA, fakeDirB)
	if err != nil || moved == nil {
		t.Fatalf("move with Security.framework: %v", err)
	}
	defer moved.Commit()
	if interaction() != 0 {
		t.Fatal("keychain interaction is enabled during the move")
	}
	check := func(service string, count int) {
		t.Helper()
		items, err := moved.keychains[0].find(service)
		defer releaseSigninItems(items)
		if err != nil || len(items) != count {
			t.Fatalf("expected %d items, got %d: %v", count, len(items), err)
		}
	}
	check(old, 0)
	check(new, 1)
	if err := moved.Undo(); err != nil {
		t.Fatal(err)
	}
	if interaction() != previous {
		t.Fatal("keychain interaction setting was not restored")
	}
}
