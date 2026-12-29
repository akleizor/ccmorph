package cli

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

// lockKey is the `--locked` operand for these profiles: each name escaped so a
// comma inside a profile's own name stays part of it, then joined. A skipped
// conf's name may hold one, and the lock takes the name as it is spelled on
// disk, not as fragments of it (GH-915).
func lockKey(names ...string) string {
	esc := make([]string, len(names))
	for i, n := range names {
		esc[i] = strings.NewReplacer(`\`, `\\`, `,`, `\,`).Replace(n)
	}
	return strings.Join(esc, ",")
}

// afterDashDash is args with a leading separator removed — the form a name a
// shell would read as a flag is printed in (GH-915).
func afterDashDash(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

// keepHistory moves regular files into native history, replacing links that
// point to the same file or are dangling.
// It replaces a linked parent directory with a real directory first (#466) and
// returns false if any file could not be moved.
func keepHistory(from, to string) bool {
	dirs, files := listHistoryEntries(from)
	for _, f := range dirs {
		dest := filepath.Join(to, strings.TrimPrefix(f, from+"/"))
		if givesWay(dest, f) && os.Remove(dest) == nil {
			os.MkdirAll(dest, 0o755)
		}
	}
	for _, f := range files {
		dest := filepath.Join(to, strings.TrimPrefix(f, from+"/"))
		if givesWay(dest, f) {
			os.Remove(dest)
		}
		if paths.Lexists(dest) {
			continue
		}
		if os.MkdirAll(filepath.Dir(dest), 0o755) == nil {
			if os.Rename(f, dest) != nil {
				exec.Command("mv", f, dest).Run() // across volumes
			}
		}
	}
	return !historyRemaining(from)
}

func listHistoryEntries(from string) (dirs, files []string) {
	filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == from {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else if d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	return dirs, files
}

func givesWay(dest, f string) bool {
	return paths.IsSymlink(dest) && (paths.SameFile(dest, f) || !paths.Exists(dest))
}

func historyRemaining(from string) bool {
	left := false
	filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			left = true
			return fs.SkipAll
		}
		return nil
	})
	return left
}

// moveBridgeFiles moves a profile's bridge state with the auth directory; a
// leftover under the new name is removed rather than joined. False, with every
// move undone, when a rename fails.
func moveBridgeFiles(root, from, to string) bool {
	src, dst := bridge.BridgeFiles(root, from), bridge.BridgeFiles(root, to)
	for i := range src {
		if !paths.Lexists(src[i]) {
			os.Remove(dst[i])
			continue
		}
		if os.Rename(src[i], dst[i]) != nil {
			for j := 0; j < i; j++ {
				if paths.Lexists(dst[j]) {
					os.Rename(dst[j], src[j])
				}
			}
			return false
		}
	}
	// A shared adapter's key names the profile it was made for, so none carries
	// over: its files go, and an adapter still running on them sees them gone and
	// ends.
	stateDir := filepath.Dir(root)
	for _, name := range []string{from, to} {
		daemonclient.EvictDaemonProfile(stateDir, name)
		for _, f := range ops.AdapterFiles(root, name) {
			os.Remove(f)
		}
	}
	return true
}
