package util

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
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

// processTable is one read of the process table: pid -> parent, executable,
// and argv; sysctl on darwin, ps elsewhere or when that read fails its
// self-check. Its ps fallback skips start times (only GCStale reads them) and
// runs without a deadline: a caller that needs a deadline uses
// processTableWithin, and a caller that needs start times uses
// processTableWithStart.
func processTable() map[int]psRow { return processTableWithin(context.Background()) }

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

// psPipeGrace is how long a ps pass may keep its output pipe after the pass
// itself has exited: a subprocess that inherited the pipe must not hold the
// read to its own end (#449). The pass exits with the kernel's table, so the
// flush the grace pays for is the pipe's own.
const psPipeGrace = 100 * time.Millisecond

// psPIDKey carries a *int through ctx so a caller can learn the pid psOutput
// ran the pass as, without changing psOutput's existing contract.
type psPIDKey struct{}

func capturePSPID(ctx context.Context) (context.Context, *int) {
	pid := new(int)
	return context.WithValue(ctx, psPIDKey{}, pid), pid
}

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
	if dst, ok := ctx.Value(psPIDKey{}).(*int); ok && cmd.Process != nil {
		*dst = cmd.Process.Pid
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return raw, true, nil
	}
	return raw, false, err
}

// ProcessTableComplete is one complete read of the process table: the kernel's
// table when its self-check passes, otherwise ps bounded by ctx. Unlike
// ProcessTable, which keeps whatever rows a ps pass managed to print, it answers
// false and a nil table unless the whole read succeeded: a ps pass that exits
// non-zero, pays the pipe grace, prints no rows, or prints any malformed,
// duplicate, or incomplete row fails the read rather than letting a caller act
// on a subset.
func ProcessTableComplete(ctx context.Context) (ProcTable, bool) {
	if t, ok := sysctlTable(); ok && len(t) > 0 {
		return ProcTable(t), true
	}
	return psProcessTableComplete(ctx)
}

func psProcessTableComplete(ctx context.Context) (ProcTable, bool) {
	skeletonCtx, skeletonPID := capturePSPID(ctx)
	raw, graced, err := psOutput(skeletonCtx, nil, "-axo", "pid=,ppid=,comm=")
	if err != nil || graced {
		return nil, false
	}
	rows, ok := parsePSProcSkeleton(raw)
	if !ok || len(rows) == 0 {
		return nil, false
	}
	// The skeleton pass's own ps has exited before this function got its output
	// and can never appear in the command pass; remove that exact pid so its
	// row is not mistaken for a process left without argv.
	if *skeletonPID > 0 {
		delete(rows, *skeletonPID)
	}
	// The command pass is required here, not enrichment: a table without every
	// row's argv is incomplete for a caller deciding what a process is.
	raw, graced, err = psOutput(ctx, nil, "-axo", "pid=,command=")
	if err != nil || graced {
		return nil, false
	}
	if !applyPSProcCommands(rows, raw) {
		return nil, false
	}
	return ProcTable(rows), true
}

// psDecimal parses a non-negative decimal field ps prints, rejecting signs and
// other spellings Atoi would take.
func psDecimal(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// parsePSProcSkeleton parses one `ps -axo pid=,ppid=,comm=` output; false if
// any non-blank line lacks a decimal pid, a ppid and a comm, or repeats a pid.
// Pid 0 is the kernel task on darwin, so it is a valid row.
func parsePSProcSkeleton(raw []byte) (map[int]psRow, bool) {
	rows := map[int]psRow{}
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) < 3 {
			return nil, false
		}
		pid, ok := psDecimal(f[0])
		if !ok {
			return nil, false
		}
		ppid, ok := psDecimal(f[1])
		if !ok {
			return nil, false
		}
		if _, dup := rows[pid]; dup {
			return nil, false
		}
		rows[pid] = psRow{ppid: ppid, comm: strings.Join(f[2:], " ")}
	}
	return rows, true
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

