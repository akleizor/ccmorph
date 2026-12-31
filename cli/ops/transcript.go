package ops

import (
	"bufio"
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util"
)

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
	o := ordjson.AsObj(v)
	if o == nil {
		return false, false
	}
	for _, key := range [...]string{"sessionId", "uuid", "timestamp"} {
		if s, ok := ordjson.GetKey(o, key).(string); !ok || s == "" {
			return false, true
		}
	}
	return true, true
}

func transcriptPermissionModeOf(r *ordjson.Obj) (string, bool) {
	typ, _ := ordjson.GetKey(r, "type").(string)
	if typ != "permission-mode" && typ != "user" {
		return "", false
	}
	m, ok := ordjson.GetKey(r, "permissionMode").(string)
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
	t, ok := util.OpenTranscript(path)
	if !ok {
		return "", false
	}
	defer t.Close()
	return t.FindLastMain(true, transcriptPermissionModeOf)
}

func transcriptEffortOf(r *ordjson.Obj) (string, bool) {
	if ordjson.GetKey(r, "type") != "assistant" {
		return "", false
	}
	msg := ordjson.AsObj(ordjson.GetKey(r, "message"))
	if msg == nil || ordjson.GetKey(msg, "role") != "assistant" {
		return "", false
	}
	m, ok := ordjson.GetKey(msg, "model").(string)
	if !ok || m == "" || m == util.SyntheticModel {
		return "", false
	}
	e := ordjson.GetKey(r, "effort")
	if e == nil || e == "" {
		return "", false
	}
	s := ordjson.PyStr(e)
	if s == "" || strings.ContainsAny(s, " \t\f\v\r\n") || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "@") || s == "?" {
		return "", false
	}
	return s, true
}

// ResumeEffort is the effort level a transcript's session last ran at, read
// from the last 256 KiB first and falling back to the whole transcript only
// when the tail holds no effort record.
func ResumeEffort(path string) (effort string, ok bool) {
	t, ok := util.OpenTranscript(path)
	if !ok {
		return "", false
	}
	defer t.Close()
	return t.FindLastMain(true, transcriptEffortOf)
}

var commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)

// ResumeModel is the model a transcript's session last used: its last /model
// command, else its last assistant turn. ok is false for an unreadable transcript.
func ResumeModel(path string) (model string, ok bool) {
	t, ok := util.OpenTranscript(path)
	if !ok {
		return "", false
	}
	defer t.Close()
	var commandModel, assistantModel string
	sawCommand := false
	for r, err := range t.MainRecords(func(line []byte) bool {
		return bytes.Contains(line, []byte(`"assistant"`)) || bytes.Contains(line, []byte("<command-name>"))
	}) {
		if err != nil {
			return "", false
		}
		if m, ok := r.Model(); ok {
			assistantModel = m
		}
		msg := ordjson.AsObj(ordjson.GetKey(r.Obj, "message"))
		if ordjson.GetKey(r.Obj, "type") != "user" || msg == nil || ordjson.GetKey(msg, "role") != "user" {
			continue
		}
		content, ok := ordjson.GetKey(msg, "content").(string)
		if !ok || !strings.Contains(content, "<command-name>/model</command-name>") {
			continue
		}
		sawCommand = true
		commandModel = ""
		if m := commandArgs.FindStringSubmatch(content); m != nil && !strings.ContainsAny(m[1], "\r\n") {
			commandModel = m[1]
		}
	}
	if sawCommand {
		return commandModel, true
	}
	return assistantModel, true
}

// SessionState is the model and effort of the last assistant turn that recorded both.
func SessionState(path string) (model, effort string, ok bool) {
	t, ok := util.OpenTranscript(path)
	if !ok {
		return "", "", false
	}
	defer t.Close()
	for r, err := range t.MainRecords(func(line []byte) bool {
		return bytes.Contains(line, []byte(`"assistant"`)) && bytes.Contains(line, []byte(`"effort"`))
	}) {
		if err != nil {
			return "", "", false
		}
		m, ok := r.Model()
		if !ok {
			continue
		}
		e := ordjson.GetKey(r.Obj, "effort")
		if e == nil || e == "" {
			continue
		}
		model, effort = m, ordjson.PyStr(e)
	}
	if model == "" || effort == "" || strings.ContainsAny(model, "\t\r\n") || strings.ContainsAny(effort, "\t\r\n") {
		return "", "", false
	}
	return model, effort, true
}
