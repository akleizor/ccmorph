package util

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
)

// transcript reads a session transcript: one JSON record per line, unreadable
// lines skipped. carrySession carries a session into another profile with a
// symlink, and Claude Code writes that session's transcript through it, so a
// valid SessionEnd input names the link (#410): resolve it to the real file
// first, then read only a regular file this account owns, refusing another
// account's link target or a FIFO without waiting. There is no size cap — a
// conversation's length is the user's.
func transcript(path string) (recs []*ordjson.Obj, ok bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	b, ok := readOwnedRegular(real, 0, os.Geteuid())
	if !ok || !utf8.Valid(b) {
		return nil, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		v, err := ordjson.Parse([]byte(line))
		if err != nil {
			continue
		}
		o := asObj(v)
		if o == nil {
			return nil, false // record.get on a non-object crashes the python program
		}
		recs = append(recs, o)
	}
	return recs, true
}

const transcriptTailBytes = 256 << 10

func openTranscript(path string) (f *os.File, real string, size int64, ok bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", 0, false
	}
	f, size, ok = openOwnedRegular(real, os.Geteuid(), false)
	if !ok {
		return nil, "", 0, false
	}
	return f, real, size, true
}

// OpenTranscript resolves symlinks and opens a same-owner regular transcript
// without blocking on FIFOs (#410).
func OpenTranscript(path string) (*os.File, bool) {
	f, _, _, ok := openTranscript(path)
	return f, ok
}

// readTranscriptTail resolves symlinks and reads the last 256 KiB of a
// same-owner regular transcript without blocking on FIFOs (#410). full is true
// when the read covered the whole file from offset 0.
func readTranscriptTail(path string) (b []byte, real string, full, ok bool) {
	f, real, size, ok := openTranscript(path)
	if !ok {
		return nil, "", false, false
	}
	defer f.Close()
	off := int64(0)
	if size > transcriptTailBytes {
		off = size - transcriptTailBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, "", false, false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, "", false, false
	}
	if off > 0 { // the seek may land mid-line: drop the fragment
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, real, off == 0, true
}

// ReadTranscriptTail returns the last 256 KiB of a same-owner regular
// transcript without blocking on FIFOs (#410), dropping any truncated leading
// line when the file is larger than the tail window.
func ReadTranscriptTail(path string) ([]byte, bool) {
	b, _, _, ok := readTranscriptTail(path)
	return b, ok
}

func scanTranscriptTail(b []byte, match func(*ordjson.Obj) (string, bool)) (string, bool) {
	for _, line := range slices.Backward(bytes.Split(b, []byte{'\n'})) {
		v, err := ordjson.Parse(line)
		r := asObj(v)
		if err != nil || r == nil {
			continue
		}
		if got, ok := match(r); ok {
			return got, true
		}
	}
	return "", false
}
