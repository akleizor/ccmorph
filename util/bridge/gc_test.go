package bridge

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

// GH-1550: the bridge sweep's alive check tested only <dir>/config.yaml, the
// word a cliproxyapi bridge carries in argv; agy-serve names its scratch dir
// only as `--tmp <dir>`, so an agy bridge older than 12h was read as dead and
// its live scratch dir removed. Both argv shapes keep the dir; a different dir
// that merely starts with this dir's name is not this bridge.
func TestGCKeepsALiveAgyBridgeScratchDir(t *testing.T) {
	root := t.TempDir()
	tmp := filepath.Join(root, "tmp")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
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
	liveFile := filepath.Join(root, "ps-out")
	if err := os.WriteFile(liveFile, []byte(scan+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\ncat '"+liveFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	state := filepath.Join(root, "state")
	util.GCStale(state, filepath.Join(root, "profiles"), tmp, LinesNameBridge(state))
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
