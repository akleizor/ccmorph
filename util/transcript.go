package util

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/akleizor/ccmorph/ordjson"
)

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
// same-owner regular transcript without blocking on FIFOs (#410).
func readTranscriptTail(path string) (b []byte, ok bool) {
	f, _, size, ok := openTranscript(path)
	if !ok {
		return nil, false
	}
	defer f.Close()
	off := int64(0)
	if size > transcriptTailBytes {
		off = size - transcriptTailBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	if off > 0 { // the seek may land mid-line: drop the fragment
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, true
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

func notSidechain(r *ordjson.Obj) bool { return getKey(r, "isSidechain") != true }

// SyntheticModel is Claude Code's placeholder model ID for assistant events
// synthesized on an error or refusal before real model inference ran.
const SyntheticModel = "<synthetic>"

// transcriptModelOf is the one record-selection rule of a transcript's model:
// an assistant record and role, never a sidechain, and a model name that is
// real -- never "" and never Claude Code's "<synthetic>", which a turn ending
// in an error or refusal writes and which matches no route option.
func transcriptModelOf(r *ordjson.Obj) (string, bool) {
	msg := asObj(getKey(r, "message"))
	if getKey(r, "type") != "assistant" || !notSidechain(r) || msg == nil || getKey(msg, "role") != "assistant" {
		return "", false
	}
	m, ok := getKey(msg, "model").(string)
	if !ok || m == "" || m == SyntheticModel {
		return "", false
	}
	return m, true
}

// TranscriptModel is the model the session's last real assistant turn ran, read
// from the last 256 KiB of its transcript. The tail bound keeps a PreToolUse
// hook off a conversation's whole length; "" when the tail cannot be read or
// holds no such turn, and the caller then falls back to the profile's aliases.
func TranscriptModel(path string) string {
	b, ok := readTranscriptTail(path)
	if !ok {
		return ""
	}
	m, _ := scanTranscriptTail(b, transcriptModelOf)
	return m
}
