package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

func refreshConfig(dir string) string {
	confPath := filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)+".conf")
	return fmt.Sprintf("host: \"127.0.0.1\"\nport: 0\nauth-dir: %q\napi-keys:\n  - \"unused\"\n", dir) +
		bridge.ClipProxyLine(bridge.ProviderProxy(confPath))
}

// refreshAuthDir runs cliproxyapi's one-shot refresh on a profile's auth dir:
// every OAuth sign-in there that expires soon is refreshed and saved. cliproxyapi
// owns each provider's OAuth client and the file; ccmorph only reads the token.
// A var so tests never start a process.
var refreshAuthDir = func(ctx context.Context, dir string) error {
	bin, err := exec.LookPath("cliproxyapi")
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "ccmorph-refresh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	conf := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(conf, []byte(refreshConfig(dir)), 0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, bin, "-refresh", "-config", conf).Run()
}

// clipAuth is the part of a cliproxyapi sign-in file the quota readers use.
type clipAuth struct {
	Type        string `json:"type"`
	AccessToken string `json:"access_token"`
	AccountID   string `json:"account_id"`
	ProjectID   string `json:"project_id"`
	Expired     string `json:"expired"`
	Disabled    bool   `json:"disabled"`
}

var errSignInExpired = errors.New("sign-in expired; start a session on it to refresh")

// clipAuthFile is the profile's cliproxyapi sign-in of the given type, refreshed
// through cliproxyapi first when it has expired.
func clipAuthFile(ctx context.Context, dir, kind string) (clipAuth, error) {
	a, err := findClipAuth(dir, kind)
	if errors.Is(err, errSignInExpired) && refreshAuthDir(ctx, dir) == nil {
		a, err = findClipAuth(dir, kind)
	}
	return a, err
}

// findClipAuth reads the sign-in from the auth dir. Symlinks are not followed: a
// credential outside the 0700 auth root is not this profile's.
func findClipAuth(dir, kind string) (clipAuth, error) {
	for _, p := range util.SignInFiles(dir) {
		if !paths.IsRegular(p) {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var a clipAuth
		if json.Unmarshal(raw, &a) != nil || a.Type != kind || a.Disabled || a.AccessToken == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, a.Expired); err == nil && now().After(t) {
			return a, errSignInExpired
		}
		return a, nil
	}
	return clipAuth{}, errors.New("not signed in")
}
