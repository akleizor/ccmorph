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

	top := ordjson.New()
	mode := PrivateFileMode

	f, info, err := paths.OpenRegular(cfg)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil
		}
	} else {
		var buf bytes.Buffer
		if sz := info.Size(); sz > 0 {
			buf.Grow(int(sz) + 64)
		}
		_, readErr := buf.ReadFrom(f)
		_ = f.Close()
		if readErr != nil {
			return nil
		}
		parsed, parseErr := ordjson.Parse(buf.Bytes())
		if parseErr != nil {
			return nil
		}
		obj, ok := parsed.(*ordjson.Obj)
		if !ok || obj == nil {
			return nil
		}
		top = obj
		if perm := info.Mode().Perm() & PrivateFileMode; perm != 0 {
			mode = perm
		}
	}

	var projects *ordjson.Obj
	if rawProjects, ok := top.Get("projects"); ok {
		obj, ok := rawProjects.(*ordjson.Obj)
		if !ok || obj == nil {
			return nil
		}
		projects = obj
	} else {
		projects = ordjson.New()
		top.Set("projects", projects)
	}

	var entry *ordjson.Obj
	if rawEntry, ok := projects.Get(resolvedFolder); ok {
		obj, ok := rawEntry.(*ordjson.Obj)
		if !ok || obj == nil {
			return nil
		}
		entry = obj
	} else {
		entry = ordjson.New()
		projects.Set(resolvedFolder, entry)
	}

	if rawTrusted, ok := entry.Get("hasTrustDialogAccepted"); ok && ordjson.Truthy(rawTrusted) {
		return nil
	}

	entry.Set("hasTrustDialogAccepted", true)
	return AtomicWrite(cfg, ordjson.Marshal(top, true), AtomicWriteOptions{Mode: mode})
}
