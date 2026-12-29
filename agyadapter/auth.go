package agyadapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

const (
	acpIsolatedGeminiDirName = "ccmorph-acp"
	acpStrictCLIDirName      = "ccmorph-strict"
)

var strictAuthRelPaths = []string{
	"oauth_creds.json",
	"google_accounts.json",
	"installation_id",
	filepath.Join("antigravity-cli", "antigravity-oauth-token"),
	filepath.Join("antigravity-cli", "installation_id"),
}

func isolatedGeminiDirs() (userGemini, geminiDir string, err error) {
	home, err := paths.HomeErr()
	if err != nil || home == "" {
		return "", "", errors.New("resolve user home directory")
	}
	userGemini = filepath.Join(home, ".gemini")
	return userGemini, filepath.Join(userGemini, acpIsolatedGeminiDirName), nil
}

func syncStrictAuthSymlinks() (bool, error) {
	userGemini, geminiDir, err := isolatedGeminiDirs()
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Join(geminiDir, "antigravity-cli"), 0o700); err != nil {
		return false, err
	}
	anyChanged := false
	for _, rel := range strictAuthRelPaths {
		changed, err := syncAuthSymlink(filepath.Join(userGemini, rel), filepath.Join(geminiDir, rel))
		if err != nil {
			return anyChanged, err
		}
		anyChanged = anyChanged || changed
	}
	return anyChanged, nil
}

func syncExistingStrictAuthSymlinks() {
	_, geminiDir, err := isolatedGeminiDirs()
	if err != nil || !paths.Exists(geminiDir) {
		return
	}
	_, _ = syncStrictAuthSymlinks()
}

func prepareStrictACPDir() (string, error) {
	_, geminiDir, err := isolatedGeminiDirs()
	if err != nil {
		return "", err
	}
	if _, err := syncStrictAuthSymlinks(); err != nil {
		return "", err
	}
	const strictSettings = `{"toolPermission":"strict"}` + "\n"
	settingsPath := filepath.Join(geminiDir, "antigravity-cli", acpStrictCLIDirName, "settings.json")
	if existing, err := paths.ReadRegularFile(settingsPath); err != nil || string(existing) != strictSettings {
		if err := paths.AtomicWrite(paths.WriteIn{
			Path:  settingsPath,
			Temp:  ".settings-*.tmp",
			Data:  []byte(strictSettings),
			Mode:  0o600,
			Mkdir: 0o700,
		}); err != nil {
			return "", err
		}
	}
	return geminiDir, nil
}

// syncAuthSymlink links dst -> src. If dst was replaced by a newer regular file
// (e.g. a CLI token rotation), valid contents are mirrored back to src first.
func syncAuthSymlink(src, dst string) (bool, error) {
	target, lerr := os.Readlink(dst)
	linked := lerr == nil && target == src

	srcInfo, srcErr := os.Stat(src)
	if srcErr != nil {
		if !errors.Is(srcErr, os.ErrNotExist) {
			return false, srcErr
		}
		if linked {
			_ = os.Remove(dst)
			return true, nil
		}
		return false, nil
	}
	if linked {
		return false, nil
	}
	if err := mirrorNewerAuthFile(src, srcInfo, dst); err != nil {
		return false, err
	}
	tmpLink := fmt.Sprintf("%s.link.%d.%d", dst, os.Getpid(), time.Now().UnixNano())
	if err := os.Symlink(src, tmpLink); err != nil {
		return false, err
	}
	if err := os.Rename(tmpLink, dst); err != nil {
		_ = os.Remove(tmpLink)
		return false, err
	}
	return true, nil
}

func mirrorNewerAuthFile(src string, srcInfo os.FileInfo, dst string) error {
	dstInfo, err := os.Lstat(dst)
	if err != nil || !dstInfo.Mode().IsRegular() || !dstInfo.ModTime().After(srcInfo.ModTime()) {
		return nil
	}
	data, err := paths.ReadRegularFile(dst)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 || (strings.HasSuffix(src, ".json") && !json.Valid(data)) {
		return nil
	}
	fresh, err := os.Stat(src)
	if err != nil || fresh.ModTime().After(srcInfo.ModTime()) || !os.SameFile(srcInfo, fresh) {
		return nil
	}
	return paths.AtomicWrite(paths.WriteIn{
		Path:  src,
		Temp:  ".auth-*.tmp",
		Data:  data,
		Mode:  0o600,
		Mkdir: 0o700,
	})
}
