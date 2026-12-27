//go:build linux

package rc

import (
	"syscall"
)

// Unified Linux syscall numbers for pidfd_open(2) and pidfd_send_signal(2),
// identical across all Linux architectures since Linux 5.1/5.3.
const (
	sysPidfdSendSignal = 424
	sysPidfdOpen       = 434
)

type boundProcess struct {
	pid   int
	pidfd int
}

// openBoundProcess pins pid to its current kernel process instance via
// pidfd_open(2) before ownership is checked, so a later signal cannot land on
// an unrelated process that reused the numeric PID. If the kernel lacks
// pidfd_open (ENOSYS), it falls back to numeric signalling with start-token
// verification.
func openBoundProcess(pid int) (boundProcess, error) {
	fd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if errno == 0 {
		return boundProcess{pid: pid, pidfd: int(fd)}, nil
	}
	if errno == syscall.ENOSYS {
		return boundProcess{pid: pid, pidfd: -1}, nil
	}
	return boundProcess{pidfd: -1}, errno
}

func (b boundProcess) signal(sig syscall.Signal) error {
	if b.pidfd >= 0 {
		_, _, errno := syscall.Syscall6(sysPidfdSendSignal, uintptr(b.pidfd), uintptr(sig), 0, 0, 0, 0)
		if errno == 0 {
			return nil
		}
		if errno != syscall.ENOSYS {
			return errno
		}
	}
	return syscall.Kill(b.pid, sig)
}

func (b boundProcess) close() {
	if b.pidfd >= 0 {
		_ = syscall.Close(b.pidfd)
	}
}
