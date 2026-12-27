//go:build !darwin

package util

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// sysctlProcessTable is the darwin reader; elsewhere the ps path is all there is.
func sysctlProcessTable() (map[int]psRow, bool) { return nil, false }

// ProcStartToken is the kernel's own mark of when pid started: this boot's id
// and the process's start in clock ticks since boot, field 22 of
// /proc/<pid>/stat. Ticks since boot are not the wall clock, so no step moves
// them, and the boot id keeps a later boot's process apart. False where there
// is no /proc, or the pid is gone.
// Exported for a caller that keeps a process's identity in a record (#926:
// the rc-hosts supervisor stamps its pid and start into hosted.json), which
// must treat false as "not this process", never as a match.
func ProcStartToken(pid int) (string, bool) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return "", false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 {
		return "", false
	}
	return strings.TrimSpace(string(boot)) + ":" + f[19], true
}

// ProcImage is pid's executable path and complete argv, from /proc/<pid>/exe
// and /proc/<pid>/cmdline. ok is false when either cannot be read completely
// (no /proc, the pid is gone, the command line is empty, is not NUL-terminated,
// or the executable link is unreadable): a caller must treat false as "not this
// process", never as a match with a partial image.
func ProcImage(pid int) (exe string, argv []string, ok bool) {
	return procImageAt("/proc", pid)
}

// procImageAt is ProcImage rooted at a proc filesystem, so a test can supply
// the files and links the kernel would expose without racing a live pid.
func procImageAt(root string, pid int) (exe string, argv []string, ok bool) {
	argv, ok = argvOfAt(root, pid)
	if !ok {
		return "", nil, false
	}
	p, err := os.Readlink(filepath.Join(root, strconv.Itoa(pid), "exe"))
	if err != nil {
		return "", nil, false
	}
	return p, argv, true
}

// parseProcCmdline splits /proc/<pid>/cmdline at its NUL boundaries. It rejects
// a record whose final argument is not NUL-terminated, keeps empty arguments
// between and after non-empty arguments, and drops only the final terminator.
func parseProcCmdline(b []byte) ([]string, bool) {
	if len(b) == 0 || b[len(b)-1] != 0 {
		return nil, false
	}
	return strings.Split(string(b[:len(b)-1]), "\x00"), true
}

// A just-exec'd process reaches /proc without its command line for a moment:
// the kernel closes the exec-status pipe Start waits on before it publishes
// the new argv, so the parent that started the pid can read the file still
// empty. Read it again over that moment, briefly, so a launch does not read a
// bridge it just started as dead and start a second.
const (
	argvOfReads = 20
	argvOfPause = time.Millisecond
)

// argvOf is pid's argv with its argument boundaries, from /proc/<pid>/cmdline,
// whose arguments are NUL-ended; false where there is no /proc, the pid is gone,
// the command line is empty, or its final argument is not terminated.
func argvOf(pid int) ([]string, bool) {
	return argvOfAt("/proc", pid)
}

func argvOfAt(root string, pid int) ([]string, bool) {
	path := filepath.Join(root, strconv.Itoa(pid), "cmdline")
	for i := 0; i < argvOfReads; i++ {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, false
		}
		if len(b) > 0 {
			return parseProcCmdline(b)
		}
		if i == argvOfReads-1 || zombieAt(root, pid) || kernelThreadAt(root, pid) {
			break
		}
		time.Sleep(argvOfPause)
	}
	return nil, false
}

// procPFKThread is PF_KTHREAD in /proc/<pid>/stat's flags field: a kernel
// thread has no command line for its whole life, so an empty cmdline needs no
// retry window.
const procPFKThread = 0x00200000

// kernelThreadAt is whether pid is a kernel thread, read from the flags field
// after the parenthesized comm in /proc/<pid>/stat.
func kernelThreadAt(root string, pid int) bool {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 7 {
		return false
	}
	flags, err := strconv.ParseUint(f[6], 10, 64)
	return err == nil && flags&procPFKThread != 0
}

// zombieAt is whether pid has exited and waits for its parent to reap it: its
// command line is empty and will not come back, so there is nothing to wait for.
func zombieAt(root string, pid int) bool {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	return i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
}
