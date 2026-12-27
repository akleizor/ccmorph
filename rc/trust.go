package rc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
)

// SeedTrust records folder as trusted in the account's .claude.json, the Go
// counterpart of the Python RC's seed_trust.
//
// An unattended Remote Control start in an untrusted folder waits on a trust
// prompt nobody can answer; the folder then never registers. Whoever launched
// ccmorph-rc here chose the folder, so trusting it is their intent.
//
// Like the Python original it is quiet about a config it must not touch: a
// missing config seeds an empty document; an unreadable, non-UTF-8, corrupt
// or non-object config is left exactly as it is and SeedTrust returns nil.
// A config whose "projects" field (or a folder entry within it) is present
// but not an object is damaged beyond this function's repair budget, and
// SeedTrust reports that instead of claiming a trust marker it never set.
// Publish errors are returned.
func SeedTrust(accountDir, folder string) error {
	cfg := newLogicalPath(accountDir).join(".claude.json").String()
	doc := ordjson.New()
	data, err := ReadAccountConfigBytes(cfg)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Python: json.loads(cfg.read_text()) if cfg.exists() else {}.
	case err != nil:
		// Python's silent OSError path. (paths.OpenRegular also covers the
		// FIFO under the name, where Python's read_text would block.)
		return nil
	default:
		parsed, parseErr := ordjson.Parse(data)
		if parseErr != nil {
			return nil // Python's ValueError path: corrupt config, no rewrite.
		}
		parsedDoc, ok := parsed.(*ordjson.Obj)
		if !ok {
			return nil // Python's isinstance(data, dict) return.
		}
		doc = parsedDoc
	}

	key, err := resolveFolderPath(folder)
	if err != nil {
		return err
	}
	projects, err := trustProjects(cfg, doc)
	if err != nil {
		return err
	}
	entry, err := trustEntry(cfg, projects, key)
	if err != nil {
		return err
	}
	if v, ok := entry.Get("hasTrustDialogAccepted"); ok && ordjson.Truthy(v) {
		return nil // Already trusted: Python returns before publishing.
	}
	entry.Set("hasTrustDialogAccepted", true)

	// The file holds the account's identity: 0600 from creation, never the
	// umask's mode; an existing file keeps its owner-only mode bits.
	mode := PrivateFileMode
	if info, statErr := os.Stat(cfg); statErr == nil {
		if kept := info.Mode().Perm() & 0o600; kept != 0 {
			mode = kept
		}
	}
	return AtomicWrite(cfg, ordjson.Marshal(doc, true), AtomicWriteOptions{Mode: mode})
}

// trustProjects returns doc's "projects" object, creating it when absent. A
// present non-object is damage: Python's setdefault(...).setdefault(...)
// raises AttributeError there, and this port reports it as an error rather
// than returning nil over an unset marker.
func trustProjects(cfg string, doc *ordjson.Obj) (*ordjson.Obj, error) {
	v, ok := doc.Get("projects")
	if !ok {
		projects := ordjson.New()
		doc.Set("projects", projects)
		return projects, nil
	}
	projects, ok := v.(*ordjson.Obj)
	if !ok {
		return nil, fmt.Errorf("rc: %s: projects is %T, not an object; cannot seed trust", cfg, v)
	}
	return projects, nil
}

// trustEntry returns projects' entry for key, creating the empty {} entry
// Python's setdefault makes. A present non-object entry is the same damage
// case as a non-object projects.
func trustEntry(cfg string, projects *ordjson.Obj, key string) (*ordjson.Obj, error) {
	v, ok := projects.Get(key)
	if !ok {
		entry := ordjson.New()
		projects.Set(key, entry)
		return entry, nil
	}
	entry, ok := v.(*ordjson.Obj)
	if !ok {
		return nil, fmt.Errorf("rc: %s: projects entry %q is %T, not an object; cannot seed trust", cfg, key, v)
	}
	return entry, nil
}

// resolveFolderPath returns the absolute physical spelling of folder, the Go
// counterpart of Python's str(Path(folder).resolve()): a symlinked component
// is followed before any ".." is taken, so "alias/.." names the parent of the
// folder alias points at, not the lexical parent of alias. filepath.Abs and
// filepath.Clean collapse ".." lexically and must not be used to start this
// resolution; filepath.EvalSymlinks does the same. The spelling is
// normalized like pathlib (duplicate separators and "." collapse) while a
// relative folder is anchored at the process working directory.
func resolveFolderPath(folder string) (string, error) {
	if !filepath.IsAbs(folder) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		folder = cwd + "/" + folder
	}
	path := folder
	for hops := 0; ; hops++ {
		if hops > maxSymlinkHops {
			return "", &SymlinkLoopError{Path: path}
		}
		resolved, linkTarget, rest, isLink := scanFolderPath(path)
		if !isLink {
			return resolved, nil
		}
		// Restart the scan through the link: an absolute target replaces the
		// prefix, a relative one hangs under the link's own directory, which
		// is the physical prefix resolved so far.
		if filepath.IsAbs(linkTarget) {
			path = linkTarget
		} else {
			path = resolved + "/" + linkTarget
		}
		if rest != "" {
			path = path + "/" + rest
		}
	}
}

// scanFolderPath walks path left to right like posixpath.realpath's scan:
// "." components drop, ".." pops the physical prefix, and the walk stops at
// the first symlinked component returning its link target and the remaining
// components so the caller can restart the scan through the link. A
// component that cannot be statted as a symlink (missing, not a link,
// unreadable directory) is kept as spelled, matching Python's
// resolve(strict=False) over not-yet-existing paths.
func scanFolderPath(path string) (resolved string, linkTarget string, rest string, isLink bool) {
	var parts []string
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range components {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
			continue
		}
		candidate := "/" + strings.Join(append(parts, part), "/")
		target, err := os.Readlink(candidate)
		if err != nil {
			parts = append(parts, part)
			continue
		}
		prefix := "/" + strings.Join(parts, "/")
		if len(components) > i+1 {
			rest = strings.Join(components[i+1:], "/")
		}
		return prefixPath(prefix), target, rest, true
	}
	return prefixPath("/" + strings.Join(parts, "/")), "", "", false
}

// prefixPath normalizes the accumulated prefix so an empty one is the root.
func prefixPath(prefix string) string {
	if prefix == "/" || prefix == "" {
		return "/"
	}
	return prefix
}
