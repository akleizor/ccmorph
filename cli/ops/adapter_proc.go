package ops

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/proc"
)

// A shebang script runs under its interpreter, which puts itself at argv[0]
// and the script path at argv[1]: execIndex steps past that host to the
// command the launch really named.
var pythonName = regexp.MustCompile(`(?i)^python(?:\d+(?:\.\d+)*)?$`)

func execIndex(args []string) int {
	if len(args) == 0 {
		return -1
	}
	if pythonName.MatchString(filepath.Base(args[0])) {
		if len(args) > 1 {
			return 1
		}
		return -1
	}
	return 0
}

// runningAdapter is "<pid>\t<holder>:<name>,..." for the profile's running adapter,
// "" when there is none, and __UNKNOWN__ when the process table cannot be read.
// The holders are the spawned children worth checking (`ccmorph-core translator`,
// any other child) and, when no other child exists, the adapter process itself
// as "shim": the shim is served in-process, so its listener is the adapter's own.
func runningAdapter(profile string) string {
	// Bounded at a second (GH-467): the sysctl read is the kernel's own cost,
	// but the ps it falls back to makes three passes — an answer past the bound
	// is SKIP, never a hang and never a half report. The goroutine cannot be
	// joined, so the same deadline bounds the work itself (GH-515): the ps it is
	// in is killed with the context, not left running behind the answer.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan map[int]psRow, 1)
	go func() { done <- processTableWithin(ctx) }()
	select {
	case t := <-done:
		if t == nil {
			return "__UNKNOWN__"
		}
		return adapterSession(t, profile)
	case <-ctx.Done():
		return "__UNKNOWN__"
	}
}

// adapterSession is runningAdapter's answer from a table already read: the
// adapter's pid and the children worth a listener check, in the pid order the
// table itself prints.
func adapterSession(t map[int]psRow, profile string) string {
	pid := findAdapter(t, profile)
	if pid == 0 {
		return ""
	}
	return adapterChildren(t, pid, util.ArgvOf)
}

func adapterChildren(t map[int]psRow, pid int, readArgv func(int) ([]string, bool)) string {
	var children []string
	shimChild := false
	for _, cpid := range sortedPids(t) {
		if t[cpid].ppid != pid {
			continue
		}
		argv, ok := readArgv(cpid)
		if !ok {
			continue
		}
		if ci := execIndex(argv); ci >= 0 {
			base := filepath.Base(argv[ci])
			if util.IsLauncherComm(base) {
				if ci+1 < len(argv) && argv[ci+1] == "translator" {
					children = append(children, fmt.Sprintf("%d:translator", cpid))
				}
				continue
			}
			children = append(children, fmt.Sprintf("%d:%s", cpid, base))
			shimChild = true
		}
	}
	// The shim is served inside the adapter process, not spawned: with no
	// other child, the adapter's own pid is the listener doctor must be told
	// to check — the port a live session's base_url points at.
	if !shimChild {
		children = append(children, fmt.Sprintf("%d:shim", pid))
	}
	return fmt.Sprintf("%d\t%s", pid, strings.Join(children, ","))
}

// listenerOf is the first TCP listen address of a pid, __UNKNOWN__ when lsof cannot say.
func listenerOf(pid string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	raw, err := proc.RunOutput(ctx, "lsof", "-nP", "-a", "-p", pid, "-iTCP", "-sTCP:LISTEN")
	if err != nil {
		return "__UNKNOWN__"
	}
	rows := strings.Split(string(raw), "\n")
	for _, row := range rows[min(1, len(rows)):] {
		if f := strings.Fields(row); len(f) > 0 {
			return f[max(len(f)-2, 0)]
		}
	}
	return ""
}
