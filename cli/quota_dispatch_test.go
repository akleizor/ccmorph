package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQuotaDispatchSameExecutable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// TestMain refuses a quota subprocess so a regression cannot recursively
	// run the test suite and cannot masquerade as a successful direct call.
	t.Setenv("CCMORPH_TEST_QUOTA_NO_EXEC", "1")
	l := testLauncher(t)
	l.libexec = t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(l.libexec, "ccmorph-core")); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, rc := capturePrepareOutput(t, func() int {
		return l.quota([]string{"--json"})
	})
	if rc != 0 || stdout != "{\"profiles\":[]}\n" || stderr != "" {
		t.Fatalf("quota = (%q, %q, %d), want empty JSON report and exit 0", stdout, stderr, rc)
	}
}

func TestQuotaDispatchExternalExecutable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := testLauncher(t)
	l.libexec = t.TempDir()
	if err := os.WriteFile(filepath.Join(l.dir, "demo.conf"), []byte("type=token\ntoken=quota-test-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nprintf 'argv:%s\\n' \"$@\"\nIFS= read -r row\nprintf 'stdin:%s\\n' \"$row\"\nprintf 'stub stderr\\n' >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(l.libexec, "ccmorph-core"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, rc := capturePrepareOutput(t, func() int {
		return l.quota([]string{"demo", "--json"})
	})
	want := "argv:quota\nargv:--json\nstdin:demo\ttoken\t" + filepath.Join(l.profileDirs, "demo") + "\tquota-test-secret\n"
	if rc != 7 || stdout != want || stderr != "stub stderr\n" {
		t.Fatalf("quota = (%q, %q, %d), want (%q, %q, 7)", stdout, stderr, rc, want, "stub stderr\n")
	}
}
