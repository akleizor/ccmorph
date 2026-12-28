package ops

import (
	"bufio"
	"bytes"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util"
)

const transcriptTailBytes = 256 << 10

func scanTranscript(path string, candidate func([]byte) bool, visit func(*ordjson.Obj)) bool {
	f, ok := util.OpenTranscript(path)
	if !ok {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var longLine []byte
	for {
		line, invalidJSON, err := readTranscriptLine(r, &longLine)
		if !utf8.Valid(line) {
			return false
		}
		line = bytes.TrimLeft(line, " \t\r\n")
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
// can resume (#288).
func HasConversation(path string) bool {
	f, ok := util.OpenTranscript(path)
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
// in, read from the last 256 KiB first and falling back to the whole transcript
// only when the tail holds no mode record (#410).
func ResumePermissionMode(path string) (mode string, ok bool) {
	f, ok := util.OpenTranscript(path)
	if !ok {
		return "", false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", false
	}
	off := int64(0)
	if fi.Size() > transcriptTailBytes {
		off = fi.Size() - transcriptTailBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return "", false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", false
	}
	if off > 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	if m, found := scanTranscriptTail(b, transcriptPermissionModeOf); found {
		return m, true
	}
	if off == 0 {
		return "", false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", false
	}
	b, err = io.ReadAll(f)
	if err != nil {
		return "", false
	}
	return scanTranscriptTail(b, transcriptPermissionModeOf)
}

var commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)

func notSidechain(r *ordjson.Obj) bool { return getKey(r, "isSidechain") != true }

func transcriptModelOf(r *ordjson.Obj) (string, bool) {
	msg := asObj(getKey(r, "message"))
	if getKey(r, "type") != "assistant" || !notSidechain(r) || msg == nil || getKey(msg, "role") != "assistant" {
		return "", false
	}
	m, ok := getKey(msg, "model").(string)
	if !ok || m == "" || m == util.SyntheticModel {
		return "", false
	}
	return m, true
}

// ResumeModel is the model a transcript's session last used: its last /model
// command, else its last assistant turn. ok is false for an unreadable transcript.
func ResumeModel(path string) (model string, ok bool) {
	var commandModel, assistantModel string
	sawCommand := false
	ok = scanTranscript(path, func(line []byte) bool {
		return bytes.Contains(line, []byte(`"assistant"`)) || bytes.Contains(line, []byte("<command-name>"))
	}, func(r *ordjson.Obj) {
		if m, ok := transcriptModelOf(r); ok {
			assistantModel = m
		}
		msg := asObj(getKey(r, "message"))
		if getKey(r, "type") != "user" || !notSidechain(r) || msg == nil || getKey(msg, "role") != "user" {
			return
		}
		content, ok := getKey(msg, "content").(string)
		if !ok || !strings.Contains(content, "<command-name>/model</command-name>") {
			return
		}
		sawCommand = true
		commandModel = ""
		if m := commandArgs.FindStringSubmatch(content); m != nil && !strings.ContainsAny(m[1], "\r\n") {
			commandModel = m[1]
		}
	})
	if !ok {
		return "", false
	}
	if sawCommand {
		return commandModel, true
	}
	return assistantModel, true
}

// SessionState is the model and effort of the last assistant turn that recorded both.
func SessionState(path string) (model, effort string, ok bool) {
	ok = scanTranscript(path, func(line []byte) bool {
		return bytes.Contains(line, []byte(`"assistant"`)) && bytes.Contains(line, []byte(`"effort"`))
	}, func(r *ordjson.Obj) {
		m, ok := transcriptModelOf(r)
		if !ok {
			return
		}
		e := getKey(r, "effort")
		if e == nil || e == "" {
			return
		}
		model, effort = m, pyStr(e)
	})
	if !ok || model == "" || effort == "" || strings.ContainsAny(model, "\t\r\n") || strings.ContainsAny(effort, "\t\r\n") {
		return "", "", false
	}
	return model, effort, true
}
