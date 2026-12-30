//go:build darwin

package util

import (
	"bytes"
	"encoding/binary"
)

// parseProcArgs2 parses one Darwin kern.procargs2 record: a native-endian argc,
// the executable's NUL-terminated path, NUL padding, then argc NUL-terminated
// arguments with the environment after them. ok is false when the record is too
// short or malformed, or holds fewer than argc complete arguments, so a caller
// never receives a partial argv. Padding and leading empty arguments share one
// representation, so empty arguments survive only where the kernel's NULs
// distinguish them (after a non-empty argument).
func parseProcArgs2(b []byte) (exe string, argv []string, ok bool) {
	if len(b) < 4 {
		return "", nil, false
	}
	n := binary.NativeEndian.Uint32(b[:4])
	body := b[4:]
	// Every argument needs at least its terminating NUL, so argc cannot exceed
	// the bytes that follow it. Check before allocating or looping: a corrupt
	// argc must not size an allocation.
	if n == 0 || uint64(n) > uint64(len(body)) {
		return "", nil, false
	}
	// The executable path is non-empty and NUL-terminated: an empty path names
	// no executable image for a caller deciding what the pid is.
	end := bytes.IndexByte(body, 0)
	if end <= 0 {
		return "", nil, false
	}
	exe = string(body[:end])
	start := end
	for start < len(body) && body[start] == 0 {
		start++
	}
	rest := body[start:]
	argc := int(n)
	if argc > len(rest) {
		return "", nil, false
	}
	// Validate every argument before building any string: a truncated final
	// argument leaves fewer NULs than arguments still to read.
	pos := 0
	for i := 0; i < argc; i++ {
		next := bytes.IndexByte(rest[pos:], 0)
		if next < 0 {
			return "", nil, false
		}
		pos += next + 1
	}
	argv = make([]string, 0, argc)
	pos = 0
	for i := 0; i < argc; i++ {
		next := bytes.IndexByte(rest[pos:], 0)
		argv = append(argv, string(rest[pos:pos+next]))
		pos += next + 1
	}
	return exe, argv, true
}
