package ctxwindow

import (
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

// Identity pins a conf file's inode, mtime and content so a writer can tell
// the file changed under it.
type Identity struct {
	dev, ino    uint64
	mtimeNs     int64
	sum, models [32]byte
}

func identityOf(f *os.File) (*Identity, []byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	id := &Identity{mtimeNs: fi.ModTime().UnixNano(), sum: sha256.Sum256(data)}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		id.dev, id.ino = uint64(st.Dev), uint64(st.Ino) //nolint: portable across the unix targets
	}
	return id, data, nil
}

// Snapshot is one read of a profile: the conf's identity, text and fields, with
// the sidecar hashed into the identity and its record merged into the fields.
// A caller that needs all three builds this instead of reading the files again.
type Snapshot struct {
	ID     *Identity
	Text   string
	Fields map[string]string
}

// profileSnapshot reads a profile's conf and sidecar once. A symlink or an
// unreadable conf is (nil, ReadConf's error); text the conf cannot carry (invalid
// UTF-8, or a line the launch syntax refuses) still pins the identity, but is an
// error with no fields, like ReadConf.
func profileSnapshot(profile string) (*Snapshot, error) {
	path, err := ProfilePath(profile)
	if err != nil {
		return nil, err
	}
	return snapshotOf(path)
}

// snapshotOf is profileSnapshot over a conf path the caller already holds, as
// confScan hands out: the same read, without the profile-name lookup.
func snapshotOf(path string) (*Snapshot, error) {
	if paths.IsSymlink(path) {
		return nil, errors.New("profile configuration must not be a symlink")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	id, data, err := identityOf(f)
	if err != nil {
		return nil, err
	}
	// The sidecar is hashed whatever the conf's text turns out to be, so the
	// identity always pins both files.
	sidecar := readSidecar(path)
	if sidecar != nil {
		id.models = sha256.Sum256(sidecar)
	}
	text, fields, derr := decodeConf(path, data, func() []byte { return sidecar })
	if derr != nil {
		return &Snapshot{ID: id}, derr
	}
	return &Snapshot{ID: id, Text: text, Fields: fields}, nil
}

// ProfileIdentity is nil for a symlink or an unreadable conf. It also pins the
// profile's models.json, so a writer sees a discovery saved since it read.
func ProfileIdentity(profile string) *Identity {
	snap, _ := profileSnapshot(profile)
	if snap == nil {
		return nil
	}
	return snap.ID
}
