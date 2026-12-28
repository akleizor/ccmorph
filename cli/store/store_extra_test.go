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
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	write := func(command string) {
		os.WriteFile(path, []byte(`{"statusLine":{"command":"`+command+`"},"x":1}`), 0o600)
	}
	for _, owned := range []string{"/state/statusline", "/lib/statusline"} {
		write(owned)
		UnwireStatusline(path, "/state/statusline", "/lib/statusline")
		if b, _ := os.ReadFile(path); string(b) != "{\n  \"x\": 1\n}\n" {
			t.Fatalf("%s: %q", owned, b)
		}
	}
	for _, theirs := range []string{"/theirs", "/Users/me/bin/ccmorph/statusline"} {
		write(theirs)
		UnwireStatusline(path, "/state/statusline", "/lib/statusline")
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), theirs) {
			t.Fatalf("%s must stay: %q", theirs, b)
		}
	}
}

func storeFixture(t *testing.T) (conf, settings string) {
	dir := t.TempDir()
	conf = filepath.Join(dir, "demo.conf")
	settings = filepath.Join(dir, "profiles", "demo", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o700)
	os.WriteFile(conf, []byte("type=apikey\napi_key=k\nbase_url=https://old.invalid\n"), 0o600)
	os.WriteFile(settings, []byte(`{"env":{"ANTHROPIC_MODEL":"old"},"other":true}`), 0o600)
	return
}

func leftovers(t *testing.T, dirs ...string) {
	for _, d := range dirs {
		if m, _ := filepath.Glob(filepath.Join(d, ".configure.*")); len(m) > 0 {
			t.Fatalf("staging files left in %s: %v", d, m)
		}
	}
}

func TestConfigStoreFailedConfReplacementLeavesBothFilesAlone(t *testing.T) {
	conf, settings := storeFixture(t)
	beforeConf, _ := os.ReadFile(conf)
	beforeSettings, _ := os.ReadFile(settings)
	old := replaceFile
	replaceFile = func(string, string) error { return errors.New("simulated replace failure") }
	defer func() { replaceFile = old }()
	var errw bytes.Buffer
	if _, rc := ConfigStore(StoreArgs{Op: "set", Conf: conf, Settings: settings, Shared: filepath.Join(filepath.Dir(conf), "shared.json"),
		Change: StoreChange{Model: "new"}}, &errw); rc != 1 {
		t.Fatalf("rc=%d", rc)
	}
	if !strings.Contains(errw.String(), "simulated replace failure") {
		t.Fatal(errw.String())
	}
	if a, _ := os.ReadFile(conf); string(a) != string(beforeConf) {
		t.Fatalf("conf changed: %q", a)
	}
	if a, _ := os.ReadFile(settings); string(a) != string(beforeSettings) {
		t.Fatalf("settings changed: %q", a)
	}
	leftovers(t, filepath.Dir(conf), filepath.Dir(settings))
}

func TestConfigStoreRollsTheConfBackWhenTheSettingsReplacementFails(t *testing.T) {
	conf, settings := storeFixture(t)
	beforeConf, _ := os.ReadFile(conf)
	beforeSettings, _ := os.ReadFile(settings)
	old := replaceFile
	replaceFile = func(from, to string) error {
		if to == settings {
			return errors.New("simulated replace failure")
		}
		return os.Rename(from, to)
	}
	defer func() { replaceFile = old }()
	var errw bytes.Buffer
	if _, rc := ConfigStore(StoreArgs{Op: "prepare-launch", Conf: conf, Settings: settings, Shared: filepath.Join(filepath.Dir(conf), "shared.json")}, &errw); rc != 1 {
		t.Fatalf("rc=%d %s", rc, errw.String())
	}
	if a, _ := os.ReadFile(conf); string(a) != string(beforeConf) {
		t.Fatalf("the seed must be rolled back: %q", a)
	}
	if a, _ := os.ReadFile(settings); string(a) != string(beforeSettings) {
		t.Fatalf("native settings changed: %q", a)
	}
	leftovers(t, filepath.Dir(conf), filepath.Dir(settings))
}
