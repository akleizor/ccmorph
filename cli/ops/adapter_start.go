package ops

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

// Refused is the line adapter-start prints on its stdout when the adapter
// itself refused with a complete cause-and-repair line: the launcher adds
// nothing to it, where a bare death or a timeout still gets the route checks
// (#374). The exit status stays 1 either way; only this line says "refused".
const Refused = "REFUSED"

// adapterNow and adapterTicker are the readiness loop's clock and poll, package
// vars so a test can drive the bound in virtual time: a starved host stretches
// the real gap between polls, and only a controlled clock can tell that
// starvation from an ignored bound (#895). Production keeps the real clock and
// a 200 ms poll; a test supplies a clock it sets and a channel it ticks.
var (
	adapterNow    = time.Now
	adapterTicker = func() (<-chan time.Time, func()) {
		tick := time.NewTicker(200 * time.Millisecond)
		return tick.C, tick.Stop
	}
)

// GuardedAdapter uses the usual readiness protocol but sends a validated pair
// only to a private adapter. The stop handle belongs to that exact child.
func GuardedAdapter(ctx context.Context, core, profile, model, logPath string, tb *budget.TicketBudget, errw io.Writer) (pid int, port string, stop func(), ok bool) {
	var out strings.Builder
	var child *os.Process
	var died <-chan struct{}
	code := spawnAdapterProcess(ctx, core, profile, model, []string{"--parent-pid", strconv.Itoa(os.Getpid())},
		false, logPath, &out, errw, tb, &child, &died)
	if code != 0 {
		return 0, "", nil, false
	}
	_, ready, _ := strings.Cut(out.String(), "\n")
	value := strings.TrimSpace(strings.TrimPrefix(ready, "PORT="))
	portNumber, err := strconv.Atoi(value)
	if !strings.HasPrefix(ready, "PORT=") || err != nil || portNumber < 1 || portNumber > 65535 {
		_ = child.Signal(syscall.SIGTERM)
		fmt.Fprintln(errw, "ccmorph: a guarded launch needs a private shim listener; choose a supported gateway or relaunch without the budget knobs")
		return 0, "", nil, false
	}
	return child.Pid, value, func() { stopChild(child, died) }, true
}

