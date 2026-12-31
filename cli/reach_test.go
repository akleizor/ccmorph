package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
)

// gatewayProfile writes one gateway profile with no saved model.
func gatewayProfile(t *testing.T, name, conf string) (state, profiles string) {
	t.Helper()
	return gatewayProfileIn(t, t.TempDir(), name, conf)
}

// gatewayProfileIn writes the same profile with its state and profile dirs
// under parent, so a test can name part of the path the launch will print.
func gatewayProfileIn(t *testing.T, parent, name, conf string) (state, profiles string) {
	t.Helper()
	state, profiles = filepath.Join(parent, "state"), filepath.Join(parent, "profiles")
	os.MkdirAll(state, 0o755)
	os.MkdirAll(filepath.Join(profiles, name), 0o755)
	if err := os.WriteFile(filepath.Join(state, name+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	return state, profiles
}

// attachLaunchTTY gives the picker a real terminal on fd 0. The CLI-only
// isTTY seam controls progress and stderr; cli/ui probes stdin itself.
func attachLaunchTTY(t *testing.T) {
	t.Helper()
	master, slave, err := openTestPTY()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close(); slave.Close() })
	saved, err := syscall.Dup(0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(saved)
	t.Cleanup(func() {
		if err := dupTestFD(saved, 0); err != nil {
			t.Error(err)
		}
		syscall.Close(saved)
	})
	if err := dupTestFD(int(slave.Fd()), 0); err != nil {
		t.Fatal(err)
	}
}

// launchAs runs one launch pass with isTTY answering terminal, and returns its
// exit status and everything it wrote to stderr.
func launchAs(t *testing.T, terminal bool, state, profiles, libexec, name string, argv []string) (int, string) {
	t.Helper()
	saved := isTTY
	isTTY = func(int) bool { return terminal }
	defer func() { isTTY = saved }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	savedErr := os.Stderr
	os.Stderr = w
	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}
	_, rc := l.controller().launch(name, false, false, argv)
	w.Close()
	os.Stderr = savedErr
	out, _ := io.ReadAll(r)
	return rc, string(out)
}

// GH-260: `ccmorph run` on a gateway that never answers sat silent for about
// 21 s in a terminal and 30 s without one. It now says it is checking within
// the progress bound, gives up at doctor's bound, and ends on the same words
// with and without a terminal: the cause with its host and port, the
// private-network advice, and the route check, before any adapter starts.
func TestRunGivesUpOnASilentGatewayWithAProgressLine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	host, port := silentLoopback(t)
	base := "http://" + host + ":" + port
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	want := "ccmorph: could not reach '" + base + "' — no answer from " + host + " port " + port + " after 1 second " +
		"(if it is an internal endpoint, connect your private network and try again)\n" +
		"  Check the route: ccmorph doctor hole\n"
	outs := map[bool]string{}
	for _, terminal := range []bool{false, true} {
		state, profiles := gatewayProfile(t, "hole", "type=apikey\nbase_url="+base+"\napi_key=k")
		libexec, calls := coreCalls(t)
		start := time.Now()
		rc, out := launchAs(t, terminal, state, profiles, libexec, "hole", nil)
		took := time.Since(start)
		if rc != util.RCGatewayDown {
			t.Fatalf("terminal=%v: rc %d, want %d (the gateway class): %s", terminal, rc, util.RCGatewayDown, out)
		}
		if took > 3*time.Second {
			t.Fatalf("terminal=%v: gave up after %v, want the 0.8s bound", terminal, took)
		}
		var progress string
		if terminal {
			progress = "\rccmorph: connecting to 'hole' (up to 1s, Ctrl-C to cancel)…\r\033[2K"
		} else {
			progress = "ccmorph: connecting to 'hole' (up to 1s, Ctrl-C to cancel)\n"
		}
		if strings.Count(out, progress) != 1 || !strings.HasSuffix(out, want) || strings.Index(out, progress) > strings.Index(out, want) {
			t.Fatalf("terminal=%v: want one progress line, then the ending\n%s\ngot:\n%s", terminal, want, out)
		}
		if adapterStarted(calls()) {
			t.Fatalf("terminal=%v: the adapter started on a silent gateway:\n%s", terminal, calls())
		}
		outs[terminal] = strings.TrimPrefix(out, progress)
	}
	if outs[true] != outs[false] {
		t.Fatalf("the terminal launch ended differently:\n%s\nno terminal:\n%s", outs[true], outs[false])
	}
}

