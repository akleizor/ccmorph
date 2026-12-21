//go:build darwin || freebsd

package cli

import (
	"syscall"
	"unsafe"
)

func ioctlTermios(fd int) (syscall.Termios, error) {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGETA, uintptr(unsafe.Pointer(&t)))
	if e != 0 {
		return t, e
	}
	return t, nil
}

func setTermios(fd int, t *syscall.Termios) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSETA, uintptr(unsafe.Pointer(t)))
	if e != 0 {
		return e
	}
	return nil
}

// winsize is the terminal's rows and columns, 0 0 when unknown.
func winsize(fd int) (int, int) {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if e != 0 {
		return 0, 0
	}
	return int(ws.Row), int(ws.Col)
}

// pollHangup reports whether fd, a terminal, has no other end left: poll's
// POLLHUP or POLLERR with no wait. Darwin's TIOCGETA still succeeds on a pty
// whose master has closed, so termios alone cannot see the hangup.
func pollHangup(fd int) bool {
	pfd := pollFd{fd: int32(fd), events: pollIn}
	for {
		n, _, e := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&pfd)), 1, 0)
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return false
		}
		return n > 0 && pfd.revents&(pollHup|pollErr) != 0
	}
}
