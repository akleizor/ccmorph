package store

import (
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// migrateProjects moves a profile-local sharable dir's files and links into the
// shared store by copying (#177): the store may sit on another filesystem,
// where a rename cannot reach, so every regular file is written to a
// destination-local temp file, fsynced, verified by size and hash, and linked
// into place only where no entry exists yet. A same-name entry the store
// already holds wins unless it is a carried link giving way or a byte-identical
// duplicate; a divergent one — or a link the store cannot take — is kept side by side in
// '<from>.premigration.<pid>.<n>' (a link stays a link) and named in report. The originals stay where they are until every file has
// verified, so a failure anywhere leaves the profile's own copy whole — the
// caller then keeps the profile on it and the launch still succeeds. A relative
// link is rewritten to an absolute one, resolved the way the kernel resolves it
// from its old place (#164, #167, #376, #399, #400). A `from` that is itself a
// link names the user's own store, on another disk: its target is read, never
// written, and left intact; only the link is replaced. The caller vets the
// store name.
func migrateProjects(from, to string, report func(string)) bool {
	if report == nil {
		report = func(string) {}
	}
	walk, ownStore := from, false
	if fi, err := os.Lstat(from); err != nil {
		return false
	} else if fi.Mode()&fs.ModeSymlink != 0 {
		r, err := filepath.EvalSymlinks(from)
		if err != nil {
			return false
		}
		walk, ownStore = r, true
	}
	// The tree's physical root, the way a link's `..` resolves through it.
	root := walk
	if r, err := filepath.EvalSymlinks(walk); err == nil {
		root = r
	}
	m := projectMigration{walk: walk, root: root, to: to, ownStore: ownStore, ok: true}
	_ = filepath.WalkDir(walk, m.visitProjectEntry)
	if !m.ok || !m.parkDivergentProjects(from, report) {
		return false
	}
	// The originals go only now that every file has verified, and only where
	// nothing touched them since: a file a live session appended to, or a link
	// that was replaced, stays for the next launch rather than losing what
	// arrived after the copy (#177). The user's own store on another disk
	// keeps every file.
	for _, w := range m.remove {
		if !ownStore && stillUnchanged(w) {
			_ = os.Remove(w.f) // a refusal keeps the dir, and prune reports it
		}
	}
	if ownStore {
		return os.Remove(from) == nil
	}
	// Only dirs that are now empty go: anything left — a file that landed
	// after the walk — keeps its dir, and the caller keeps the profile on
	// that dir until a later launch migrates what arrived (#177).
	return pruneEmpty(from)
}

type projectMigration struct {
	walk, root, to  string
	ownStore, ok    bool
	remove, diverge []walked
}

func (m *projectMigration) visitProjectEntry(f string, d fs.DirEntry, err error) error {
	if err != nil {
		m.ok = false // an unreadable entry is never moved blindly
		return nil
	}
	if d.IsDir() {
		if f == m.walk {
			return nil
		}
		// #185: a carried sidecar dir arrives as a link at the store path.
		// It must give way before its children are walked: resolving through
		// the link would make every file look like a duplicate of itself.
		dest := m.to + "/" + strings.TrimPrefix(f, m.walk+"/")
		if paths.IsSymlink(dest) && linkGivesWay(dest, f) {
			if os.Remove(dest) != nil {
				m.ok = false
				return fs.SkipDir
			}
		}
		return nil
	}
	if n := d.Name(); n == ".DS_Store" || n == ".localized" {
		// Finder junk must not hold the tree open; on the user's own disk
		// it stays (#177: the target is left intact).
		if !m.ownStore {
			_ = os.Remove(f)
		}
		return nil
	}
	fi, err := d.Info()
	if err != nil {
		m.ok = false // no stat means nothing can be verified as unchanged later
		return nil
	}
	rel := strings.TrimPrefix(f, m.walk+"/")
	dest := m.to + "/" + rel
	// A dangling link where the store needs a directory names nothing, so it
	// gives way like a dangling leaf does; left there it stops every later launch.
	clearDanglingParents(m.to, rel)
	if paths.Lexists(dest) && !m.clearProjectDestination(f, dest, d, fi) {
		return nil
	}
	if os.MkdirAll(zshH(dest), 0o777) != nil {
		m.ok = false
		return nil
	}
	tgt := ""
	if d.Type()&fs.ModeSymlink != 0 {
		tgt, _ = os.Readlink(f)
	}
	m.installProjectEntry(f, dest, rel, tgt, d, fi)
	return nil
}

// clearProjectDestination reports whether the source can be installed at dest.
func (m *projectMigration) clearProjectDestination(f, dest string, d fs.DirEntry, fi fs.FileInfo) bool {
	switch {
	case d.Type()&fs.ModeSymlink != 0 && paths.SameFile(f, dest):
		// The profile's link already reaches this very entry in the store:
		// only the link goes. Writing it at dest would loop onto itself.
		tgt, _ := os.Readlink(f)
		m.remove = append(m.remove, walked{f, fi, tgt})
		return false
	case linkGivesWay(dest, f):
		// A carried session link gives way to the transcript it points
		// at (or to anything, once it dangles), so the real file never
		// stays behind (#173).
		if os.Remove(dest) != nil {
			m.ok = false
			return false
		}
	case d.Type()&fs.ModeSymlink != 0:
		// A link never overwrites a settled entry.
		m.diverge = append(m.diverge, atWalk(f, fi))
		return false
	case resolved(dest) == resolved(f):
		// #185: the store path reaches this very file through a link on a
		// parent dir, so it is never a removable duplicate.
		m.ok = false
		return false
	case sameContent(dest, f):
		// The store already holds this very content; the profile's
		// copy is a duplicate that can go once everything verifies.
		m.remove = append(m.remove, walked{f, fi, ""})
		return false
	default:
		m.diverge = append(m.diverge, atWalk(f, fi))
		return false
	}
	return true
}

func (m *projectMigration) installProjectEntry(f, dest, rel, tgt string, d fs.DirEntry, fi fs.FileInfo) {
	if tgt == "" || strings.HasPrefix(tgt, "/") {
		// A regular file is copied and verified; an absolute link moves as
		// a link with the target it already spells.
		if tgt == "" {
			if !d.Type().IsRegular() {
				m.ok = false // a socket or device is never moved blindly
				return
			}
			if copyVerified(f, dest) != nil {
				m.ok = false
				return
			}
		} else if resolved(tgt) == resolved(dest) {
			// #185: the target was pruned from the store; writing it here
			// would make a link to itself. Park it beside the profile.
			m.diverge = append(m.diverge, atWalk(f, fi))
			return
		} else if os.Symlink(tgt, dest) != nil {
			m.diverge = append(m.diverge, atWalk(f, fi)) // parked as a link, the merge goes on
			return
		}
		m.remove = append(m.remove, walked{f, fi, tgt})
		return
	}
	phys, found := m.projectLinkTarget(rel, tgt)
	if !found {
		m.diverge = append(m.diverge, atWalk(f, fi))
		return
	}
	if os.Symlink(phys, dest) == nil {
		m.remove = append(m.remove, walked{f, fi, tgt})
	} else {
		m.diverge = append(m.diverge, atWalk(f, fi)) // parked as a link, the merge goes on
	}
}

func (m *projectMigration) projectLinkTarget(rel, tgt string) (string, bool) {
	// The parent resolves physically (a link's `..` leaves the link target); the
	// leaf stays unresolved so a link to a sibling link follows that sibling.
	phys, leaf := m.root+"/"+zshH(rel)+"/"+tgt, ""
	if !(tgt == "." || tgt == ".." || strings.HasSuffix(tgt, "/.") || strings.HasSuffix(tgt, "/..")) {
		leaf, phys = "/"+zshT(phys), zshH(phys)
	}
	// A link dir moved earlier is retried in the store; a parent that resolves
	// nowhere keeps its unresolvable tail as spelled, so the link dangles where it
	// pointed rather than collapsing onto another file.
	pdir, found := physDir(phys)
	if !found {
		pdir, found = physDir(m.to + "/" + strings.TrimPrefix(phys, m.root+"/"))
	}
	if !found {
		pdir, found = physPrefix(phys)
	}
	if !found {
		return "", false
	}
	phys = strings.TrimSuffix(pdir, "/") + leaf
	if strings.HasPrefix(phys, m.root+"/") {
		phys = m.to + "/" + strings.TrimPrefix(phys, m.root+"/")
	}
	return phys, true
}

func (m *projectMigration) parkDivergentProjects(from string, report func(string)) bool {
	if len(m.diverge) > 0 {
		bak := from + ".premigration." + strconv.Itoa(os.Getpid()) + "." + strconv.Itoa(rand.Intn(32768))
		for _, w := range m.diverge {
			f := w.f
			rel := strings.TrimPrefix(f, m.walk+"/")
			if paths.IsSymlink(f) {
				// A link is parked as the link it is, its literal target kept;
				// copyVerified would follow it.
				lt, err := os.Readlink(f)
				if err != nil || os.MkdirAll(filepath.Dir(bak+"/"+rel), 0o777) != nil || os.Symlink(lt, bak+"/"+rel) != nil {
					return false
				}
			} else if copyVerified(f, bak+"/"+rel) != nil {
				return false
			}
			report("kept '" + rel + "' in '" + bak + "': it could not join the shared store as is")
			// The parked copy is verified; the original can go with the rest —
			// but only as the walk saw it: a line that arrived while the park
			// copy ran keeps the original for the next launch (#177, #185).
			m.remove = append(m.remove, w)
		}
	}
	return true
}

// atWalk is a divergent entry with the identity it had when the walk saw it:
// the park copy runs later, and a file that changed in between must keep its
// original (#185).
func atWalk(f string, fi os.FileInfo) walked {
	w := walked{f: f, fi: fi}
	if fi != nil && fi.Mode()&fs.ModeSymlink != 0 {
		w.fi = nil // a link's identity is its literal target
		w.link, _ = os.Readlink(f)
	}
	return w
}

// walked is one migrated entry with the identity it had when the walk saw it:
// what the removal step must re-check before the original goes (#177).
type walked struct {
	f    string
	fi   os.FileInfo // walk-time size and mtime of a regular file
	link string      // the textual target a symlink was migrated as
}

// stillUnchanged reports whether the entry is what the walk saw: a regular
// file of the same size and mtime, or a link with the same target. Anything a
// live session rewrote or replaced since the copy stays for the next launch
// (#177).
func stillUnchanged(w walked) bool {
	fi, err := os.Lstat(w.f)
	if err != nil {
		return false
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		t, err := os.Readlink(w.f)
		return err == nil && t == w.link
	}
	if w.fi == nil {
		return false // the walk never saw its size and mtime: never remove
	}
	return fi.Size() == w.fi.Size() && fi.ModTime().Equal(w.fi.ModTime())
}

// pruneEmpty removes a tree's directories bottom-up, only where they are
// empty, and reports whether the whole tree went: anything still inside — a
// file that arrived after the walk — survives with its dir (#177).
func pruneEmpty(root string) bool {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i]) // a non-empty dir refuses, keeping what is inside
	}
	return !paths.Lexists(root)
}

