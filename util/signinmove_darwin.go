//go:build darwin

package util

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/ebitengine/purego"
)

// The one place ccmorph touches Apple's keychain with anything other than
// security(1): mv changes exactly one item's service attribute in place, so
// the payload Claude Code owns never crosses into this process and the item
// keeps its keychain and its access. Only the symbols named here are bound,
// and a missing one is a named refusal, never a panic. CGO stays off in the
// release build; purego's Dlsym/RegisterFunc need nothing else.

const (
	// errSecItemNotFound is the only answer that means "there is no such item".
	errSecItemNotFound = -25300
	// 'svce' — the generic password's service attribute.
	svceAttr             = 0x73766365
	genericPasswordClass = 'g'<<24 | 'e'<<16 | 'n'<<8 | 'p'
	keychainUnlocked     = 1
)

// secKeychainAttribute and secKeychainAttributeList mirror Security's
// SecKeychainAttribute / SecKeychainAttributeList as the Darwin 64-bit C ABI
// lays them out: {UInt32 tag; UInt32 length; void *data} with data at offset
// 8, and {UInt32 count; SecKeychainAttribute *attr} with attr at offset 8.
type secKeychainAttribute struct {
	tag    uint32
	length uint32
	data   *byte
}

type secKeychainAttributeList struct {
	count uint32
	_     [4]byte // C's alignment hole before the 64-bit pointer
	attr  *secKeychainAttribute
}

// The bound Security.framework and CoreFoundation entry points. OSStatus is
// SInt32; Boolean is UInt8; a SecKeychainRef or SecKeychainItemRef is a CF
// type, so a pointer-width handle released with CFRelease.
var (
	fnKeychainOpen   func(path string, keychain *uintptr) int32
	fnKeychainStatus func(keychain uintptr, status *uint32) int32
	fnSearchCreate   func(keychain uintptr, class uint32, attrs *secKeychainAttributeList, search *uintptr) int32
	fnSearchNext     func(search uintptr, item *uintptr) int32
	fnModifyItem     func(item uintptr, attrs *secKeychainAttributeList, dataLength uint32, data *byte) int32
	fnGetInteract    func(allowed *uint8) int32
	fnSetInteract    func(allowed uint8) int32
	fnRelease        func(cfRef uintptr)
)

// signinStatus names a failed framework call by operation and OSStatus and
// nothing else: an OSStatus is a number the caller can act on, and whatever
// else the framework said is not this command's output to echo.
func signinStatus(op string, status int32) error {
	return fmt.Errorf("%s: OSStatus %d", op, status)
}

// newSigninBackend loads the two frameworks and binds exactly the symbols
// the in-place service change needs.
func newSigninBackend() (signinBackend, error) {
	security, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_LAZY)
	if err != nil {
		return nil, errors.New("could not load Security.framework")
	}
	foundation, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY)
	if err != nil {
		return nil, errors.New("could not load CoreFoundation")
	}
	for _, bind := range []struct {
		lib  uintptr
		name string
		fn   any
	}{
		{security, "SecKeychainOpen", &fnKeychainOpen},
		{security, "SecKeychainGetStatus", &fnKeychainStatus},
		{security, "SecKeychainSearchCreateFromAttributes", &fnSearchCreate},
		{security, "SecKeychainSearchCopyNext", &fnSearchNext},
		{security, "SecKeychainItemModifyAttributesAndData", &fnModifyItem},
		{security, "SecKeychainGetUserInteractionAllowed", &fnGetInteract},
		{security, "SecKeychainSetUserInteractionAllowed", &fnSetInteract},
		{foundation, "CFRelease", &fnRelease},
	} {
		sym, err := purego.Dlsym(bind.lib, bind.name)
		if err != nil {
			return nil, fmt.Errorf("Security.framework does not provide %s", bind.name)
		}
		purego.RegisterFunc(bind.fn, sym)
	}
	return frameworkBackend{}, nil
}

type frameworkBackend struct{}

// enter turns this process's keychain interaction off for the whole held
// window — the search, the in-place modify, and an undo's second modify — and
// restores the previous setting when the move commits or rolls back. A locked
// or access-denied keychain then answers the search with its error instead of
// stopping mv behind a prompt mv cannot answer.
func (frameworkBackend) enter() (func(), error) {
	var prev uint8
	if st := fnGetInteract(&prev); st != 0 {
		return nil, signinStatus("SecKeychainGetUserInteractionAllowed", st)
	}
	if st := fnSetInteract(0); st != 0 {
		return nil, signinStatus("SecKeychainSetUserInteractionAllowed", st)
	}
	return func() { fnSetInteract(prev) }, nil
}

func (frameworkBackend) open(path string) (signinKeychain, error) {
	var ref uintptr
	if st := fnKeychainOpen(path, &ref); st != 0 {
		return nil, signinStatus("SecKeychainOpen", st)
	}
	return &frameworkKeychain{ref: ref}, nil
}

type frameworkKeychain struct{ ref uintptr }

// Search generic-password metadata by service only, without requesting data.
func (k *frameworkKeychain) find(service string) ([]signinItem, error) {
	var status uint32
	if st := fnKeychainStatus(k.ref, &status); st != 0 {
		return nil, signinStatus("SecKeychainGetStatus", st)
	}
	if status&keychainUnlocked == 0 {
		return nil, errors.New("the keychain is locked")
	}
	bytes := []byte(service)
	attr := secKeychainAttribute{tag: svceAttr, length: uint32(len(bytes)), data: &bytes[0]}
	attrs := secKeychainAttributeList{count: 1, attr: &attr}
	var search uintptr
	st := fnSearchCreate(k.ref, genericPasswordClass, &attrs, &search)
	runtime.KeepAlive(bytes)
	if st != 0 {
		return nil, signinStatus("SecKeychainSearchCreateFromAttributes", st)
	}
	defer fnRelease(search)
	var items []signinItem
	for {
		var item uintptr
		switch st := fnSearchNext(search, &item); st {
		case errSecItemNotFound:
			return items, nil
		case 0:
			items = append(items, &frameworkItem{ref: item})
		default:
			releaseSigninItems(items)
			return nil, signinStatus("SecKeychainSearchCopyNext", st)
		}
	}
}

func (k *frameworkKeychain) release() { fnRelease(k.ref) }

type frameworkItem struct{ ref uintptr }

// renameService writes one svce attribute with zero data length and NULL
// data: the item's service, and nothing about its payload or its access.
func (i *frameworkItem) renameService(to string) error {
	b := []byte(to)
	attr := secKeychainAttribute{tag: svceAttr, length: uint32(len(b)), data: &b[0]}
	attrs := secKeychainAttributeList{count: 1, attr: &attr}
	st := fnModifyItem(i.ref, &attrs, 0, nil)
	runtime.KeepAlive(b)
	if st != 0 {
		return signinStatus("SecKeychainItemModifyAttributesAndData", st)
	}
	return nil
}

func (i *frameworkItem) release() { fnRelease(i.ref) }
