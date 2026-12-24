package adapter

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/quirks"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

// logf writes the adapter's one stderr line format.
func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "ccmorph-adapter: %s\n", fmt.Sprintf(format, a...))
}

// Exit paths all go through exit so the cleanups (rendered state, restored
// config) run on every one of them, like the Python atexit handlers. Only the
// first caller exits; a concurrent one (a signal racing the supervisor) waits
// for the process to end.
var (
	exitMu   sync.Mutex
	cleanups []func()
	exiting  atomic.Bool
	exitFn   = os.Exit // swapped by unit tests
)

func atExit(fn func()) {
	exitMu.Lock()
	defer exitMu.Unlock()
	cleanups = append(cleanups, fn)
}

func exit(code int) {
	if !exiting.CompareAndSwap(false, true) {
		select {}
	}
	exitMu.Lock()
	fns := cleanups
	cleanups = nil
	exitMu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
	exitFn(code)
}

func die(format string, a ...any) {
	logf(format, a...)
	exit(1)
}

// abortAfter bounds selected-model classification; it runs serially so cleanup
// can unwind. The returned func disarms it.
func abortAfter(d time.Duration, message string) func() {
	t := time.AfterFunc(d, func() {
		logf("%s", message)
		exit(1)
	})
	return func() { t.Stop() }
}

func freePort() (int, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// loopbackListenerExists is true when something would answer a connection to
// this endpoint. A bind-table probe cannot ask that question (macOS lets a
// specific bind succeed right over a wildcard listener); connecting does.
func loopbackListenerExists(port int) bool {
	c, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), time.Second)
	if err == nil {
		c.Close()
		return true
	}
	// Refused means nothing listens; anything else (a timeout cannot really
	// happen on loopback) counts the port as taken -- fail safe for a credential
	// endpoint.
	return !strings.Contains(err.Error(), "refused")
}

// reservePort holds a fixed port from validation until the shim takes it over.
// The whole startup runs between validating --port and the shim's bind; held,
// the worst case is the sub-second gap between release and the shim's bind.
// SO_REUSEADDR so a restart right after a stop is not refused over TIME_WAIT,
// and a bound socket still blocks every other binder.
func reservePort(port int) (int, error) {
	if loopbackListenerExists(port) {
		return -1, fmt.Errorf("something is already serving on 127.0.0.1:%d", port)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	syscall.CloseOnExec(fd)
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

var controlChars = regexp.MustCompile(`[\x00-\x1f\x7f]`)

// readInboundToken reads the inbound credential of a long-lived endpoint from a
// 0600 file. Everything is judged through the one O_NOFOLLOW fd, so there is no
// window between the check and the read. The token is a credential: every
// message names the path, never the content.
func readInboundToken(path string) string {
	refuse := func(why string) { die("inbound token file %s: %s", path, why) }
	// O_NONBLOCK so a FIFO cannot hold the open forever; a symlink dies with ELOOP
	// before any content is read.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		refuse(fmt.Sprintf("cannot be read (%s)", err.(syscall.Errno).Error()))
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		refuse(fmt.Sprintf("cannot be read (%s)", err.(syscall.Errno).Error()))
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		refuse("is not a regular file")
	}
	if st.Mode&0o777 != 0o600 {
		refuse(fmt.Sprintf("must have mode 0600 (has %04o)", st.Mode&0o777))
	}
	if int(st.Uid) != os.Getuid() {
		refuse("is not owned by you")
	}
	// Bounded: no real credential is pages long.
	var data []byte
	buf := make([]byte, 4096)
	for {
		n, err := syscall.Read(fd, buf)
		if n <= 0 || err != nil {
			break
		}
		data = append(data, buf[:n]...)
		if len(data) > 4096 {
			refuse("holds more than 4096 characters")
		}
	}
	if !utf8.Valid(data) {
		refuse("is not valid utf-8")
	}
	token := strings.TrimSpace(string(data))
	if utf8.RuneCountInString(token) < 32 {
		refuse("holds fewer than 32 characters")
	}
	// The token travels as an HTTP header value; a control character in it cannot
	// be sent, so it would surface much later as a readiness timeout.
	if controlChars.MatchString(token) {
		refuse("holds control characters")
	}
	return token
}

// proc is a child process, or (cmd nil) the shim served inside this process, with
// its exit observable from several goroutines.
type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	stop func() // in-process only: ends the server
	out  *util.CmdPipes
}

