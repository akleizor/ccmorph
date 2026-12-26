package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testLauncher(t *testing.T) *launcher {
	t.Helper()
	dir := t.TempDir()
	return &launcher{
		dir:         dir,
		profileDirs: filepath.Join(dir, "profiles"),
		confReads:   map[string]*confMemo{},
		storeReads:  map[string]*storeMemo{},
	}
}

func TestUseRunsPrepareCmdWithProfileEnvAndAbortsOnFailure(t *testing.T) {
	l := testLauncher(t)
	marker := filepath.Join(l.dir, "ran")
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=printf '%s' \"$CCMORPH_PROFILE\" > '" + marker + "'",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "local.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := l.use([]string{"local"}); rc != 0 {
		t.Fatalf("use returned %d, want 0", rc)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "local" {
		t.Fatalf("marker = %q (%v), want \"local\"", got, err)
	}
	active, err := os.ReadFile(filepath.Join(l.dir, "active"))
	if err != nil || strings.TrimSpace(string(active)) != "local" {
		t.Fatalf("active = %q (%v), want \"local\"", active, err)
	}

	failConf := strings.Join([]string{
		"type=sub",
		"email=b",
		"prepare_cmd=exit 7",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "broken.conf"), []byte(failConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := l.use([]string{"broken"}); rc == 0 {
		t.Fatal("use succeeded despite failing prepare_cmd")
	}
	// Failing prepare_cmd must not overwrite the previously active profile.
	active, _ = os.ReadFile(filepath.Join(l.dir, "active"))
	if strings.TrimSpace(string(active)) != "local" {
		t.Fatalf("active changed to %q after failed prepare_cmd", active)
	}
}

func TestResolveLaunchSkipsPrepareCmdWhenNoSessionOpens(t *testing.T) {
	l := testLauncher(t)
	marker := filepath.Join(l.dir, "ran")
	conf := strings.Join([]string{
		"type=sub",
		"email=a",
		"prepare_cmd=touch '" + marker + "'",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(l.dir, "local.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rc := l.resolveLaunch("local", false, false, []string{"--version"}); rc != 0 {
		t.Fatalf("resolveLaunch(--version) returned %d, want 0", rc)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("prepare_cmd ran for --version (no session opened)")
	}
	if plan, rc := l.resolveLaunch("local", false, false, nil); plan == nil || rc != 0 {
		t.Fatalf("resolveLaunch(session) returned plan=%v rc=%d", plan, rc)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("prepare_cmd did not run when opening a session: %v", err)
	}
}
