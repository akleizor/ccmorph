package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnwireStatuslineKeepsOthers(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.json")
	for _, tc := range []struct {
		cmd  string
		drop bool
	}{
		{"/state/statusline", true},
		{"/lib/statusline", true},
		{"/theirs", false},
		{"/Users/me/bin/ccmorph/statusline", false},
	} {
		mustWrite(t, path, `{"statusLine":{"command":"`+tc.cmd+`"},"x":1}`)
		UnwireStatusline(path, "/state/statusline", "/lib/statusline")
		b, _ := os.ReadFile(path)
		if (tc.drop && string(b) != "{\n  \"x\": 1\n}\n") || (!tc.drop && !strings.Contains(string(b), tc.cmd)) {
			t.Fatalf("%s (drop=%t): %q", tc.cmd, tc.drop, b)
		}
	}
}

func TestConfigStoreReplaceFailureLeavesBothFilesUnchanged(t *testing.T) {
	const wantConf, wantSettings = "type=apikey\napi_key=k\nbase_url=https://old.invalid\n", `{"env":{"ANTHROPIC_MODEL":"old"},"other":true}`
	for _, tc := range []struct {
		name, op string
		change   StoreChange
		onlySet  bool
	}{
		{"conf", "set", StoreChange{Model: "new"}, false},
		{"settings-rollback", "prepare-launch", StoreChange{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			conf, settings := filepath.Join(dir, "demo.conf"), filepath.Join(dir, "profiles", "demo", "settings.json")
			mustWrite(t, conf, wantConf)
			mustWrite(t, settings, wantSettings)
			old := replaceFile
			t.Cleanup(func() { replaceFile = old })
			replaceFile = func(from, to string) error {
				if tc.onlySet && to != settings {
					return os.Rename(from, to)
				}
				return errors.New("simulated replace failure")
			}
			var errw bytes.Buffer
			if _, rc := ConfigStore(StoreArgs{Op: tc.op, Conf: conf, Settings: settings, Shared: filepath.Join(dir, "shared.json"), Change: tc.change}, &errw); rc != 1 || !strings.Contains(errw.String(), "simulated replace failure") {
				t.Fatalf("rc=%d err=%s", rc, errw.String())
			}
			for path, want := range map[string]string{conf: wantConf, settings: wantSettings} {
				if a, _ := os.ReadFile(path); string(a) != want {
					t.Fatalf("%s changed: %q", path, a)
				}
			}
			for _, d := range []string{dir, filepath.Dir(settings)} {
				if m, _ := filepath.Glob(filepath.Join(d, ".configure.*")); len(m) > 0 {
					t.Fatalf("staging files left in %s: %v", d, m)
				}
			}
		})
	}
}
