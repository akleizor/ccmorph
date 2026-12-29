//go:build linux

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	tiocgptn   = 0x80045430 // TIOCGPTN: read the pty slave number
	tiocsptlck = 0x40045431 // TIOCSPTLCK: unlock the pty slave
)

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(fd), "/dev/ptmx")
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), tiocsptlck, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		t.Fatalf("unlock pty: %v", errno)
	}
	var n uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), tiocgptn, uintptr(unsafe.Pointer(&n))); errno != 0 {
		master.Close()
		t.Fatalf("pty slave number: %v", errno)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatalf("open pty slave %d: %v", n, err)
	}
	return master, slave
}

// A successful prepare hook keeps the terminal input it always had: moving it
// into its own process group hands that group the foreground terminal, reads
// the caller's line, and returns the terminal to ccmorph afterwards. Without
// the foreground handoff the hook's read stops on SIGTTIN.
func TestPrepareCmdHookReadsTerminalInput(t *testing.T) { testPrepareTerminalInput(t, "") }

// The same, for a job that began in the background and is resumed by the
// shell's `fg` while the hook is already stopped on its terminal read.
func TestPrepareCmdHookReadsTerminalInputAfterFg(t *testing.T) { testPrepareTerminalInput(t, "1") }

func testPrepareTerminalInput(t *testing.T, bg string) {
	root := t.TempDir()
	work := filepath.Join(root, "state")
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(work, "started")
	answer := filepath.Join(work, "answer")

	master, slave := openPTY(t)
	defer master.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrepareCmdTerminalInputChild$", "-test.v=false")
	// HOME=home is a deliberate hand-down, so it travels with the harness
	// pipe voucher: the child's TestMain keeps the home it was given instead
	// of pinning a fresh one, and the fixture's own config paths answer.
	cmd.Env = append(os.Environ(),
		"_CCM1967_TTY_CHILD=1",
		"_CCM1967_TTY_DIR="+work,
		"_CCM1967_TTY_BG="+bg,
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"TMPDIR="+root,
	)
	vouchHome(t, cmd, home)
	cmd.Stdin = slave
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		t.Fatalf("start terminal child: %v", err)
	}
	slave.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	startedTimer := time.NewTimer(3 * time.Second)
	defer startedTimer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("child exited before hook started: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		case <-ticker.C:
		case <-startedTimer.C:
			t.Fatalf("hook never wrote its started marker\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
		}
	}
	if _, err := master.Write([]byte("tty-answer\n")); err != nil {
		t.Fatalf("write terminal input: %v", err)
	}

	waitTimer := time.NewTimer(4 * time.Second)
	defer waitTimer.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("child failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
	case <-waitTimer.C:
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		t.Fatalf("child did not finish after terminal input\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	if got, err := os.ReadFile(answer); err != nil || string(got) != "tty-answer" {
		t.Fatalf("hook read %q (%v), want %q\nstdout:\n%s\nstderr:\n%s", got, err, "tty-answer", stdout.String(), stderr.String())
	}
}

// TestPrepareCmdTerminalInputChild is the helper above's child: one `use`
// whose hook reads a line from the controlling terminal, then checks ccmorph
// got the foreground back.
func TestPrepareCmdTerminalInputChild(t *testing.T) {
	if os.Getenv("_CCM1967_TTY_CHILD") != "1" {
		t.Skip("helper child: run by TestPrepareCmdHookReadsTerminalInput")
	}
	dir := os.Getenv("_CCM1967_TTY_DIR")
	prepareTimeout = 2 * time.Second
	prepareGrace = 100 * time.Millisecond
	started := filepath.Join(dir, "started")
	answer := filepath.Join(dir, "answer")
	hook := "touch " + paths.ShellSingleQuote(started) +
		"; IFS= read -r answer; printf '%s' \"$answer\" > " + paths.ShellSingleQuote(answer)
	conf := "type=sub\nemail=a\nprepare_cmd=" + hook + "\n"
	if err := os.WriteFile(filepath.Join(dir, "tty.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isTTY(0) {
		t.Fatal("helper stdin is not a terminal")
	}
	if os.Getenv("_CCM1967_TTY_BG") == "1" {
		// Become a background job: another group takes the foreground, and
		// a stand-in for the shell's `fg` returns it once the hook waits.
		other := exec.Command("sleep", "30")
		other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
		setForegroundQuietly(0, int32(other.Process.Pid))
		if fg, _ := ui.ForegroundPgrp(0); int(fg) == syscall.Getpgrp() {
			t.Fatal("helper did not move to the background")
		}
		go func() {
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(300 * time.Millisecond)
			setForegroundQuietly(0, int32(syscall.Getpgrp()))
		}()
	}
	l := &launcher{
		dir:         dir,
		profileDirs: filepath.Join(dir, "profiles"),
		cache:       cacheState{confReads: map[string]*confMemo{}, storeReads: map[string]*storeMemo{}},
	}
	if rc := l.verbs().use([]string{"tty"}); rc != 0 {
		t.Fatalf("use returned %d", rc)
	}
	fg, err := ui.ForegroundPgrp(0)
	if err != nil || int(fg) != syscall.Getpgrp() {
		t.Fatalf("foreground pgrp after prepare = %d (%v), want restored %d", fg, err, syscall.Getpgrp())
	}
}
