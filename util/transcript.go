package util

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
)

// scanTranscript visits candidate objects in file order. Malformed JSON lines
// are ignored; invalid UTF-8 or a valid non-object line rejects the whole file.
func scanTranscript(path string, candidate func([]byte) bool, visit func(*ordjson.Obj)) bool {
	f, ok := OpenTranscript(path)
	if !ok {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var longLine []byte
	for {
		line, err := r.ReadSlice('\n')
		// A literal NUL cannot occur in JSON. Sparse padding can run for
		// many buffers: drop complete UTF-8 fragments without saving them.
		invalidJSON := err == bufio.ErrBufferFull && bytes.IndexByte(line, 0) >= 0
		if invalidJSON {
			for err == bufio.ErrBufferFull && utf8.Valid(line) {
				line, err = r.ReadSlice('\n')
			}
		}
		if err == bufio.ErrBufferFull {
			longLine = append(longLine[:0], line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				longLine = append(longLine, line...)
			}
			line = longLine
		}
		if !utf8.Valid(line) {
			return false
		}
		line = bytes.TrimLeft(line, " \t\r\n")
		// A Unicode escape could hide any key or value in the filter.
		if !invalidJSON && len(line) > 0 && (line[0] != '{' || candidate(line) || bytes.Contains(line, []byte(`\u`))) {
			if v, parseErr := ordjson.Parse(line); parseErr == nil {
				obj := asObj(v)
				if obj == nil {
					return false
				}
				visit(obj)
			}
		}
		if err != nil {
			return err == io.EOF
		}
	}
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

// HasConversation reports whether a transcript holds a conversation Claude Code
// can resume. Claude Code refuses an id whose transcript carries no record with
// the identity it resumes by -- which is every session that has yet to see its
// first message, the file still empty or not written (#288).
//
// Streams line-by-line under the #410 owner/regular/no-FIFO guards so large
// transcripts return on the first matching record instead of reading and
// parsing the entire file on every resume launch.
func HasConversation(path string) bool {
	f, ok := OpenTranscript(path)
	if !ok {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if found, valid := conversationLine(line); found || !valid {
			return found
		}
		if err != nil {
			return false
		}
	}
}

// conversationLine reports a resume identity or a line that rejects the transcript.
func conversationLine(line []byte) (found, valid bool) {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	if !utf8.Valid(line) {
		return false, false
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return false, true
	}
	if trimmed[0] != '{' {
		_, err := ordjson.Parse(line)
		return false, err != nil
	}
	if !(bytes.Contains(trimmed, []byte(`\u`)) ||
		(bytes.Contains(trimmed, []byte(`"sessionId"`)) &&
			bytes.Contains(trimmed, []byte(`"uuid"`)) &&
			bytes.Contains(trimmed, []byte(`"timestamp"`)))) {
		return false, true
	}
	v, err := ordjson.Parse(line)
	if err != nil {
		return false, true
	}
	o := asObj(v)
	if o == nil {
		return false, false
	}
	for _, key := range [...]string{"sessionId", "uuid", "timestamp"} {
		if s, ok := getKey(o, key).(string); !ok || s == "" {
			return false, true
		}
	}
	return true, true
}

// transcriptPermissionModeOf extracts a valid Claude Code permissionMode from a
// main-session transcript record: either a standalone "permission-mode" record
// (written on launch and on interactive Shift+Tab mode switches) or a
// non-sidechain "user" record (written on every turn, including -p sessions).
// Only known Claude Code permission mode spellings are accepted.
func transcriptPermissionModeOf(r *ordjson.Obj) (string, bool) {
	typ, _ := getKey(r, "type").(string)
	if (typ != "permission-mode" && typ != "user") || !notSidechain(r) {
		return "", false
	}
	m, ok := getKey(r, "permissionMode").(string)
	if !ok {
		return "", false
	}
	switch m {
	case "default", "manual", "acceptEdits", "auto", "dontAsk", "plan", "bypassPermissions":
		return m, true
	default:
		return "", false
	}
}

// ResumePermissionMode is the permission mode a transcript's session last ran
// in, read from the last 256 KiB first (matching TranscriptModel's bound) and
// falling back to the whole transcript only when the tail holds no mode record.
// Both paths read only a same-owner regular file (#410).
func ResumePermissionMode(path string) (mode string, ok bool) {
	b, real, full, ok := readTranscriptTail(path)
	if !ok {
		return "", false
	}
	if m, found := scanTranscriptTail(b, transcriptPermissionModeOf); found {
		return m, true
	}
	if full {
		return "", false
	}
	b, ok = readOwnedRegular(real, 0, os.Geteuid())
	if !ok {
		return "", false
	}
	return scanTranscriptTail(b, transcriptPermissionModeOf)
}
