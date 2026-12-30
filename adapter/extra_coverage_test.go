package adapter

import (
	"os"
	"strconv"
	"testing"

	pidstate "github.com/akleizor/ccmorph/util/proc"
)

func TestAdapterRejectsReusedParentPID(t *testing.T) {
	pid := os.Getpid()
	start, ok := pidstate.StartToken(pid)
	if !ok || start == "" {
		t.Fatal("own PID has no start token")
	}
	a, code := parseArgs([]string{"profile", "--parent-pid", strconv.Itoa(pid)})
	if code != 0 || a == nil || a.parentStart != start {
		t.Fatalf("parseArgs parentStart = (%+v, %d), want %q", a, code, start)
	}
	a.checkParent(func(int) { t.Error("adapter stopped with original parent alive") })
	a.parentStart += "-stale"
	got := -1
	a.checkParent(func(c int) { got = c })
	if got != 0 {
		t.Fatalf("shutdown code = %d, want 0", got)
	}
}
