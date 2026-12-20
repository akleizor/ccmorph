//go:build linux

package cli

import (
	"os"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"unsafe"
)

// openPTY opens a fresh Linux pty pair: the master writes terminal input, the
// slave is the key reader's own *os.File, so ttyGone sees a real terminal.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx: %v", err)
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		m.Close()
		t.Skipf("unlockpt: %v", errno)
	}
	var n uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); errno != 0 {
		m.Close()
		t.Skipf("ptsnumber: %v", errno)
	}
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		t.Fatalf("open slave pty: %v", err)
	}
	return m, s
}

// ptyReadable reports whether the slave has input waiting for its reader.
func ptyReadable(f *os.File) bool {
	fd := int(f.Fd())
	var set syscall.FdSet
	set.Bits[fd/64] |= int64(1) << (uint(fd) % 64)
	tv := syscall.Timeval{}
	n, err := syscall.Select(fd+1, &set, nil, nil, &tv)
	return err == nil && n > 0
}

// A terminal that closes after Esc is read, while the menu is waiting for the
// rest of the escape sequence, is input-ended and never the bare Esc cancel.
func TestNumberedKeysInputEndedWhenTerminalLostDuringEscape(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"Esc lookahead", "\x1b"},
		{"escape tail", "\x1b["},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := openPTY(t)
			defer slave.Close()
			origRaw := rawTTY
			restore, err := origRaw(slave)
			if err != nil {
				master.Close()
				t.Fatalf("rawTTY: %v", err)
			}
			defer restore()
			// Give the closing goroutine room to close the master before the
			// raw read would time out; a close wakes the read at once.
			term, err := ioctlTermios(int(slave.Fd()))
			if err != nil {
				master.Close()
				t.Fatalf("ioctlTermios: %v", err)
			}
			term.Cc[syscall.VTIME] = 2
			if err := setTermios(int(slave.Fd()), &term); err != nil {
				master.Close()
				t.Fatalf("setTermios: %v", err)
			}
			oldRaw, oldRead, oldNotify := rawTTY, readKeys, notifySignals
			rawTTY = func(*os.File) (func(), error) { return func() {}, nil }
			notifySignals = func(chan<- os.Signal, ...os.Signal) {}
			readKeys = func() *keys { return &keys{in: slave} }
			t.Cleanup(func() { rawTTY, readKeys, notifySignals = oldRaw, oldRead, oldNotify })
			if _, err := master.Write([]byte(tc.input)); err != nil {
				master.Close()
				t.Fatalf("write pty: %v", err)
			}
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				for ptyReadable(slave) {
					runtime.Gosched()
				}
				master.Close()
			}()
			var value string
			var rc int
			var ok bool
			captureStderr(t, func() {
				value, rc, ok = themeFor(2).numberedKeys("Provider", []string{"custom"}, "labels", true)
			})
			<-closed
			if !ok || value != "" || rc != uiInputEnded {
				t.Fatalf("numberedKeys = %q, %d, %v; want %q, %d, true", value, rc, ok, "", uiInputEnded)
			}
		})
	}
}
