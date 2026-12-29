package adapter

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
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
	"github.com/akleizor/ccmorph/util/budget"
	pidstate "github.com/akleizor/ccmorph/util/proc"
)

// logf writes the adapter's one stderr line format.
func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "ccmorph-adapter: %s\n", fmt.Sprintf(format, a...))
}

// adapterRun owns the exit status and the resources of one standalone launch.
type adapterRun struct {
	exitCh      chan int
	signalCtx   context.Context
	probeFailed bool // --print-config fell back to cached classification (GH-592)
	stopping    atomic.Bool
	exiting     atomic.Bool
	cleanupMu   sync.Mutex
	cleanups    []func()
}

func (run *adapterRun) atExit(fn func()) {
	run.cleanupMu.Lock()
	defer run.cleanupMu.Unlock()
	run.cleanups = append(run.cleanups, fn)
}

// Only the launching goroutine registers cleanups; the watchdog can drain
// them first. On a successful route update the rollback is no longer needed.
func (run *adapterRun) discardLastCleanup() {
	run.cleanupMu.Lock()
	defer run.cleanupMu.Unlock()
	if n := len(run.cleanups); n > 0 {
		run.cleanups = run.cleanups[:n-1]
	}
}

func (run *adapterRun) runCleanups() {
	run.cleanupMu.Lock()
	defer run.cleanupMu.Unlock()
	for i := len(run.cleanups) - 1; i >= 0; i-- {
		run.cleanups[i]()
	}
	run.cleanups = nil
}

type exitStatus int

func (run *adapterRun) exit(code int) {
	if run.exiting.CompareAndSwap(false, true) {
		run.runCleanups()
		if run.exitCh == nil {
			panic(exitStatus(code))
		}
		run.exitCh <- code
	}
	runtime.Goexit()
}

func (run *adapterRun) signalContext() context.Context {
	if run.signalCtx != nil {
		return run.signalCtx
	}
	return context.Background()
}

func (run *adapterRun) shutdown(cleanup func()) func(int) {
	var once sync.Once
	return func(code int) {
		once.Do(func() {
			run.stopping.Store(true)
			cleanup()
			run.exit(code)
		})
		runtime.Goexit()
	}
}

func (run *adapterRun) die(format string, a ...any) {
	logf(format, a...)
	run.exit(1)
}

