package agentproxy

import (
	"fmt"
	"io"
	"strconv"
)

// The one Remote Control helper still spelled as a `ccmorph-core util` verb:
// rc-proc-started reports a process start to the detached POSIX sh route
// watcher. It wraps ProcStarted, so the start rule keeps its one home here.
//
// RCVerbs is the table cmd/ccmorph-core merges into `util`'s: util cannot
// import agentproxy (util sits below agentproxy), so the verb is registered where
// both are already in scope, and the rule stays in its one package.
func RCVerbs() map[string]func(args []string, in io.Reader, out, errw io.Writer) int {
	return map[string]func(args []string, in io.Reader, out, errw io.Writer) int{
		"rc-proc-started": rcProcStarted,
	}
}

// rcProcStarted prints the start of the process at pid, or exits 1 when no
// process holds the pid and when this OS has no exact start to read. The two
// cases are one answer on purpose: every caller of the route watcher reads an
// exit of 1 as "nothing here I can name", and neither may be taken for a start.
func rcProcStarted(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-proc-started <pid>")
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
