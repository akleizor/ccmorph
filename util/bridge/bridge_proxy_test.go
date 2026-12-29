package bridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestProviderProxyResolution(t *testing.T) {
	cases := []struct {
		name       string
		confBody   string
		httpsProxy string
		lowerProxy string
		noProxy    string
		want       string
	}{
		{
			name: "unset yields empty",
			want: "",
		},
		{
			name:       "global HTTPS_PROXY applies",
			httpsProxy: "http://proxy.example:3128",
			want:       "http://proxy.example:3128",
		},
		{
			name:       "lowercase https_proxy fallback",
			lowerProxy: "socks5://127.0.0.1:1080",
			want:       "socks5://127.0.0.1:1080",
		},
		{
			name:       "uppercase HTTPS_PROXY wins over lowercase",
			httpsProxy: "http://upper:3128",
			lowerProxy: "http://lower:3128",
			want:       "http://upper:3128",
		},
		{
			name:       "per-profile CCMORPH_UPSTREAM_PROXY overrides global",
			confBody:   "type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=http://profile-proxy:8080\n",
			httpsProxy: "http://global-proxy:3128",
			want:       "http://profile-proxy:8080",
		},
		{
			name:       "per-profile direct opts out of global proxy",
			confBody:   "type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=direct\n",
			httpsProxy: "http://global-proxy:3128",
			want:       "",
		},
		{
			name:       "per-profile none opts out of global proxy",
			confBody:   "type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=NONE\n",
			httpsProxy: "http://global-proxy:3128",
			want:       "",
		},
		{
			name:       "NO_PROXY wildcard suppresses global and profile proxy",
			confBody:   "type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=http://profile-proxy:8080\n",
			httpsProxy: "http://global-proxy:3128",
			noProxy:    "*",
			want:       "",
		},
		{
			name:       "normal NO_PROXY list still proxies external provider hosts",
			httpsProxy: "http://proxy.example:3128",
			noProxy:    "127.0.0.1,localhost,.local,internal.example",
			want:       "http://proxy.example:3128",
		},
		{
			name:       "userinfo with spaces is encoded cleanly",
			httpsProxy: "http://u:p w@proxy:3128",
			want:       "http://u:p%20w@proxy:3128",
		},
		{
			name:       "unusable proxy string is ignored",
			httpsProxy: "not-a-url",
			want:       "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTPS_PROXY", tc.httpsProxy)
			t.Setenv("https_proxy", tc.lowerProxy)
			t.Setenv("NO_PROXY", tc.noProxy)
			t.Setenv("no_proxy", "")
			confPath := ""
			if tc.confBody != "" {
				confPath = filepath.Join(t.TempDir(), "codex.conf")
				if err := os.WriteFile(confPath, []byte(tc.confBody), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := ProviderProxy(confPath); got != tc.want {
				t.Fatalf("ProviderProxy() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAcquireBridgeReplacesIdleBridgeWhenProxyChanges(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")

	base := t.TempDir()
	root := filepath.Join(base, "auth")
	stubProbe(t, func(port, key string) bool { return true })

	starts := 0
	var procs []*exec.Cmd
	start := func() (pid, port, key, tmp string, ok bool) {
		starts++
		tmp = filepath.Join(base, "ccmorph-bridge-"+strconv.Itoa(starts))
		cmd := bridgeProc(t, tmp)
		procs = append(procs, cmd)
		cfg := "host: \"127.0.0.1\"\nport: 4100\n" + ClipProxyLine(ProviderProxy(filepath.Join(base, "codex.conf")))
		if err := os.WriteFile(filepath.Join(tmp, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	t.Cleanup(func() {
		for _, c := range procs {
			_ = c.Process.Kill()
		}
	})

	// First bridge starts with no proxy; simulate an idle handle left behind
	// (no active session holding .users).
	b1, ok, err := AcquireBridge(context.Background(), root, "codex", "", start)
	if err != nil || !ok || starts != 1 {
		t.Fatalf("first acquire: ok=%v err=%v starts=%d", ok, err, starts)
	}
	// Release the shared users lock without stopping the bridge so it stays idle.
	b1.Users.Close()
	if b1.instanceUsers != nil {
		b1.instanceUsers.Close()
	}

	// Enabling HTTPS_PROXY replaces the idle bridge.
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	b2, ok, err := AcquireBridge(context.Background(), root, "codex", "", start)
	if err != nil || !ok || starts != 2 {
		t.Fatalf("second acquire after proxy change: ok=%v err=%v starts=%d", ok, err, starts)
	}

	// While b2 is actively held, changing the proxy must NOT spawn a rival
	// cliproxyapi on the same auth dir (#250).
	t.Setenv("HTTPS_PROXY", "http://other-proxy.example:3128")
	b3, ok, err := AcquireBridge(context.Background(), root, "codex", "", start)
	if err != nil || !ok || starts != 2 || b3.PID != b2.PID {
		t.Fatalf("held acquire should reuse bridge: ok=%v err=%v starts=%d pid=%s want=%s", ok, err, starts, b3.PID, b2.PID)
	}
	b3.ReleaseContext(t.Context(), filepath.Join(root, "codex"))
	b2.ReleaseContext(t.Context(), filepath.Join(root, "codex"))
}
