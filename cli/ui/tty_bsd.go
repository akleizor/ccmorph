//go:build darwin || freebsd

package ui

import (
	"syscall"
	"unsafe"
)

const getTermios, putTermios = syscall.TIOCGETA, syscall.TIOCSETA

func pollOnce(p unsafe.Pointer) syscall.Errno {
	_, _, err := syscall.Syscall(syscall.SYS_POLL, uintptr(p), 1, 0)
	return err
}
