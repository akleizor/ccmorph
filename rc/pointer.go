package rc

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// PointerTTL is how long a bridge pointer counts as fresh: Claude drops its
// bridge pointer after four hours, and the launcher keeps a pointer younger
// than three.
const PointerTTL = 3 * time.Hour

// HostPointer is the account's live registration record path for folder:
// <accountDir>/projects/<folder-key>/bridge-pointer.json. The folder key is
// folder resolved like pathlib's Path.resolve (symlinks followed before "..",
// missing tails kept) with every rune outside A-Za-z0-9 replaced by "-". It
// names the path and touches nothing.
func HostPointer(accountDir, folder string) string {
	key := physicalPath(folder)
	var slug strings.Builder
	for _, r := range key {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			slug.WriteRune(r)
		} else {
			slug.WriteByte('-')
		}
	}
	return newLogicalPath(accountDir).join("projects", slug.String(), "bridge-pointer.json").String()
}

// physicalPath resolves folder to an absolute physical path the way pathlib's
// Path.resolve does: each component is walked from the root, symlinks are
// followed before a following ".." is applied, and a missing tail is kept.
func physicalPath(folder string) string {
	raw := folder
	if raw == "" {
		raw = "."
	}
	if !strings.HasPrefix(raw, "/") {
		if cwd, err := os.Getwd(); err == nil {
			raw = cwd + "/" + raw
		} else if abs, err := filepath.Abs(raw); err == nil {
			raw = abs
		} else {
			return filepath.Clean(raw)
		}
	}
	hops := 0
	parts := resolvePhysicalParts(nil, strings.Split(raw, "/"), map[string]bool{}, &hops)
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

func resolvePhysicalParts(resolved, parts []string, active map[string]bool, hops *int) []string {
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		candidate := "/" + part
		if len(resolved) > 0 {
			candidate = "/" + strings.Join(resolved, "/") + "/" + part
		}
		fi, err := os.Lstat(candidate)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 || active[candidate] || *hops >= maxSymlinkHops {
			resolved = append(resolved, part)
			continue
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			resolved = append(resolved, part)
			continue
		}
		*hops++
		childActive := make(map[string]bool, len(active)+1)
		for link := range active {
			childActive[link] = true
		}
		childActive[candidate] = true
		base := append([]string(nil), resolved...)
		if strings.HasPrefix(target, "/") {
			base = nil
		}
		resolved = resolvePhysicalParts(base, strings.Split(target, "/"), childActive, hops)
	}
	return resolved
}

func savedPointerPath(folder string) string {
	return newLogicalPath(folder).join(".claude", "rc-host.json").String()
}

func readRegistrationRecord(path string) (map[string]json.RawMessage, bool) {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(data, &record); err != nil || record == nil {
		return nil, false
	}
	return record, true
}

func recordEnvironment(record map[string]json.RawMessage) (string, bool) {
	raw, ok := record["environmentId"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var env string
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", false
	}
	return env, true
}

// KeepHost keeps one folder's host registration across restarts: a fresh
// bridge pointer is copied into .claude/rc-host.json, while a missing or stale
// pointer is restored from that saved registration. Top-level pid and procStart
// ownership fields are never copied. An absent, unreadable or malformed source
// record is a silent no-op; a write failure is returned.
func KeepHost(accountDir, folder string) error {
	return keepHostAt(accountDir, folder, time.Now())
}

func keepHostAt(accountDir, folder string, now time.Time) error {
	pointer := HostPointer(accountDir, folder)
	saved := savedPointerPath(folder)
	fresh := false
	if info, err := os.Stat(pointer); err == nil {
		fresh = now.Sub(info.ModTime()) < PointerTTL
	}
	src, dst := saved, pointer
	if fresh {
		src, dst = pointer, saved
	}
	record, ok := readRegistrationRecord(src)
	if !ok {
		return nil
	}
	delete(record, "pid")
	delete(record, "procStart")
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return AtomicWrite(dst, data, AtomicWriteOptions{MkdirMode: PrivateDirMode})
}

// DirectSessionPin reports whether passthrough arguments carry Claude's bare
// --session-id token. A pinned conversation is reattached by that id, so the
// launcher skips the normal folder registration update for it.
func DirectSessionPin(passthrough []string) bool {
	for _, arg := range passthrough {
		if arg == "--session-id" {
			return true
		}
	}
	return false
}

// KeepHostForLaunch keeps the folder's host registration unless passthrough
// pins a session directly with --session-id.
func KeepHostForLaunch(accountDir, folder string, passthrough []string) error {
	if DirectSessionPin(passthrough) {
		return nil
	}
	return KeepHost(accountDir, folder)
}

// PointerEnv returns the nonempty environment id a readable bridge pointer
// younger than ttl names. Absent, expired, unreadable, malformed, non-object
// or blank-id pointers report false so the caller falls back to the saved row.
func PointerEnv(pointer string, ttl time.Duration, now time.Time) (string, bool) {
	info, err := os.Stat(pointer)
	if err != nil || now.Sub(info.ModTime()) >= ttl {
		return "", false
	}
	record, ok := readRegistrationRecord(pointer)
	if !ok {
		return "", false
	}
	env, ok := recordEnvironment(record)
	if !ok || env == "" {
		return "", false
	}
	return env, true
}

// SavedEnv returns the environment id a folder's saved .claude/rc-host.json
// names, or false when the record is absent, unreadable, malformed or not a
// string id.
func SavedEnv(folder string) (string, bool) {
	record, ok := readRegistrationRecord(savedPointerPath(folder))
	if !ok {
		return "", false
	}
	return recordEnvironment(record)
}
