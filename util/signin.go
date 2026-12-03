package util

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
)

// ReadSigninKeychain reads the specified Claude Code keychain item.
func ReadSigninKeychain(service, account string) ([]byte, error) {
	return exec.Command("/usr/bin/security", "find-generic-password", "-a", account, "-s", service, "-w").Output()
}

// signinAccount is the account Claude Code files a profile's generic password
// under: the process's own name, the first of its name envs that answers, and
// the account's own when none does. mv reads it through the same helper the
// reader uses, so a rename looks the item up under the one account name a
// session would find it under.
func signinAccount() string {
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
	return account
}

// signinService is the service Claude Code files a profile's generic password
// under: its own prefix and the first eight lowercase hex digits of the SHA-256
// of the profile's config dir — hashed on the spelling it is handed, the same
// string its sessions see as CLAUDE_CONFIG_DIR (profile.ConfigDir).
func signinService(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return "Claude Code-credentials-" + hex.EncodeToString(sum[:])[:8]
}

// ReadSigninCredentials reads Claude Code's credential storage for a profile.
func ReadSigninCredentials(dir string, readKeychain func(string, string) ([]byte, error)) ([]byte, error) {
	if runtime.GOOS == "darwin" {
		return readKeychain(signinService(dir), signinAccount())
	}
	return os.ReadFile(filepath.Join(dir, ".credentials.json"))
}
