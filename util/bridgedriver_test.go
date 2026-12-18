package util

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestBridgeDriverCapabilities(t *testing.T) {
	for _, tc := range []struct {
		provider, binary   string
		stamped, discovery bool
	}{
		{"agy", "agy", true, true},
		{"antigravity", "cliproxyapi", false, true},
		{"other", "cliproxyapi", false, false},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			root := confRoot(t, "demo", "type=provider\nprovider="+tc.provider+"\n")
			d := BridgeDriverForConf(filepath.Join(root, "demo.conf"))
			if d.Binary != tc.binary || d.UsesDiscoveredCatalog != tc.discovery {
				t.Fatalf("binary=%q discovery=%t", d.Binary, d.UsesDiscoveredCatalog)
			}
			want := "bridge_core_stamped=false\n"
			if tc.stamped {
				want = "bridge_core_stamped=true\n"
			}
			out, stderr, code := runRCVerb(t, "rc-conf", "demo", "bridge_core_stamped")
			if code != 0 || out != want {
				t.Fatalf("rc-conf: exit %d, stdout %q, stderr %q", code, out, stderr)
			}
		})
	}
}

func TestBridgeDriverMissingScratch1550(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), bridgeScratchPrefix()+"gone")
	oldProbe, oldID := probeAgyCore, selfCoreID
	t.Cleanup(func() { probeAgyCore, selfCoreID = oldProbe, oldID })
	selfCoreID = func() string { return "same" }
	probeAgyCore = func(string) (string, bool) { return selfCoreID(), true }
	d := BridgeDriverFor("agy")
	if !d.stale([]string{"ccmorph-core", agyServe, "--tmp", tmp}, "", tmp, "", "", false) {
		t.Fatal("a vanished instance lock directory must trigger replacement")
	}
}

func TestBridgeDriverBoundary(t *testing.T) {
	literal := regexp.MustCompile("[\"'`]agy(-serve)?[\"'`]")
	for _, path := range []string{
		"sharedbridge.go",
		"gc.go",
		"../cli/run.go",
		"../cli/check.go",
		"../cli/doctor.go",
		"../addons/remote-control/ccmorph-rc",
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
