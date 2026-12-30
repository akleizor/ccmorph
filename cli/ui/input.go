package ui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"github.com/akleizor/ccmorph/util/proc"
)

const InputEnded = 3

func InputClosed(rc int) bool { return rc == InputEnded || rc == 129 }

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if err != 0 {
		return err
	}
	return nil
}

func ioctlTermios(fd int) (t syscall.Termios, err error) {
	err = ioctl(fd, getTermios, unsafe.Pointer(&t))
	return
}
func setTermios(fd int, t *syscall.Termios) error { return ioctl(fd, putTermios, unsafe.Pointer(t)) }
func WindowSize(fd int) (int, int) {
	var w struct{ rows, cols, x, y uint16 }
	_ = ioctl(fd, syscall.TIOCGWINSZ, unsafe.Pointer(&w))
	return int(w.rows), int(w.cols)
}
func ForegroundPgrp(fd int) (pg int32, err error) {
	err = ioctl(fd, syscall.TIOCGPGRP, unsafe.Pointer(&pg))
	return
}
func SetForegroundPgrp(fd int, pgid int32) error {
	return ioctl(fd, syscall.TIOCSPGRP, unsafe.Pointer(&pgid))
}
func isTTY(fd int) bool { _, err := ioctlTermios(fd); return err == nil }

func pollHangup(fd int) bool {
	p := struct {
		fd            int32
		events, ready int16
	}{int32(fd), 1, 0}
	for {
		err := pollOnce(unsafe.Pointer(&p))
		if err != syscall.EINTR {
			return err == 0 && p.ready&(8|16|32) != 0 // POLLERR, POLLHUP, POLLNVAL
		}
	}
}
func ttyGone(f *os.File) bool {
	fd := int(f.Fd())
	if !pollHangup(fd) {
		return false
	}
	_, err := ioctlTermios(fd)
	return err == nil || err == syscall.EIO
}

func rawTTY(f *os.File) (func(), error) {
	fd := int(f.Fd())
	old, err := ioctlTermios(fd)
	if err != nil {
		return nil, err
	}
	raw := old
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 0, 1
	return func() { _ = setTermios(fd, &old) }, setTermios(fd, &raw)
}

const (
	up = -1 - iota
	down
	home
	end
	unknown
	resize
)

type keys struct {
	in    *os.File
	winch <-chan os.Signal
}

func readKeys() *keys { return &keys{in: os.Stdin} }

// VTIME lets us check signals without a competing reader. A PTY idle tick is EOF, but not a hangup.
func (k *keys) read(sigs <-chan os.Signal, once bool) (int, int) {
	var b [1]byte
	var winch <-chan os.Signal
	if !once {
		winch = k.winch
	}
	for {
		select {
		case sig := <-sigs:
			return 0, 128 + int(sig.(syscall.Signal))
		case <-winch:
			return resize, 0
		default:
		}
		if n, err := k.in.Read(b[:]); n > 0 {
			return int(b[0]), 0
		} else if err != nil && (err != io.EOF || pollHangup(int(k.in.Fd()))) {
			return 0, InputEnded
		}
		if once {
			return 27, 0
		}
	}
}

func (k *keys) next(sigs <-chan os.Signal) (int, int) {
	c, rc := k.read(sigs, false)
	if c != 27 || rc != 0 {
		return c, rc
	}
	c, rc = k.read(sigs, true)
	if rc != 0 || c != '[' && c != 'O' {
		return 27, rc
	}
	var tail []byte
	for len(tail) < 16 {
		c, rc = k.read(sigs, true)
		if rc != 0 {
			return 27, rc
		}
		if c == 27 {
			if len(tail) > 0 {
				return unknown, 0
			}
			return 27, 0
		}
		tail = append(tail, byte(c))
		if c >= 0x40 && c <= 0x7e {
			break
		}
	}
	switch string(tail) {
	case "A":
		return up, 0
	case "B":
		return down, 0
	case "H", "1~", "7~":
		return home, 0
	case "F", "4~", "8~":
		return end, 0
	}
	return unknown, 0
}

