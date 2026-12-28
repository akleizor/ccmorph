//go:build linux

package ui

import (
	"syscall"
	"unsafe"
)

func ioctlTermios(fd int) (syscall.Termios, error) {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	if e != 0 {
		return t, e
	}
	return t, nil
}

func setTermios(fd int, t *syscall.Termios) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(t)))
	if e != 0 {
		return e
	}
	return nil
}

// winsize is the terminal's rows and columns, 0 0 when unknown.
func WindowSize(fd int) (int, int) {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e != 0 {
		return 0, 0
	}
	return int(ws.Row), int(ws.Col)
}

// ForegroundPgrp is the terminal's foreground process group.
func ForegroundPgrp(fd int) (int32, error) {
	var pgrp int32
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pgrp)))
	if e != 0 {
		return 0, e
	}
	return pgrp, nil
}

// SetForegroundPgrp gives the terminal's foreground to pgid.
func SetForegroundPgrp(fd int, pgid int32) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSPGRP, uintptr(unsafe.Pointer(&pgid)))
	if e != 0 {
		return e
	}
	return nil
}

// pollHangup reports whether fd, a terminal, has no other end left: poll's
// POLLHUP or POLLERR with no wait, alongside the EIO Linux answers for a pty
// whose master has closed.
func pollHangup(fd int) bool {
	pfd := pollFd{fd: int32(fd), events: pollIn}
	var timeout syscall.Timespec
	for {
		n, _, e := syscall.Syscall6(syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&pfd)), 1,
			uintptr(unsafe.Pointer(&timeout)), 0, 0, 0)
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return false
		}
		return n > 0 && pfd.revents&(pollHup|pollErr|pollNval) != 0
	}
}
