package ops

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

func TestMain(m *testing.M) {
	if users := os.Getenv("CCMORPH_TEST_HOLD_USERS"); users != "" {
		os.Exit(util.MainWithVerbs([]string{"route-hold", users}, nil, os.Stdout, io.Discard, nil))
	}
	lib, err := filepath.Abs("../../lib")
	if err != nil {
		panic(err)
	}
	os.Setenv("CCMORPH_LIB_DIR", lib)
	os.Exit(m.Run())
}

func setLockWait(d time.Duration) (restore func()) {
	old := paths.LockWait
	paths.LockWait = d
	return func() { paths.LockWait = old }
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func loadObj(path string, def *ordjson.Obj) (*ordjson.Obj, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return def, nil
		}
		return nil, err
	}
	v, err := ordjson.Parse(b)
	if err != nil {
		return nil, err
	}
	o := asObj(v)
	if o == nil {
		return nil, fmt.Errorf("%s: expected JSON object", path)
	}
	return o, nil
}

func atomicJSON(path string, doc *ordjson.Obj) error {
	return paths.AtomicWrite(paths.WriteIn{
		Path: path,
		Temp: ".test.*",
		Data: ordjson.Marshal(doc, true),
		Mode: 0o600,
	})
}

func holdProc(t *testing.T, exe, users string, argv ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(exe)
	cmd.Args = argv
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS="+users)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	defer pr.Close()
	end, hasEnd := t.Deadline()
	if !hasEnd {
		end = time.Now().Add(10 * time.Minute)
	}
	if err := pr.SetReadDeadline(time.Now().Add(time.Until(end) / 2)); err != nil {
		t.Fatal(err)
	}
	one := make([]byte, 1)
	if _, err := io.ReadFull(pr, one); err != nil || one[0] != '1' {
		t.Fatalf("the hold never landed: %v %q", err, one)
	}
	return cmd
}