func edit(value []byte, key int) []byte {
	switch {
	case key == 127 || key == 8:
		_, n := utf8.DecodeLastRune(value)
		return value[:len(value)-n]
	case key == 21:
		return nil
	case key == 23:
		rest := bytes.TrimRight(value, " \t")
		return rest[:bytes.LastIndexAny(rest, " \t")+1]
	case key >= 32:
		return append(value, byte(key))
	}
	return value
}

func readKeyLine(k *keys, sigs <-chan os.Signal, hidden bool, w *os.File, confirm ...bool) (string, int) {
	var value []byte
	for {
		key, rc := k.next(sigs)
		if rc != 0 {
			return string(value), rc
		}
		switch key {
		case '\r', '\n':
			return string(value), 0
		case 3, 4, 27:
			return string(value), 1
		}
		next := edit(value, key)
		if len(confirm) > 0 && confirm[0] {
			switch key {
			case down:
				next = []byte("y")
			case up:
				next = nil
			}
		}
		if !hidden && !bytes.Equal(value, next) {
			cp := 0
			for cp < len(value) && cp < len(next) && value[cp] == next[cp] {
				cp++
			}
			if cp < len(value) {
				fmt.Fprint(w, strings.Repeat("\b \b", Cells(string(value[cp:]))))
			}
			if cp < len(next) {
				w.Write(next[cp:])
			}
		}
		value = next
	}
}

func Input(prompt string, hidden bool) (string, int) { return InputShown(prompt, hidden, nil) }
func InputShown(prompt string, hidden bool, shown func(string) string) (string, int) {
	return input(prompt, hidden, shown, false)
}
func input(prompt string, hidden bool, shown func(string) string, confirm bool) (string, int) {
	if !isTTY(int(os.Stdin.Fd())) {
		if ttyGone(os.Stdin) {
			cancelled()
			return "", InputEnded
		}
		fmt.Fprint(os.Stderr, prompt)
		var line []byte
		var b [1]byte
		for {
			n, _ := os.Stdin.Read(b[:]) // Do not consume the next prompt's answer.
			if n == 0 || b[0] == '\n' {
				if hidden || n == 0 && len(line) == 0 {
					fmt.Fprintln(os.Stderr)
				}
				if n == 0 && len(line) == 0 {
					return "", 1
				}
				return strings.TrimSuffix(string(line), "\r"), 0
			}
			line = append(line, b[0])
		}
	}
	sigs, stop := proc.WatchTermSignals()
	defer stop()
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		return "", InputEnded
	}
	const hint = "  Enter Submit · Esc Cancel"
	t := theme()
	fold := isTTY(int(os.Stderr.Fd())) && os.Getenv("TERM") != "dumb"
	fmt.Fprintf(os.Stderr, "%s\n%s\n❯ ", t.heading(prompt), t.dim(hint))
	value, rc := readKeyLine(readKeys(), sigs, hidden || shown != nil, os.Stderr, confirm)
	restore()
	fmt.Fprintln(os.Stderr)
	if fold {
		_, cols := TermSize()
		echoed := 0
		if !hidden && shown == nil {
			echoed = Cells(scrub(value))
		}
		EraseLines(lineCount(Cells(prompt)+2, cols) + lineCount(Cells(hint), cols) + lineCount(echoed+2, cols))
	}
	if rc != 0 {
		cancelled()
		return "", rc
	}
	if fold {
		if hidden || value == "" {
			fmt.Fprintln(os.Stderr, t.heading(prompt))
		} else {
			if shown != nil {
				t.receipt(prompt, shown(value))
			} else {
				t.receipt(prompt, value)
			}
		}
	}
	return value, 0
}

func lineCount(cells, cols int) int { return (max(1, cells)-1)/cols + 1 }

func Confirm(prompt string) int {
	answer, rc := input(prompt+" [y/N] ", false, nil, true)
	if rc != 0 {
		return 2
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return 0
	}
	return 1
}