func start(cmd *exec.Cmd) (*proc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

// startWithOutput runs cmd with stdout/stderr through util.StartCommand's own
// pipes rather than os/exec's copy goroutines. cmd.Wait then returns when the
// direct child exits, even if a descendant inherited the pipe's write end; the
// bounded drain that follows never gates p.done.
func startWithOutput(cmd *exec.Cmd, stdout, stderr io.Writer) (*proc, error) {
	pipes, err := util.StartCommand(cmd, stdout, stderr)
	if err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, done: make(chan struct{}), out: pipes}
	go func() {
		cmd.Wait()
		close(p.done)
		pipes.Drain(util.CmdPipeDrainGrace)
	}()
	return p, nil
}

// drainOutput waits (bounded) for output drainers to finish after a child exit.
func (p *proc) drainOutput() {
	if p != nil {
		p.out.Drain(util.CmdPipeDrainGrace)
	}
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *proc) code() int {
	if p.cmd == nil {
		return 1 // a server that stopped serving on its own is a failure
	}
	return p.cmd.ProcessState.ExitCode()
}

func (p *proc) terminate() {
	if p.cmd == nil {
		p.stop()
		return
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
}

func (p *proc) kill() {
	if p.cmd == nil {
		p.stop()
		return
	}
	p.cmd.Process.Kill()
}

// stopGrace is each process's own SIGTERM-to-SIGKILL budget.
var stopGrace = 10 * time.Second

// stopProcesses terminates every live process and gives each its OWN grace
// budget: a shared deadline let an early process that ignores SIGTERM consume
// the whole window, so a later one was SIGKILLed with zero grace mid-token-refresh.
// The waits overlap in wall-clock because all were already terminated.
func stopProcesses(procs ...*proc) {
	var live []*proc
	for _, p := range procs {
		if p != nil && !p.exited() {
			live = append(live, p)
			p.terminate()
		}
	}
	var survivors []*proc
	for _, p := range live {
		select {
		case <-p.done:
		case <-time.After(stopGrace):
			survivors = append(survivors, p)
		}
	}
	for _, p := range survivors {
		p.kill()
	}
	for _, p := range survivors {
		<-p.done
	}
}

// tether starts a separate tiny process that outlives a SIGKILLed adapter: the
// adapter's own handlers cannot run then, and macOS has no parent-death signal,
// so its children were reparented to launchd and served an empty port forever
// (40 translator+shim pairs found leaked on 2026-10-02). Once the adapter is
// gone the tether stops every child with the same TERM-then-KILL grace and
// removes the state directory holding the credential.
// One tether watches every child of its adapter (#29): the first call starts it
// with the state dir, and every call hands it one more child pid on its stdin,
// so a translator plus a profile's hooks shim still cost one process, not two.
var tether = tetherImpl

var (
	tetherMu sync.Mutex
	tetherIn *os.File // the running tether's stdin, nil until the first child
)

func tetherImpl(exe string, child *proc, state string) {
	_ = watchChild(exe, child.cmd.Process.Pid, state)
}

// WatchChild gives a bridge the same parent-death protection as an adapter.
func WatchChild(pid int) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return watchChild(exe, pid, "")
}

func watchChild(exe string, pid int, state string) error {
	tetherMu.Lock()
	defer tetherMu.Unlock()
	if tetherIn == nil {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, "tether", strconv.Itoa(os.Getpid()), state)
		cmd.Stdin = r
		// Its own session, so the hangup that ends a tmux session cannot take the
		// tether down before the adapter's SIGHUP handler has stopped the child.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		err = cmd.Start()
		r.Close()
		if err != nil {
			w.Close()
			return err
		}
		go cmd.Wait()
		tetherIn = w
	}
	// The pipe is close-on-exec, so no child inherits it: it reaches EOF only
	// when the adapter itself goes.
	_, err := fmt.Fprintf(tetherIn, "%d\n", pid)
	return err
}

