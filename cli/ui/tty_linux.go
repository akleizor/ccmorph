//go:build linux

package ui

import (
	"syscall"
	"unsafe"
)

const getTermios, putTermios = syscall.TCGETS, syscall.TCSETS

func pollOnce(p unsafe.Pointer) syscall.Errno {
	var timeout syscall.Timespec
	_, _, err := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(p), 1, uintptr(unsafe.Pointer(&timeout)), 0, 0, 0)
	return err
}