// GH-260: a refused gateway is named once, in plain words, and the launch goes
// on the way it always has. In a terminal with no saved model the picker used
// to open on that gateway and end on a different sentence than the
// no-terminal launch; the terminal launch now takes the same path, so both end
// on the same words, and neither blames a network.
func TestRunNamesARefusedGatewayTheSameWithAndWithoutATerminal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := closedLoopback(t)
	host, port, _ := strings.Cut(strings.TrimPrefix(base, "http://"), ":")
	cause := "could not reach '" + base + "' — connection refused: " + host + " port " + port
	outs, rcs := map[bool]string{}, map[bool]int{}
	for _, terminal := range []bool{false, true} {
		state, profiles := gatewayProfile(t, "gw260", "type=apikey\nbase_url="+base+"\napi_key=k")
		root := t.TempDir()
		libexec := filepath.Join(root, "libexec")
		os.MkdirAll(filepath.Join(root, "bin"), 0o755)
		os.MkdirAll(libexec, 0o755)
		log := filepath.Join(libexec, "calls.log")
		os.WriteFile(coreBin(libexec), []byte(
			"#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> '"+log+"'\n"+
				fakeDaemonExec(t, state)+
				"if [ \"$1\" = --internal ] && [ \"$2\" = adapter ]; then\n"+
				"  echo \"ccmorph: 'gw260': adapter exited before readiness; session not started.\" >&2\n"+
				"  exit 1\nfi\nexit 0\n"), 0o755)
		rc, out := launchAs(t, terminal, state, profiles, libexec, "gw260", nil)
		if rc == 0 {
			t.Fatalf("terminal=%v: rc 0 on a refused gateway: %s", terminal, out)
		}
		if !strings.HasPrefix(out, "ccmorph: "+cause+"\n") {
			t.Fatalf("terminal=%v: the cause must be the launch's first words:\n%s", terminal, out)
		}
		if strings.Contains(out, "network") || strings.Contains(out, "did not answer") || strings.Contains(out, "Checking") {
			t.Fatalf("terminal=%v: a refused port is not a network problem and needs no wait:\n%s", terminal, out)
		}
		if b, _ := os.ReadFile(log); !adapterStarted(string(b)) {
			t.Fatalf("terminal=%v: the launch did not go on to its adapter:\n%s", terminal, b)
		}
		outs[terminal], rcs[terminal] = out, rc
	}
	// The adapter's log sits in each launch's own state dir, named by its key.
	// A slow run may also emit the adapter-start progress line (printed in both
	// terminal and non-terminal modes by daemonclient) before the adapter
	// refuses; strip it from both sides so load-dependent timing does not
	// obscure the GH-260 exit-wording comparison.
	key := regexp.MustCompile(`Log: \S+`)
	for k := range outs {
		outs[k] = strings.Replace(outs[k], "ccmorph: Starting adapter for 'gw260'…\n", "", 1)
		outs[k] = key.ReplaceAllString(outs[k], "Log: -")
	}
	if outs[true] != outs[false] || rcs[true] != rcs[false] {
		t.Fatalf("the terminal launch (rc %d) ended differently:\n%s\nno terminal (rc %d):\n%s", rcs[true], outs[true], rcs[false], outs[false])
	}
}

// GH-260: `ccmorph run <profile> -i` on a gateway named unreachable said the
// cause twice and stopped, naming no next step. It says the cause once, then
// the route check, opens no picker, starts no adapter, and does not fall back to
// the saved model -i was asked to replace.
func TestRunInteractiveOnAnUnreachableGatewayEndsOnTheRouteCheck(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := closedLoopback(t)
	host, port, _ := strings.Cut(strings.TrimPrefix(base, "http://"), ":")
	want := "ccmorph: could not reach '" + base + "' — connection refused: " + host + " port " + port + "\n" +
		"  Check the route: ccmorph doctor gwi\n"
	for _, conf := range []string{
		"type=apikey\nbase_url=" + base + "\napi_key=k",
		"type=apikey\nmodel=saved-model\nbase_url=" + base + "\napi_key=k",
	} {
		for _, terminal := range []bool{false, true} {
			state, profiles := gatewayProfile(t, "gwi", conf)
			libexec, calls := coreCalls(t)
			rc, out := launchAs(t, terminal, state, profiles, libexec, "gwi", []string{"-i"})
			if rc != 1 || out != want {
				t.Fatalf("terminal=%v: rc %d, out:\n%s\nwant rc 1 and:\n%s", terminal, rc, out, want)
			}
			if adapterStarted(calls()) {
				t.Fatalf("terminal=%v: the adapter started:\n%s", terminal, calls())
			}
		}
	}

	// A gateway that never answers ends -i where it ends every other launch.
	shost, sport := silentLoopback(t)
	sbase := "http://" + shost + ":" + sport
	t.Setenv("CCMORPH_REACH_PROGRESS", "0.2")
	t.Setenv("CCMORPH_REACH_BOUND", "0.8")
	state, profiles := gatewayProfile(t, "gwi", "type=apikey\nbase_url="+sbase+"\napi_key=k")
	libexec, calls := coreCalls(t)
	rc, out := launchAs(t, true, state, profiles, libexec, "gwi", []string{"-i"})
	silent := "\rccmorph: connecting to 'gwi' (up to 1s, Ctrl-C to cancel)…\r\033[2K" +
		"ccmorph: could not reach '" + sbase + "' — no answer from " + shost + " port " + sport + " after 1 second " +
		"(if it is an internal endpoint, connect your private network and try again)\n" +
		"  Check the route: ccmorph doctor gwi\n"
	if rc != util.RCGatewayDown || out != silent || adapterStarted(calls()) {
		t.Fatalf("silent gateway: rc %d, out:\n%s\nwant rc %d and:\n%s", rc, out, util.RCGatewayDown, silent)
	}
}

