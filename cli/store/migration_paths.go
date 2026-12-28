package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util/paths"
)

// statTarget stats a store link's target; a test seam for the errors only a
// refusing or stalled mount answers (#204).
var statTarget = os.Stat

// namesNothing reports whether a link's stat error proves the link dangles: the
// path itself ends nowhere. Any other error (EACCES, EIO, ETIMEDOUT, a stalled
// mount) says the target could not be asked, and it may hold the user's store
// (#204).
func namesNothing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP)
}

// clearDanglingParents removes the dangling links among rel's parent dirs under
// the store root.
func clearDanglingParents(root, rel string) {
	p := root
	parts := strings.Split(rel, "/")
	for _, c := range parts[:len(parts)-1] {
		p += "/" + c
		if paths.IsSymlink(p) {
			if _, err := statTarget(p); namesNothing(err) {
				_ = os.Remove(p)
			}
		}
	}
}

// linkGivesWay reports whether the link at dest names f or provably names nothing.
func linkGivesWay(dest, f string) bool {
	if !paths.IsSymlink(dest) {
		return false // a real file in the store never gives way
	}
	t, err := statTarget(dest)
	if err != nil {
		return namesNothing(err)
	}
	o, err := os.Stat(f)
	return err == nil && os.SameFile(t, o)
}

// physDir is a directory's physical path plus a trailing "/" (so the root is "//"),
// the way a `cd -P` reports it; false when it is not a reachable directory.
func physDir(p string) (string, bool) {
	if !strings.HasPrefix(p, "/") {
		wd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		p = wd + "/" + p
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	if !paths.IsDir(r) {
		return "", false
	}
	if _, err := os.ReadDir(r); err != nil {
		return "", false
	}
	return r + "/", true
}

// physPrefix resolves p's longest existing prefix and keeps the rest as spelled.
func physPrefix(p string) (string, bool) {
	head, rest := p, ""
	dir, ok := physDir(head)
	for !ok {
		if head == zshH(head) {
			return "", false
		}
		rest = "/" + zshT(head) + rest
		head = zshH(head)
		dir, ok = physDir(head)
	}
	if dir == "//" {
		dir = ""
	}
	if rest == "" {
		rest = "/"
	}
	return strings.TrimSuffix(dir, "/") + rest + "/", true
}

// zshH and zshT are zsh's :h and :t modifiers: no lexical cleaning, so `x/..`
// keeps its `..`.
func zshH(p string) string {
	if p == "" {
		return "."
	}
	q := strings.TrimRight(p, "/")
	if q == "" {
		return "/"
	}
	i := strings.LastIndex(q, "/")
	if i < 0 {
		return "."
	}
	if h := strings.TrimRight(q[:i], "/"); h != "" {
		return h
	}
	return "/"
}

func zshT(p string) string {
	q := strings.TrimRight(p, "/")
	return q[strings.LastIndex(q, "/")+1:]
}
