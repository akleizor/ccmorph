package install

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func installTestNoStaging(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		for _, name := range installTestFiles(t, dir) {
			if strings.Contains(name, ".new.") {
				t.Fatalf("staging entry left in %s: %s", dir, name)
			}
		}
	}
}

func TestInstallReplaceFile(t *testing.T) {
	t.Run("symlink chain keeps links and gives the final target a new inode and mode", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "#!/bin/sh\necho fresh\n", 0o755)
		realDir := filepath.Join(base, "real", "nested")
		final := filepath.Join(realDir, "ccmorph")
		installTestWrite(t, final, "old bytes\n", 0o640)
		marker := filepath.Join(base, "old-marker")
		if err := os.Link(final, marker); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(final)
		if err != nil {
			t.Fatal(err)
		}
		links := filepath.Join(base, "links")
		if err := os.MkdirAll(links, 0o755); err != nil {
			t.Fatal(err)
		}
		first := filepath.Join(links, "first")
		if err := os.Symlink("../real/nested/ccmorph", first); err != nil {
			t.Fatal(err)
		}
		second := filepath.Join(links, "second")
		if err := os.Symlink("first", second); err != nil {
			t.Fatal(err)
		}
		third := filepath.Join(links, "third")
		if err := os.Symlink(second, third); err != nil {
			t.Fatal(err)
		}
		fourth := filepath.Join(links, "fourth")
		if err := os.Symlink(third, fourth); err != nil {
			t.Fatal(err)
		}
		warning, err := installReplaceFile(src, fourth)
		if err != nil || warning != "" {
			t.Fatalf("installReplaceFile chain = warning %q, err %v", warning, err)
		}
		data, err := os.ReadFile(final)
		if err != nil || string(data) != "#!/bin/sh\necho fresh\n" {
			t.Fatalf("final content = %q, %v", data, err)
		}
		after, err := os.Stat(final)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(before, after) {
			t.Fatal("final target kept its old inode; replacement was not a rename")
		}
		if got := after.Mode().Perm(); got != 0o640 {
			t.Fatalf("final mode = %o, want 640", got)
		}
		old, err := os.ReadFile(marker)
		if err != nil || string(old) != "old bytes\n" {
			t.Fatalf("hardlinked marker = %q, %v; old inode was overwritten", old, err)
		}
		for path, want := range map[string]string{first: "../real/nested/ccmorph", second: "first", third: second, fourth: third} {
			info, err := os.Lstat(path)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s is no longer a symlink: %v", path, err)
			}
			if got, err := os.Readlink(path); err != nil || got != want {
				t.Fatalf("%s target = %q, %v; want %q", path, got, err, want)
			}
		}
		installTestNoStaging(t, base, links, realDir)
	})

	t.Run("dangling chain creates the final target and keeps links", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "fresh.txt")
		installTestWrite(t, src, "fresh\n", 0o644)
		finalDir := filepath.Join(base, "final")
		links := filepath.Join(base, "links")
		if err := os.MkdirAll(finalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(links, 0o755); err != nil {
			t.Fatal(err)
		}
		entry := filepath.Join(links, "entry")
		next := filepath.Join(links, "next")
		if err := os.Symlink("next", entry); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../final/missing.json", next); err != nil {
			t.Fatal(err)
		}
		warning, err := installReplaceFile(src, entry)
		if err != nil || warning != "" {
			t.Fatalf("installReplaceFile dangling = warning %q, err %v", warning, err)
		}
		final := filepath.Join(finalDir, "missing.json")
		data, err := os.ReadFile(final)
		if err != nil || string(data) != "fresh\n" {
			t.Fatalf("created final target = %q, %v", data, err)
		}
		for path, want := range map[string]string{entry: "next", next: "../final/missing.json"} {
			info, err := os.Lstat(path)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("dangling chain link %s was replaced: %v", path, err)
			}
			if got, err := os.Readlink(path); err != nil || got != want {
				t.Fatalf("link %s target = %q, %v; want %q", path, got, err, want)
			}
		}
		installTestNoStaging(t, base, links, finalDir)
	})

	t.Run("new target takes source mode subject to umask", func(t *testing.T) {
		oldMask := syscall.Umask(0o027)
		defer syscall.Umask(oldMask)
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "payload\n", 0o777)
		dst := filepath.Join(base, "placed.sh")
		warning, err := installReplaceFile(src, dst)
		if err != nil || warning != "" {
			t.Fatalf("installReplaceFile new target = warning %q, err %v", warning, err)
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o750 {
			t.Fatalf("new target mode = %o, want 750 (source 777 under umask 027)", got)
		}
		installTestNoStaging(t, base)
	})

	t.Run("mode copy failure warns but still places", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "fresh\n", 0o604)
		dst := filepath.Join(base, "placed.sh")
		installTestWrite(t, dst, "old\n", 0o640)
		warning, err := installReplaceFileWith(src, dst, func(string, os.FileMode) error {
			return errors.New("chmod refused")
		})
		if err != nil {
			t.Fatalf("mode-copy failure err = %v, want placement", err)
		}
		wantWarning := "  could not copy the mode of " + dst + " to the updated file"
		if warning != wantWarning {
			t.Fatalf("warning = %q, want %q", warning, wantWarning)
		}
		data, err := os.ReadFile(dst)
		if err != nil || string(data) != "fresh\n" {
			t.Fatalf("placed content = %q, %v", data, err)
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() == 0o640 {
			t.Fatal("target kept old mode even though mode copy failed")
		}
		installTestNoStaging(t, base)
	})

	t.Run("failed placements clean staging and leave target unchanged", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "fresh\n", 0o644)
		dst := filepath.Join(base, "placed.sh")
		installTestWrite(t, dst, "old\n", 0o640)

		missing := filepath.Join(base, "missing-source")
		if _, err := installReplaceFile(missing, dst); err == nil || err.Error() != "ccmorph install: could not place "+dst {
			t.Fatalf("missing source error = %v, want exact placement refusal", err)
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != "old\n" {
			t.Fatalf("target changed after missing source: %q, %v", data, err)
		}

		noDirTarget := filepath.Join(base, "no-such-dir", "file")
		if _, err := installReplaceFile(src, noDirTarget); err == nil || err.Error() != "ccmorph install: could not place "+noDirTarget {
			t.Fatalf("missing target dir error = %v", err)
		}
		if _, err := os.Stat(filepath.Dir(noDirTarget)); !os.IsNotExist(err) {
			t.Fatalf("missing target directory was created: %v", err)
		}

		dirTarget := filepath.Join(base, "target-dir")
		if err := os.Mkdir(dirTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := installReplaceFile(src, dirTarget); err == nil || err.Error() != "ccmorph install: could not place "+dirTarget {
			t.Fatalf("directory target error = %v", err)
		}
		if info, err := os.Stat(dirTarget); err != nil || !info.IsDir() {
			t.Fatalf("directory target changed: %v", err)
		}

		dirSource := filepath.Join(base, "source-dir")
		if err := os.Mkdir(dirSource, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := installReplaceFile(dirSource, dst); err == nil || err.Error() != "ccmorph install: could not place "+dst {
			t.Fatalf("directory source error = %v", err)
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != "old\n" {
			t.Fatalf("target changed after directory source: %q, %v", data, err)
		}
		installTestNoStaging(t, base)
	})

	t.Run("chain longer than forty hops stops at the bound", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "fresh\n", 0o755)
		final := filepath.Join(base, "final")
		installTestWrite(t, final, "old\n", 0o640)
		names := make([]string, 45)
		for i := range names {
			names[i] = filepath.Join(base, "link-"+strconv.Itoa(i))
		}
		if err := os.Symlink("final", names[44]); err != nil {
			t.Fatal(err)
		}
		for i := 43; i >= 0; i-- {
			if err := os.Symlink(filepath.Base(names[i+1]), names[i]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := installReplaceFile(src, names[0]); err != nil {
			t.Fatalf("deep chain err = %v", err)
		}
		for i := 0; i < 40; i++ {
			info, err := os.Lstat(names[i])
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("link %s was not kept as a symlink: %v", names[i], err)
			}
		}
		info, err := os.Lstat(names[40])
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("link at the 40-hop bound = %v, want regular replacement", err)
		}
		if data, err := os.ReadFile(names[40]); err != nil || string(data) != "fresh\n" {
			t.Fatalf("replacement at bound = %q, %v", data, err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("replacement mode at bound = %o, want 640", got)
		}
		if data, err := os.ReadFile(final); err != nil || string(data) != "old\n" {
			t.Fatalf("final past bound changed = %q, %v", data, err)
		}
		for i := 41; i <= 44; i++ {
			info, err := os.Lstat(names[i])
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("link %s past bound changed: %v", names[i], err)
			}
		}
		installTestNoStaging(t, base)
	})

	t.Run("symlinked component and parent traversal resolve like the kernel", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "source.sh")
		installTestWrite(t, src, "fresh\n", 0o755)
		sub := filepath.Join(base, "dirA", "sub")
		destDir := filepath.Join(base, "dirB")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("dirA/sub", filepath.Join(base, "link")); err != nil {
			t.Fatal(err)
		}
		final := filepath.Join(destDir, "target")
		installTestWrite(t, final, "old\n", 0o640)
		marker := filepath.Join(destDir, "old-marker")
		if err := os.Link(final, marker); err != nil {
			t.Fatal(err)
		}
		dst := base + "/link/../../dirB/target"
		warning, err := installReplaceFile(src, dst)
		if err != nil || warning != "" {
			t.Fatalf("lexical traversal replace = warning %q, err %v", warning, err)
		}
		if data, err := os.ReadFile(final); err != nil || string(data) != "fresh\n" {
			t.Fatalf("final content = %q, %v", data, err)
		}
		info, err := os.Stat(final)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("final mode = %o, want 640", got)
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != "old\n" {
			t.Fatalf("old target inode changed = %q, %v", data, err)
		}
		installTestNoStaging(t, base, destDir, sub)
	})
}

