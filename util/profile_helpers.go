package util

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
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
	return readSigninFile(dir, false)
}

func readSigninFile(dir string, noFollow bool) ([]byte, error) {
	path := filepath.Join(dir, ".credentials.json")
	if !noFollow {
		return paths.ReadRegularFile(path)
	}
	f, err := paths.OpenRegularFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// ClaudeOAuthCredentials is the sign-in and subscription metadata stored by Claude Code.
type ClaudeOAuthCredentials struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresAt        int64  `json:"expiresAt"`
	SubscriptionType string `json:"subscriptionType"`
	RateLimitTier    string `json:"rateLimitTier"`
}

// UnmarshalJSON keeps usable credentials when the expiry is absent or malformed.
func (c *ClaudeOAuthCredentials) UnmarshalJSON(data []byte) error {
	type credentials ClaudeOAuthCredentials
	doc := struct {
		*credentials
		Expiry json.RawMessage `json:"expiresAt"`
	}{credentials: (*credentials)(c)}
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	c.ExpiresAt = 0
	var expiry json.Number
	if json.Unmarshal(doc.Expiry, &expiry) == nil {
		if n, err := expiry.Int64(); err == nil {
			c.ExpiresAt = n
		}
	}
	return nil
}

// ReadClaudeOAuth reads the native sign-in. fileFallback allows the profile file
// when a macOS keychain item cannot be read.
func ReadClaudeOAuth(dir string, readKeychain func(string, string) ([]byte, error), fileFallback bool) (ClaudeOAuthCredentials, error) {
	var raw []byte
	var err error
	if fileFallback && runtime.GOOS != "darwin" {
		raw, err = readSigninFile(dir, true)
	} else {
		raw, err = ReadSigninCredentials(dir, readKeychain)
		if err != nil && fileFallback {
			raw, err = readSigninFile(dir, true)
		}
	}
	if err != nil {
		return ClaudeOAuthCredentials{}, err
	}
	var doc struct {
		OAuth ClaudeOAuthCredentials `json:"claudeAiOauth"`
	}
	err = json.Unmarshal(raw, &doc)
	return doc.OAuth, err
}
