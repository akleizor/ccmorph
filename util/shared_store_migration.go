package util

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
	var remove []walked
	var diverge []walked
	ok := true
	_ = filepath.WalkDir(walk, func(f string, d fs.DirEntry, err error) error {
		if err != nil {
			ok = false // an unreadable entry is never moved blindly
			return nil
		}
		if d.IsDir() {
			if f == walk {
				return nil
			}
			// #185: a carried sidecar dir arrives as a link at the store path.
			// It must give way before its children are walked: resolving through
			// the link would make every file look like a duplicate of itself.
			dest := to + "/" + strings.TrimPrefix(f, walk+"/")
			if paths.IsSymlink(dest) && linkGivesWay(dest, f) {
				if os.Remove(dest) != nil {
					ok = false
					return fs.SkipDir
				}
			}
			return nil
		}
		if n := d.Name(); n == ".DS_Store" || n == ".localized" {
			// Finder junk must not hold the tree open; on the user's own disk
			// it stays (#177: the target is left intact).
			if !ownStore {
				_ = os.Remove(f)
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			ok = false // no stat means nothing can be verified as unchanged later
			return nil
		}
		rel := strings.TrimPrefix(f, walk+"/")
		dest := to + "/" + rel
		// A dangling link where the store needs a directory names nothing, so it
		// gives way like a dangling leaf does; left there it stops every later launch.
		clearDanglingParents(to, rel)
		if paths.Lexists(dest) {
			switch {
			case d.Type()&fs.ModeSymlink != 0 && paths.SameFile(f, dest):
				// The profile's link already reaches this very entry in the store:
				// only the link goes. Writing it at dest would loop onto itself.
				tgt, _ := os.Readlink(f)
				remove = append(remove, walked{f, fi, tgt})
				return nil
			case linkGivesWay(dest, f):
				// A carried session link gives way to the transcript it points
				// at (or to anything, once it dangles), so the real file never
				// stays behind (#173).
				if os.Remove(dest) != nil {
					ok = false
					return nil
				}
			case d.Type()&fs.ModeSymlink != 0:
				// A link never overwrites a settled entry.
				diverge = append(diverge, atWalk(f, fi))
				return nil
			case resolved(dest) == resolved(f):
				// #185: the store path reaches this very file through a link on a
				// parent dir, so it is never a removable duplicate.
				ok = false
				return nil
			case sameContent(dest, f):
				// The store already holds this very content; the profile's
				// copy is a duplicate that can go once everything verifies.
				remove = append(remove, walked{f, fi, ""})
				return nil
			default:
				diverge = append(diverge, atWalk(f, fi))
				return nil
			}
		}
		if os.MkdirAll(zshH(dest), 0o777) != nil {
			ok = false
			return nil
		}
		tgt := ""
		if d.Type()&fs.ModeSymlink != 0 {
			tgt, _ = os.Readlink(f)
		}
		if tgt == "" || strings.HasPrefix(tgt, "/") {
			// A regular file is copied and verified; an absolute link moves as
			// a link with the target it already spells.
			if tgt == "" {
				if !d.Type().IsRegular() {
					ok = false // a socket or device is never moved blindly
					return nil
				}
				if copyVerified(f, dest) != nil {
					ok = false
					return nil
				}
			} else if resolved(tgt) == resolved(dest) {
				// #185: the target was pruned from the store; writing it here
				// would make a link to itself. Park it beside the profile.
				diverge = append(diverge, atWalk(f, fi))
				return nil
			} else if os.Symlink(tgt, dest) != nil {
				diverge = append(diverge, atWalk(f, fi)) // parked as a link, the merge goes on
				return nil
			}
			remove = append(remove, walked{f, fi, tgt})
			return nil
		}
		// The parent resolves physically (a link's `..` leaves the link target); the
		// leaf stays unresolved so a link to a sibling link follows that sibling.
		phys, leaf := root+"/"+zshH(rel)+"/"+tgt, ""
		if !(tgt == "." || tgt == ".." || strings.HasSuffix(tgt, "/.") || strings.HasSuffix(tgt, "/..")) {
			leaf, phys = "/"+zshT(phys), zshH(phys)
		}
		// A link dir moved earlier is retried in the store; a parent that resolves
		// nowhere keeps its unresolvable tail as spelled, so the link dangles where it
		// pointed rather than collapsing onto another file.
		pdir, found := physDir(phys)
		if !found {
			pdir, found = physDir(to + "/" + strings.TrimPrefix(phys, root+"/"))
		}
		if !found {
			pdir, found = physPrefix(phys)
		}
		if !found {
			diverge = append(diverge, atWalk(f, fi))
			return nil
		}
		phys = strings.TrimSuffix(pdir, "/") + leaf
		if strings.HasPrefix(phys, root+"/") {
			phys = to + "/" + strings.TrimPrefix(phys, root+"/")
		}
		if os.Symlink(phys, dest) == nil {
			remove = append(remove, walked{f, fi, tgt})
		} else {
			diverge = append(diverge, atWalk(f, fi)) // parked as a link, the merge goes on
		}
		return nil
	})
	if !ok {
		return false
	}
	if len(diverge) > 0 {
		bak := from + ".premigration." + strconv.Itoa(os.Getpid()) + "." + strconv.Itoa(rand.Intn(32768))
		for _, w := range diverge {
			f := w.f
			rel := strings.TrimPrefix(f, walk+"/")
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
			remove = append(remove, w)
		}
	}
	// The originals go only now that every file has verified, and only where
	// nothing touched them since: a file a live session appended to, or a link
	// that was replaced, stays for the next launch rather than losing what
	// arrived after the copy (#177). The user's own store on another disk
	// keeps every file.
	for _, w := range remove {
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
			if d.Type()&fs.ModeSymlink != 0 {
				if t, err := os.Readlink(f); err != nil || os.Symlink(t, dest) != nil {
					return kept("the shared store could not take it")
				}
				_ = os.Remove(f)
				return nil
			}
			if !d.Type().IsRegular() || copyVerified(f, dest) != nil {
				return kept("the shared store could not take it")
			}
			_ = os.Remove(f)
			return nil
		})
		// Only dirs left empty go: a sweep never deletes what its walk did not see.
		pruneEmpty(park)
	}
}
