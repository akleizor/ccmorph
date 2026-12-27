package util

import (
	"bytes"
	"strconv"
)

// httpBlocks counts stdout for the launch probe. For a strict probe it
// also tracks complete header blocks without buffering header values.
type httpBlocks struct {
	keep  bool
	count int64
	code  int // last completed non-informational status

	status     int // pending status; zero until the first line ends
	inHeaders  bool
	linePrefix [32]byte // enough for the HTTP version, status, and separator
	prefixLen  int
	lineLen    int
}

func (h *httpBlocks) Write(p []byte) (int, error) {
	n := len(p)
	h.count += int64(n)
	if !h.keep {
		return n, nil
	}
	for len(p) > 0 {
		line, rest, ended := bytes.Cut(p, []byte("\n"))
		// Beyond the prefix, only the distinction between an empty line
		// and a header value matters, even across writes.
		h.prefixLen += copy(h.linePrefix[h.prefixLen:], line)
		h.lineLen = min(2, h.lineLen+len(line))
		if !ended {
			break
		}
		switch {
		case !h.inHeaders:
			h.status = statusLine(h.linePrefix[:h.prefixLen])
			h.inHeaders = true
		case h.lineLen == 0 || (h.lineLen == 1 && h.linePrefix[0] == '\r'):
			if h.status >= 200 {
				h.code = h.status
			}
			h.inHeaders = false
		}
		h.prefixLen, h.lineLen = 0, 0
		p = rest
	}
	return n, nil
}

func statusLine(line []byte) int {
	fields := bytes.Fields(line)
	if len(fields) < 2 || len(fields[1]) != 3 {
		return 0
	}
	switch string(fields[0]) {
	case "HTTP/1.0", "HTTP/1.1", "HTTP/2", "HTTP/3":
	default:
		return 0
	}
	for _, digit := range fields[1] {
		if digit < '0' || digit > '9' {
			return 0
		}
	}
	n, _ := strconv.Atoi(string(fields[1]))
	if n < 100 || n > 599 {
		return 0
	}
	return n
}