// mergeParks returns the transcripts parked beside a profile to /resume: a
// v0.5.0 launch and every earlier failed merge left '<what>.premigration.*'
// dirs holding files that exist nowhere else. Each parked file the shared
// store does not already hold is copied in and leaves the park; a file the
// store holds differently stays in its park and is named, never clobbered.
// Only the dirs left empty go, so what the walk could not read stays parked
// (#185, #204).
func mergeParks(dir, store string, report func(string)) {
	if report == nil {
		report = func(string) {}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "projects.premigration.") {
			continue
		}
		park := filepath.Join(dir, e.Name())
		_ = filepath.WalkDir(park, func(f string, d fs.DirEntry, err error) error {
			return mergeParkEntry(park, store, f, d, err, report)
		})
		// Only dirs left empty go: a sweep never deletes what its walk did not see.
		pruneEmpty(park)
	}
}

func mergeParkEntry(park, store, f string, d fs.DirEntry, err error, report func(string)) error {
	if err != nil {
		report("could not read '" + f + "': it stays in its park")
		return nil
	}
	if d.IsDir() {
		return nil
	}
	rel := strings.TrimPrefix(f, park+"/")
	dest := store + "/" + rel
	kept := func(why string) error {
		report("kept '" + rel + "' in '" + park + "': " + why)
		return nil
	}
	clearDanglingParents(store, rel)
	if paths.Lexists(dest) {
		switch {
		case d.Type()&fs.ModeSymlink != 0 && paths.SameFile(f, dest):
			// The parked link already reaches this store entry: only it goes.
			_ = os.Remove(f)
			return nil
		case linkGivesWay(dest, f):
			if os.Remove(dest) != nil {
				return kept("the shared store could not take it")
			}
		case resolved(dest) == resolved(f):
			return kept("the shared store reaches this very file through a link")
		case sameContent(dest, f):
			_ = os.Remove(f)
			return nil
		default:
			if _, err := statTarget(dest); err != nil {
				return kept("the shared store could not be read")
			}
			return kept("the shared store already holds a different copy")
		}
	}
	if os.MkdirAll(zshH(dest), 0o777) != nil {
		return kept("the shared store could not take it")
	}
	if !copyParkEntry(f, dest, d.Type()) {
		return kept("the shared store could not take it")
	}
	_ = os.Remove(f)
	return nil
}

func copyParkEntry(from, to string, mode fs.FileMode) bool {
	if mode&fs.ModeSymlink != 0 {
		target, err := os.Readlink(from)
		return err == nil && os.Symlink(target, to) == nil
	}
	return mode.IsRegular() && copyVerified(from, to) == nil
}