func TestInstallSymlinkReplacesWithoutFollowing(t *testing.T) {
	t.Run("existing destination symlink is replaced itself", func(t *testing.T) {
		base := t.TempDir()
		oldTarget := filepath.Join(base, "old-target")
		installTestWrite(t, oldTarget, "keep me\n", 0o640)
		dst := filepath.Join(base, "command")
		if err := os.Symlink(oldTarget, dst); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(base, "next-command")
		if err := installSymlink(target, dst); err != nil {
			t.Fatalf("installSymlink: %v", err)
		}
		info, err := os.Lstat(dst)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("destination is not a symlink: %v", err)
		}
		if got, err := os.Readlink(dst); err != nil || got != target {
			t.Fatalf("destination target = %q, %v; want verbatim %q", got, err, target)
		}
		oldInfo, err := os.Lstat(oldTarget)
		if err != nil || oldInfo.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("old target was replaced instead of the destination link: %v", err)
		}
		if data, err := os.ReadFile(oldTarget); err != nil || string(data) != "keep me\n" {
			t.Fatalf("old target content = %q, %v", data, err)
		}
		installTestNoStaging(t, base)
	})

	t.Run("dangling destination symlink is replaced", func(t *testing.T) {
		base := t.TempDir()
		dst := filepath.Join(base, "command")
		missingTarget := filepath.Join(base, "gone")
		if err := os.Symlink(missingTarget, dst); err != nil {
			t.Fatal(err)
		}
		if err := installSymlink("../new-target", dst); err != nil {
			t.Fatalf("installSymlink dangling: %v", err)
		}
		if got, err := os.Readlink(dst); err != nil || got != "../new-target" {
			t.Fatalf("dangling destination target = %q, %v", got, err)
		}
		if _, err := os.Lstat(missingTarget); !os.IsNotExist(err) {
			t.Fatalf("old dangling target was touched: %v", err)
		}
		installTestNoStaging(t, base)
	})

	t.Run("failures clean staging", func(t *testing.T) {
		base := t.TempDir()
		dirTarget := filepath.Join(base, "target-dir")
		if err := os.Mkdir(dirTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := installSymlink("target", dirTarget); err == nil || err.Error() != "ccmorph install: could not place "+dirTarget {
			t.Fatalf("directory destination error = %v", err)
		}
		if info, err := os.Stat(dirTarget); err != nil || !info.IsDir() {
			t.Fatalf("directory destination changed: %v", err)
		}
		missingParent := filepath.Join(base, "missing", "link")
		if err := installSymlink("target", missingParent); err == nil || err.Error() != "ccmorph install: could not place "+missingParent {
			t.Fatalf("missing parent error = %v", err)
		}
		if _, err := os.Stat(filepath.Dir(missingParent)); !os.IsNotExist(err) {
			t.Fatalf("missing parent was created: %v", err)
		}
		installTestNoStaging(t, base)
	})
}

