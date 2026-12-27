package util

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
)

var commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)

func notSidechain(r *ordjson.Obj) bool { return getKey(r, "isSidechain") != true }

// SyntheticModel is Claude Code's placeholder model ID for assistant events
// synthesized on an error or refusal before real model inference ran.
const SyntheticModel = "<synthetic>"

// transcriptModelOf is the one record-selection rule of a transcript's model:
// an assistant record and role, never a sidechain, and a model name that is
// real -- never "" and never Claude Code's "<synthetic>", which a turn ending
// in an error or refusal writes and which matches no route option. ResumeModel,
// SessionState and TranscriptModel all answer through it.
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
// from the last 256 KiB of its transcript. It answers through the record rule
// ResumeModel and SessionState share (transcriptModelOf), so a synthetic,
// non-assistant, wrong-role or sidechain record never names it. The tail bound
// keeps a PreToolUse hook off a conversation's whole length; "" when the tail
// cannot be read or holds no such turn, and the caller then falls back to the
// profile's aliases.
func TranscriptModel(path string) string {
	b, ok := ReadTranscriptTail(path)
	if !ok {
		return ""
	}
	m, _ := scanTranscriptTail(b, transcriptModelOf)
	return m
}

// ResumeModel is the model a transcript's session last used: its last /model
// command, else its last assistant turn. ok is false for an unreadable transcript.
func ResumeModel(path string) (model string, ok bool) {
	var commandModel, assistantModel string
	sawCommand := false
	ok = scanTranscript(path, func(line []byte) bool {
		// Match the opening tag only: JSON can escape the slashes in the marker.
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
