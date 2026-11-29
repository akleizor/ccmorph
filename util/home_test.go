package util

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestHomeVerb(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_HOME_NO_ACCOUNT") == "1" {
		paths.AccountHome = func() string { return "" }
		os.Exit(Main([]string{"home"}, nil, os.Stdout, os.Stderr))
	}

	account := filepath.Join(t.TempDir(), "account home")
	old := paths.AccountHome
	t.Cleanup(func() { paths.AccountHome = old })
	calls := 0
	paths.AccountHome = func() string { calls++; return account }

	for _, tc := range []struct {
		name, home, want string
		lookups          int
	}{
		{"explicit", filepath.Join(t.TempDir(), "explicit home"), "", 0},
		{"fallback", "", account, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			want := tc.want
			if tc.home != "" {
				want = tc.home
			}
			var out, errOut bytes.Buffer
			code := Main([]string{"home"}, nil, &out, &errOut)
			if code != 0 || out.String() != want || errOut.Len() != 0 || calls != tc.lookups || os.Getenv("HOME") != want {
				t.Fatalf("util home: exit=%d stdout=%q stderr=%q account lookups=%d HOME=%q; want exactly %q, no stderr, %d lookups", code, &out, &errOut, calls, os.Getenv("HOME"), want, tc.lookups)
			}
			t.Logf("util home: exact %s HOME, %d account lookups", tc.name, tc.lookups)
		})
	}

	t.Run("no_account", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHomeVerb$")
		cmd.Env = append(cmd.Environ(), "HOME=", "CCMORPH_TEST_HOME_NO_ACCOUNT=1")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		const reason = "ccmorph: HOME is unset and no home directory is known; set HOME\n"
		if err, ok := cmd.Run().(*exec.ExitError); !ok || err.ExitCode() != 1 || stdout.Len() != 0 || stderr.String() != reason {
			t.Fatalf("missing account: error=%v stdout=%q stderr=%q; want exit 1 and %q on stderr only", err, &stdout, &stderr, reason)
		}
		t.Logf("exit 1: %s", reason)
	})
}
