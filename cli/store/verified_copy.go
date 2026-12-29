package store

import (
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/akleizor/ccmorph/util/paths"
)

// linkFile publishes a verified temp file; a test seam for the filesystems
// that refuse hard links (#185).
var linkFile = os.Link

// copyVerified copies the regular file f into dest through a destination-local
// temp file (#177): the store may sit on another filesystem, where a rename
// cannot reach. The bytes are hashed as they stream, the temp file is synced,
// and both size and hash are read back and compared before the file is linked
// into place — an existing dest is never overwritten.
func copyVerified(f, dest string) error {
	src, fi, err := paths.OpenRegular(f)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o777); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".ccm-copy-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := os.Chmod(name, fi.Mode().Perm()); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	h := sha256.New()
	_, werr := io.Copy(io.MultiWriter(tmp, h), src)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(name)
		return werr
	}
	// Read the temp back: the hash proves what landed on the store's own
	// filesystem, not what was sent to it.
	got, err := fileHash(name)
	if err != nil {
		os.Remove(name)
		return err
	}
	if got != [sha256.Size]byte(h.Sum(nil)) {
		os.Remove(name)
		return errors.New(f + ": the copied bytes did not verify")
	}
	if fi2, err := os.Stat(name); err != nil || fi2.Size() != fi.Size() {
		os.Remove(name)
		return errors.New(f + ": the copied size did not verify")
	}
	// A migrated session keeps its age: /resume sorts by modification time.
	if err := os.Chtimes(name, fi.ModTime(), fi.ModTime()); err != nil {
		os.Remove(name)
		return err
	}
	return publishVerifiedCopy(name, dest)
}

func publishVerifiedCopy(name, dest string) error {
	// Publish without overwrite: link(2) refuses an existing dest, so a file
	// another writer created meanwhile is never clobbered.
	err := linkFile(name, dest)
	if err == nil || errors.Is(err, fs.ErrExist) {
		os.Remove(name)
		return err
	}
	// #185: exFAT, FAT and some SMB mounts refuse hard links; rename is atomic
	// too (shim/mask.go's key falls back the same way). The reserved name keeps
	// a file another writer created meanwhile from being clobbered.
	reserved, err2 := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err2 != nil {
		os.Remove(name)
		return err2
	}
	reserved.Close()
	if err2 = os.Rename(name, dest); err2 != nil {
		os.Remove(name)
		os.Remove(dest)
		return err2
	}
	return nil
}

// sameContent reports whether two paths hold the same regular content.
func sameContent(a, b string) bool {
	sa, err := os.Stat(a)
	if err != nil || !sa.Mode().IsRegular() {
		return false
	}
	sb, err := os.Stat(b)
	if err != nil || !sb.Mode().IsRegular() || sa.Size() != sb.Size() {
		return false
	}
	if os.SameFile(sa, sb) {
		return true
	}
	ha, err := fileHash(a)
	if err != nil {
		return false
	}
	hb, err := fileHash(b)
	return err == nil && ha == hb
}

func fileHash(p string) ([sha256.Size]byte, error) {
	var h [sha256.Size]byte
	f, _, err := paths.OpenRegular(p)
	if err != nil {
		return h, err
	}
	defer f.Close()
	g := sha256.New()
	if _, err := io.Copy(g, f); err != nil {
		return h, err
	}
	copy(h[:], g.Sum(nil))
	return h, nil
}
