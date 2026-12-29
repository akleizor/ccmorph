package proc

import (
	"encoding/binary"
	"os"
	"sync"
	"syscall"
)

// The Darwin arm64 and amd64 kinfo_proc ABI: timeval at 0, p_pid at 40,
// e_ppid at 560. Verify the layout once against the current process.
const (
	darwinRecordSize = 648
	darwinPIDOffset  = 40
	darwinPPIDOffset = 560
)

var darwinLayoutOK = sync.OnceValue(func() bool {
	var record [darwinRecordSize]byte
	var now syscall.Timeval
	return readProcessRecord(os.Getpid(), record[:]) &&
		int(binary.LittleEndian.Uint32(record[darwinPIDOffset:])) == os.Getpid() &&
		int(binary.LittleEndian.Uint32(record[darwinPPIDOffset:])) == os.Getppid() &&
		syscall.Gettimeofday(&now) == nil &&
		binary.LittleEndian.Uint64(record[:]) <= uint64(now.Sec) &&
		binary.LittleEndian.Uint64(record[:]) > 0
})

func startToken(pid int) (string, bool) {
	var record [darwinRecordSize]byte
	if !darwinLayoutOK() || !readProcessRecord(pid, record[:]) || int(binary.LittleEndian.Uint32(record[darwinPIDOffset:])) != pid {
		return "", false
	}
	return timeToken(int64(binary.LittleEndian.Uint64(record[:])), int64(int32(binary.LittleEndian.Uint32(record[8:]))))
}
