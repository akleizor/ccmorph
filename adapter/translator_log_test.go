package adapter

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// findTranslatorLog locates translator.log under root, the persistent state
// root where a test expects the adapter to place its runtime files.
func findTranslatorLog(t *testing.T, root string) string {
	t.Helper()
	var found string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "translator.log" {
			found = path
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found
}

func waitForFileContains(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(b), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, _ := os.ReadFile(path)
	t.Fatalf("log %s never contained %q (got %q)", path, want, b)
}

func translatorLogStub(t *testing.T, helper, line string) (stub, argsPath, donePath string) {
	t.Helper()
	argsPath = filepath.Join(helper, "translator.argv")
	donePath = filepath.Join(helper, "translator.done")
	stub = filepath.Join(helper, "stub-translator")
	writeFile(t, stub, fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprintf '%%s\\n' %q\nprintf '%%s\\n' %q >&2\n: > %q\nexec sleep 10\n",
		argsPath, line, line, donePath), 0o755)
	return stub, argsPath, donePath
}

func readConfigArg(t *testing.T, argsPath string) string {
	t.Helper()
	raw, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("stub translator never recorded its arguments: %v", err)
	}
	argv := strings.Fields(string(raw))
	for i, a := range argv {
		if a == "-config" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	t.Fatalf("stub translator did not receive -config: %v", argv)
	return ""
}

func waitForFile(path string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTranslatorLogSurvivesTempPurge(t *testing.T) {
	helper := t.TempDir()
	stateHome := filepath.Join(helper, "state")
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateHome)
	purgeRoot := filepath.Join(helper, "os-temp")
	if err := os.MkdirAll(purgeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", purgeRoot)

	stub, argsPath, donePath := translatorLogStub(t, helper, "translator-marker")
	t.Setenv("CCMORPH_TRANSLATOR", stub)
	swap(t, &servingFn, func(int, string) bool { return true })
	ports := 46100
	swap(t, &freePortFn, func() (int, error) { ports++; return ports, nil })

	wantRoot := filepath.Join(stateHome, "ccmorph", "adapters") + string(filepath.Separator)
	var wipes, logPath, confPath string
	swap(t, &spawnShim, func(*exec.Cmd) (*proc, error) {
		waitForFile(donePath)
		confPath = readConfigArg(t, argsPath)
		if !strings.HasPrefix(confPath, wantRoot) {
			t.Errorf("rendered config %s is not under the persistent state root %s", confPath, wantRoot)
		}
		if filepath.Base(confPath) != "config.json" {
			t.Errorf("config name = %q, want config.json", filepath.Base(confPath))
		}
		if st, err := os.Stat(confPath); err != nil {
			t.Errorf("config missing: %v", err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %o, want 600", st.Mode().Perm())
		}
		logPath = findTranslatorLog(t, stateHome)
		if logPath == "" {
			t.Errorf("no translator.log under the persistent state root %s", stateHome)
			return nil, fmt.Errorf("abandoned")
		}
		if !strings.HasPrefix(logPath, wantRoot) {
			t.Errorf("translator.log %s is not under %s", logPath, wantRoot)
		}
		if filepath.Dir(logPath) != filepath.Dir(confPath) {
			t.Errorf("translator.log dir %s differs from rendered config dir %s", filepath.Dir(logPath), filepath.Dir(confPath))
		}
		if st, err := os.Stat(logPath); err != nil {
			t.Errorf("stat translator.log: %v", err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("translator.log mode = %o, want 600", st.Mode().Perm())
		}
		if st, err := os.Stat(filepath.Dir(logPath)); err != nil {
			t.Errorf("stat state dir: %v", err)
		} else if st.Mode().Perm() != 0o700 {
			t.Errorf("state dir mode = %o, want 700", st.Mode().Perm())
		}
		waitForFileContains(t, logPath, "translator-marker")
		entries, err := os.ReadDir(purgeRoot)
		if err != nil {
			t.Errorf("read temp root: %v", err)
			return nil, fmt.Errorf("abandoned")
		}
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(purgeRoot, e.Name()))
		}
		wipes = "wiped"
		if _, err := os.Stat(logPath); err != nil {
			t.Errorf("translator.log %s did not survive the temp purge: %v", logPath, err)
		}
		if _, err := os.Stat(confPath); err != nil {
			t.Errorf("rendered config %s did not survive the temp purge: %v", confPath, err)
		}
		waitForFileContains(t, logPath, "translator-marker")
		return nil, fmt.Errorf("abandoned")
	})

	rows := []Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-chat", Dialect: "chat", Status: 200},
	}
	captureStdio(t)
	exits(t, func() {
		serve(&cliArgs{profile: "demo", reserved: -1}, rows, "", "https://gateway", "k", "id", "",
			"/stable/hooks.py", map[string]string{"CCMORPH_SHIM_HOOKS": "/stable/hooks.py"}, map[string]string{}, nil)
	})

	if wipes == "" || logPath == "" {
		t.Fatal("the temp purge scenario did not run")
	}
	for _, path := range []string{logPath, confPath, filepath.Dir(logPath)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survived adapter exit: %v", path, err)
		}
	}
}

