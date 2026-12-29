//go:build darwin

package util

import (
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestProcImageParsesKernProcArgs2AndRejectsTruncatedBuffers(t *testing.T) {
	orig := sysctlRaw
	t.Cleanup(func() { sysctlRaw = orig })
	var gotMIB []int32
	payload := kernProcArgs2(3, "/usr/local/bin/node\x00\x00node\x00/a b/cli.js\x00\x00HOME=/x\x00")
	sysctlRaw = func(mib []int32, buf []byte) ([]byte, bool) {
		gotMIB = append([]int32(nil), mib...)
		return payload, true
	}
	exe, argv, ok := ProcImage(42)
	if !ok || exe != "/usr/local/bin/node" || !slices.Equal(argv, []string{"node", "/a b/cli.js", ""}) {
		t.Fatalf("ProcImage: got exe %q argv %q ok=%v", exe, argv, ok)
	}
	if !slices.Equal(gotMIB, []int32{1, 49, 42}) {
		t.Fatalf("kern.procargs2 MIB = %v, want [1 49 42]", gotMIB)
	}

	// No NUL after x: the third argument is unterminated. A second NUL would
	// instead terminate a valid empty third argument before the trailing x.
	payload = kernProcArgs2(3, "/usr/local/bin/node\x00\x00node\x00/a b/cli.js\x00x")
	if exe, argv, ok := ProcImage(42); ok || exe != "" || argv != nil {
		t.Fatalf("a truncated record must not answer, got %q %q ok=%v", exe, argv, ok)
	}
}

func TestSysctlProcessTableSeesAChild(t *testing.T) {
	before := time.Now()
	cmd := exec.Command("/bin/sleep", "30")
	if cmd.Start() != nil {
		t.Fatal("could not start a child")
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	tab, ok := sysctlProcessTable()
	if !ok {
		t.Fatal("the sysctl process table must be readable on darwin")
	}
	if r, ok := tab[os.Getpid()]; !ok || r.ppid != os.Getppid() {
		t.Fatalf("this process must sit under its parent, got %+v", r)
	}
	r, ok := tab[cmd.Process.Pid]
	if !ok || r.ppid != os.Getpid() || r.comm != "sleep" || r.args != "/bin/sleep 30" {
		t.Fatalf("the child must be read with its parent, comm and argv, got %+v", r)
	}
	if r.start.Before(before.Add(-time.Second)) || r.start.After(time.Now()) {
		t.Fatalf("the child must be read with the time it started, got %v, no earlier than %v", r.start, before)
	}
	if self := tab[os.Getpid()]; self.start.IsZero() || self.start.After(before) {
		t.Fatalf("this process must be read with the time it started, got %v, no later than %v", self.start, before)
	}
	mine, ok := proc.StartToken(os.Getpid())
	again, _ := proc.StartToken(os.Getpid())
	child, cok := proc.StartToken(cmd.Process.Pid)
	if !ok || !cok || mine == "" || mine != again || mine == child {
		t.Fatalf("each process must read one mark of its own, got self %q/%q, child %q", mine, again, child)
	}
	if m, ok := proc.StartToken(999999); ok {
		t.Fatalf("a pid nobody holds must read no mark, got %q", m)
	}
}
