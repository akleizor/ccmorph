//go:build freebsd

package cli

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// openTestPTY opens a real pseudo-terminal pair through FreeBSD's standard
// posix_openpt syscall: it allocates the master and its /dev/pts/N slave
// without requiring the optional pty(4) compatibility /dev/ptmx node.
// FreeBSD's grantpt and unlockpt are no-ops because the slave is created
// with its permissions on allocation. The device opens use O_NOCTTY so a
// test process that leads a session never takes a controlling terminal.
func openTestPTY() (*os.File, *os.File, error) {
	fd, _, e := syscall.Syscall(syscall.SYS_POSIX_OPENPT,
		uintptr(syscall.O_RDWR|syscall.O_NOCTTY), 0, 0)
	if e != 0 {
		return nil, nil, e
	}
	master := os.NewFile(fd, "pty master")
	var number uint32
	if err := ptyIoctl(int(master.Fd()), syscall.TIOCGPTN, unsafe.Pointer(&number)); err != nil {
		master.Close()
		return nil, nil, err
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", number)
	slaveFD, err := syscall.Open(slavePath, syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, os.NewFile(uintptr(slaveFD), slavePath), nil
}

func ptyIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}