func TestTranslatorConfigStaysEphemeralAndIsCleanedOnExit(t *testing.T) {
	helper := t.TempDir()
	stateHome := filepath.Join(helper, "state")
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateHome)
	purgeRoot := filepath.Join(helper, "os-temp")
	if err := os.MkdirAll(purgeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", purgeRoot)

	stub, argsPath, donePath := translatorLogStub(t, helper, "config-marker")
	t.Setenv("CCMORPH_TRANSLATOR", stub)
	swap(t, &servingFn, func(int, string) bool { return true })
	ports := 46200
	swap(t, &freePortFn, func() (int, error) { ports++; return ports, nil })

	wantRoot := filepath.Join(stateHome, "ccmorph", "adapters") + string(filepath.Separator)
	var confPath, sidecarPath, logPath string
	swap(t, &spawnShim, func(*exec.Cmd) (*proc, error) {
		waitForFile(donePath)
		confPath = readConfigArg(t, argsPath)
		if !strings.HasPrefix(confPath, wantRoot) {
			t.Errorf("rendered config %s is not under the persistent state root %s", confPath, wantRoot)
		}
		if filepath.Base(confPath) != "config.json" {
			t.Errorf("config name = %q, want config.json", filepath.Base(confPath))
		}
		st, err := os.Stat(confPath)
		if err != nil {
			t.Errorf("config missing: %v", err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %o, want 600", st.Mode().Perm())
		}
		sidecarPath = confPath + ".rows"
		if st, err := os.Stat(sidecarPath); err != nil {
			t.Errorf("active rows sidecar missing: %v", err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("sidecar mode = %o, want 600", st.Mode().Perm())
		}
		logPath = findTranslatorLog(t, stateHome)
		if logPath == "" {
			t.Errorf("no translator.log under the persistent state root %s", stateHome)
		} else if filepath.Dir(logPath) != filepath.Dir(confPath) {
			t.Errorf("translator.log dir %s differs from rendered config dir %s", filepath.Dir(logPath), filepath.Dir(confPath))
		}
		return nil, fmt.Errorf("abandoned")
	})

	rows := []Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-chat", Dialect: "chat", Status: 200},
	}
	captureStdio(t)
	exits(t, func() {
		serve(&cliArgs{profile: "demo", reserved: -1}, rows, "", "https://gateway", "k", "id", "",
			"/stable/hooks.py", map[string]string{"CCMORPH_SHIM_HOOKS": "/stable/hooks.py"}, map[string]string{}, nil)
	})

	if confPath == "" {
		t.Fatal("the config cleanup scenario did not run")
	}
	for _, path := range []string{confPath, sidecarPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("ephemeral config file %s survived adapter exit: %v", path, err)
		}
	}
	if logPath != "" {
		if _, err := os.Stat(filepath.Dir(logPath)); !os.IsNotExist(err) {
			t.Errorf("per-adapter state directory %s survived adapter exit: %v", filepath.Dir(logPath), err)
		}
	}
}

func TestRotatingTranslatorLogBoundsSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "translator.log")
	log, err := openRotatingLog(path, 64, 2)
	if err != nil {
		t.Fatal(err)
	}
	write := func(b byte) {
		t.Helper()
		if _, err := log.Write(bytes.Repeat([]byte{b}, 40)); err != nil {
			t.Fatalf("write %q: %v", b, err)
		}
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}
	requireSize := func(p string, want int) {
		t.Helper()
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if st.Size() > 64 {
			t.Fatalf("%s size = %d, want <= 64", p, st.Size())
		}
		if want >= 0 && int(st.Size()) != want {
			t.Fatalf("%s size = %d, want %d", p, st.Size(), want)
		}
	}

	write('a')
	requireSize(path, 40)
	write('b')
	requireSize(path, 40)
	requireSize(path+".1", 40)
	if got := read(path); got != string(bytes.Repeat([]byte{'b'}, 40)) {
		t.Fatalf("current generation = %q, want b's", got)
	}
	if got := read(path + ".1"); got != string(bytes.Repeat([]byte{'a'}, 40)) {
		t.Fatalf("backup generation = %q, want a's", got)
	}
	write('c')
	requireSize(path, 40)
	requireSize(path+".1", 40)
	requireSize(path+".2", 40)
	write('d')
	requireSize(path, 40)
	requireSize(path+".1", 40)
	requireSize(path+".2", 40)
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("generation beyond backup count exists: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	over := filepath.Join(dir, "oversized.log")
	log, err = openRotatingLog(over, 32, 1)
	if err != nil {
		t.Fatal(err)
	}
	seq := make([]byte, 100)
	for i := range seq {
		seq[i] = byte(i)
	}
	if n, err := log.Write(seq); err != nil || n != len(seq) {
		t.Fatalf("oversized write = %d, %v; want %d, nil", n, err, len(seq))
	}
	if got, want := read(over), string(seq[len(seq)-32:]); got != want {
		t.Fatalf("oversized write kept %q, want tail %q", got, want)
	}
	if _, err := os.Stat(over + ".1"); !os.IsNotExist(err) {
		t.Fatalf("first oversized write unexpectedly rotated: %v", err)
	}
	big := bytes.Repeat([]byte{'z'}, 100)
	if n, err := log.Write(big); err != nil || n != len(big) {
		t.Fatalf("second oversized write = %d, %v; want %d, nil", n, err, len(big))
	}
	for _, p := range []string{over, over + ".1"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if st.Size() != 32 {
			t.Fatalf("%s size = %d, want 32", p, st.Size())
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
}
