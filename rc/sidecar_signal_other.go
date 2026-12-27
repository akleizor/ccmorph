//go:build !linux

package rc

import "syscall"

type boundProcess struct {
	pid int
}

// openBoundProcess prepares a handle for pid on platforms without unprivileged
// pidfd_open(2); Retire pairs it with start-token pinning before and after
// every ownership check.
func openBoundProcess(pid int) (boundProcess, error) {
	return boundProcess{pid: pid}, nil
}

func (b boundProcess) signal(sig syscall.Signal) error {
	return syscall.Kill(b.pid, sig)
}

func (b boundProcess) close() {}
