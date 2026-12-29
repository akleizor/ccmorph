package agentproxy

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestRCVerbsKeepOnlyProcStarted(t *testing.T) {
	verbs := RCVerbs()
	if verbs["rc-proc-started"] == nil {
		t.Error("RCVerbs must register rc-proc-started")
	}
	delete(verbs, "rc-proc-started")
	if RCVerbs()["rc-proc-started"] == nil {
		t.Fatal("mutating a returned map changed the next registration")
	}
	for verb := range RCVerbs() {
		if verb != "rc-proc-started" {
			t.Errorf("RCVerbs registers retired verb %q", verb)
		}
	}
}

// TestRCProcStartedSaysWhetherItKnows: the route watcher reads an exit of 1 as
// "no start I can name", the one answer its caller expects when ProcStarted
// cannot read a process start.
func TestRCProcStartedSaysWhetherItKnows(t *testing.T) {
	verb := RCVerbs()["rc-proc-started"]
	if verb == nil {
		t.Fatal("RCVerbs has no rc-proc-started")
	}
	call := func(args ...string) (int, string) {
		var out, errw strings.Builder
		rc := verb(args, strings.NewReader(""), &out, &errw)
		return rc, out.String()
	}
	own := os.Getpid()
	wantOwn, ok := ProcStarted(own)
	if !ok {
		t.Fatalf("ProcStarted(%d) could not read this process start", own)
	}
	if rc, out := call(strconv.Itoa(own)); rc != 0 || out != wantOwn+"\n" {
		t.Fatalf("own pid: exit %d, out %q, want 0 %q", rc, out, wantOwn+"\n")
	}
	if rc, out := call("0"); rc != 1 || out != "" {
		t.Errorf("pid 0: exit %d, out %q; want 1 and nothing", rc, out)
	}
	for _, pid := range []string{"-5", "2147483647"} {
		if rc, out := call(pid); rc != 1 || out != "" {
			t.Errorf("rc-proc-started %s = %d %q, want 1 and no output", pid, rc, out)
		}
	}
	for _, args := range [][]string{{"not-a-number"}, {}, {"1", "2"}} {
		if rc, out := call(args...); rc != 2 || out != "" {
			t.Errorf("rc-proc-started %v = %d %q; want 2 and no output", args, rc, out)
		}
	}
}
