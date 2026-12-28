package util

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type psRow struct {
	ppid  int
	comm  string
	args  string
	start time.Time // when the process started; zero when the table cannot tell
}

// sysctlTable is sysctlProcessTable. A variable so a test can reach the ps
// fallback on darwin, where the kernel's read never fails and no PATH double
// reaches it.
var sysctlTable = sysctlProcessTable

// processTableWithStart is processTable including process start times on the ps
// fallback path, for callers (GCStale) that verify PID reuse against start time.
func processTableWithStart() map[int]psRow {
	return processTableOpts(context.Background(), true)
}

// processTableWithin is processTable with the ps fallback bounded by ctx: a
// caller that has given up on the read leaves no ps of its own running.
func processTableWithin(ctx context.Context) map[int]psRow {
	return processTableOpts(ctx, false)
}

func processTableOpts(ctx context.Context, needStart bool) map[int]psRow {
	if t, ok := sysctlTable(); ok {
		return t
	}
	return psProcessTable(ctx, needStart)
}

// WalkProcessTable reads the process table once under ctx (sysctl on darwin,
// psOutput fallback elsewhere) and invokes fn for each entry. Returns false
// when the process table could not be read.
func WalkProcessTable(ctx context.Context, fn func(pid, ppid int, comm, args string)) bool {
	t := processTableWithin(ctx)
	if t == nil {
		return false
	}
	for pid, r := range t {
		fn(pid, r.ppid, r.comm, r.args)
	}
	return true
}

// psPipeGrace is how long a ps pass may keep its output pipe after the pass
// itself has exited: a subprocess that inherited the pipe must not hold the
// read to its own end (#449). The pass exits with the kernel's table, so the
// flush the grace pays for is the pipe's own.
const psPipeGrace = 100 * time.Millisecond

// psOutput is one ps pass under ctx and the only reader of ps output in the
// codebase: it runs `ps args...` with WaitDelay closing the pass's pipe at
// psPipeGrace, and hands back what the pass flushed plus whether it paid the
// grace. A pass that exits 0 while a process it started still holds the pipe
// reports ErrWaitDelay — but it had already written its whole table before
// exiting, the grace is the pipe's own (#449) — so the flushed output comes
// back with graced=true and no error. Discarding it makes a consumer act on
// nothing, which is the miss #1072 fixes; each consumer keeps its own verdict
// on graced (hop and a nested launch use the flushed rows; GCStale's scan
// keeps #1064's cannot-tell). A pass that exits non-zero is a failed read
// either way: exec reports the ExitError, which wins over the grace, so err
// says so and graced is false. env nil inherits the environment; the lstart
// pass pins LC_ALL for its one date layout.
func psOutput(ctx context.Context, env []string, args ...string) (raw []byte, graced bool, err error) {
	// -ww asks for unlimited width. ps otherwise truncates its command column
	// to COLUMNS, which a terminal — or a caller that exports a width, like the
	// pytest host's workers — hands this child; a long exec path would then cut
	// off before the words doctor and hop match.
	cmd := exec.CommandContext(ctx, "ps", append([]string{"-ww"}, args...)...)
	cmd.WaitDelay = psPipeGrace
	if env != nil {
		cmd.Env = env
	}
	raw, err = cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		return raw, true, nil
	}
	return raw, false, err
}

// resolvePSCommand replaces ps's bracketed [comm] placeholder, printed when a
// live process's cmdline read empty during exec, with the kernel's argv when it
// is readable. A kernel thread or zombie keeps the placeholder, and an ordinary
// command line is returned unchanged.
func resolvePSCommand(pid int, args string) string {
	if !strings.HasPrefix(args, "[") || !strings.HasSuffix(args, "]") {
		return args
	}
	if argv, ok := argvOf(pid); ok {
		if joined := strings.Join(argv, " "); joined != "" {
			return joined
		}
	}
	return args
}

// psProcessTable is processTable through ps. Start times are read only when
// needStart is set so hop, session ancestry, and adapter-liveness checks do not
// pay a third ps invocation whose output they never read; a ps without lstart
// then costs the times and not the rows hop needs, and a line that does not
// parse leaves its row at the cannot-tell zero. Every pass runs under ctx, so a
// stalled ps is killed with the caller's deadline rather than outliving the read.
func psProcessTable(ctx context.Context, needStart bool) map[int]psRow {
	// The skeleton pass answers from a graced flush too (#1072): the pass
	// exited 0 with its whole table written, so hop and a nested launch act
	// on the rows it named, not on a discard that reads as "no such process".
	raw, _, err := psOutput(ctx, nil, "-axo", "pid=,ppid=,comm=")
	if err != nil {
		return nil
	}
	rows := map[int]psRow{}
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		if e1 == nil && e2 == nil {
			rows[pid] = psRow{ppid: ppid, comm: strings.Join(f[2:], " ")}
		}
	}
	// argv and start times are enrichment: a pass that fails or pays the
	// grace degrades as it did before #1072 — rows keep the cannot-tell empty
	// args and zero start, which their readers already treat as unknown —
	// while the skeleton the read already made stands.
	if raw, graced, err := psOutput(ctx, nil, "-axo", "pid=,command="); err == nil && !graced {
		for _, l := range strings.Split(string(raw), "\n") {
			l = strings.TrimSpace(l)
			p, rest, _ := strings.Cut(l, " ")
			if pid, err := strconv.Atoi(p); err == nil {
				r := rows[pid]
				r.args = resolvePSCommand(pid, strings.TrimSpace(rest))
				rows[pid] = r
			}
		}
	}
	if !needStart {
		return rows
	}
	readPSStartTimes(ctx, rows)
	return rows
}

func readPSStartTimes(ctx context.Context, rows map[int]psRow) {
	// lstart is "Mon Jan _2 15:04:05 2006" in the locale's words, so the read
	// pins LC_ALL and the fields are joined back for the one layout parsed. A
	// ps that lacks lstart prints an error and exits non-zero: no times.
	if raw, graced, err := psOutput(ctx, append(os.Environ(), "LC_ALL=C"), "-axo", "pid=,lstart="); err == nil && !graced {
		for _, l := range strings.Split(string(raw), "\n") {
			f := strings.Fields(l)
			if len(f) < 6 {
				continue
			}
			pid, err := strconv.Atoi(f[0])
			if err != nil {
				continue
			}
			start, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(f[1:6], " "), time.Local)
			if err != nil {
				continue
			}
			if r, ok := rows[pid]; ok {
				r.start = start
				rows[pid] = r
			}
		}
	}
}

// launcherComm is the core binary's name in libexec/; isLauncherComm matches
// both the public `ccmorph` command name and `ccmorph-core`.
const launcherComm = "ccmorph-core"

func isLauncherComm(base string) bool {
	return base == launcherComm || base == "ccmorph"
}

// IsLauncherComm reports whether base names the core launcher binary.
func IsLauncherComm(base string) bool { return isLauncherComm(base) }
