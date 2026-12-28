package rc

import (
	"bytes"
	"errors"
	"os"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/paths"
)

// SeedTrust records folder as trusted in accountDir's .claude.json so an
// unattended Remote Control start does not stall on an interactive trust
// prompt.
//
// It mirrors addons/remote-control/ccmorph-rc's seed_trust:
//   - Existing .claude.json files of any size are read whole through
//     paths.OpenRegular (refusing FIFOs/devices without blocking, and without
//     the small-record byte cap in ReadRecordBytes because real .claude.json
//     files routinely exceed MaxRecordBytes).
//   - Unreadable, non-regular, invalid-JSON or non-object files are left
//     untouched and return nil.
//   - All unrelated top-level and project fields (and their key order) are
//     preserved via ordjson.
//   - If the folder is already marked trusted, the file is not rewritten.
//   - Publication goes through AtomicWrite with an owner-only mode: 0600 on
//     creation, or (existing mode & 0600) falling back to 0600 on update,
//     never widened by or weakened under the process umask.
func SeedTrust(accountDir, folder string) error {
	if accountDir == "" || folder == "" {
		return nil
	}
	resolvedFolder, err := resolveLogicalPath(folder)
	if err != nil {
		return err
	}
	cfg := newLogicalPath(accountDir).join(".claude.json").String()
	top, mode, ok := readTrustConfig(cfg)
	if !ok {
		return nil
	}
	projects, ok := ensureObjectField(top, "projects")
	if !ok {
		return nil
	}
	entry, ok := ensureObjectField(projects, resolvedFolder)
	if !ok {
		return nil
	}
	if rawTrusted, ok := entry.Get("hasTrustDialogAccepted"); ok && ordjson.Truthy(rawTrusted) {
		return nil
	}
	entry.Set("hasTrustDialogAccepted", true)
	return AtomicWrite(cfg, ordjson.Marshal(top, true), AtomicWriteOptions{Mode: mode})
}

func readTrustConfig(cfg string) (*ordjson.Obj, os.FileMode, bool) {
	f, info, err := paths.OpenRegular(cfg)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ordjson.New(), PrivateFileMode, true
		}
		return nil, 0, false
	}
	var buf bytes.Buffer
	if sz := info.Size(); sz > 0 {
		buf.Grow(int(sz) + 64)
	}
	_, readErr := buf.ReadFrom(f)
	_ = f.Close()
	if readErr != nil {
		return nil, 0, false
	}
	parsed, parseErr := ordjson.Parse(buf.Bytes())
	if parseErr != nil {
		return nil, 0, false
	}
	obj, ok := parsed.(*ordjson.Obj)
	if !ok || obj == nil {
		return nil, 0, false
	}
	mode := PrivateFileMode
	if perm := info.Mode().Perm() & PrivateFileMode; perm != 0 {
		mode = perm
	}
	return obj, mode, true
}

func ensureObjectField(parent *ordjson.Obj, key string) (*ordjson.Obj, bool) {
	if raw, ok := parent.Get(key); ok {
		obj, ok := raw.(*ordjson.Obj)
		if !ok || obj == nil {
			return nil, false
		}
		return obj, true
	}
	obj := ordjson.New()
	parent.Set(key, obj)
	return obj, true
}