// applyPSProcCommands sets each skeleton row's args from one
// `ps -axo pid=,command=` output; false on a non-blank line without a decimal
// pid and non-empty command, a repeated pid, or any skeleton row left without a
// command. A row for a pid the skeleton pass did not see is ignored (a process
// started between passes, or the second ps itself), so the command pass never
// adds a row without its parent and comm.
func applyPSProcCommands(rows map[int]psRow, raw []byte) bool {
	seen := map[int]bool{}
	matched := 0
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		p, rest := l, ""
		if i := strings.IndexAny(l, " \t"); i >= 0 {
			p, rest = l[:i], strings.TrimSpace(l[i+1:])
		}
		pid, ok := psDecimal(p)
		if !ok || rest == "" || seen[pid] {
			return false
		}
		seen[pid] = true
		if r, exists := rows[pid]; exists {
			r.args = resolvePSCommand(pid, rest)
			rows[pid] = r
			matched++
		}
	}
	return matched > 0 && matched == len(rows)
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
	return rows
}

var shellComm = regexp.MustCompile(`^-?(zsh|bash|sh|dash)$`)

// launcherComm is the core binary's name in libexec/; isLauncherComm matches
// both the public `ccmorph` command name and `ccmorph-core`. claude runs as its
// child (the core's claude-session execs into it), so it stands between the
// relay and Claude Code and must never be the hop's target: TERM to it is read
// as a signal this launch forwarded, which discards the queued switch.
const launcherComm = "ccmorph-core"

func isLauncherComm(base string) bool {
	return base == launcherComm || base == "ccmorph"
}

// ProcTable is one read of the process table, for a command that asks more
// than one question of the same machine: a hop asks which profile this session
// runs on and which Claude Code process to end, moments apart, and one read
// answers both. The zero value is an empty table.
type ProcTable map[int]psRow

// ProcessTable is one read of the process table.
func ProcessTable() ProcTable { return processTable() }

// HopTarget is the Claude Code process to end for a hop: the first process below
// the relay in pid's ancestry that is neither a shell nor the core launcher (the
// shells between are the relay's forwarding subshells and the one Claude Code runs
// the command in). 0 when there is none. t is the read the command already made
// for its first question.
func HopTarget(t ProcTable, relay, pid int) int {
	var chain []int
	for n := 0; pid > 1 && n < 32; n++ {
		r, ok := t[pid]
		if !ok {
			return 0
		}
		chain = append(chain, pid)
		if r.ppid == relay {
			// Nearest the relay first.
			for i := len(chain) - 1; i >= 0; i-- {
				base := filepath.Base(t[chain[i]].comm)
				if !shellComm.MatchString(base) && !isLauncherComm(base) {
					return chain[i]
				}
			}
			return 0
		}
		pid = r.ppid
	}
	return 0
}

// IsRelayChild reports whether claudePID is a live Claude Code child of relayPID
// in the process table snapshot t (matching HopTarget's ancestry rule).
func IsRelayChild(t ProcTable, relayPID, claudePID int) bool {
	if relayPID <= 0 || claudePID <= 0 {
		return false
	}
	if _, ok := t[relayPID]; !ok {
		return false
	}
	return HopTarget(t, relayPID, claudePID) == claudePID
}

// RelayAncestor finds the nearest ccmorph launcher process above claudePID in t,
// returning its PID and command line (or 0, "" when none exists).
func RelayAncestor(t ProcTable, claudePID int) (int, string) {
	r, ok := t[claudePID]
	if !ok {
		return 0, ""
	}
	pid := r.ppid
	for n := 0; pid > 1 && n < 8; n++ {
		p, ok := t[pid]
		if !ok {
			return 0, ""
		}
		if isLauncherComm(filepath.Base(p.comm)) {
			return pid, p.args
		}
		pid = p.ppid
	}
	return 0, ""
}