// shimArgv is the command line of a shim run as its own executable.
func shimArgv(o shim.Options) []string {
	args := []string{strconv.Itoa(o.Port), o.Target}
	for flag, on := range map[string]bool{"--preserve-tool-ids": o.PreserveIDs, "--random-device-id": o.RandomDeviceID,
		"--retry-transport": o.RetryTransport} {
		if on {
			args = append(args, flag)
		}
	}
	return args
}

// shimGetenv is the shim's view of its settings: the values the adapter hands
// it first, then the process environment for the knobs that configure the shim
// rather than a profile's route. CCMORPH_UPSTREAM_PROXY is the profile conf's
// alone (GH-773): a spelling the launcher's shell exported must not steer the
// shim while the probes and the translator read the profile conf and ignore
// it -- the split GH-580 ended, mirrored.
func shimGetenv(env map[string]string) func(string) string {
	return func(k string) string {
		if util.IsTicketBudgetEnv(k) {
			return ""
		}
		if v, ok := env[k]; ok {
			return v
		}
		if k == "CCMORPH_UPSTREAM_PROXY" {
			return ""
		}
		return os.Getenv(k)
	}
}

// startShim runs the gateway shim. By default it is served inside this process:
// one helper per session, no child to leak. A profile that names its own hooks
// build (CCMORPH_SHIM_HOOKS) still gets that executable, spawned. env holds the
// shim's settings; stdout and stderr are the spawned shim's streams (nil: none).
func startShim(hooksBin string, o shim.Options, env map[string]string, stdout, stderr io.Writer) (*proc, error) {
	if hooksBin != "" {
		cmd := exec.Command(hooksBin, shimArgv(o)...)
		cmd.Env = environWith(env)
		p, err := spawnShim(cmd, stdout, stderr)
		if err == nil {
			tether(selfPath(), p, "")
		}
		return p, err
	}
	getenv := shimGetenv(env)
	h, err := quirks.FromGetenv(getenv)
	if err != nil {
		return nil, err
	}
	srv, ln, err := shim.Listen(h, o, getenv)
	if err != nil {
		return nil, err
	}
	// The stock adapter never enters shim.Main, so the pre-shard move starts
	// here too; its lock serializes this start against a report's (#513).
	shim.MoveFlatRowsAsync()
	p := &proc{done: make(chan struct{}), stop: func() { srv.Close() }}
	go func() { srv.Serve(ln); close(p.done) }()
	return p, nil
}

// Exit runs the registered cleanups, then exits with code.
func Exit(code int) { exit(code) }

// Tether is the `ccmorph-core tether <adapter-pid> <state-dir>` body. Its stdin
// carries the pid of every child to watch, one per line, as the adapter starts
// them.
func Tether(args []string) {
	if len(args) != 2 {
		os.Exit(2)
	}
	adapter, _ := strconv.Atoi(args[0])
	state := args[1]
	var (
		mu       sync.Mutex
		children []int
	)
	// Pids arrive while the adapter runs; a pid it wrote just before dying is
	// still in the pipe when the poll below notices it is gone.
	read := make(chan struct{})
	go func() {
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			pid, err := strconv.Atoi(strings.TrimSpace(s.Text()))
			if err == nil && pid > 0 {
				mu.Lock()
				children = append(children, pid)
				mu.Unlock()
			}
		}
		close(read)
	}()
	alive := func(pid int) bool { return pidstate.Probe(pid) == pidstate.Alive }
	for os.Getppid() == adapter {
		time.Sleep(2 * time.Second)
		// A child that exited on its own is never signalled later, when its pid
		// (and some other process's) could have come around again.
		mu.Lock()
		children = slices.DeleteFunc(children, func(pid int) bool { return !alive(pid) })
		mu.Unlock()
	}
	select {
	case <-read:
	case <-time.After(2 * time.Second):
	}
	mu.Lock()
	var live []int
	for _, pid := range children {
		if alive(pid) {
			syscall.Kill(pid, syscall.SIGTERM)
			live = append(live, pid)
		}
	}
	mu.Unlock()
	// Every child was asked to stop at the same moment, so one deadline still
	// gives each its own full grace.
	deadline := time.Now().Add(stopGrace)
	for time.Now().Before(deadline) && slices.ContainsFunc(live, alive) {
		time.Sleep(200 * time.Millisecond)
	}
	for _, pid := range live {
		if alive(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	removeAdapterDirs(state)
}