// The probe asks the route the launch itself builds (util.ProfileEnv, the read
// the route check uses too): the
// key is the stored one, asked once per pass (#260).
func TestRunProbeAsksTheRouteTheLaunchUses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	saved2 := probeListing
	probeListing = func(string, string, string, []string, ...string) (string, string) { return "", "000" }
	t.Cleanup(func() { probeListing = saved2 })
	conf := "type=apikey\nbase_url=http://127.0.0.1:9\napi_key=route-key-260"
	var asked []string
	saved := reachListing
	reachListing = func(ctx context.Context, base, key, via string, strip []string, progress func()) ops.Reach {
		asked = append(asked, base+" "+key)
		return ops.Reach{}
	}
	state, profiles := gatewayProfile(t, "gwroute", conf)
	libexec, _ := coreCalls(t)
	_, out := launchAs(t, false, state, profiles, libexec, "gwroute", []string{"--model", "m", "-p", "hi"})
	reachListing = saved
	if strings.Join(asked, ",") != "http://127.0.0.1:9 route-key-260" {
		t.Fatalf("%q: the probe asked %q, want the launch's route once: %s", conf, asked, out)
	}
}

// A launch that opens no session asks the route nothing (#650), the probe
// included, and a URL's credential never reaches the probe's sentence.
func TestRunProbeSkipsALaunchThatOpensNoSessionAndHidesTheURLsCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", "0")
	asked := 0
	saved := reachListing
	reachListing = func(ctx context.Context, base, key, via string, strip []string, progress func()) ops.Reach {
		asked++
		return ops.Reach{}
	}
	state, profiles := gatewayProfile(t, "gw650r", "type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k")
	libexec, _ := coreCalls(t)
	launchAs(t, false, state, profiles, libexec, "gw650r", []string{"--help"})
	reachListing = saved
	if asked != 0 {
		t.Fatalf("a --help launch asked the gateway %d time(s)", asked)
	}

	// The password must be a spelling no OS-issued path can carry: Go builds
	// its temp-dir suffix from a uint32 rendered in base 10, so a digits-only
	// password could match the launch's own Log path under this test's
	// t.TempDir() home and redden the pass on its own evidence (GH-1084, CI of
	// 3aedaa51 on macOS). Letters put the whole password out of that reach,
	// so a real leak still fails.
	state, profiles = gatewayProfile(t, "gwpw", "type=apikey\nbase_url=http://alice:pw2024k/ss@127.0.0.1:9\napi_key=k")
	libexec, _ = coreCalls(t)
	_, out := launchAs(t, false, state, profiles, libexec, "gwpw", []string{"--model", "m", "-p", "hi"})
	if !strings.Contains(out, "connection refused: 127.0.0.1 port 9") || strings.Contains(out, "alice") || strings.Contains(out, "pw2024k") {
		t.Fatalf("the cause must name the redacted host only:\n%s", out)
	}

	// GH-1084: the refusal ends with the adapter's `Log:` path, built from the
	// state dir the test hands the launcher, so the credential-absence assert
	// reads the test's own paths. Plant the state under a dir named for the
	// password's digits: the refusal must still name the redacted host only.
	// With the digits-only password this block is red at 3aedaa51, matching
	// the planted `2024` in its own Log line; the letter in `pw2024k` is what
	// a digits-only OS or planted path can never carry.
	t.Run("a planted path segment carrying the password's digits", func(t *testing.T) {
		planted := filepath.Join(t.TempDir(), "2024")
		state, profiles := gatewayProfileIn(t, planted, "gwpw", "type=apikey\nbase_url=http://alice:pw2024k/ss@127.0.0.1:9\napi_key=k")
		libexec, _ := coreCalls(t)
		_, out := launchAs(t, false, state, profiles, libexec, "gwpw", []string{"--model", "m", "-p", "hi"})
		if !strings.Contains(out, "Log: "+planted) {
			t.Fatalf("the refusal must carry the planted path for this to prove anything:\n%s", out)
		}
		if !strings.Contains(out, "connection refused: 127.0.0.1 port 9") || strings.Contains(out, "alice") || strings.Contains(out, "pw2024k") {
			t.Fatalf("a planted path may not change the cause or leak the credential:\n%s", out)
		}
	})
}

