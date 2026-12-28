package adapter

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/util/bridge"
)

// requireBridgeLoopback skips a test whose subject must bind a loopback port,
// but only on the sandbox's permission refusal (issue #611): EPERM or EACCES at
// bind is a stable environment fact and gets the one loud skip.
func requireBridgeLoopback(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && (errno == syscall.EPERM || errno == syscall.EACCES) {
			t.Skip("SKIP: loopback bind denied in this sandbox (runs in CI)")
		}
		t.Fatalf("loopback probe failed: %v", err)
	}
	l.Close()
}

// gateBridge is the version gate's stub cliproxyapi: `-h` prints
// FAKE_BRIDGE_BANNER and records the read in FAKE_BRIDGE_ASKED; started as
// `-config <file>` it copies the config it was handed to FAKE_BRIDGE_CONF and
// exits, so the test reads exactly what bridgeStart rendered. No python, no
// server, no readiness wait: the python stub never served inside bridgeStart's
// 30s on the macOS runner (PR #681).
const gateBridge = `#!/bin/sh
if [ "$1" = "-h" ]; then
  if [ -n "$FAKE_BRIDGE_ASKED" ]; then echo h >> "$FAKE_BRIDGE_ASKED"; fi
  printf '%s' "$FAKE_BRIDGE_BANNER"
  exit 0
fi
cp "$2" "$FAKE_BRIDGE_CONF"
exit 1
`

// TestBridgeRenderVersionGate: antigravity.sensitive-patterns-replace first
// exists in cliproxyapi 8.0.70, and an older bridge drops the unknown section
// without a word, so every Antigravity turn answers 429 with nothing naming the
// cause. The gate reads the same binary's -h banner once, before rendering:
// below the floor it writes no section and names the repair, scoping the 429 to
// Antigravity requests because every provider's bridge prints it; at/above the
// floor and on an unparseable banner it writes the section.
func TestBridgeRenderVersionGate(t *testing.T) {
	requireBridgeLoopback(t) // bridgeStart picks its port by binding one
	// The gate reads the stub's -h before rendering, and an empty read counts
	// as a current bridge (BannerBelow): give the spawn the same headroom the
	// adapter's bound gets, so a loaded host cannot flip the below-floor case.
	t.Setenv("CCMORPH_BRIDGE_BANNER_TIMEOUT", "600")
	for _, tc := range []struct {
		name       string
		banner     string
		wantRules  bool
		wantNotice bool
	}{
		{"below the floor", "CLIProxyAPI Version: 8.0.45, Commit: Homebrew\n", false, true},
		{"at the floor", "CLIProxyAPI Version: 8.0.70, Commit: x\n", true, false},
		{"above the floor", "CLIProxyAPI Version: v8.1.0, Commit: x\n", true, false},
		{"unparseable banner counts as new", "CLIProxyAPI Version: dev, Commit: x\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("FAKE_BRIDGE_BANNER", tc.banner)
			asked := filepath.Join(dir, "asked")
			t.Setenv("FAKE_BRIDGE_ASKED", asked)
			seen := filepath.Join(dir, "seen-config.yaml")
			t.Setenv("FAKE_BRIDGE_CONF", seen)
			bin := filepath.Join(dir, "cliproxyapi")
			if err := os.WriteFile(bin, []byte(gateBridge), 0o755); err != nil {
				t.Fatal(err)
			}
			auth := filepath.Join(dir, "auth")
			os.MkdirAll(auth, 0o700)
			bridge.SetGatewayHooks(GatewayHooks())
			var out, errw bytes.Buffer
			// The stub exits once it holds its config, so bridge-start reports a death.
			rc := bridge.BridgeStartVerb([]string{"p", bin, auth, filepath.Join(dir, "log")}, nil, &out, &errw)
			if rc != 1 || !strings.Contains(errw.String(), "exited before becoming ready") {
				t.Fatalf("rc=%d err=%q, want the stub's exit reported", rc, errw.String())
			}
			rendered, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the stub was never started with -config: %v", err)
			}
			if has := strings.Contains(string(rendered), "sensitive-patterns-replace"); has != tc.wantRules {
				if !tc.wantRules {
					t.Fatalf("sensitive-patterns-replace present=%v, want %v (fixture banner %q); "+
						"cause: this cliproxyapi is below the 8.0.70 floor and decodes its config with plain "+
						"yaml.Unmarshal, which drops the unknown antigravity.sensitive-patterns-replace section "+
						"without a word, so the bridge starts, lists models, and every Antigravity request answers "+
						"429 RESOURCE_EXHAUSTED with nothing naming the cause; fix: read the same executable's -h "+
						"banner before rendering, omit antigravity.sensitive-patterns-replace below 8.0.70, and "+
						"print `upgrade cliproxyapi`", has, tc.wantRules, tc.banner)
				}
				t.Fatalf("sensitive-patterns-replace present=%v, want %v (fixture banner %q); "+
					"cause: the gate withheld antigravity.sensitive-patterns-replace at or above the 8.0.70 "+
					"floor (or for an unparseable banner), so the Claude Code lines Antigravity refuses reach "+
					"it and answer 429; fix: write the section at/above the floor and when the banner cannot be "+
					"read", has, tc.wantRules, tc.banner)
			}
			notice := errw.String()
			if got := strings.Contains(notice, "upgrade cliproxyapi"); got != tc.wantNotice {
				t.Fatalf("stderr %q: upgrade notice=%v, want %v; "+
					"cause: the notice belongs to the below-floor bridge alone — printed there so a silent 429 "+
					"has a repair, absent at and above the floor so a current bridge is not told to fix what is "+
					"fine; fix: print `upgrade cliproxyapi` only when BannerBelow(banner, 8, 0, 70) says the "+
					"bridge is older", notice, got, tc.wantNotice)
			}
			if tc.wantNotice && !(strings.Contains(notice, "8.0.70") && strings.Contains(notice, "429")) {
				t.Fatalf("notice %q must name the 8.0.70 floor and the 429 it prevents; "+
					"cause: a repair that names neither the version that first reads the section nor the failure "+
					"it avoids gives an operator nothing to upgrade to and no reason to; "+
					"fix: name 8.0.70 and 429 RESOURCE_EXHAUSTED", notice)
			}
			// Every provider's bridge prints this notice, so its 429 must be
			// Antigravity's alone (INTENT #8: a truthful reason).
			if tc.wantNotice && (!strings.Contains(notice, "an Antigravity request") || strings.Contains(notice, "every turn")) {
				t.Fatalf("notice %q must scope the 429 to Antigravity requests; "+
					"cause: every provider's bridge prints this notice, so an unscoped 429 claims codex and qwen "+
					"turns fail too, which is false; fix: name `an Antigravity request` and never `every turn`", notice)
			}
			// The version is read once, before rendering.
			reads, _ := os.ReadFile(asked)
			if n := strings.Count(string(reads), "h"); n != 1 {
				t.Fatalf("-h read %d times, want 1; "+
					"cause: the version must be read once, before rendering, so the gate's decision cannot "+
					"change between a check and the render and a bridge start spends one -h spawn; "+
					"fix: keep one banner read per bridgeStart and pass it to bridgeConfig", n)
			}
		})
	}
}

