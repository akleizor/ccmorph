package adapter

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

// findTranslatorLog locates translator.log under root, the persistent state
// root where a test expects the adapter to place its logs.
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

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Errorf("stat %s: %v", path, err)
		return
	}
	if st.Mode().Perm() != want {
		t.Errorf("%s mode = %o, want %o", path, st.Mode().Perm(), want)
	}
}

func requireOwnerRecord(t *testing.T, dir string) {
	t.Helper()
	pidPath := filepath.Join(dir, "ccmorph-owner")
	markPath := filepath.Join(dir, "ccmorph-owner-start")
	pidRaw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Errorf("owner record missing in %s: %v", dir, err)
	} else if strings.TrimSpace(string(pidRaw)) != strconv.Itoa(os.Getpid()) {
		t.Errorf("owner record = %q, want %d", strings.TrimSpace(string(pidRaw)), os.Getpid())
	}
	requireMode(t, pidPath, 0o600)
	mark, err := os.ReadFile(markPath)
	if err != nil {
		t.Errorf("owner start mark missing in %s: %v", dir, err)
	} else if strings.TrimSpace(string(mark)) == "" {
		t.Errorf("owner start mark in %s is empty", dir)
	}
	requireMode(t, markPath, 0o600)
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
	tempPrefix := filepath.Clean(purgeRoot) + string(filepath.Separator)
	var wipes, logPath, confPath string
	swap(t, &spawnShim, func(*exec.Cmd, io.Writer, io.Writer) (*proc, error) {
		waitForFile(donePath)
		confPath = readConfigArg(t, argsPath)
		if !strings.HasPrefix(confPath, tempPrefix) {
			t.Errorf("rendered unredacted config %s is not in the ephemeral temp root %s", confPath, tempPrefix)
		}
		if strings.HasPrefix(confPath, wantRoot) {
			t.Errorf("rendered unredacted config %s landed in the persistent state root %s", confPath, wantRoot)
		}
		if filepath.Base(confPath) != "config.json" {
			t.Errorf("config name = %q, want config.json", filepath.Base(confPath))
		}
		requireMode(t, confPath, 0o600)
		requireMode(t, filepath.Dir(confPath), 0o700)

		logPath = findTranslatorLog(t, stateHome)
		if logPath == "" {
			t.Errorf("no translator.log under the persistent state root %s", stateHome)
			return nil, fmt.Errorf("abandoned")
		}
		if !strings.HasPrefix(logPath, wantRoot) {
			t.Errorf("translator.log %s is not under %s", logPath, wantRoot)
		}
		if filepath.Dir(logPath) == filepath.Dir(confPath) {
			t.Errorf("translator.log and unredacted config share one dir %s; config must stay ephemeral", filepath.Dir(logPath))
		}
		requireMode(t, logPath, 0o600)
		requireMode(t, filepath.Dir(logPath), 0o700)
		requireOwnerRecord(t, filepath.Dir(logPath))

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
		if _, err := os.Stat(confPath); !os.IsNotExist(err) {
			t.Errorf("ephemeral rendered config %s survived the temp purge: %v", confPath, err)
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

	if wipes == "" || logPath == "" || confPath == "" {
		t.Fatal("the temp purge scenario did not run")
	}
	for _, path := range []string{logPath, filepath.Dir(logPath), confPath, filepath.Dir(confPath)} {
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
	tempPrefix := filepath.Clean(purgeRoot) + string(filepath.Separator)
	var confPath, sidecarPath, logPath string
	swap(t, &spawnShim, func(*exec.Cmd, io.Writer, io.Writer) (*proc, error) {
		waitForFile(donePath)
		confPath = readConfigArg(t, argsPath)
		if !strings.HasPrefix(confPath, tempPrefix) {
			t.Errorf("rendered config %s is not under the ephemeral temp root %s", confPath, tempPrefix)
		}
		if strings.HasPrefix(confPath, wantRoot) {
			t.Errorf("rendered unredacted config %s landed in the persistent state root %s", confPath, wantRoot)
		}
		if filepath.Base(confPath) != "config.json" {
			t.Errorf("config name = %q, want config.json", filepath.Base(confPath))
		}
		requireMode(t, confPath, 0o600)
		requireMode(t, filepath.Dir(confPath), 0o700)
		sidecarPath = confPath + ".rows"
		requireMode(t, sidecarPath, 0o600)
		logPath = findTranslatorLog(t, stateHome)
		if logPath == "" {
			t.Errorf("no translator.log under the persistent state root %s", stateHome)
		} else {
			if !strings.HasPrefix(logPath, wantRoot) {
				t.Errorf("translator.log %s is not under %s", logPath, wantRoot)
			}
			if filepath.Dir(logPath) == filepath.Dir(confPath) {
				t.Errorf("translator.log and rendered config share one dir %s; config must stay ephemeral", filepath.Dir(logPath))
			}
			requireMode(t, logPath, 0o600)
			requireMode(t, filepath.Dir(logPath), 0o700)
			requireOwnerRecord(t, filepath.Dir(logPath))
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

	if confPath == "" || logPath == "" {
		t.Fatal("the config cleanup scenario did not run")
	}
	for _, path := range []string{confPath, sidecarPath, filepath.Dir(confPath), logPath, filepath.Dir(logPath)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("per-adapter runtime path %s survived adapter exit: %v", path, err)
		}
	}
}

// TestAdapterLogAllocatorSweepsStaleLogDirs covers the power-loss orphan: the
// allocator records its owner's pid and kernel start mark, and before making a
// new persistent log directory it reaps old siblings only when that identity
// proves the owner gone or its pid recycled. Young, live, unknown, legacy, and
// unreadable-owner directories stay.
func TestAdapterLogAllocatorSweepsStaleLogDirs(t *testing.T) {
	helper := t.TempDir()
	stateHome := filepath.Join(helper, "state")
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateHome)
	root := filepath.Join(stateHome, "ccmorph", "adapters")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Minute)
	dir := func(name, owner, start string, old bool, mode os.FileMode) string {
		d := filepath.Join(root, name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if owner != "" {
			if err := os.WriteFile(filepath.Join(d, "ccmorph-owner"), []byte(owner), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if start != "" {
			if err := os.WriteFile(filepath.Join(d, "ccmorph-owner-start"), []byte(start), mode); err != nil {
				t.Fatal(err)
			}
		}
		if old {
			if err := os.Chtimes(d, past, past); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}

	recycled := exec.Command("/bin/sleep", "30")
	if err := recycled.Start(); err != nil {
		t.Fatalf("start recycled-pid stand-in: %v", err)
	}
	defer func() { recycled.Process.Kill(); recycled.Wait() }()
	otherMark := "0.000001"
	if cur, ok := util.ProcStartToken(recycled.Process.Pid); ok && cur == otherMark {
		otherMark = "0.000002"
	}

	deadOld := dir("dead", "999997", "123", true, 0o600)
	recycledOld := dir("recycled", strconv.Itoa(recycled.Process.Pid), otherMark, true, 0o600)
	liveOld := dir("live", strconv.Itoa(os.Getpid()), "", true, 0o600)
	if mark, ok := util.ProcStartToken(os.Getpid()); ok {
		if err := os.WriteFile(filepath.Join(liveOld, "ccmorph-owner-start"), []byte(mark), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(liveOld, past, past)
	}
	legacyOld := dir("legacy", strconv.Itoa(os.Getpid()), "", true, 0o600)
	emptyMarkOld := dir("empty-mark", strconv.Itoa(os.Getpid()), "", true, 0o600)
	if err := os.WriteFile(filepath.Join(emptyMarkOld, "ccmorph-owner-start"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(emptyMarkOld, past, past)
	noOwnerOld := dir("no-owner", "", "", true, 0o600)
	youngDead := dir("young", "999996", "", false, 0o600)
	// A symlink named like a log directory must never be followed or reaped.
	outside := filepath.Join(helper, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	fresh, err := newAdapterLogDir("fresh")
	if err != nil {
		t.Fatalf("newAdapterLogDir: %v", err)
	}
	defer os.RemoveAll(fresh)
	requireMode(t, fresh, 0o700)
	requireOwnerRecord(t, fresh)

	for _, d := range []string{deadOld, recycledOld} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s must go: its owner is dead or its pid was recycled", d)
		}
	}
	for _, d := range []string{liveOld, legacyOld, emptyMarkOld, noOwnerOld, youngDead} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s must stay: owner live or cannot-tell, no owner, or under a minute old: %v", d, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("symlink target %s was removed: %v", outside, err)
	}
}

// TestTranslatorExitIsNotHeldByInheritedOutputDescriptor reproduces the broken
// route of INTENT.md promise 8: the translator spawns a helper that inherits
// its stdout/stderr descriptors and exits. The adapter must observe the direct
// child's exit and fail promptly even while the helper keeps those descriptors
// open, then still clean up its ephemeral config and persistent log directory.
func TestTranslatorExitIsNotHeldByInheritedOutputDescriptor(t *testing.T) {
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

	pidPath := filepath.Join(helper, "helper.pid")
	scriptPath := filepath.Join(helper, "translator")
	writeFile(t, scriptPath, fmt.Sprintf(
		"#!/bin/sh\nsleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nprintf '%%s\\n' 'translator-inherited-marker'\nprintf '%%s\\n' 'translator-inherited-marker' >&2\nexit 1\n",
		pidPath), 0o755)
	t.Setenv("CCMORPH_TRANSLATOR", scriptPath)
	swap(t, &servingFn, func(int, string) bool { return false })
	swap(t, &readyTimeout, 500*time.Millisecond)
	swap(t, &stopGrace, 100*time.Millisecond)
	ports := 46300
	swap(t, &freePortFn, func() (int, error) { ports++; return ports, nil })

	killHelper := func() {
		b, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	defer killHelper()

	rows := []Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200},
		{Model: "m-chat", Dialect: "chat", Status: 200},
	}
	captureStdio(t)
	type outcome struct {
		code int
		did  bool
	}
	done := make(chan outcome, 1)
	start := time.Now()
	go func() {
		code, did := exits(t, func() {
			serve(&cliArgs{profile: "demo", reserved: -1}, rows, "", "https://gateway", "k", "id", "",
				"/stable/hooks.py", map[string]string{"CCMORPH_SHIM_HOOKS": "/stable/hooks.py"}, map[string]string{}, nil)
		})
		done <- outcome{code, did}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		killHelper()
		got = <-done
		t.Fatalf("translator exit was held by an inherited output descriptor for %s; adapter must observe the direct child exit and fail promptly", time.Since(start))
	}
	elapsed := time.Since(start)
	killHelper()
	if !got.did || got.code != 1 {
		t.Fatalf("exited=(%d, %v), want failure exit 1", got.code, got.did)
	}
	if elapsed > time.Second {
		t.Fatalf("translator failure took %s, want prompt failure while helper holds its descriptor", elapsed)
	}
	if entries, err := os.ReadDir(purgeRoot); err != nil {
		t.Fatalf("read temp root: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("ephemeral config directory survived translator failure exit: %v", entries)
	}
	if entries, err := os.ReadDir(filepath.Join(stateHome, "ccmorph", "adapters")); err != nil && !os.IsNotExist(err) {
		t.Fatalf("read state root: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("persistent translator log directory survived translator failure exit: %v", entries)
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