// A key Claude Code was told to refuse stops the launch before any request
// (#236): the probe does not ask the gateway first.
func TestRunProbeAsksNothingWithARefusedKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	asked := 0
	saved := reachListing
	reachListing = func(ctx context.Context, base, key, via string, strip []string, progress func()) ops.Reach {
		asked++
		return ops.Reach{}
	}
	t.Cleanup(func() { reachListing = saved })
	key := "sk-refused-260-fixture-key"
	state, profiles := gatewayProfile(t, "gwno", "type=apikey\nbase_url=http://127.0.0.1:9\napi_key="+key)
	os.WriteFile(filepath.Join(profiles, "gwno", ".claude.json"),
		[]byte(`{"customApiKeyResponses":{"approved":[],"rejected":["`+key[len(key)-20:]+`"]}}`), 0o600)
	libexec, _ := coreCalls(t)
	rc, out := launchAs(t, false, state, profiles, libexec, "gwno", []string{"--model", "m", "-p", "hi"})
	if rc == 0 || asked != 0 {
		t.Fatalf("rc %d, %d probe(s): a refused key must stop the launch before any request: %s", rc, asked, out)
	}
}

// GH-260: a gateway reachable only through the profile's
// env.CCMORPH_UPSTREAM_PROXY is asked through that proxy, the route its
// session takes (docs/guide.md, the profile proxy), never directly; and a shell's
// own CCMORPH_UPSTREAM_PROXY is not the profile's route (adapter environWith).
func TestIssue260ProfileProxyReachProbe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_REACH_BOUND", "0.2")
	savedProbe, savedProbeWhy, savedListing, savedPause := probeListing, probeListingWhy, launchListing, gatewayListingPause
	probeListing = func(string, string, string, []string, ...string) (string, string) { return "", "000" }
	probeListingWhy = func(string, string, string, []string, ...string) (string, string, string) { return "", "000", "" }
	launchListing = func(string, string, string, []string, int) (string, bool) { return "", false }
	gatewayListingPause = 10 * time.Millisecond
	t.Cleanup(func() {
		probeListing, probeListingWhy, launchListing, gatewayListingPause = savedProbe, savedProbeWhy, savedListing, savedPause
	})
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	proxy := newStubProxy(t, nil)
	key := "{{SECRET_" + "rpp22z33jbzh}}"
	viaLine := "\nenv.CCMORPH_UPSTREAM_PROXY=" + proxy.URL
	for _, c := range []struct {
		name, conf, shell, noProxy string
		want                       bool
	}{
		{"the profile's proxy", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=" + key + viaLine,
			"", "", true},
		{"a shell's knob is not the profile's", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=k",
			"http://127.0.0.1:3999", "", false},
		{"the profile's proxy over inherited NO_PROXY", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=" + key + viaLine,
			"", "10.0.0.0/8", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			proxy.reset()
			t.Setenv("CCMORPH_UPSTREAM_PROXY", c.shell)
			t.Setenv("NO_PROXY", c.noProxy)
			t.Setenv("no_proxy", "")
			state, profiles := gatewayProfile(t, "gwvia", c.conf)
			libexec, _ := coreCalls(t)
			launchAs(t, false, state, profiles, libexec, "gwvia", []string{"--model", "m", "-p", "hi"})
			reqs := proxy.Requests()
			if !c.want {
				if len(reqs) != 0 {
					t.Fatalf("the shell's knob became the probe's route: %d request(s) met the profile's proxy", len(reqs))
				}
				return
			}
			if len(reqs) == 0 {
				t.Fatalf("the launch asked the gateway nothing through the profile's proxy")
			}
			if got := reqs[0].URL.String(); got != "http://10.0.0.5:8080/v1/models?limit=1000" {
				t.Fatalf("the profile's proxy received %q, want the listing URL", got)
			}
		})
	}
}
