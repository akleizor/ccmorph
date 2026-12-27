package rc

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// PointerTTL is the freshness window for a Claude bridge pointer before
// KeepHost and PointerEnv fall back to the folder's saved registration.
// Claude drops its own bridge pointer after 4h.
const PointerTTL = 3 * time.Hour

// HostPointer returns the account's live bridge-pointer path for folder:
// <accountDir>/projects/<sanitized-resolved-folder>/bridge-pointer.json.
// Pure: it resolves folder symlinks (matching pathlib Path.resolve()) and
// touches nothing.
func HostPointer(accountDir, folder string) (string, error) {
	resolved, err := resolveLogicalPath(folder)
	if err != nil {
		return "", err
	}
	return newLogicalPath(accountDir).
		join("projects", sanitizePointerSlug(resolved), "bridge-pointer.json").
		String(), nil
}

// SavedHostPath returns the folder's saved registration record path:
// <folder>/.claude/rc-host.json.
func SavedHostPath(folder string) string {
	return newLogicalPath(folder).join(".claude", "rc-host.json").String()
}

// IsDirectSessionPin reports whether rcArgs explicitly pins a single Remote
// Control conversation via --session-id (either separate arg or --session-id=).
// Direct session pins must skip normal folder host registration updates.
func IsDirectSessionPin(rcArgs []string) bool {
	for _, arg := range rcArgs {
		if arg == "--session-id" || strings.HasPrefix(arg, "--session-id=") {
			return true
		}
	}
	return false
}

// KeepHost preserves one host identity per folder across restarts.
//
// When rcArgs carries a direct session pin (--session-id), KeepHost is a no-op.
// Otherwise: if the account's bridge pointer is present and younger than
// PointerTTL, it is copied into <folder>/.claude/rc-host.json; if missing or
// stale, the saved folder record is copied back to the bridge pointer.
//
// PID-specific ownership fields ("pid", "procStart") are always stripped before
// publishing so a restored registration never claims another process's PID.
// Missing, unreadable, non-regular, invalid-JSON or non-object sources are
// ignored without modifying the destination.
func KeepHost(accountDir, folder string, rcArgs []string, now func() time.Time) error {
	if accountDir == "" || folder == "" || IsDirectSessionPin(rcArgs) {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	pointer, err := HostPointer(accountDir, folder)
	if err != nil {
		return err
	}
	kept := SavedHostPath(folder)

	var raw []byte
	dst := pointer
	if f, info, openErr := paths.OpenRegular(pointer); openErr == nil {
		if now().Sub(info.ModTime()) < PointerTTL {
			raw, err = readBounded(f, info, pointer, 0)
			dst = kept
		}
		_ = f.Close()
		if dst == kept && err != nil {
			return nil
		}
	}
	if dst == pointer {
		raw, err = ReadRecordBytes(kept, 0)
		if err != nil {
			return nil
		}
	}

	parsed, err := ordjson.Parse(raw)
	if err != nil {
		return nil
	}
	obj, ok := parsed.(*ordjson.Obj)
	if !ok || obj == nil {
		return nil
	}
	obj.Delete("pid")
	obj.Delete("procStart")

	return AtomicWrite(dst, ordjson.Marshal(obj, false), AtomicWriteOptions{
		MkdirMode: PrivateDirMode,
	})
}

// SavedEnv returns the non-empty string environmentId from folder's saved
// .claude/rc-host.json, or "" when missing, unreadable, non-string, or
// malformed.
func SavedEnv(folder string) string {
	if folder == "" {
		return ""
	}
	raw, err := ReadRecordBytes(SavedHostPath(folder), 0)
	if err != nil {
		return ""
	}
	return extractEnvironmentID(raw)
}

// PointerEnv returns the non-empty environmentId named by a readable bridge
// pointer younger than ttl, or "" for every reason to prefer the saved row:
// absent, expired (>= ttl), non-regular, unreadable, or malformed (#1202).
func PointerEnv(pointerPath string, ttl time.Duration, now time.Time) string {
	if pointerPath == "" {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	f, info, err := paths.OpenRegular(pointerPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	if now.Sub(info.ModTime()) >= ttl {
		return ""
	}
	raw, err := readBounded(f, info, pointerPath, 0)
	if err != nil {
		return ""
	}
	return extractEnvironmentID(raw)
}

func extractEnvironmentID(raw []byte) string {
	var doc struct {
		EnvironmentID string `json:"environmentId"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return doc.EnvironmentID
}

func sanitizePointerSlug(resolved string) string {
	var b strings.Builder
	b.Grow(len(resolved))
	for _, r := range resolved {
		if r < utf8.RuneSelf && isASCIIAlnum(byte(r)) {
			b.WriteByte(byte(r))
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}
