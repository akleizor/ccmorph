//go:build darwin || (freebsd && amd64)

package proc

import (
	"fmt"
	"syscall"
	"unsafe"
)

// readProcessRecord reads exactly one kern.proc.pid record into a buffer
// sized for this platform's supported kinfo_proc ABI.
func readProcessRecord(pid int, record []byte) bool {
	mib := [...]int32{1, 14, 1, int32(pid)}
	n := uintptr(len(record))
	_, _, err := syscall.Syscall6(syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&record[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
	return err == 0 && n == uintptr(len(record))
}

func timeToken(sec, usec int64) (string, bool) {
	if sec <= 0 || usec < 0 || usec >= 1_000_000 {
		return "", false
	}
	return fmt.Sprintf("%d.%06d", sec, usec), true
}
