package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

func refreshConfig(dir string) string {
	confPath := filepath.Join(filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)+".conf")
	return fmt.Sprintf("host: \"127.0.0.1\"\nport: 0\nauth-dir: %q\napi-keys:\n  - \"unused\"\n", dir) +
		bridge.ClipProxyLine(bridge.ProviderProxy(confPath))
}

// refreshTimeout bounds one cliproxyapi refresh run; refreshTermGrace is the
// refresh tree's own SIGTERM-to-SIGKILL budget once the run is interrupted.
// A caller bound by a tighter budget passes a shorter parent context.
const (
	refreshTimeout   = 45 * time.Second
	refreshTermGrace = 2 * time.Second
)

// refreshAuthDir runs cliproxyapi's one-shot refresh on a profile's auth dir:
// every OAuth sign-in there that expires soon is refreshed and saved. cliproxyapi
// owns each provider's OAuth client and the file; ccmorph only reads the token.
// A var so tests never start a process.
//
// The run holds its own process group and the four termination signals are
// caught from before the temp dir exists: a refresh ended by TERM, INT, HUP,
// QUIT or the timeout reaps the whole group — the leader, and every helper it
// spawned (a leader that dies first leaves them in the group) — before the
// temp dir is removed, so a killed or stuck refresh leaks no scratch config
// and no live child. signal.NotifyContext's stop only unhooks this refresh's
// own channel, so a caller that also watches these signals keeps watching.
var refreshAuthDir = func(parent context.Context, dir string) error {
	bin, err := exec.LookPath("cliproxyapi")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	tmp, err := os.MkdirTemp("", "ccmorph-refresh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	conf := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(conf, []byte(refreshConfig(dir)), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(bin, "-refresh", "-config", conf)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pgid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case err := <-waitDone:
		return err
	case <-ctx.Done():
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-waitDone:
	case <-time.After(refreshTermGrace):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-waitDone
	}
	// The group outliving its reaped leader names descendants: kill the rest
	// and let the group empty before the temp dir goes, so no grandchild reads
	// or writes it after.
	if proc.ProbeGroup(pgid) != proc.Gone {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		deadline := time.Now().Add(time.Second)
		for proc.ProbeGroup(pgid) != proc.Gone && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return ctx.Err()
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
