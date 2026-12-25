package util

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExternalDriverManifest(t *testing.T) {
	dir := t.TempDir()
	drivers := filepath.Join(dir, "drivers")
	if err := os.Mkdir(drivers, 0700); err != nil {
		t.Fatal(err)
	}
	const manifest = `{"schema_version":1,"provider":"demo","name":"Example Harness","binary":"fake-driver","start_args":["serve","--tmp={{tmp}}"]}`
	write := func(provider, raw string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(drivers, provider+".json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("demo", manifest)
	t.Setenv("CCMORPH_STATE_DIR", dir)
	t.Setenv("PATH", t.TempDir())
	if BridgeDriverFor("demo").Binary != "cliproxyapi" || len(InstalledCLIProvidersIn("")) != 0 {
		t.Fatal("ambient driver lookup")
	}
	d := BridgeDriverForIn(dir, "demo")
	if d.Binary != "fake-driver" || !d.UsesDiscoveredCatalog || d.CheckTimeout != time.Minute || d.UsesAuthDir || d.external.KeyEnv != "CCMORPH_BRIDGE_KEY" || d.external.HealthPath != "/health" {
		t.Fatalf("unexpected defaults: %+v", d)
	}
	argv := []string{"/bin/fake-driver", "serve", "--tmp=/scratch"}
	if !d.ownsArgv(argv, "/scratch") || d.ownsArgv(argv, "/scrat") || !linesNameBridge(AllBridgeDriversIn(dir), []string{strings.Join(argv, " ")}, "/scratch") {
		t.Fatal("wrong scratch ownership")
	}
	for _, provider := range []string{"agy", "cliproxyapi", "bad name"} {
		write(provider, strings.ReplaceAll(manifest, "demo", provider))
		if BridgeDriverForIn(dir, provider).Binary == "fake-driver" {
			t.Errorf("accepted %q", provider)
		}
	}
	for _, tc := range []struct{ name, from, to string }{
		{"schema", `:1`, `:2`},
		{"mismatch", "demo", "other"},
		{"tmp", "{{tmp}}", "{{port}}"},
		{"binary", "fake-driver", "./driver"},
		{"requires", `{`, `{"requires_binary":"../tool",`},
		{"quota", `{`, `{"quota_command":"tool --arg",`},
		{"backend", `{`, `{"key_env":"ANTHROPIC_API_KEY",`},
		{"key", `{`, `{"key_env":"LD_PRELOAD",`},
		{"prefix", `{`, `{"env_prefixes":["AWS_"],`},
		{"nested", `{`, `{"env_prefixes":["CCMORPH_STATE_"],`},
		{"timeout", `{`, `{"ready_timeout_sec":0,`},
		{"path", `{`, `{"health_path":"/../",`},
		{"size", `{`, strings.Repeat(" ", 64<<10) + `{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("demo", strings.Replace(manifest, tc.from, tc.to, 1))
			if BridgeDriverForIn(dir, "demo").Binary == "fake-driver" {
				t.Fatal("invalid driver accepted")
			}
		})
	}
	write("demo", manifest)
	other := t.TempDir()
	if err := os.Symlink(drivers, filepath.Join(other, "drivers")); err != nil {
		t.Fatal(err)
	}
	if len(AllBridgeDriversIn(other)) != len(AllBridgeDriversIn("")) || BridgeDriverForIn(other, "demo").Binary == "fake-driver" {
		t.Fatal("followed drivers symlink")
	}
	path := filepath.Join(drivers, "demo.json")
	if err := os.Rename(path, path+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".real", path); err != nil {
		t.Fatal(err)
	}
	if BridgeDriverForIn(dir, "demo").Binary == "fake-driver" {
		t.Fatal("followed manifest symlink")
	}
}

func TestChildEnvReservedKeys(t *testing.T) {
	env := []string{"HOME=/home", "DEMO_OPTION=yes", "ANTHROPIC_API_KEY=x", "CLAUDECODE=x", "CLAUDE_CODE_SIMPLE=x", "AGENT_DISPATCH_JOB=x", "CCMORPH_OTHER=x", "SECRET=x"}
	got := ChildEnv(env, []string{"CLAUDECODE"}, []string{"DEMO_", "ANTHROPIC_", "CLAUDE_", "AGENT_"})
	if !slices.Equal(got, env[:2]) {
		t.Fatalf("unexpected child environment: %q", got)
	}
}

func TestExternalDriverPrerequisitesAndStamp(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("CCMORPH_LIB_DIR", filepath.Join(root, "lib"))
	t.Setenv("PATH", bin)
	for _, dir := range []string{"share/drivers", "libexec"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "share/drivers/demo.json"), `{"schema_version":1,"provider":"demo","name":"Demo","binary":"driver","requires_binary":"helper","quota_command":"usage","version_stamped":true,"start_args":["--tmp={{tmp}}"]}`)
	d := BridgeDriverFor("demo")
	if !d.CoreStamped || d.QuotaCommand != "usage" || d.DisplayBinary() != "helper" {
		t.Fatalf("wrong driver capabilities: %+v", d)
	}
	if _, why := d.LookupBinary(); !strings.Contains(why, "helper not found") {
		t.Fatal(why)
	}
	write(filepath.Join(bin, "helper"), "helper")
	if _, why := d.LookupBinary(); !strings.Contains(why, "driver not found") || len(InstalledCLIProvidersIn("")) != 0 {
		t.Fatal(why)
	}
	write(filepath.Join(bin, "driver"), "path")
	driver := filepath.Join(root, "libexec", "driver")
	write(driver, "bundled")
	if got, why := d.LookupBinary(); got != driver || why != "" || !slices.Equal(InstalledCLIProvidersIn(""), []string{"demo"}) {
		t.Fatalf("driver=%s: %s", got, why)
	}
	tmp := filepath.Join(root, bridgeScratchPrefix()+"gone")
	argv := []string{driver, "--tmp=" + tmp}
	id := BinaryIdentity(driver)
	for _, tc := range []struct {
		name, live string
		held, want bool
	}{
		{"missing scratch", id, false, true}, {"held", id, true, false}, {"older", "0.0.0|1|old", true, true}, {"newer", "999.0.0|1|new", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, stale := staleDriver(argv, true, "", tmp, "", tc.live, true, tc.held); stale != tc.want {
				t.Fatalf("stale=%v", stale)
			}
		})
	}
}
