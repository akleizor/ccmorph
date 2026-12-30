package util

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestLaunchAndMainHelpers(t *testing.T) {
	for _, base := range []string{"", "https://api.anthropic.com", "https://api.anthropic.com/"} {
		if !NativeBase(base) {
			t.Errorf("NativeBase(%q) = false, want true", base)
		}
	}
	if NativeBase("https://gw.example") {
		t.Error("NativeBase(gateway) = true, want false")
	}
	for _, c := range []struct{ upper, lower, want string }{
		{"http://127.0.0.1:8123/", "", "8123"},
		{"", "http://127.0.0.1:9000", "9000"},
		{"", "http://127.0.0.1:99999", ""}, // port > 65535 is no proxy
		{"", "http://proxy.example:8080", ""},
	} {
		t.Setenv("HTTPS_PROXY", c.upper)
		t.Setenv("https_proxy", c.lower)
		p, ok := LoopbackProxyPort() // HTTPS_PROXY first, https_proxy as fallback
		if got := c.want != ""; ok != got || got && strconv.Itoa(p) != c.want {
			t.Fatalf("HTTPS_PROXY=%q https_proxy=%q: got %d, %v, want %q", c.upper, c.lower, p, ok, c.want)
		}
	}
	var out, errw bytes.Buffer
	if rc := MainWithVerbs(nil, nil, &out, &errw, nil); rc != 2 {
		t.Fatalf("empty args rc=%d", rc)
	}
	hello := map[string]Verb{"hello": func(args []string, _ io.Reader, out, _ io.Writer) int {
		_, _ = io.WriteString(out, strings.Join(args, ","))
		return 0
	}}
	if rc := MainWithVerbs([]string{"hello", "a", "b"}, nil, &out, &errw, hello); rc != 0 || out.String() != "a,b" {
		t.Fatalf("extra verb rc=%d out=%q", rc, out.String())
	}
	func() { // the duplicate-verb panic must not unwind past the rest of the test
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("duplicate verb did not panic")
			}
		}()
		noop := func([]string, io.Reader, io.Writer, io.Writer) int { return 0 }
		MainWithVerbs([]string{"route-hold"}, nil, io.Discard, io.Discard, map[string]Verb{"route-hold": noop})
	}()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if IsTerminal(int(r.Fd())) {
		t.Fatal("pipe reported as terminal")
	}
}

func TestProfileHelpersAndSharedDaemon(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	good := filepath.Join(state, "good.conf")
	write(good, "type=apikey\napi_key=k\n")
	write(filepath.Join(state, "bad name.conf"), "type=apikey\n")
	if err := os.Symlink(good, filepath.Join(state, "sym.conf")); err != nil {
		t.Fatal(err)
	}
	confs := ValidConfs(state) // the spaced name and the symlink are not valid confs
	if len(confs) != 1 || confs[0] != good {
		t.Fatalf("ValidConfs = %v, want [%s]", confs, good)
	}
	if typ, env, err := ProfileEnv(state, profiles, "good", nil); err != nil || typ != "apikey" || len(env) == 0 {
		t.Fatalf("ProfileEnv good = %q, %d, %v", typ, len(env), err)
	}
	if _, _, err := ProfileEnv(state, profiles, "missing", nil); err == nil {
		t.Fatal("ProfileEnv missing succeeded")
	}
	if runtime.GOOS == "darwin" { // ReadSigninCredentials delegates to readKeychain here, to a file elsewhere
		got, err := ReadSigninCredentials(dir, func(svc, acct string) ([]byte, error) { return []byte(svc + ":" + acct), nil })
		if err != nil || !strings.HasPrefix(string(got), "Claude Code-credentials-") {
			t.Fatalf("ReadSigninCredentials darwin = %q %v", string(got), err)
		}
	}
	authDir := filepath.Join(dir, "auth") // AuthJSONFiles walks 3 levels including dot files
	deep := filepath.Join(authDir, "a", "b")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(authDir, "top.json"), "{}")
	write(filepath.Join(deep, ".dot.json"), "{}")
	if files := AuthJSONFiles(authDir); len(files) != 2 {
		t.Fatalf("AuthJSONFiles = %v, want 2", files)
	}
	d := SharedDaemon{State: filepath.Join(dir, "daemon")} // Acquire / WriteRecord / ReadRecord / SameFile / ArgvOf / LockInstanceUsers
	mu, users, held, err := d.Acquire(context.Background(), true)
	if err != nil || held || mu == nil || users == nil {
		t.Fatalf("Acquire = %v %v %v %v", mu, users, held, err)
	}
	if err := d.WriteRecord("1234", "8080"); err != nil {
		t.Fatal(err)
	}
	if rec, err := d.ReadRecord(); err != nil || rec != "1234 8080" {
		t.Fatalf("ReadRecord = %q %v", rec, err)
	}
	if !SameFile(users, d.UsersPath()) || SameFile(nil, d.UsersPath()) || SameFile(users, "") {
		t.Fatal("SameFile mismatch")
	}
	mu.Close()
	users.Close()
	if f := LockInstanceUsers(t.Context(), filepath.Join(dir, "inst.users")); f == nil {
		t.Fatal("LockInstanceUsers returned nil for existing dir")
	} else {
		f.Close()
	}
	if f := LockInstanceUsers(t.Context(), filepath.Join(dir, "no-such-dir", "x")); f != nil {
		f.Close()
		t.Fatal("LockInstanceUsers accepted missing dir")
	}
	if argv, ok := ArgvOf(os.Getpid()); !ok || len(argv) == 0 {
		t.Fatalf("ArgvOf(self) = %v, %v", argv, ok)
	}
}

func TestTranscriptMainRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	body := strings.Join([]string{
		`{"type":"assistant","keep":true}`,
		`{"type":"assistant","isSidechain":true,"keep":true}`,
		`{"type":"assistant","keep":false}`,
		`{not-json`,
		`{"type":"user","keep":true,"pad":"` + strings.Repeat("x", 70<<10) + `"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, ok := OpenTranscript(path)
	if !ok {
		t.Fatal("OpenTranscript failed")
	}
	defer tr.Close()
	got := 0
	for rec, err := range tr.MainRecords(func(b []byte) bool { return strings.Contains(string(b), `"keep":true`) }) {
		if err != nil || rec.Obj == nil {
			t.Fatalf("MainRecords err=%v rec=%v", err, rec)
		}
		got++
	}
	if got != 2 {
		t.Fatalf("MainRecords count = %d, want 2", got)
	}
	for _, bad := range []string{"\xff\n", "[]\n"} {
		bp := filepath.Join(t.TempDir(), "bad.jsonl")
		if err := os.WriteFile(bp, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		bt, ok := OpenTranscript(bp)
		if !ok {
			t.Fatal("OpenTranscript bad failed")
		}
		sawErr := false
		for _, err := range bt.MainRecords(func([]byte) bool { return true }) {
			if err != nil {
				sawErr = true
			}
		}
		bt.Close()
		if !sawErr {
			t.Fatalf("MainRecords(%q) expected error", bad)
		}
	}
}
