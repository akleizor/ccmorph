package util

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

const transcriptTailBytes = 256 << 10

// Transcript is an opened, same-owner regular transcript.
type Transcript struct {
	*os.File
	size int64
}

// OpenTranscript resolves symlinks and opens a same-owner regular transcript
// without blocking on FIFOs (#410). The caller closes the returned file.
func OpenTranscript(path string) (*Transcript, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	f, size, ok := paths.OpenOwnedRegular(real, os.Geteuid(), false)
	if !ok {
		return nil, false
	}
	return &Transcript{File: f, size: size}, true
}

// FindLastMain searches the last 256 KiB for a matching main-conversation
// record. If fallback is set and no record matches, it searches the rest.
func (t *Transcript) FindLastMain(fallback bool, match func(*ordjson.Obj) (string, bool)) (string, bool) {
	off := max(int64(0), t.size-transcriptTailBytes)
	b, ok := t.readFrom(off)
	if !ok {
		return "", false
	}
	if got, found := findLastMain(b, match); found || !fallback || off == 0 {
		return got, found
	}
	b, ok = t.readFrom(0)
	if !ok {
		return "", false
	}
	return findLastMain(b, match)
}

func (t *Transcript) readFrom(off int64) ([]byte, bool) {
	if _, err := t.Seek(off, io.SeekStart); err != nil {
		return nil, false
	}
	b, err := io.ReadAll(t)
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

func findLastMain(b []byte, match func(*ordjson.Obj) (string, bool)) (string, bool) {
	for _, line := range slices.Backward(bytes.Split(b, []byte{'\n'})) {
		v, err := ordjson.Parse(line)
		r := ordjson.AsObj(v)
		if err != nil || r == nil || !mainTranscriptRecord(r) {
			continue
		}
		if got, ok := match(r); ok {
			return got, true
		}
	}
	return "", false
}

func mainTranscriptRecord(r *ordjson.Obj) bool { return ordjson.GetKey(r, "isSidechain") != true }

type transcriptRecord struct{ *ordjson.Obj }

// MainRecords walks forward from the current offset, skipping sidechains and
// malformed JSON. A candidate filter can skip object lines before parsing;
// escaped records still reach the parser. A terminal read or format error is
// yielded once.
func (t *Transcript) MainRecords(candidate func([]byte) bool) iter.Seq2[transcriptRecord, error] {
	return func(yield func(transcriptRecord, error) bool) {
		r := bufio.NewReaderSize(t, 64<<10)
		var longLine []byte
		for {
			line, invalidJSON, err := readTranscriptLine(r, &longLine)
			record, parseErr := mainRecordLine(line, invalidJSON, candidate)
			if parseErr != nil {
				yield(transcriptRecord{}, parseErr)
				return
			}
			if record.Obj != nil && !yield(record, nil) {
				return
			}
			if err != nil {
				if err != io.EOF {
					yield(transcriptRecord{}, err)
				}
				return
			}
		}
	}
}

func mainRecordLine(line []byte, invalidJSON bool, candidate func([]byte) bool) (transcriptRecord, error) {
	if !utf8.Valid(line) {
		return transcriptRecord{}, errors.New("invalid UTF-8 in transcript")
	}
	line = bytes.TrimLeft(line, " \t\r\n")
	if invalidJSON || len(line) == 0 || (line[0] == '{' && !candidate(line) && !bytes.Contains(line, []byte(`\u`))) {
		return transcriptRecord{}, nil
	}
	v, err := ordjson.Parse(line)
	if err != nil {
		return transcriptRecord{}, nil
	}
	obj := ordjson.AsObj(v)
	if obj == nil {
		return transcriptRecord{}, errors.New("transcript record is not an object")
	}
	if !mainTranscriptRecord(obj) {
		return transcriptRecord{}, nil
	}
	return transcriptRecord{obj}, nil
}

func readTranscriptLine(r *bufio.Reader, scratch *[]byte) ([]byte, bool, error) {
	line, err := r.ReadSlice('\n')
	invalidJSON := err == bufio.ErrBufferFull && bytes.IndexByte(line, 0) >= 0
	if invalidJSON {
		for err == bufio.ErrBufferFull && utf8.Valid(line) {
			line, err = r.ReadSlice('\n')
		}
	}
	if err == bufio.ErrBufferFull {
		*scratch = append((*scratch)[:0], line...)
		for err == bufio.ErrBufferFull {
			line, err = r.ReadSlice('\n')
			*scratch = append(*scratch, line...)
		}
		line = *scratch
	}
	return line, invalidJSON, err
}

// SyntheticModel is Claude Code's placeholder model ID for assistant events
// synthesized on an error or refusal before real model inference ran.
const SyntheticModel = "<synthetic>"

// Model is the one record-selection rule of a transcript's model:
// an assistant record and role, never a sidechain, and a model name that is
// real -- never "" and never Claude Code's "<synthetic>", which a turn ending
// in an error or refusal writes and which matches no route option.
func (r transcriptRecord) Model() (string, bool) {
	msg := ordjson.AsObj(ordjson.GetKey(r.Obj, "message"))
	if ordjson.GetKey(r.Obj, "type") != "assistant" || msg == nil || ordjson.GetKey(msg, "role") != "assistant" {
		return "", false
	}
	m, ok := ordjson.GetKey(msg, "model").(string)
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
	t, ok := OpenTranscript(path)
	if !ok {
		return ""
	}
	defer t.Close()
	m, _ := t.FindLastMain(false, func(r *ordjson.Obj) (string, bool) {
		return transcriptRecord{r}.Model()
	})
	return m
}
