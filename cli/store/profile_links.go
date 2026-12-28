package store

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/paths"
)

// The shared harness layer (skills, plugins, hooks, memory, keybindings...) belongs
// to the machine: every profile links these to ~/.claude, so behaviour cannot fork
// per profile. Dirs are linked even while empty; a real profile-local file is a
// deliberate override. Session history is shared the same way (#177): projects/,
// the paste cache and history.jsonl link into ~/.claude too, so /resume, the
// prompt history and pasted text see every profile's sessions.
var (
	sharedDirs  = []string{"skills", "hooks", "plugins", "commands", "output-styles", "rules", "agents", "session-env", "file-history", "projects", "paste-cache"}
	sharedFiles = []string{settingscompose.LocalFile, "keybindings.json", "CLAUDE.md", ".i-have-adhd-always"}
)

// mergeable stores hold content the profile owns, so a profile-local copy merges
// into the shared store; any other collision belongs to its owning tool.
var mergeable = map[string]bool{"rules": true, "agents": true, "projects": true, "session-env": true, "file-history": true, "paste-cache": true}

// historyShares are the shared stores a live session writes through; they are
// linked only while no session of the profile runs (#177).
var historyShares = map[string]bool{"projects": true, "paste-cache": true}

// resolved is zsh's :A: absolute, every link followed, a missing tail kept as spelled.
func resolved(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(a); err == nil {
		return r
	}
	if d := filepath.Dir(a); d != a {
		return filepath.Join(resolved(d), filepath.Base(a))
	}
	return a
}

// ensureSymlink creates link -> src, tolerating a concurrent launch that linked
// the exact same target between our Lexists check and os.Symlink.
func ensureSymlink(src, link string) bool {
	if err := os.Symlink(src, link); err != nil {
		return errors.Is(err, os.ErrExist) && paths.IsSymlink(link) && resolved(link) == resolved(src)
	}
	return true
}

// linkTargetIs reports whether the link at p spells path; a resolution would
// follow a dangling store link to nowhere, so the spelled target is compared
// (#185).
func linkTargetIs(p, path string) bool {
	t, err := os.Readlink(p)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(p), t)
	}
	return filepath.Clean(t) == filepath.Clean(path)
}

// linkResolvesTo reports whether the symlink at link resolves to the same
// existing target as src. When src already exists and link literally names src
// (the standard symlink SetupProfile writes), one os.Readlink suffices instead
// of walking every path component twice via filepath.EvalSymlinks.
func linkResolvesTo(link, src string) bool {
	t, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if filepath.IsAbs(t) && filepath.Clean(t) == filepath.Clean(src) {
		return true
	}
	return resolved(link) == resolved(src)
}
