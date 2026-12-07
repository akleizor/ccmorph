package cli

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestAntigravityQuotaServedListing (#1250): the coverage seam answers from
// the profile's own shared bridge — one acquisition and one release per
// listing, the ids exactly as unfiltered `models` prints them (a configured
// exclusion stays in coverage while routing drops it), the bridge key in no
// subprocess argument, and a firm refusal of any auth directory the launcher
// did not resolve for that name.
func TestAntigravityQuotaServedListing(t *testing.T) {
	const bridgeKey = "bridge-secret-key"
	servedFixture := `{"data":[` +
		`{"id":"gemini-4-carbon-high"},{"id":"gemini-4-hydrogen"},{"id":"gemini-4-neon"},` +
		`{"id":"gemini-4-argon-high"},{"id":"claude-sonnet-4-6"}]}`
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bridgeKey {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(servedFixture))
	})
	go http.Serve(ln, mux)

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	auth := filepath.Join(state, "auth", "gultra")
	for _, d := range []string{profiles, auth} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	conf := "type=provider\nprovider=antigravity\nexcluded_models=gemini-4-argon-high\n"
	if err := os.WriteFile(filepath.Join(state, "gultra.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cred := `{"type":"antigravity","access_token":"live","project_id":"p-1"}`
	if err := os.WriteFile(filepath.Join(auth, "a.json"), []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	binstub := t.TempDir()
	if err := os.WriteFile(filepath.Join(binstub, "cliproxyapi"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binstub+string(os.PathListSeparator)+os.Getenv("PATH"))

	libexec := t.TempDir()
	starts := filepath.Join(libexec, "starts")
	argvLog := filepath.Join(libexec, "argv")
	portFile := filepath.Join(libexec, "port")
	if err := os.WriteFile(portFile, []byte(port), 0o600); err != nil {
		t.Fatal(err)
	}
	bridges := filepath.Clean(t.TempDir())
	// The stub core answers `util bridge-start` with the contract the launcher
	// reads — the port the test's own server listens on — and logs its argv so
	// the test can prove no bridge key rides in it. The started "bridge" is a
	// sleep named by a config file under its own temp dir, the shape the
	// ownership checks read (#408).
	body := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"'util bridge-start')\n" +
		"printf '%s\\n' \"$@\" >> '" + argvLog + "'\n" +
		"printf x >> '" + starts + "'\n" +
		"d=\"$(mktemp -d '" + bridges + "/1250bridge.XXXXXX')\"\n" +
		"ln -s \"$(command -v sleep)\" \"$d/config.yaml\"\n" +
		"\"$d/config.yaml\" 600 >/dev/null 2>&1 &\n" +
		"printf 'PID=%d\\nPORT=%s\\nKEY=" + bridgeKey + "\\nTMPDIR=%s\\n' \"$!\" \"$(cat '" + portFile + "')\" \"$d\"\n" +
		";;\n" +
		"*)\n" +
		"exit 7\n" +
		";;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	count := func() int {
		b, _ := os.ReadFile(starts)
		return len(b)
	}
	served := newQuotaServed(state, libexec, "")
	good := filepath.Join(state, "auth", "gultra")

	ids, serr := served("gultra", good)
	if serr != nil {
		t.Fatalf("served: %v", serr)
	}
	// Exactly the unfiltered listing: the excluded id is still here (routing
	// takes it out elsewhere, coverage never loses it), and nothing else.
	want := []string{"claude-sonnet-4-6", "gemini-4-argon-high", "gemini-4-carbon-high", "gemini-4-hydrogen", "gemini-4-neon"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("ids %v, want %v", ids, want)
	}
	if count() != 1 {
		t.Fatalf("one bridge acquisition per listing, got %d", count())
	}
	// The bridge record lived for the listing and is gone after the release.
	if _, err := os.Stat(filepath.Join(state, "auth", ".gultra.bridge")); err == nil {
		t.Fatal("the bridge record outlived the release")
	}
	// The key reached the request, never the subprocess arguments.
	logged, _ := os.ReadFile(argvLog)
	if strings.Contains(string(logged), bridgeKey) {
		t.Fatalf("the bridge key rode in subprocess args: %s", logged)
	}

	// A quota line whose auth directory is not the launcher-resolved one is
	// refused before anything is started — no bridge for an arbitrary path.
	if _, err := served("gultra", filepath.Join(t.TempDir(), "auth", "gultra")); err == nil {
		t.Fatal("a mismatched auth directory must be refused")
	}
	if _, err := served("gultra", filepath.Join(state, "auth", "other")); err == nil {
		t.Fatal("an auth directory for another name must be refused")
	}
	if _, err := served("../escape", good); err == nil {
		t.Fatal("a name that is not a profile name must be refused")
	}
	if count() != 1 {
		t.Fatalf("a refusal starts no bridge: %d starts", count())
	}

	// A symlinked auth root is refused too — the same check launch makes.
	symState := t.TempDir()
	if err := os.Symlink(filepath.Join(state, "auth"), filepath.Join(symState, "auth")); err != nil {
		t.Fatal(err)
	}
	if _, err := newQuotaServed(symState, libexec, "")("gultra", filepath.Join(symState, "auth", "gultra")); err == nil {
		t.Fatal("a symlinked auth root must be refused")
	}
	if count() != 1 {
		t.Fatalf("a symlink refusal starts no bridge: %d starts", count())
	}
}

// TestQuotaChildGetsTheLauncherPaths (#1250): `ccmorph quota` hands the core
// child the launcher's own roots the normal way, so on a host whose state
// moved, the child's cache and auth resolution follow the root the launcher
// reads, not whatever the environment alone spells.
func TestQuotaChildGetsTheLauncherPaths(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=http://127.0.0.1:9\n"
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	libexec := t.TempDir()
	envLog := filepath.Join(libexec, "child-env")
	body := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"quota)\n" +
		"printf 'STATE=%s\\nHANDOFF=%s\\n' \"$CCMORPH_STATE_DIR\" \"$_CCMORPH_DIR\" > '" + envLog + "'\n" +
		"cat >/dev/null\n" +
		"exit 0\n" +
		";;\n" +
		"*)\n" +
		"exit 7\n" +
		";;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", filepath.Join(t.TempDir(), "elsewhere"))
	l := &launcher{dir: state, libexec: libexec, profileDirs: profiles, memo: map[string]string{}}
	if rc := l.quota([]string{"gw"}); rc != 0 {
		t.Fatalf("quota rc %d", rc)
	}
	b, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, want := range []string{"STATE=" + state + "\n", "HANDOFF=" + state + "\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("child env %q, want %q", text, want)
		}
	}
}