func TestBridgeStartRendersProxyURL(t *testing.T) {
	requireBridgeLoopback(t)
	t.Setenv("CCMORPH_BRIDGE_BANNER_TIMEOUT", "600")
	t.Setenv("FAKE_BRIDGE_BANNER", "CLIProxyAPI Version: 8.0.76-akleizor.7\n")

	for _, tc := range []struct {
		name       string
		confBody   string
		httpsProxy string
		noProxy    string
		wantLine   string
	}{
		{
			name:       "global HTTPS_PROXY written to bridge config",
			httpsProxy: "http://proxy.example:3128",
			wantLine:   `proxy-url: "http://proxy.example:3128"`,
		},
		{
			name:       "per-profile proxy overrides global",
			confBody:   "type=provider\nprovider=codex\nenv.CCMORPH_UPSTREAM_PROXY=http://192.0.2.2:8080\n",
			httpsProxy: "http://proxy.example:3128",
			wantLine:   `proxy-url: "http://192.0.2.2:8080"`,
		},
		{
			name:       "NO_PROXY wildcard omits proxy-url",
			httpsProxy: "http://proxy.example:3128",
			noProxy:    "*",
			wantLine:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("TMPDIR", root)
			t.Setenv("HTTPS_PROXY", tc.httpsProxy)
			t.Setenv("https_proxy", "")
			t.Setenv("NO_PROXY", tc.noProxy)
			t.Setenv("no_proxy", "")

			if tc.confBody != "" {
				if err := os.WriteFile(filepath.Join(root, "codex.conf"), []byte(tc.confBody), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			auth := filepath.Join(root, "auth", "codex")
			if err := os.MkdirAll(auth, 0o700); err != nil {
				t.Fatal(err)
			}
			seen := filepath.Join(root, "seen-config.yaml")
			t.Setenv("FAKE_BRIDGE_CONF", seen)
			bin := filepath.Join(root, "cliproxyapi")
			if err := os.WriteFile(bin, []byte(gateBridge), 0o755); err != nil {
				t.Fatal(err)
			}

			bridge.SetGatewayHooks(GatewayHooks())
			var out, errw bytes.Buffer
			rc := bridge.BridgeStartVerb([]string{"codex", bin, auth, filepath.Join(root, "log")}, nil, &out, &errw)
			if rc != 1 {
				t.Fatalf("rc=%d err=%q", rc, errw.String())
			}
			rendered, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("bridge config not written: %v", err)
			}
			text := string(rendered)
			if tc.wantLine == "" {
				if strings.Contains(text, "proxy-url:") {
					t.Fatalf("expected no proxy-url in config, got:\n%s", text)
				}
			} else if !strings.Contains(text, tc.wantLine+"\n") {
				t.Fatalf("missing %q in rendered bridge config:\n%s", tc.wantLine, text)
			}
		})
	}
}