// abortAfter bounds selected-model classification. The returned func disarms it.
func (run *adapterRun) abortAfter(d time.Duration, message string) func() {
	t := time.AfterFunc(d, func() {
		logf("%s", message)
		run.exit(1)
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
func (run *adapterRun) readInboundToken(path string) string {
	refuse := func(why string) { run.die("inbound token file %s: %s", path, why) }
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
}

func start(cmd *exec.Cmd) (*proc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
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
	type entry struct {
		p        *proc
		deadline time.Time
	}
	var live []entry
	for _, p := range procs {
		if p != nil && !p.exited() {
			p.terminate()
			live = append(live, entry{p: p, deadline: time.Now().Add(stopGrace)})
		}
	}
	var survivors []*proc
	for _, e := range live {
		rem := time.Until(e.deadline)
		if rem <= 0 {
			if !e.p.exited() {
				survivors = append(survivors, e.p)
			}
			continue
		}
		timer := time.NewTimer(rem)
		select {
		case <-e.p.done:
			timer.Stop()
		case <-timer.C:
			survivors = append(survivors, e.p)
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
// with the state dir, and every call registers one more child on its stdin,
// so an adapter with a translator still costs one process, not two.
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
	started, _ := pidstate.StartToken(pid)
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
	if started != "" {
		_, err := fmt.Fprintf(tetherIn, "%d %s\n", pid, started)
		return err
	}
	_, err := fmt.Fprintf(tetherIn, "%d\n", pid)
	return err
}

// shimGetenv is the shim's view of its settings: the values the adapter hands
// it first, then the process environment for the knobs that configure the shim
// rather than a profile's route. CCMORPH_UPSTREAM_PROXY is the profile conf's
// alone (GH-773): a spelling the launcher's shell exported must not steer the
// shim while the probes and the translator read the profile conf and ignore
// it -- the split GH-580 ended, mirrored.
func shimGetenv(env map[string]string) func(string) string {
	return func(k string) string {
		if budget.IsTicketBudgetEnv(k) {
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

// startShim runs the gateway shim inside this process: one helper per session,
// no child to leak. env holds the shim's settings.
func startShim(o shim.Options, env map[string]string) (*proc, error) {
	getenv := shimGetenv(env)
	h, err := quirks.FromGetenv(getenv)
	if err != nil {
		return nil, err
	}
	srv, ln, err := shim.Listen(h, o, getenv)
	if err != nil {
		return nil, err
	}
	// The stock adapter never enters shim.Main, so closed-day compaction starts
	// here too; its lock serializes this start against a report's (#513).
	shim.MoveFlatRowsAsync()
	return serveShim(srv, ln, func() time.Duration { return defaultInstanceShutdownTimeout }, func(err error) {
		logf("shim serve failed: %v", err)
	}), nil
}

// serveShim publishes exit only once both Serve and the drain have finished.
func serveShim(srv *http.Server, ln net.Listener, timeout func() time.Duration, logErr func(error)) *proc {
	p := &proc{done: make(chan struct{})}
	drain := sync.OnceFunc(func() { _ = shim.Shutdown(srv, ln, timeout()) })
	p.stop = func() {
		drain()
		<-p.done
	}
	go func() {
		defer close(p.done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logErr(err)
		}
		drain()
	}()
	return p
}

type trackedChild struct {
	pid     int
	started string
}

func (c trackedChild) alive() bool {
	return pidstate.ParentAlive(c.pid, c.started, pidstate.StartToken)
}

func readTetherChildren(input io.Reader, mu *sync.Mutex, children *[]trackedChild, done chan<- struct{}) {
	defer close(done)
	s := bufio.NewScanner(input)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) == 0 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			continue
		}
		var started string
		if len(fields) > 1 {
			started = fields[1]
		} else {
			started, _ = pidstate.StartToken(pid)
			if started == "" && pidstate.Probe(pid) == pidstate.Alive {
				started, _ = pidstate.StartToken(pid)
			}
		}
		if started == "" {
			continue
		}
		mu.Lock()
		*children = append(*children, trackedChild{pid: pid, started: started})
		mu.Unlock()
	}
}

// Tether is the `ccmorph-core tether <adapter-pid> <state-dir>` body. Stdin
// carries each child's PID and, when available, its start token, one per line.
func Tether(args []string) int {
	return tetherFrom(args, os.Stdin)
}

func tetherFrom(args []string, input io.Reader) int {
	if len(args) != 2 {
		return 2
	}
	adapter, _ := strconv.Atoi(args[0])
	state := args[1]
	var (
		mu       sync.Mutex
		children []trackedChild
	)
	// Pids arrive while the adapter runs; a pid it wrote just before dying is
	// still in the pipe when the poll below notices it is gone.
	read := make(chan struct{})
	go readTetherChildren(input, &mu, &children, read)
	for os.Getppid() == adapter {
		time.Sleep(2 * time.Second)
		mu.Lock()
		children = slices.DeleteFunc(children, func(c trackedChild) bool { return !c.alive() })
		mu.Unlock()
	}
	select {
	case <-read:
	case <-time.After(2 * time.Second):
	}
	mu.Lock()
	var live []trackedChild
	for _, c := range children {
		if pidstate.SignalIfSame(c.pid, c.started, syscall.SIGTERM) {
			live = append(live, c)
		}
	}
	mu.Unlock()
	// Every child gets the full grace period after TERM.
	deadline := time.Now().Add(stopGrace)
	for time.Now().Before(deadline) && slices.ContainsFunc(live, trackedChild.alive) {
		time.Sleep(200 * time.Millisecond)
	}
	for _, c := range live {
		pidstate.SignalIfSame(c.pid, c.started, syscall.SIGKILL)
	}
	if state != "" {
		os.RemoveAll(state)
	}
	return 0
}