func TestInstallHardlinkAndFallback(t *testing.T) {
	t.Run("hardlink shares the source inode and replaces the destination entry", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "ccmorph-core")
		installTestWrite(t, src, "core bytes\n", 0o755)
		oldTarget := filepath.Join(base, "old-target")
		installTestWrite(t, oldTarget, "old bytes\n", 0o644)
		dst := filepath.Join(base, "ccmorph")
		if err := os.Symlink(oldTarget, dst); err != nil {
			t.Fatal(err)
		}
		if err := installHardlink(src, dst); err != nil {
			t.Fatalf("installHardlink: %v", err)
		}
		info, err := os.Lstat(dst)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("hardlink destination is not a regular file: %v", err)
		}
		srcInfo, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		dstInfo, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(srcInfo, dstInfo) {
			t.Fatal("hardlink destination does not share the source inode")
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != "core bytes\n" {
			t.Fatalf("hardlink content = %q, %v", data, err)
		}
		if data, err := os.ReadFile(oldTarget); err != nil || string(data) != "old bytes\n" {
			t.Fatalf("old destination target changed = %q, %v", data, err)
		}
		installTestNoStaging(t, base)
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "cross-device EXDEV", err: syscall.EXDEV},
		{name: "unsupported ENOTSUP", err: syscall.ENOTSUP},
		{name: "permission EPERM", err: syscall.EPERM},
	} {
		t.Run("fallback on "+tc.name, func(t *testing.T) {
			base := t.TempDir()
			cfg := filepath.Join(base, "cfg")
			src := filepath.Join(cfg, "libexec", "ccmorph-core")
			dst := filepath.Join(cfg, "bin", "ccmorph")
			installTestWrite(t, src, "core bytes\n", 0o755)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			err := installHardlinkVia(src, dst, func(string, string) error { return tc.err })
			if err != nil {
				t.Fatalf("fallback failed: %v", err)
			}
			info, err := os.Lstat(dst)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("fallback destination is not a symlink: %v", err)
			}
			if got, err := os.Readlink(dst); err != nil || got != "../libexec/ccmorph-core" {
				t.Fatalf("fallback target = %q, %v; want ../libexec/ccmorph-core", got, err)
			}
			if data, err := os.ReadFile(dst); err != nil || string(data) != "core bytes\n" {
				t.Fatalf("fallback content = %q, %v", data, err)
			}
			entries := installTestFiles(t, filepath.Dir(dst))
			if len(entries) != 1 || entries[0] != "ccmorph" {
				t.Fatalf("fallback directory entries = %v, want only ccmorph", entries)
			}
		})
	}

	t.Run("fallback keeps the relative target through a symlinked destination parent", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real-home")
		homeLink := filepath.Join(base, "home-link")
		if err := os.Symlink(realHome, homeLink); err != nil {
			t.Fatal(err)
		}
		realCfg := filepath.Join(realHome, ".config", "ccmorph")
		src := filepath.Join(realCfg, "libexec", "ccmorph-core")
		dst := filepath.Join(homeLink, ".config", "ccmorph", "bin", "ccmorph")
		installTestWrite(t, src, "core bytes\n", 0o755)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := installHardlinkVia(src, dst, func(string, string) error { return syscall.EXDEV }); err != nil {
			t.Fatalf("symlinked-parent fallback failed: %v", err)
		}
		if got, err := os.Readlink(dst); err != nil || got != "../libexec/ccmorph-core" {
			t.Fatalf("symlinked-parent fallback target = %q, %v", got, err)
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != "core bytes\n" {
			t.Fatalf("symlinked-parent fallback content = %q, %v", data, err)
		}
	})

	t.Run("fallback resolves symlinked parents before dot-dot on both sides", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real-home")
		realCfg := filepath.Join(realHome, ".config", "ccmorph")
		src := filepath.Join(realCfg, "libexec", "ccmorph-core")
		installTestWrite(t, src, "core bytes\n", 0o755)
		nested := filepath.Join(realCfg, "nested")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(realCfg, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(base, "cfg-alias")
		if err := os.Symlink(nested, alias); err != nil {
			t.Fatal(err)
		}
		srcSpelling := alias + "/../libexec/ccmorph-core"
		if data, err := os.ReadFile(srcSpelling); err != nil || string(data) != "core bytes\n" {
			t.Fatalf("source spelling does not reach the source through the kernel: %q, %v", data, err)
		}
		dst := filepath.Join(realCfg, "bin", "ccmorph")
		if err := installHardlinkVia(srcSpelling, dst, func(string, string) error { return syscall.EXDEV }); err != nil {
			t.Fatalf("symlinked-parent source fallback failed: %v", err)
		}
		if got, err := os.Readlink(dst); err != nil || got != "../libexec/ccmorph-core" {
			t.Fatalf("symlinked-parent source fallback target = %q, %v", got, err)
		}
		if data, err := os.ReadFile(dst); err != nil || string(data) != "core bytes\n" {
			t.Fatalf("symlinked-parent source fallback content = %q, %v", data, err)
		}

		dstSpelling := alias + "/../bin/ccmorph"
		if err := installHardlinkVia(src, dstSpelling, func(string, string) error { return syscall.EXDEV }); err != nil {
			t.Fatalf("symlinked-parent destination fallback failed: %v", err)
		}
		if got, err := os.Readlink(dst); err != nil || got != "../libexec/ccmorph-core" {
			t.Fatalf("symlinked-parent destination fallback target = %q, %v", got, err)
		}
		if data, err := os.ReadFile(dstSpelling); err != nil || string(data) != "core bytes\n" {
			t.Fatalf("symlinked-parent destination fallback content = %q, %v", data, err)
		}
	})

	t.Run("missing source fails instead of creating a dangling link", func(t *testing.T) {
		base := t.TempDir()
		dst := filepath.Join(base, "ccmorph")
		src := filepath.Join(base, "missing-core")
		if err := installHardlink(src, dst); err == nil || err.Error() != "ccmorph install: could not place "+dst {
			t.Fatalf("missing source hardlink error = %v", err)
		}
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			t.Fatalf("missing source created destination: %v", err)
		}
		installTestNoStaging(t, base)
	})

	t.Run("failed hardlink and fallback clean staging", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "ccmorph-core")
		installTestWrite(t, src, "core bytes\n", 0o755)
		dst := filepath.Join(base, "target-dir")
		if err := os.Mkdir(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := installHardlink(src, dst); err == nil || err.Error() != "ccmorph install: could not place "+dst {
			t.Fatalf("directory destination hardlink error = %v", err)
		}
		if info, err := os.Stat(dst); err != nil || !info.IsDir() {
			t.Fatalf("directory destination changed: %v", err)
		}
		installTestNoStaging(t, base)
	})
}

