package util

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// GH-321: a launch with nothing old to reap must not scan the host's processes.
// Launch-settings overlays and provider bridge dirs go after 12h unless a live
// process still names them; a young one stays; and an old neighbour that is
// neither overlay nor bridge is spared. The scan's error classes split the rest
// (GH-1064): ps exiting non-zero is a failed scan that names nothing, so the
// old ones go; a scan past the deadline cannot tell, so they stay and the
// launch goes on (#185); and a pass that exits 0 but pays the pipe grace — a
// grandchild inherited the pipe (#449) — cannot tell either: the sweep is the
// consumer that keeps a graced scan's candidates (#1064; #1072 pins the split
// so hop's consumers use the flush and this one does not).
func TestGCOverlaysAndBridgesScanProcessesOnlyWhenSomethingIsOld(t *testing.T) {
	for _, c := range []struct {
		name        string
		state       string // empty, young, old, live
		psStatus    int
		wantPresent bool
		wantScans   int
		psStalls    bool
		psGraces    bool
	}{
		{"nothing to reap", "empty", 0, false, 0, false, false},
		{"young stays without a scan", "young", 0, true, 0, false, false},
		{"abandoned goes", "old", 0, false, 1, false, false},
		{"live stays", "live", 0, true, 1, false, false},
		{"a failed process scan reaps", "live", 1, false, 1, false, false},
		{"a stalled process scan keeps them and returns", "old", 0, true, 1, true, false},
		{"a pipe-graced process scan keeps them", "live", 0, true, 1, false, true},
	} {
		root := t.TempDir()
		// A tmp dir whose own path looks like a bridge must not make its neighbours one.
		tmp := filepath.Join(root, "ccmorph-bridge-"+strconv.Itoa(os.Getuid())+"-tmp")
		profiles := filepath.Join(root, "profiles")
		os.MkdirAll(tmp, 0o700)
		os.MkdirAll(filepath.Join(profiles, "demo", "cache"), 0o700)
		os.MkdirAll(filepath.Join(root, "bin"), 0o700)
		live := filepath.Join(root, "live-processes")
		scans := filepath.Join(root, "ps-scans")
		os.WriteFile(live, nil, 0o600)
		os.WriteFile(scans, nil, 0o600)
		stall := ""
		if c.psStalls {
			stall = "exec sleep 30\n"
		}
		// The #449 shape: the pass flushes the table and exits 0, but the
		// backgrounded sleep inherited the stdout pipe, so exec pays
		// psPipeGrace and the pass is graced — for this scan, cannot-tell.
		grace := ""
		if c.psGraces {
			grace = "sleep 5 &\n"
		}
		os.WriteFile(filepath.Join(root, "bin", "ps"), []byte("#!/bin/sh\nprintf 'scan\\n' >> '"+scans+"'\ncat '"+live+"'\n"+stall+grace+"exit "+strconv.Itoa(c.psStatus)+"\n"), 0o755)
		t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))

		ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		unrelated := filepath.Join(tmp, "ccmorph-rc-ready.test")
		os.Mkdir(unrelated, 0o700)
		os.Chtimes(unrelated, ancient, ancient)

		overlayA := filepath.Join(profiles, "demo", "cache", "launch-settings.test")
		overlayB := filepath.Join(tmp, "ccmorph-launch-settings.test")
		bridge := filepath.Join(tmp, "ccmorph-bridge-"+strconv.Itoa(os.Getuid())+"-test")
		candidates := []string{overlayA, overlayB, bridge}
		if c.state != "empty" {
			os.WriteFile(overlayA, []byte("{}"), 0o600)
			os.WriteFile(overlayB, []byte("{}"), 0o600)
			os.Mkdir(bridge, 0o700)
			os.WriteFile(filepath.Join(bridge, "config.yaml"), []byte("{}"), 0o600)
			if c.state != "young" {
				for _, f := range candidates {
					os.Chtimes(f, ancient, ancient)
				}
			}
			if c.state == "live" {
				os.WriteFile(live, []byte("claude --settings "+overlayA+"\nclaude --settings "+overlayB+"\ncliproxyapi --config "+bridge+"/config.yaml\n"), 0o600)
			}
		}

		began := time.Now()
		GCStale(filepath.Join(root, "state"), profiles, tmp)
		if took := time.Since(began); took > 5*gcScanLimit {
			t.Errorf("%s: GCStale took %v behind a stalled ps", c.name, took)
		}

		b, _ := os.ReadFile(scans)
		if n := len(strings.Fields(string(b))); n != c.wantScans {
			t.Errorf("%s: want %d process scans, got %d", c.name, c.wantScans, n)
		}
		if _, err := os.Stat(unrelated); err != nil {
			t.Errorf("%s: removed %s", c.name, unrelated)
		}
		if c.state == "empty" {
			continue
		}
		for _, f := range candidates {
			if _, err := os.Stat(f); (err == nil) != c.wantPresent {
				t.Errorf("%s: %s present=%v, want %v", c.name, f, err == nil, c.wantPresent)
			}
		}
	}
}

