package agentproxy

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util"
)

// The Remote Control add-on's half of the edge rules, as `ccmorph-core util
// <verb>` words. The add-on is Python on a 3.8 floor and carried its own copy
// of these rules (rc_route.py); two copies of one rule drift, and these had:
// the Python copy refused a pid of 0 or less a start and the Go one read
// macOS's kern.proc.pid for pid 0 and answered with the kernel's own mark. The
// owner of each rule is the Go code right above these wrappers — edgeName,
// safePart, procStarted, startTag, edgeServes, routeEdge, switchEdge, and util
// ProcCensus for the census — so this file adds no rule, only a line-oriented
// spelling of their answers that
// Python 3.8 reads with str.splitlines(). Precedent: #555, where the installer
// stopped re-spelling the completion scan and asked the core.
//
// Every verb prints one line, or nothing at all, and says what it means by its
// exit status, so a caller never has to tell an empty answer from a failure:
//
//	rc-edge-name                   <route on stdin>   0: the edge's file-name part
//	rc-safe-part                   <token on stdin>   0: the token as one file-name part
//	rc-proc-started <pid>                             0: the start; 1: no exact start here
//	rc-proc-census                                      0: one JSON array of {pid, ppid, start, zombie, stopped}; 1: no census
//	rc-start-tag [<started>]                          0: the start as one file-name part
//	rc-route-edge <edges dir>      <route on stdin>   0: the record, one JSON line; 1: it cannot serve
//	rc-switch-edge <edges dir>                        0: "<n>", and the record on a second line when there is one
//
// The route-taking verbs take the route on stdin, not argv: a route is any word
// a person may write into rc-hosts, and argv carries neither a NUL nor a lone
// surrogate, which the Python copy of the rule named just fine. Naming a file
// may not raise where it used to answer (#846: a route nothing could name
// escaped the supervisor's tick). The route's own bytes are passed through, so
// a name is read back exactly as it was written.
//
// RCVerbs is the table cmd/ccmorph-core merges into `util`'s: util cannot
// import agentproxy (agentproxy imports util), so the words are registered
// where both are already in scope, and the rule stays in its one package.
var RCVerbs = map[string]func(args []string, in io.Reader, out, errw io.Writer) int{
	"rc-edge-name":    rcEdgeName,
	"rc-safe-part":    rcSafePart,
	"rc-proc-started": rcProcStarted,
	"rc-proc-census":  rcProcCensus,
	"rc-start-tag":    rcStartTag,
	"rc-route-edge":   rcRouteEdge,
	"rc-switch-edge":  rcSwitchEdge,
}

// rcOperand is the one operand a naming verb takes: every byte on stdin, with
// one trailing newline removed. The caller writes the route and nothing else,
// so an empty stdin is the empty route — which has a name of its own.
func rcOperand(in io.Reader) (string, error) {
	b, err := io.ReadAll(in)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

func rcEdgeName(args []string, in io.Reader, out, errw io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-edge-name < <route>")
		return 2
	}
	route, err := rcOperand(in)
	if err != nil {
		fmt.Fprintln(errw, "rc-edge-name:", err)
		return 2
	}
	fmt.Fprintln(out, edgeName(route))
	return 0
}

func rcSafePart(args []string, in io.Reader, out, errw io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-safe-part < <token>")
		return 2
	}
	token, err := rcOperand(in)
	if err != nil {
		fmt.Fprintln(errw, "rc-safe-part:", err)
		return 2
	}
	fmt.Fprintln(out, safePart(token))
	return 0
}

// rcProcStarted prints the start of the process at pid, or exits 1 when no
// process holds the pid and when this OS has no exact start to read. The two
// cases are one answer on purpose: every caller of the add-on's proc_started
// read None as "nothing here I can name", and neither may be taken for a start.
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
	started, ok := procStarted(pid)
	if !ok {
		return 1
	}
	fmt.Fprintln(out, started)
	return 0
}

// procCensus is util.ProcCensus, a variable so a test can answer with a table
// it wrote, as util's sysctlTable and sysctlRaw are.
var procCensus = util.ProcCensus

// rcProcCensus prints the kernel's census of every process — pid, parent, the
// start in procStarted's own spelling and zombie and stopped flags, one JSON array —
// from one bounded read of the kernel's table, never a subprocess per row and
// never anyone's argv. A census that cannot be read exits 1 and prints nothing:
// the add-on reads that as "this tick knows nothing". An exit 0 with an empty
// array never happens, because the caller's next question is "is the process I
// tracked still this process", and a failed read must not answer that with
// "there was no process there at all" — missing or unread evidence is not
// proof of death.
func rcProcCensus(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-proc-census")
		return 2
	}
	rows, ok := procCensus()
	if !ok || len(rows) == 0 {
		return 1
	}
	for i := range rows {
		if rows[i].Start != "" { // "" is "no start to name": it matches nothing, and stays itself
			rows[i].Start = spellStarted(rows[i].Start)
		}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		fmt.Fprintln(errw, "rc-proc-census: the census cannot be written as JSON:", err)
		return 1
	}
	fmt.Fprintln(out, string(b))
	return 0
}

// rcStartTag takes the start on argv, or no operand at all for a start that
// could not be read ("unknown"): the Python caller passes what it holds.
func rcStartTag(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-start-tag [<started>]")
		return 2
	}
	started := ""
	if len(args) == 1 {
		started = args[0]
	}
	fmt.Fprintln(out, startTag(started))
	return 0
}

func rcRouteEdge(args []string, in io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-route-edge <edges dir> < <route>")
		return 2
	}
	route, err := rcOperand(in)
	if err != nil {
		fmt.Fprintln(errw, "rc-route-edge:", err)
		return 2
	}
	edge := routeEdge(args[0], route)
	if edge == nil {
		return 1
	}
	return printEdge(out, errw, edge)
}

// rcSwitchEdge prints how many shared edges serve on its first line, and the
// one `--switch` hands to on a second when there is exactly one and its start
// can be read. Both are answers, so both exit 0: the count is what --switch
// refuses on, and a caller that had to tell "no record" from "no answer" by
// the exit status would read a broken core as "no edges serve" and wait
// forever for one. One line means no record; two mean a record.
func rcSwitchEdge(args []string, _ io.Reader, out, errw io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(errw, "usage: ccmorph-core util rc-switch-edge <edges dir>")
		return 2
	}
	n, edge := switchEdge(args[0])
	fmt.Fprintln(out, n)
	if edge == nil {
		return 0
	}
	return printEdge(out, errw, edge)
}

// printEdge writes a record as one JSON line. A record that cannot be marshalled
// is no record: the add-on reads an exit of 1 as "this edge cannot serve", which
// is the safe answer for a record nothing can describe.
func printEdge(out, errw io.Writer, edge map[string]any) int {
	b, err := json.Marshal(edge)
	if err != nil {
		fmt.Fprintln(errw, "rc edge record cannot be written as JSON:", err)
		return 1
	}
	fmt.Fprintln(out, string(b))
	return 0
}