func stopChild(child *os.Process, died <-chan struct{}) {
	if child == nil {
		return
	}
	_ = child.Signal(syscall.SIGTERM)
	if died == nil {
		return
	}
	select {
	case <-died:
	case <-time.After(2 * time.Second):
		_ = child.Signal(syscall.SIGKILL)
		select {
		case <-died:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// AdapterFiles returns any leftover shared-adapter state files under root for
// name (from pre-daemon installs), so `rm` and `mv` remove or rename them too.
func AdapterFiles(root, name string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "."+name+".adapter.*"))
	return files
}

func startAdapterCmd(core, profile, bare string, lifetime []string, detach bool, ready, logf *os.File, tb *budget.TicketBudget) (*exec.Cmd, error) {
	argv := []string{"--internal", "adapter", profile, "--auto"}
	if bare != "" {
		argv = append(argv, "--model", bare)
	}
	argv = append(argv, lifetime...)
	cmd := exec.Command(core, argv...)
	if tb != nil {
		cmd.Env = append(budget.WithoutTicketBudget(os.Environ()), tb.AdapterEnv()...)
	}
	devnull, _ := os.Open(os.DevNull)
	if devnull != nil {
		defer devnull.Close()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, ready, logf
	if detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func readFirstLine(path string) string {
	b, _ := paths.ReadRegularFile(path)
	line, _, _ := strings.Cut(string(b), "\n")
	return line
}

func handleReadyLine(line string, pid int, out io.Writer, refuse func(string) int) (int, bool) {
	switch {
	case strings.HasPrefix(line, "PORT=") || line == "NATIVE=1":
		fmt.Fprintf(out, "PID=%d\n%s\n", pid, line)
		return 0, true
	case strings.HasPrefix(line, "EXIT="):
		return refuse(strings.TrimPrefix(line, "EXIT=")), true
	default:
		return 0, false
	}
}

func emitAdapterProgress(errw io.Writer, profile, label string, waited, said int) {
	if waited <= said {
		return
	}
	if waited == 1 {
		fmt.Fprintf(errw, "ccmorph: Starting adapter for '%s'…\n", label)
	} else if waited%5 == 0 {
		fmt.Fprintf(errw, "ccmorph: Waiting for '%s' adapter (%ds); Ctrl-C to cancel.\n", profile, waited)
	}
}

func waitAdapterReady(ctx context.Context, cmd *exec.Cmd, died <-chan struct{}, readyPath, profile, bare string, out, errw io.Writer) int {
	limit := wire.AdapterReadyLimit()
	label := profile
	if bare != "" {
		label += " (" + bare + ")"
	}
	start := adapterNow()
	tick, stopTick := adapterTicker()
	defer stopTick()
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	fail := func(msg string) int {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		fmt.Fprintln(errw, "ccmorph: "+msg)
		return 1
	}
	refuse := func(msg string) int {
		fmt.Fprintln(out, Refused)
		return fail(msg)
	}
	said := 0
	for {
		if rc, done := handleReadyLine(readFirstLine(readyPath), cmd.Process.Pid, out, refuse); done {
			return rc
		}
		select {
		case <-ctxDone:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-died:
			case <-time.After(200 * time.Millisecond):
				_ = cmd.Process.Signal(syscall.SIGKILL)
				<-died
			}
			return 1
		case <-died:
			// The last line may have landed between the read above and the exit.
			if rc, done := handleReadyLine(readFirstLine(readyPath), cmd.Process.Pid, out, refuse); done {
				return rc
			}
			return fail(fmt.Sprintf("'%s': adapter exited before readiness; session not started.", profile))
		case <-tick:
		}
		elapsed := adapterNow().Sub(start)
		waited := int(elapsed / time.Second)
		if elapsed >= limit {
			return fail(fmt.Sprintf("'%s': adapter timed out after %ds; session not started.", profile, waited))
		}
		emitAdapterProgress(errw, profile, label, waited, said)
		said = waited
	}
}

func spawnAdapterProcess(ctx context.Context, core, profile, model string, lifetime []string, detach bool, logPath string, out, errw io.Writer,
	tb *budget.TicketBudget, process **os.Process, exited *<-chan struct{}) int {
	if ctx != nil && ctx.Err() != nil {
		return 1
	}
	// The bare id is the one the adapter is asked for and the one the
	// progress line names: a trailing [1m] is ccmorph's own context-window
	// marker, an internal that a person saw in "Starting adapter for
	// 'work (claude-sonnet-5-5[1m])'" and in no other screen (#971).
	bare := modelid.TrimWindowMarker(model)
	logf, _ := paths.OpenLogOrNull(logPath)
	if logf == nil {
		return 1
	}
	defer logf.Close()
	ready, err := os.CreateTemp(os.Getenv("TMPDIR"), "ccmorph-adapter-ready.")
	if err != nil {
		return 1
	}
	defer os.Remove(ready.Name())
	defer ready.Close()
	cmd, err := startAdapterCmd(core, profile, bare, lifetime, detach, ready, logf, tb)
	if err != nil {
		fmt.Fprintf(errw, "ccmorph: '%s': adapter exited before readiness; session not started.\n", profile)
		return 1
	}
	if process != nil {
		*process = cmd.Process
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	if exited != nil {
		*exited = died
	}
	return waitAdapterReady(ctx, cmd, died, ready.Name(), profile, bare, out, errw)
}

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
// The holders are the spawned children worth checking (`ccmorph --internal translator`,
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
				if ci+2 < len(argv) && argv[ci+1] == "--internal" && argv[ci+2] == "translator" {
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
