package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/akleizor/ccmorph/util/paths"
)

var installStagingSeq atomic.Uint64

func installJoin(dir, base string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + base
	}
	return dir + "/" + base
}

func installPathDir(p string) string {
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	if p == "" || p == "/" {
		return "/"
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		if i == 0 {
			return "/"
		}
		return p[:i]
	}
	return "."
}

func installPathBase(p string) string {
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	if p == "" || p == "/" {
		return "/"
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func installStagingPath(dst string) string {
	dir := installPathDir(dst)
	base := installPathBase(dst)
	return installJoin(dir, fmt.Sprintf(".%s.new.%d.%d", base, os.Getpid(), installStagingSeq.Add(1)))
}

func installPlaceError(path string) error {
	return fmt.Errorf("ccmorph install: could not place %s", path)
}

func installFollowDestination(dst string) string {
	for hops := 0; hops < 40 && paths.IsSymlink(dst); hops++ {
		link, err := os.Readlink(dst)
		if err != nil {
			break
		}
		if !strings.HasPrefix(link, "/") {
			link = installJoin(installPathDir(dst), link)
		}
		dst = link
	}
	return dst
}

func installCreateStagingFile(target string, perm os.FileMode) (*os.File, string, error) {
	var last error
	for attempts := 0; attempts < 100; attempts++ {
		tmp := installStagingPath(target)
		out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return out, tmp, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
		last = err
	}
	return nil, "", last
}

func installCopyPermissions(mode os.FileMode) os.FileMode {
	return mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func installReplaceFileWith(src, dst string, chmod func(string, os.FileMode) error) (string, error) {
	target := installFollowDestination(dst)
	in, err := os.Open(src)
	if err != nil {
		return "", installPlaceError(target)
	}
	fi, err := in.Stat()
	if err != nil {
		in.Close()
		return "", installPlaceError(target)
	}
	out, tmp, err := installCreateStagingFile(target, installCopyPermissions(fi.Mode()))
	if err != nil {
		in.Close()
		return "", installPlaceError(target)
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp)
		}
	}()
	_, copyErr := io.Copy(out, in)
	in.Close()
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		return "", installPlaceError(target)
	}
	warning := ""
	if existing, statErr := os.Stat(target); statErr == nil {
		if chmodErr := chmod(tmp, installCopyPermissions(existing.Mode())); chmodErr != nil {
			warning = fmt.Sprintf("  could not copy the mode of %s to the updated file", target)
		}
	}
	if err := os.Rename(tmp, target); err != nil {
		return warning, installPlaceError(target)
	}
	keep = true
	return warning, nil
}

// InstallReplaceFile places src at dst by staging a copy beside the ultimate
// target and renaming it into place. Destination symlink chains stay links;
// an existing target keeps its mode; a new target takes the source mode.
func InstallReplaceFile(src, dst string) (string, error) {
	return installReplaceFileWith(src, dst, os.Chmod)
}

// InstallSymlink replaces dst itself with a symlink to target by renaming a
// staged link into place, never following a symlink already at dst.
func InstallSymlink(target, dst string) error {
	for attempts := 0; attempts < 100; attempts++ {
		tmp := installStagingPath(dst)
		if err := os.Symlink(target, tmp); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return installPlaceError(dst)
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			return installPlaceError(dst)
		}
		return nil
	}
	return installPlaceError(dst)
}

// installAbsoluteSpelling makes p absolute without cleaning it, preserving
// any symlink before a .. component so the kernel's own traversal stays intact.
func installAbsoluteSpelling(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return installJoin(wd, p), nil
}

func installRelativeTarget(src, dst string) (string, error) {
	srcDir, err := installAbsoluteSpelling(installPathDir(src))
	if err != nil {
		return "", err
	}
	canonicalSrcDir, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		return "", err
	}
	dstDir, err := installAbsoluteSpelling(installPathDir(dst))
	if err != nil {
		return "", err
	}
	canonicalDstDir, err := filepath.EvalSymlinks(dstDir)
	if err != nil {
		return "", err
	}
	canonicalSrc := installJoin(canonicalSrcDir, installPathBase(src))
	return filepath.Rel(canonicalDstDir, canonicalSrc)
}

// InstallHardlink places dst as a hard link to src by atomic rename. When
// hard-linking fails, it falls back to a relative symlink to src.
func InstallHardlink(src, dst string) error {
	return installHardlinkVia(src, dst, os.Link)
}

func installHardlinkVia(src, dst string, link func(string, string) error) error {
	if _, err := os.Lstat(src); err != nil {
		return installPlaceError(dst)
	}
	for attempts := 0; attempts < 100; attempts++ {
		tmp := installStagingPath(dst)
		err := link(src, tmp)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			break
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			break
		}
		return nil
	}
	rel, err := installRelativeTarget(src, dst)
	if err != nil {
		return installPlaceError(dst)
	}
	return InstallSymlink(rel, dst)
}

// InstallSameDirectory reports whether a and b name one directory, following
// symlinks on both sides so a self-copy is refused even through an alias.
func InstallSameDirectory(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && fa.IsDir() && fb.IsDir() && os.SameFile(fa, fb)
}
