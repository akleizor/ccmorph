package proc

import "encoding/binary"

func startToken(pid int) (string, bool) {
	// FreeBSD amd64 kinfo_proc (sys/user.h): ki_structsize at 0, ki_pid
	// at 72, and ki_start (a pair of int64s) at 336.
	const size, pidOffset, startOffset = 1088, 72, 336
	var record [size]byte
	if !readProcessRecord(pid, record[:]) || binary.LittleEndian.Uint32(record[:]) != size || int(binary.LittleEndian.Uint32(record[pidOffset:])) != pid {
		return "", false
	}
	return timeToken(int64(binary.LittleEndian.Uint64(record[startOffset:])), int64(binary.LittleEndian.Uint64(record[startOffset+8:])))
}
