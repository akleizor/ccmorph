package rc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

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
//   - All unrelated top-level and project fields are preserved verbatim.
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

	top := map[string]json.RawMessage{}
	mode := PrivateFileMode

	f, info, err := paths.OpenRegular(cfg)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil
		}
	} else {
		raw, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			return nil
		}
		if err := json.Unmarshal(raw, &top); err != nil || top == nil {
			return nil
		}
		if perm := info.Mode().Perm() & PrivateFileMode; perm != 0 {
			mode = perm
		}
	}

	projects := map[string]json.RawMessage{}
	if rawProjects, ok := top["projects"]; ok {
		if err := json.Unmarshal(rawProjects, &projects); err != nil || projects == nil {
			return nil
		}
	}

	entry := map[string]json.RawMessage{}
	if rawEntry, ok := projects[resolvedFolder]; ok {
		if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
			return nil
		}
	}

	if rawTrusted, ok := entry["hasTrustDialogAccepted"]; ok && jsonTruthy(rawTrusted) {
		return nil
	}

	entry["hasTrustDialogAccepted"] = json.RawMessage("true")
	encodedEntry, err := marshalJSONNoEscape(entry, false)
	if err != nil {
		return err
	}
	projects[resolvedFolder] = encodedEntry

	encodedProjects, err := marshalJSONNoEscape(projects, false)
	if err != nil {
		return err
	}
	top["projects"] = encodedProjects

	out, err := marshalJSONNoEscape(top, true)
	if err != nil {
		return err
	}
	return AtomicWrite(cfg, out, AtomicWriteOptions{Mode: mode})
}

// resolveLogicalPath mirrors Python pathlib's Path(p).resolve() (strict=False):
// symlinks are followed before ".." through the OS on the deepest existing
// prefix, and any non-existent trailing segments are joined onto it.
func resolveLogicalPath(p string) (string, error) {
	if resolved, ok := evalAbs(p); ok {
		return resolved, nil
	}
	root, parts := parseLogicalPath(p)
	for cut := len(parts) - 1; cut >= 0; cut-- {
		prefix := formatLogicalPath(root, parts[:cut]).String()
		if abs, ok := evalAbs(prefix); ok {
			segs := append([]string{abs}, parts[cut:]...)
			return filepath.Join(segs...), nil
		}
	}
	return filepath.Abs(p)
}

func evalAbs(p string) (string, bool) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	abs, err := filepath.Abs(r)
	if err != nil {
		return "", false
	}
	if r2, err := filepath.EvalSymlinks(abs); err == nil {
		return r2, true
	}
	return abs, true
}

func jsonTruthy(raw json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func marshalJSONNoEscape(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