func TestInstallSameDirectory(t *testing.T) {
	base := t.TempDir()
	realHome := filepath.Join(base, "real-home")
	realCfg := filepath.Join(realHome, ".config", "ccmorph")
	if err := os.MkdirAll(realCfg, 0o755); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(base, "home-link")
	if err := os.Symlink(realHome, homeLink); err != nil {
		t.Fatal(err)
	}
	aliasCfg := filepath.Join(homeLink, ".config", "ccmorph")
	if !installSameDirectory(realCfg, aliasCfg) {
		t.Fatal("symlinked HOME alias not recognized as the same directory")
	}
	if !installSameDirectory(aliasCfg, realCfg) {
		t.Fatal("reverse symlinked HOME alias not recognized as the same directory")
	}
	if !installSameDirectory(realCfg, realCfg) {
		t.Fatal("same direct directory not recognized")
	}
	realSource := filepath.Join(base, "real-source")
	if err := os.Mkdir(realSource, 0o755); err != nil {
		t.Fatal(err)
	}
	sourceLink := filepath.Join(base, "source-link")
	if err := os.Symlink(realSource, sourceLink); err != nil {
		t.Fatal(err)
	}
	if !installSameDirectory(sourceLink, realSource) {
		t.Fatal("symlinked source not recognized as the same directory")
	}
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if installSameDirectory(realCfg, other) {
		t.Fatal("distinct directories reported as the same")
	}
	file := filepath.Join(base, "plain-file")
	installTestWrite(t, file, "not a directory\n", 0o644)
	if installSameDirectory(file, file) {
		t.Fatal("regular file reported as a directory")
	}
	if installSameDirectory(realCfg, filepath.Join(base, "missing")) {
		t.Fatal("missing directory reported as the same directory")
	}
	missing := filepath.Join(base, "missing")
	if installSameDirectory(missing, missing) {
		t.Fatal("equal unresolved operands reported as the same directory")
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	if installSameDirectory(dangling, dangling) {
		t.Fatal("equal dangling symlink operands reported as the same directory")
	}
}
