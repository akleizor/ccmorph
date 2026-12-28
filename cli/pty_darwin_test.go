//go:build darwin

package cli

import (
	"os"
	"syscall"
	"unsafe"
)

// openTestPTY opens a real pseudo-terminal pair: the master and its slave.
// Closing the master is the terminal closing; the slave stays open to be
// asked whether it is gone. The device opens go through syscall.Open for
// O_NOCTTY, so a test process that leads a session never takes a controlling
// terminal.
func openTestPTY() (*os.File, *os.File, error) {
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	master := os.NewFile(uintptr(fd), "/dev/ptmx")
	if err := ptyIoctl(int(master.Fd()), syscall.TIOCPTYGRANT, nil); err != nil {
		master.Close()
		return nil, nil, err
	}
	if err := ptyIoctl(int(master.Fd()), syscall.TIOCPTYUNLK, nil); err != nil {
		master.Close()
		return nil, nil, err
	}
	var name [128]byte
	if err := ptyIoctl(int(master.Fd()), syscall.TIOCPTYGNAME, unsafe.Pointer(&name)); err != nil {
		master.Close()
		return nil, nil, err
	}
	end := 0
	for end < len(name) && name[end] != 0 {
		end++
	}
	if end == 0 || end == len(name) {
		master.Close()
		return nil, nil, syscall.EINVAL
	}
	slavePath := string(name[:end])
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

func dupTestFD(src, dst int) error { return syscall.Dup2(src, dst) }