// underClaude says whether a Claude Code process is an ancestor of pid.
func underClaude(t map[int]psRow, pid int) bool {
	for n := 0; pid > 1 && n < 64; n++ {
		r, ok := t[pid]
		if !ok {
			return false
		}
		argv := append(strings.Fields(r.args), "", "")
		// native binary, a versioned install, an interpreted script, or npm's cli.js
		if filepath.Base(r.comm) == "claude" || filepath.Base(argv[0]) == "claude" || filepath.Base(argv[1]) == "claude" ||
			strings.Contains(r.args, "/claude/versions/") || strings.Contains(r.args, "@anthropic-ai/claude-code/") {
			return true
		}
		pid = r.ppid
	}
	return false
}

var adapterArgv = regexp.MustCompile(`ccmorph-(?:core )?adapter\s+(\S+)`)

// sessionHoldProfile is the profile of the shared adapter whose session marker
// pid is: a core route-hold spawned with --exit-on-stdin-eof on that adapter's
// users file, proved from the kernel's own record the way EndRouteHold proves a
// hold before it signals one. "" for every other process, including a route
// hold a provider route owns: it holds the bridge's users file, which is not an
// adapter's, and a hold kept for a subagent pick: its adapter is some other
// profile the session's router borrowed, never the profile the session runs on
// (#1022).
func sessionHoldProfile(pid int) string {
	users, role, ok := routeHoldUsers(pid)
	if !ok || role != holdSession {
		return ""
	}
	return adapterProfileFromUsers(users)
}

// SessionAdapter is the profile of the adapter <launcher> started, read from
// its argv in t; "" when there is none. A session
// keeps one adapter alive across passes, but `util adapter-start` exits once it is
// ready, so the adapter is reparented and its --parent-pid argument names the
// launcher where its ppid no longer can. The pid must match whole, so 10 is never
// taken for 100.
//
// A shared adapter is joined rather than started, and a joining launcher is
// parent of no adapter at all: the mark it does have is the route-hold child
// AcquireAdapter spawns on the adapter's users file, which dies with it (#1022).
// Both are read in one pass over the pids ascending, the order ps prints, so the
// answer does not depend on map iteration; an adapter in argv wins over a hold,
// as it did before shared adapters existed.
func SessionAdapter(t ProcTable, launcher int) string {
	parent := regexp.MustCompile(`(?:^|\s)--parent-pid[= ]` + strconv.Itoa(launcher) + `(?:\s|$)`)
	hold := ""
	for _, pid := range sortedPids(t) {
		r := t[pid]
		if r.ppid == launcher || parent.MatchString(r.args) {
			if m := adapterArgv.FindStringSubmatch(r.args); m != nil {
				return m[1]
			}
		}
		if hold == "" && r.ppid == launcher {
			hold = sessionHoldProfile(pid)
		}
	}
	return hold
}

// adapterProfile is the profile an adapter's argv names: the core runs
// `ccmorph-core adapter <profile>`, the older build `ccmorph-adapter <profile>`,
// either possibly behind the python host a wrapped install runs it through.
func adapterProfile(a []string) (string, bool) {
	i := execIndex(a)
	if i < 0 || i+1 >= len(a) {
		return "", false
	}
	if filepath.Base(a[i]) == "ccmorph-core" && a[i+1] == "adapter" {
		if i+2 < len(a) {
			return a[i+2], true
		}
		return "", false
	}
	if filepath.Base(a[i]) == "ccmorph-adapter" {
		return a[i+1], true
	}
	return "", false
}

// findAdapter is the pid of the adapter serving profile, 0 when there is none.
// The table's command lines are joined text — they cannot say where one
// argument ends — so the match is the kernel's argv, read per pid: the joined
// line only cuts the walk to the pids that can match. Pids ascend, the order
// ps itself prints, so the earliest match is the one the table's own order
// always gave.
func findAdapter(t map[int]psRow, profile string) int {
	for _, pid := range sortedPids(t) {
		if adapterArgv.FindString(t[pid].args) == "" {
			continue
		}
		if argv, ok := argvOf(pid); ok {
			if name, ok := adapterProfile(argv); ok && name == profile {
				return pid
			}
		}
	}
	return 0
}

// sortedPids is the table's pids ascending, the order ps itself prints them.
func sortedPids(t map[int]psRow) []int {
	pids := make([]int, 0, len(t))
	for pid := range t {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}
