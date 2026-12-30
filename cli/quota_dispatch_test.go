package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaDispatchSameExecutable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// TestMain refuses a quota subprocess so a regression cannot recursively
	// run the test suite and cannot masquerade as a successful direct call.
	t.Setenv("CCMORPH_TEST_QUOTA_NO_EXEC", "1")
	l := testLauncher(t)
	root := t.TempDir()
	l.libexec = filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, coreBin(l.libexec)); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, rc := capturePrepareOutput(t, func() int {
		return l.verbs().quota([]string{"--json"})
	})
	if rc != 0 || stdout != "{\"profiles\":[]}\n" || stderr != "" {
		t.Fatalf("quota = (%q, %q, %d), want empty JSON report and exit 0", stdout, stderr, rc)
	}
}

func TestQuotaDispatchExternalExecutable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := testLauncher(t)
	root := t.TempDir()
	l.libexec = filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	security := t.TempDir()
	t.Setenv("PATH", security)
	t.Setenv("LOOKUP_LOG_DIR", security)
	stubSecurity := `#!/bin/sh
case "$1" in
login-keychain) printf '"/test/login.keychain-db"\n' ;;
find-generic-password)
  printf 'lookup\n' >> "$LOOKUP_LOG_DIR/$5"
  case "$5" in
    login.bad_*) exit 1 ;;
    login.ok_*) printf 'fixture-token\n' ;;
    *) exit 2 ;;
  esac ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(security, "security"), []byte(stubSecurity), 0o700); err != nil {
		t.Fatal(err)
	}
	var wantOut, wantErr strings.Builder
	wantOut.WriteString("argv:--internal\nargv:quota\nargv:--json\n")
	var accounts []string
	for i := range 5 {
		bad, ok := fmt.Sprintf("bad_%d", i), fmt.Sprintf("ok_%d", i)
		for _, name := range []string{bad, ok} {
			account := "login." + name + ".token"
			accounts = append(accounts, account)
			conf := "type=token\ntoken=keychain:" + account + "\n"
			if err := os.WriteFile(filepath.Join(l.dir, name+".conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Fprintf(&wantErr, "ccmorph: skipping invalid profile '%s' — set it again with: ccmorph config %s\n", bad, bad)
		fmt.Fprintf(&wantOut, "stdin:%s\ttoken\t%s\tfixture-token\n", ok, filepath.Join(l.profileDirs, ok))
	}
	wantErr.WriteString("stub stderr\n")
	stub := "#!/bin/sh\nprintf 'argv:%s\\n' \"$@\"\nwhile IFS= read -r row; do printf 'stdin:%s\\n' \"$row\"; done\nprintf 'stub stderr\\n' >&2\nexit 7\n"
	if err := os.WriteFile(coreBin(l.libexec), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, rc := capturePrepareOutput(t, func() int {
		return l.verbs().quota([]string{"--json"})
	})
	if rc != 7 || stdout != wantOut.String() || stderr != wantErr.String() {
		t.Fatalf("quota = (%q, %q, %d), want (%q, %q, 7)", stdout, stderr, rc, wantOut.String(), wantErr.String())
	}
	for _, account := range accounts {
		b, err := os.ReadFile(filepath.Join(security, account))
		if err != nil || string(b) != "lookup\n" {
			t.Errorf("quota lookups for %s = %q, %v; want one lookup", account, b, err)
		}
	}
}
