package bridge

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestBridgeDriverCapabilities(t *testing.T) {
	for _, tc := range []struct {
		provider, binary   string
		stamped, discovery bool
	}{
		{"agy", "ccmorph-driver-agy", true, true},
		{"antigravity", "cliproxyapi", false, true},
		{"other", "cliproxyapi", false, false},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CCMORPH_STATE_DIR", root)
			conf := filepath.Join(root, "demo.conf")
			if err := os.WriteFile(conf, []byte("type=provider\nprovider="+tc.provider+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct {
				source string
				driver BridgeDriver
			}{
				{"profile file", BridgeDriverForConf(conf)},
				{"direct provider", BridgeDriverForIn(root, tc.provider)},
			} {
				d := want.driver
				if d.Binary != tc.binary || d.UsesDiscoveredCatalog != tc.discovery || d.CoreStamped != tc.stamped {
					t.Fatalf("%s driver binary=%q discovery=%t stamped=%t, want binary=%q discovery=%t stamped=%t",
						want.source, d.Binary, d.UsesDiscoveredCatalog, d.CoreStamped, tc.binary, tc.discovery, tc.stamped)
				}
			}
		})
	}
}

func TestBridgeDriverMissingScratch1550(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), bridgeScratchPrefix()+"gone")
	oldProbe, oldID := probeAgyCore, selfCoreID
	t.Cleanup(func() { probeAgyCore, selfCoreID = oldProbe, oldID })
	selfCoreID = func(string) string { return "same" }
	probeAgyCore = func(string) (string, bool) { return selfCoreID(""), true }
	d := driverForArgvIn("", []string{"ccmorph-core", agyServe})
	if !d.lifecycle.stale([]string{"ccmorph-core", agyServe, "--tmp", tmp}, "", tmp, "", "", "", false, false) {
		t.Fatal("an idle bridge with a vanished scratch directory must trigger replacement")
	}
	if d.lifecycle.stale([]string{"ccmorph-core", agyServe, "--tmp", tmp}, "", tmp, "", "", "", false, true) {
		t.Fatal("a held bridge with a vanished scratch directory must not be superseded under active sessions")
	}
}

func TestAcquireBridgeKeepsHeldAgyBridgeWithMissingScratch(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "auth")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goneTmp := filepath.Join(t.TempDir(), bridgeScratchPrefix()+"gone")
	oldCmd := bridgeProc(t, filepath.Join(t.TempDir(), "placeholder"))
	oldPID := strconv.Itoa(oldCmd.Process.Pid)
	files := BridgeFiles(root, "demo")
	if err := os.WriteFile(files[0], []byte(oldPID+" 54314 key-old "+goneTmp), 0o600); err != nil {
		t.Fatal(err)
	}
	oldArgv, oldProbe, oldID := argvOfPID, probeAgyCore, selfCoreID
	t.Cleanup(func() { argvOfPID, probeAgyCore, selfCoreID = oldArgv, oldProbe, oldID })
	argvOfPID = func(pid int) ([]string, bool) {
		if pid == oldCmd.Process.Pid {
			return []string{"/opt/bin/ccmorph-core", agyServe, "--tmp", goneTmp}, true
		}
		return oldArgv(pid)
	}
	selfCoreID = func(string) string { return "0.6.37|1|abc" }
	probeAgyCore = func(string) (string, bool) { return "0.6.37|1|abc", true }

	// Session A holds .users: Session B must join oldPID, NOT supersede it.
	holder, err := paths.OpenLockedFile(files[2], os.O_CREATE|os.O_RDWR, syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	started := 0
	b, ok, err := AcquireBridge(context.Background(), root, "demo", "", func() (string, string, string, string, bool) {
		started++
		return "99999", "54315", "key-new", filepath.Join(t.TempDir(), bridgeScratchPrefix()+"new"), true
	})
	if err != nil || !ok {
		t.Fatalf("AcquireBridge while held: ok=%t err=%v", ok, err)
	}
	if started != 0 || b.PID != oldPID {
		t.Fatalf("held acquire replaced live bridge: started=%d pid=%s want=%s", started, b.PID, oldPID)
	}
	b.ReleaseContext(t.Context(), filepath.Join(root, "demo"))
	holder.Close()

	// Once nobody holds .users, an idle bridge with vanished scratch dir IS replaced.
	newTmp := filepath.Join(t.TempDir(), bridgeScratchPrefix()+"new")
	if err := os.MkdirAll(newTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	b2, ok, err := AcquireBridge(context.Background(), root, "demo", "", func() (string, string, string, string, bool) {
		started++
		return "99998", "54316", "key-new", newTmp, true
	})
	if err != nil || !ok {
		t.Fatalf("AcquireBridge while idle: ok=%t err=%v", ok, err)
	}
	if started != 1 || b2.PID != "99998" {
		t.Fatalf("idle acquire did not replace vanished-scratch bridge: started=%d pid=%s", started, b2.PID)
	}
	b2.Users.Close()
}

func TestAcquireBridgeHandlesProviderDriverChange(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "auth")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// Profile conf now declares provider=agy, while the recorded live daemon is cliproxyapi.
	if err := os.WriteFile(filepath.Join(dir, "demo.conf"), []byte("type=provider\nprovider=agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTmp := filepath.Join(t.TempDir(), "ccmorph-bridge-old")
	oldCmd := bridgeProc(t, oldTmp)
	oldPID := strconv.Itoa(oldCmd.Process.Pid)
	files := BridgeFiles(root, "demo")
	if err := os.WriteFile(files[0], []byte(oldPID+" 54314 key-old "+oldTmp), 0o600); err != nil {
		t.Fatal(err)
	}
	oldProbe := probeBridge
	t.Cleanup(func() { probeBridge = oldProbe })
	probeBridge = func(string, string) bool { return true }

	// While held by another session, refuse cleanly instead of joining the wrong daemon.
	holder, err := paths.OpenLockedFile(files[2], os.O_CREATE|os.O_RDWR, syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	_, ok, err := AcquireBridge(context.Background(), root, "demo", "", func() (string, string, string, string, bool) {
		t.Fatal("start must not run while another session holds the previous driver")
		return "", "", "", "", false
	})
	if ok || err == nil || !strings.Contains(err.Error(), "now uses agy") {
		t.Fatalf("held driver-change acquire: ok=%t err=%v, want refusal naming agy", ok, err)
	}
	holder.Close()

	// Once idle, stop the old cliproxyapi daemon and start the new agy daemon.
	started := 0
	newTmp := filepath.Join(t.TempDir(), bridgeScratchPrefix()+"new")
	if err := os.MkdirAll(newTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	b, ok, err := AcquireBridge(context.Background(), root, "demo", "", func() (string, string, string, string, bool) {
		started++
		return "99997", "54317", "key-new", newTmp, true
	})
	if err != nil || !ok || started != 1 || b.PID != "99997" {
		t.Fatalf("idle driver-change acquire: ok=%t err=%v started=%d pid=%v", ok, err, started, b)
	}
	b.Users.Close()
}

func TestBridgeDriverBoundary(t *testing.T) {
	literal := regexp.MustCompile("[\"'`]agy(-serve)?[\"'`]")
	for _, path := range []string{
		"shared_bridge.go",
		"../stale_gc.go",
		"../../cli/run.go",
		"../../cli/check.go",
		"../../cli/doctor.go",
		"../../addons/remote-control/ccmorph-rc",
	} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if match := literal.Find(src); match != nil {
			t.Errorf("%s: query BridgeDriver instead of checking %s", path, match)
		}
	}
}
