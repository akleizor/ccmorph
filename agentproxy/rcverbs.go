package agentproxy

import (
	"fmt"
	"io"
	"strconv"
)

// RCProcStarted prints the start of the process at pid, or exits 1 when no
// process holds the pid and when this OS has no exact start to read. The two
// cases are one answer on purpose: every caller of the route watcher reads an
// exit of 1 as "nothing here I can name", and neither may be taken for a start.
func RCProcStarted(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph --internal util rc-proc-started <pid>")
		return 2
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil {
		fmt.Fprintln(errw, "rc-proc-started: pid must be a number")
		return 2
	}
	started, ok := ProcStarted(pid)
	if !ok {
		return 1
	}
	fmt.Fprintln(out, started)
	return 0
}
