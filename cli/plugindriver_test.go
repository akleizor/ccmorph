package cli

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestExternalDriverProfile(t *testing.T) {
	dir := t.TempDir()
	core := coreCopy(t)
	bin := filepath.Dir(core)
	cmd := exec.Command("go", "build", "-o", filepath.Join(bin, "fake-driver"), "../cmd/testdata/fakedriver")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build driver: %v %s", err, out)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", bin)
	t.Setenv("CCMORPH_STATE_DIR", dir)
	t.Setenv("CCMORPH_TEST_HOLD_USERS", "1") // TestMain dispatches the core's util verb.
	t.Setenv("ANTHROPIC_API_KEY", "caller")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CCMORPH_OTHER", "private")
	t.Setenv("DEMO_SETTING", "yes")
	writeFakeBin(t, bin, "claude", "exit 0")
	if err := os.Mkdir(filepath.Join(dir, "drivers"), 0700); err != nil {
		t.Fatal(err)
	}
	spec := `{
        "schema_version":1,"provider":"demo","name":"Example Harness","binary":"fake-driver",
        "start_args":["{{port}}","--tmp={{tmp}}",
                      "{{profile}}","{{auth_dir}}","{{bridge_state}}"],
        "env_prefixes":["DEMO_"],"key_env":"DEMO_KEY","health_path":"/ready"
    }`
	if err := os.WriteFile(filepath.Join(dir, "drivers", "demo.json"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo.conf"), []byte("type=provider\nprovider=demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	libexec := filepath.Join(filepath.Dir(bin), "libexec")
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles"), libexec: libexec, version: "test", logPath: filepath.Join(dir, "bridge.log")}
	if got, _ := addProvidersIn(dir); !slices.Equal(got, []string{"demo"}) {
		t.Fatalf("providers: %v", got)
	}
	if mode, label := providerSignInModeIn(dir, "demo"); mode != signInCLI || label != "Example Harness" || !l.adder().providerLogin("demo", "demo") {
		t.Fatal("missing CLI sign-in")
	}
	if out, rc := doctorOutput(t, l, "demo"); rc != 0 || !strings.Contains(out, "OK provider bridge: fake-driver installed") {
		t.Fatalf("doctor: %d %s", rc, out)
	}
	if out, rc := captureStdout(t, func() int { return l.verbs().inspect([]string{"demo"}) }); rc != 0 || !strings.Contains(out, "bridge     fake-driver") {
		t.Fatalf("inspect: %d %s", rc, out)
	}
	if out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{"demo", "--json"}) }); rc != 0 || !strings.Contains(out, `"fake-driver"`) {
		t.Fatalf("config: %d %s", rc, out)
	}
	h := &agentHop{}
	defer h.stop()
	resolve := h.resolver(l.runtimeEnv())
	endpoint, err := resolve(agentproxy.Pick{Word: "demo"})
	if err != nil {
		log, _ := os.ReadFile(l.logPath)
		t.Fatalf("resolve: %v %s", err, log)
	}
	defer endpoint.Release()
	record, err := os.ReadFile(bridge.BridgeFiles(filepath.Join(dir, "auth"), "demo")[0])
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.SplitN(strings.TrimSpace(string(record)), " ", 4)
	if len(fields) != 4 {
		t.Fatalf("invalid bridge record: %d fields", len(fields))
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	tmp := fields[3]
	t.Cleanup(func() {
		if proc.Probe(pid) != proc.Gone {
			t.Error("driver still running")
			p, _ := os.FindProcess(pid)
			_ = p.Kill()
		}
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Error("scratch left behind")
		}
	})
	joined, err := resolve(agentproxy.Pick{Word: "demo", Model: "example"})
	if err != nil {
		t.Fatal(err)
	}
	defer joined.Release()
	if joined.Base.String() != endpoint.Base.String() {
		t.Fatal("did not reuse driver")
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/ready", `{"version":"1"}`},
		{"GET", "/v1/models", `{"data":[{"id":"example"}]}`},
		{"POST", "/v1/messages", `{"type":"message"}`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, endpoint.Base.String()+tc.path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", endpoint.Key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || string(body) != tc.body {
			t.Fatalf("%s: %d %s %v", tc.path, resp.StatusCode, body, err)
		}
	}
}
