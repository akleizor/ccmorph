package util

import (
	"os"

	"github.com/akleizor/ccmorph/ordjson"
)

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
// Same-owner regular-file rules match transcript() (#410).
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
