package util

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// ValidConfs is every profile conf under dir, in Glob order: one whose name
// profile's one gate accepts, and not a symlink. The keychain migration and
// the router's profile list use one scan so the two lists cannot drift (#848).
// The cli's confNames is deliberately unfiltered (zsh parity, cli/verbs.go)
// and keeps its own scan.
func ValidConfs(dir string) []string {
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(dir), "*.conf"))
	var valid []string
	for _, conf := range confs {
		if profile.ValidProfileName(strings.TrimSuffix(filepath.Base(conf), ".conf")) && !paths.IsSymlink(conf) {
			valid = append(valid, conf)
		}
	}
	return valid
}

// ProfileEnv reads, validates and builds the profile's launch environment, one
// VAR=value per entry, with its type. A refusal is the error; removed-key notices
// go to notice.
func ProfileEnv(state, profiles, name string, notice func(string)) (typ string, env []string, err error) {
	f, err := profile.Read(state, name, true, profile.Defaults(), notice)
	if err == nil {
		err = profile.Validate(name, f)
	}
	if err == nil {
		env, err = profile.Env(name, profiles, f)
	}
	if err != nil {
		return "", nil, err
	}
	return f["type"], env, nil
}

// ReadSigninKeychain reads the specified Claude Code keychain item.
func ReadSigninKeychain(service, account string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), profile.KeychainTimeout)
	defer cancel()
	return proc.RunOutput(ctx, "/usr/bin/security", "find-generic-password", "-a", account, "-s", service, "-w")
}

// ReadSigninCredentials reads Claude Code's credential storage for a profile.
func ReadSigninCredentials(dir string, readKeychain func(string, string) ([]byte, error)) ([]byte, error) {
	if runtime.GOOS == "darwin" {
		account := ""
		for _, k := range []string{"LOGNAME", "USER", "LNAME", "USERNAME"} {
			if account = os.Getenv(k); account != "" {
				break
			}
		}
		if account == "" {
			if u, err := user.Current(); err == nil {
				account = u.Username
			}
		}
		sum := sha256.Sum256([]byte(dir))
		return readKeychain("Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8], account)
	}
	return paths.ReadRegularFile(filepath.Join(dir, ".credentials.json"))
}

func openOwnedRegular(path string, owner int, private bool) (*os.File, int64, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != owner || (private && fi.Mode().Perm()&0o022 != 0) {
		f.Close()
		return nil, 0, false
	}
	return f, fi.Size(), true
}
