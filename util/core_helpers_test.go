package util

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLaunchAndMainHelpers(t *testing.T) {
	t.Run("NativeBase", func(t *testing.T) {
		for _, base := range []string{"", "https://api.anthropic.com", "https://api.anthropic.com/"} {
			if !NativeBase(base) {
				t.Errorf("NativeBase(%q) = false, want true", base)
			}
		}
		if NativeBase("https://gw.example") {
			t.Error("NativeBase(gateway) = true, want false")
		}
	})

	t.Run("LoopbackProxyPort", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8123/")
		t.Setenv("https_proxy", "")
		if p, ok := LoopbackProxyPort(); !ok || p != 8123 {
			t.Fatalf("got %d, %v", p, ok)
		}
		t.Setenv("HTTPS_PROXY", "")
		t.Setenv("https_proxy", "http://127.0.0.1:9000")
		if p, ok := LoopbackProxyPort(); !ok || p != 9000 {
			t.Fatalf("lowercase got %d, %v", p, ok)
		}
		t.Setenv("https_proxy", "http://127.0.0.1:99999")
		if _, ok := LoopbackProxyPort(); ok {
			t.Fatal("port > 65535 accepted")
		}
		t.Setenv("https_proxy", "http://proxy.example:8080")
		if _, ok := LoopbackProxyPort(); ok {
			t.Fatal("non-loopback proxy accepted")
		}
	})

	t.Run("MainWithVerbs", func(t *testing.T) {
		var out, errw bytes.Buffer
		if rc := MainWithVerbs(nil, nil, &out, &errw, nil); rc != 2 {
			t.Fatalf("empty args rc=%d", rc)
		}
		extra := map[string]Verb{
			"hello": func(args []string, _ io.Reader, out, _ io.Writer) int {
				_, _ = io.WriteString(out, strings.Join(args, ","))
				return 0
			},
		}
		if rc := MainWithVerbs([]string{"hello", "a", "b"}, nil, &out, &errw, extra); rc != 0 || out.String() != "a,b" {
			t.Fatalf("extra verb rc=%d out=%q", rc, out.String())
		}
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("duplicate verb did not panic")
			}
		}()
		MainWithVerbs([]string{"route-hold"}, nil, io.Discard, io.Discard, map[string]Verb{
			"route-hold": func([]string, io.Reader, io.Writer, io.Writer) int { return 0 },
		})
	})

	t.Run("IsTerminalOnPipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if IsTerminal(int(r.Fd())) {
			t.Fatal("pipe reported as terminal")
		}
	})
}

func TestProfileHelpersAndSharedDaemon(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(state, "good.conf")
	if err := os.WriteFile(good, []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(state, "bad name.conf")
	if err := os.WriteFile(bad, []byte("type=apikey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(state, "sym.conf")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	confs := ValidConfs(state)
	if len(confs) != 1 || confs[0] != good {
		t.Fatalf("ValidConfs = %v, want [%s]", confs, good)
	}

	typ, env, err := ProfileEnv(state, profiles, "good", nil)
	if err != nil || typ != "apikey" || len(env) == 0 {
		t.Fatalf("ProfileEnv good = %q, %d, %v", typ, len(env), err)
	}
	if _, _, err := ProfileEnv(state, profiles, "missing", nil); err == nil {
		t.Fatal("ProfileEnv missing succeeded")
	}

	// ReadSigninCredentials delegates to readKeychain on darwin, file elsewhere.
	if runtime.GOOS == "darwin" {
		got, err := ReadSigninCredentials(dir, func(svc, acct string) ([]byte, error) {
			return []byte(svc + ":" + acct), nil
		})
		if err != nil || !strings.HasPrefix(string(got), "Claude Code-credentials-") {
			t.Fatalf("ReadSigninCredentials darwin = %q %v", string(got), err)
		}
	}

	// AuthJSONFiles walks 3 levels including dot files.
	authDir := filepath.Join(dir, "auth")
	deep := filepath.Join(authDir, "a", "b")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(authDir, "top.json")
	f2 := filepath.Join(deep, ".dot.json")
	_ = os.WriteFile(f1, []byte("{}"), 0o600)
	_ = os.WriteFile(f2, []byte("{}"), 0o600)
	if files := AuthJSONFiles(authDir); len(files) != 2 {
		t.Fatalf("AuthJSONFiles = %v, want 2", files)
	}

	// SharedDaemon Acquire / WriteRecord / ReadRecord / SameFile / ArgvOf / LockInstanceUsers.
	d := SharedDaemon{State: filepath.Join(dir, "daemon")}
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
	if f := LockInstanceUsers(dir, filepath.Join(dir, "inst.users")); f == nil {
		t.Fatal("LockInstanceUsers returned nil for existing dir")
	} else {
		f.Close()
	}
	if f := LockInstanceUsers(filepath.Join(dir, "no-such-dir"), filepath.Join(dir, "no-such-dir", "x")); f != nil {
		f.Close()
		t.Fatal("LockInstanceUsers accepted missing dir")
	}
	if argv, ok := ArgvOf(os.Getpid()); !ok || len(argv) == 0 {
		t.Fatalf("ArgvOf(self) = %v, %v", argv, ok)
	}
}