// GH-1550: the bridge sweep's alive check tested only <dir>/config.yaml, the
// word a cliproxyapi bridge carries in argv; agy-serve names its scratch dir
// only as `--tmp <dir>`, so an agy bridge older than 12h was read as dead and
// its live scratch dir removed. Both argv shapes keep the dir; a different dir
// that merely starts with this dir's name is not this bridge.
func TestGCKeepsALiveAgyBridgeScratchDir(t *testing.T) {
	orig := gcProcessScan
	t.Cleanup(func() { gcProcessScan = orig })
	root := t.TempDir()
	tmp := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	prefix := "ccmorph-bridge-" + strconv.Itoa(os.Getuid()) + "-"
	liveAgy := filepath.Join(tmp, prefix+"live-agy")
	liveAgyEq := filepath.Join(tmp, prefix+"live-agy-eq")
	liveClip := filepath.Join(tmp, prefix+"live-clip")
	dead := filepath.Join(tmp, prefix+"dead-agy")
	prefixDead := filepath.Join(tmp, prefix+"agy")
	nonAgy := filepath.Join(tmp, prefix+"non-agy-tmp")
	nonAgyEq := filepath.Join(tmp, prefix+"non-agy-tmp-eq")
	otherSub := filepath.Join(tmp, prefix+"other-sub")
	nonCore := filepath.Join(tmp, prefix+"non-core-agy")
	dirs := []string{liveAgy, liveAgyEq, liveClip, dead, prefixDead, nonAgy, nonAgyEq, otherSub, nonCore}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(d, "work"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, d := range dirs {
		if err := os.Chtimes(d, ancient, ancient); err != nil {
			t.Fatal(err)
		}
	}
	scan := strings.Join([]string{
		"/opt/homebrew/bin/ccmorph-core agy-serve --port 501 --tmp " + liveAgy + " --agy /Users/x/.local/bin/agy",
		"ccmorph-core agy-serve --port 502 --tmp=" + liveAgyEq + " --agy /Users/x/.local/bin/agy",
		"cliproxyapi -config " + liveClip + "/config.yaml",
		"ccmorph-core agy-serve --port 503 --tmp " + prefixDead + "2 --agy /Users/x/.local/bin/agy",
		"other-tool --tmp " + nonAgy + " --flag",
		"other-tool --tmp=" + nonAgyEq + " --flag",
		"ccmorph-core adapter --tmp " + otherSub,
		"other-tool agy-serve --port 504 --tmp " + nonCore + " --agy /Users/x/.local/bin/agy",
	}, "\n")
	gcProcessScan = func(context.Context, []string, ...string) ([]byte, bool, error) {
		return []byte(scan), false, nil
	}
	GCStale(filepath.Join(root, "state"), filepath.Join(root, "profiles"), tmp)
	for _, d := range []string{liveAgy, liveAgyEq, liveClip} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("live bridge scratch dir was reaped: %s", d)
		}
	}
	for _, d := range []string{dead, prefixDead, nonAgy, nonAgyEq, otherSub, nonCore} {
		if _, err := os.Stat(d); err == nil {
			t.Errorf("old bridge scratch dir with no live bridge survived: %s", d)
		}
	}
}

func TestGCStaleKeepsCandidatesWhenPsErrors(t *testing.T) {
	orig := gcProcessScan
	t.Cleanup(func() { gcProcessScan = orig })
	root := t.TempDir()
	tmp := filepath.Join(root, "tmp")
	bridge := filepath.Join(tmp, "ccmorph-bridge-"+strconv.Itoa(os.Getuid())+"-live")
	overlay := filepath.Join(root, "profiles", "p", "cache", "launch-settings.1")
	if err := os.MkdirAll(bridge, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(overlay), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ancient := time.Now().Add(-24 * time.Hour)
	_ = os.Chtimes(bridge, ancient, ancient)
	_ = os.Chtimes(overlay, ancient, ancient)

	gcProcessScan = func(context.Context, []string, ...string) ([]byte, bool, error) {
		return nil, false, os.ErrPermission
	}
	GCStale(filepath.Join(root, "state"), filepath.Join(root, "profiles"), tmp)
	if _, err := os.Stat(bridge); err != nil {
		t.Fatalf("bridge scratch dir must survive when ps fails: %v", err)
	}
	if _, err := os.Stat(overlay); err != nil {
		t.Fatalf("launch-settings overlay must survive when ps fails: %v", err)
	}
}
