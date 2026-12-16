package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

// ErrBridgeNotStarted is AcquireBridge's answer when start failed; it has
// already printed its own reason.
var ErrBridgeNotStarted = errors.New("bridge did not start")

// SharedBridge is a provider profile's one cliproxyapi, used by every session of
// that profile. OpenAI refresh tokens are single-use and cliproxyapi joins
// concurrent refreshes only inside one process, so two bridges on one auth
// directory send the same refresh token and the second gets
// refresh_token_reused, which signs the profile out (#250).
type SharedBridge struct {
	PID, Port, Key, TmpDir string
	mutex, state           string
	users                  *os.File // profile-wide shared lock while this session uses the bridge
	instanceUsers          *os.File // per-bridge shared lock (<TmpDir>/.holders) for safe superseded retirement
}

// BridgeHoldersPath is the per-bridge shared lock file inside tmp so a
// superseded agy-serve knows whether any holder still uses this specific bridge
// instance even while newer holders keep the profile-wide .users lock held.
func BridgeHoldersPath(tmp string) string {
	if tmp == "" {
		return ""
	}
	return filepath.Join(tmp, ".holders")
}

// BridgeHoldersFree reports whether no live process holds a shared lock on
// tmp's per-bridge .holders file. A missing file means no holder ever locked
// it (free); any other error is treated conservatively as held.
func BridgeHoldersFree(tmp string) bool {
	p := BridgeHoldersPath(tmp)
	if p == "" {
		return true
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return os.IsNotExist(err)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

func acquireInstanceHold(tmp string) *os.File {
	if tmp == "" {
		return nil
	}
	fi, err := os.Stat(tmp)
	if err != nil || !fi.IsDir() {
		return nil
	}
	f, err := lockFile(BridgeHoldersPath(tmp), syscall.LOCK_SH)
	if err != nil {
		return nil
	}
	return f
}

func lockFile(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// probeBridge is whether a bridge answers its listing; a test swaps in a probe
// that never answers to model a slow bridge.
var probeBridge = listsModel

// probeAgyCore reads a live agy-serve bridge's /health response and binary
// identity header; ok is false on any transport error or non-200 status so a
// transient probe blip never marks a healthy bridge stale.
var probeAgyCore = probeHealth

// selfCoreID returns this ccmorph-core binary's identity; a test swaps it to
// model a binary upgrade without replacing the test binary on disk.
var selfCoreID = CurrentCoreIdentity

// isAgyBridge reports whether pid runs ccmorph-core's built-in agy-serve bridge
// rather than an external cliproxyapi process.
func isAgyBridge(pid int) bool {
	if pid <= 0 {
		return false
	}
	argv, ok := argvOfPID(pid)
	return ok && len(argv) >= 2 && argv[1] == "agy-serve"
}

// staleAgyBridge reports whether a live agy-serve bridge was started from a
// strictly older ccmorph-core binary than the caller (e.g. after a Homebrew
// upgrade), or from a binary path that has since been removed from disk (e.g.
// after brew cleanup, reinstall, or downgrade). External cliproxyapi bridges,
// transient /health probe failures, and live newer bridges are never marked
// stale here.
func staleAgyBridge(pid, port, tmp string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || !isAgyBridge(n) {
		return false
	}
	if yours, _ := owns(n, tmp); !yours {
		return false
	}
	want := selfCoreID()
	if want == "" {
		return false
	}
	got, ok := probeAgyCore(port)
	if !ok {
		return false
	}
	if IsCoreIdentityOlder(got, want) {
		return true
	}
	// If the live bridge's own binary path was removed from disk (e.g. Cellar
	// cleanup after reinstall/downgrade) and its identity differs from ours,
	// replace it even when semver/mtime did not strictly increase.
	if got != want {
		if argv, aok := argvOfPID(n); aok && len(argv) > 0 && filepath.IsAbs(argv[0]) {
			if _, serr := os.Stat(argv[0]); os.IsNotExist(serr) {
				return true
			}
		}
	}
	return false
}

// bridgeProbeTries bounds how often a launch asks a recorded bridge whether it
// serves before the record counts as dead.
const bridgeProbeTries = 3

// BridgeFiles are a profile's bridge state under root: the handle, the
// start/stop mutex and the users' shared locks. rm deletes and mv moves them
// with the profile.
func BridgeFiles(root, name string) []string {
	base := filepath.Join(root, "."+name+".bridge")
	return []string{base, base + ".lock", base + ".users"}
}

// parseHandle reads a recorded handle: PID PORT KEY TMPDIR, split at the first
// three spaces so a TMPDIR holding one still reads whole.
func parseHandle(raw string) (pid, port, key, tmp string, ok bool) {
	f := strings.SplitN(strings.TrimSuffix(raw, "\n"), " ", 4)
	if len(f) != 4 {
		return "", "", "", "", false
	}
	for _, v := range f {
		if v == "" {
			return "", "", "", "", false
		}
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n <= 0 {
		return "", "", "", "", false
	}
	return f[0], f[1], f[2], f[3], true
}

// othersHold is whether a session other than this one still holds the users
// lock. Call it under the mutex and before taking this session's own shared
// lock: flock is per open file, so our lock would answer yes. A lock file that
// cannot be read is held: a launch must never start a second bridge on doubt.
func othersHold(path string) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return true
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

// staleClipBridgeProxy reports whether an existing cliproxyapi bridge's
// rendered config.yaml was written with a different top-level proxy-url than
// ProviderProxy(confPath) resolves now. Non-cliproxyapi bridges (such as
// agy-serve) carry no config.yaml and return false.
func staleClipBridgeProxy(tmp, confPath string) bool {
	if tmp == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(tmp, "config.yaml"))
	if err != nil {
		return false
	}
	return parseConfigProxy(string(raw)) != ProviderProxy(confPath)
}

// AcquireBridge returns the profile's running bridge, or starts one with start.
// Files <root>/.<name>.bridge{,.lock,.users} hold its handle, the start/stop
// mutex and the users' shared locks. Ok is false when start failed; err names
// any other refusal in words the launch prints.
func AcquireBridge(root, name string, start func() (pid, port, key, tmp string, ok bool)) (*SharedBridge, bool, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, false, fmt.Errorf("could not create bridge dir %s: %w", root, err)
	}
	files := BridgeFiles(root, name)
	base := files[0]
	mu, err := lockFile(base+".lock", syscall.LOCK_EX)
	if err != nil {
		return nil, false, fmt.Errorf("could not lock %s: %w", base+".lock", err)
	}
	defer mu.Close()
	held := othersHold(files[2])
	users, err := lockFile(base+".users", syscall.LOCK_SH)
	if err != nil {
		return nil, false, fmt.Errorf("could not lock %s: %w", files[2], err)
	}
	b := &SharedBridge{mutex: base + ".lock", state: base, users: users}
	var replacePID, replaceTmp string
	confPath := filepath.Join(filepath.Dir(root), name+".conf")
	if raw, err := os.ReadFile(base); err == nil {
		pid, port, key, tmp, ok := parseHandle(string(raw))
		if ok && answers(pid, port, key, tmp, held) {
			if staleAgyBridge(pid, port, tmp) {
				// An agy-serve started by a strictly older ccmorph-core binary must
				// not keep serving upgraded launches. Start and record the fresh
				// bridge FIRST so a failed launch never turns an upgrade check into
				// an outage. Once recorded: if nobody else held the old bridge, stop
				// it right away; if another live session still holds it, leave it
				// for in-flight turns (agy-serve self-retires once superseded + idle).
				if !held {
					replacePID, replaceTmp = pid, tmp
				}
			} else if !held && staleClipBridgeProxy(tmp, confPath) {
				// An idle cliproxyapi bridge whose proxy-url no longer matches the
				// current proxy setting is stopped BEFORE starting its replacement
				// so two cliproxyapi processes never share the same auth dir (#250).
				stopIfOurs(pid, tmp)
			} else {
				b.PID, b.Port, b.Key, b.TmpDir = pid, port, key, tmp
				b.instanceUsers = acquireInstanceHold(tmp)
				return b, true, nil
			}
		} else if ok {
			stopIfOurs(pid, tmp) // a stuck bridge would still refresh the token
		} else if held {
			users.Close()
			return nil, false, fmt.Errorf("the bridge record %s cannot be read while another session of '%s' uses it; quit that session, or remove the file once none runs", base, name)
		}
	}
	pid, port, key, tmp, ok := start()
	if !ok {
		users.Close()
		return nil, false, ErrBridgeNotStarted
	}
	b.PID, b.Port, b.Key, b.TmpDir = pid, port, key, tmp
	b.instanceUsers = acquireInstanceHold(tmp)
	if werr := os.WriteFile(base, []byte(strings.Join([]string{pid, port, key, tmp}, " ")), 0o600); werr != nil {
		// A bridge nobody recorded must not outlive the launch: the next launch
		// would find no handle and start a second on the same auth dir.
		if b.instanceUsers != nil {
			b.instanceUsers.Close()
			b.instanceUsers = nil
		}
		n, _ := strconv.Atoi(pid)
		bridgeStop(n, tmp, filepath.Join(root, name))
		os.Remove(base)
		users.Close()
		return nil, false, fmt.Errorf("could not record the bridge for '%s' in %s (%v); stopped it, so no second bridge shares its login", name, base, werr)
	}
	if replacePID != "" {
		stopIfOurs(replacePID, replaceTmp)
	}
	return b, true, nil
}

// argvOfPID reads the argv the ownership checks use; a test swaps in a reader
// that cannot answer for a pid, as an unreadable table or a row without argv
// does.
var argvOfPID = argvOf

// owns is whether pid still runs the bridge whose scratch dir is tmp, read from
// that pid's own argv, never a reused PID: one read of one process, not a walk
// of every process on the machine. A cliproxyapi bridge carries
// <tmp>/config.yaml in its argv; the core's agy bridge carries --tmp <tmp>.
// known is false when the read cannot answer for pid: no argv was read while
// the pid exists, as an unreadable table or a row without arguments gives. A
// pid that is certainly gone is dead; doubt is read as alive, the way
// othersHold treats a lock it cannot read.
func owns(pid int, tmp string) (yours, known bool) {
	if pid <= 0 || tmp == "" {
		return false, true
	}
	argv, ok := argvOfPID(pid)
	if ok {
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "--tmp" && argv[i+1] == tmp {
				return true, true
			}
		}
		return strings.Contains(strings.Join(argv, " "), filepath.Join(tmp, "config.yaml")), true
	}
	if proc.Probe(pid) == proc.Gone {
		return false, true // the pid is gone: dead, not doubt
	}
	return false, false
}

// routeHoldExitStdin is the operand that ends a route hold when its stdin
// reaches EOF: a session's shared-adapter hold is spawned with the write end of
// a pipe only its launcher keeps, so a launcher that dies without releasing
// closes it and the marker goes with its session (#1022).
const routeHoldExitStdin = "--exit-on-stdin-eof"

// routeHoldSubagent marks a hold kept for a subagent pick's shared adapter:
// the session's launcher acquires it for another profile, so `ccmorph hop` must
// never read it as the profile the session itself runs on (#1022).
const routeHoldSubagent = "--subagent"

// holdRole is what a core route-hold child runs, read from its exact operands.
// A session's own shared-adapter marker is the only hold the hop may read as
// that session's profile: a subagent pick acquires the same adapter from the
// same launcher, and its hold answers for the subagent's profile, not the
// session's.
type holdRole int

const (
	holdNone     holdRole = iota
	holdRoute             // a provider route's four-word hold
	holdSession           // a session's shared-adapter marker
	holdSubagent          // a shared adapter joined for a subagent pick
)

// routeHoldUsers is the users file a core route-hold process is holding, and
// the role its operands spell, read from one record of that pid, never a reused
// PID: the kernel names its executable ccmorph-core and its argv, argument by
// argument, is <dir>/ccmorph-core util route-hold <users>[, --exit-on-stdin-eof
// [--subagent]], as the launch spawned it. The executable is the proof — not
// argv[0], which the program chooses — and the argument boundaries are kept:
// the joined command line ps prints can not tell one operand reading
// "/x/ccmorph-core util route-hold <users>" from the three words it spells, so
// a hold on some other file would pass for this route's. No readable record,
// no proof (#408).
func routeHoldUsers(pid int) (users string, role holdRole, ok bool) {
	if pid <= 0 {
		return "", holdNone, false
	}
	exe, argv, ok := imageOf(pid)
	if !ok || len(argv) == 0 || !isLauncherComm(filepath.Base(exe)) ||
		!isLauncherComm(filepath.Base(argv[0])) {
		return "", holdNone, false
	}
	switch {
	case len(argv) == 4 && argv[1] == "util" && argv[2] == "route-hold":
		return argv[3], holdRoute, true
	case len(argv) == 5 && argv[1] == "util" && argv[2] == "route-hold" && argv[4] == routeHoldExitStdin:
		return argv[3], holdSession, true
	case len(argv) == 6 && argv[1] == "util" && argv[2] == "route-hold" && argv[4] == routeHoldExitStdin && argv[5] == routeHoldSubagent:
		return argv[3], holdSubagent, true
	}
	return "", holdNone, false
}

// holdsRoute is whether pid still runs the core's route hold on users: the
// proof is routeHoldUsers', and the users file must be this one. No users file,
// no proof (#408).
func holdsRoute(pid int, users string) bool {
	if pid <= 0 || users == "" {
		return false
	}
	got, _, ok := routeHoldUsers(pid)
	return ok && got == users
}

// retirable is the PID a retirement may signal for the bridge its handle
// names: pid while the process table shows it running that bridge, 0 once it
// is gone, so the auth files and the rendered config are still cleaned up.
// Ok is false while pid still runs something the table does not show as that
// bridge — a PID the system reused, perhaps another session's, or a bridge
// whose argv the table could not read: nothing of it is the retirement's to
// touch, and the next acquire probes the record (#408).
func retirable(pid, tmp string) (n int, ok bool) {
	n, _ = strconv.Atoi(pid)
	if yours, _ := owns(n, tmp); yours {
		return n, true
	}
	if n > 0 && proc.Probe(n) != proc.Gone {
		return 0, false
	}
	return 0, true
}

// answers is whether the recorded bridge serves. One failed probe proves
// nothing while the bridge still runs its config and another session holds it:
// joining a slow bridge keeps one refresher, while killing it and starting a
// second signs the profile out (#294). Without a holder alive, a bounded retry
// is what says dead; a table that could not answer for the PID is not death.
func answers(pid, port, key, tmp string, held bool) bool {
	n, _ := strconv.Atoi(pid)
	agy := isAgyBridge(n)
	doubt := false
	for i := 0; i < bridgeProbeTries; i++ {
		if agy {
			// Probe agy-serve via /health so slow `agy models` refreshes (>5s)
			// never kill a healthy bridge. Fall back to probeBridge only if /health
			// fails (e.g. an older binary or transient /health blip).
			if _, ok := probeAgyCore(port); ok {
				return true
			}
		}
		if probeBridge(port, key) {
			return true
		}
		yours, known := owns(n, tmp)
		if known && !yours {
			return false // dead or a reused PID: nothing to wait for
		}
		if held {
			return true
		}
		doubt = !known
	}
	// Doubt is not death: a table that could not answer never makes a launch
	// start a second bridge on the same auth dir.
	return doubt
}

// stopIfOurs stops a recorded bridge only while that PID still runs the
// cliproxyapi whose config lives in tmp, never a reused PID. A read that
// cannot answer proves neither death nor ownership, so it stops nothing and
// leaves the config for the bridge that may still run it.
func stopIfOurs(pid, tmp string) {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 || tmp == "" {
		return
	}
	yours, known := owns(n, tmp)
	if yours {
		bridgeStop(n, tmp, "")
	} else if known {
		if _, err := os.Stat(tmp); err == nil && strings.Contains(filepath.Base(tmp), "ccmorph-bridge-") {
			os.RemoveAll(tmp)
		}
	}
}

// recordNames is whether the record at path names the bridge whose rendered
// config lives in tmp: its TMPDIR field, split as parseHandle splits it. Each
// start makes a fresh TMPDIR (MkdirTemp), so it names one bridge for good,
// where a PID can be reused and a port or key can repeat. A record that is
// missing, unreadable, half written or names another bridge is not this
// bridge's to remove.
func recordNames(path, tmp string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || tmp == "" {
		return false
	}
	f := strings.SplitN(strings.TrimSuffix(string(raw), "\n"), " ", 4)
	return len(f) == 4 && f[3] == tmp
}

func sameFile(f *os.File, path string) bool {
	if f == nil || path == "" {
		return false
	}
	fi1, err1 := f.Stat()
	fi2, err2 := os.Stat(path)
	return err1 == nil && err2 == nil && os.SameFile(fi1, fi2)
}

// Release ends this session's use; the last user stops the bridge.
func (b *SharedBridge) Release(authDir string) {
	if b == nil || b.users == nil {
		return
	}
	if b.instanceUsers != nil {
		b.instanceUsers.Close()
		b.instanceUsers = nil
	}
	// No O_CREATE: rm takes these files with the profile, and a session that
	// outlives it must not put them back.
	if f, err := os.OpenFile(b.mutex, os.O_RDWR, 0); err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		defer f.Close()
	}
	fd := int(b.users.Fd())
	syscall.Flock(fd, syscall.LOCK_UN)
	if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		pid, _ := strconv.Atoi(b.PID)
		yours, known := owns(pid, b.TmpDir)
		// A read that cannot answer proves nothing: the bridge may still run,
		// so its record and config stay for the next launch to join or stop.
		// Reading doubt as death here cleared the PID, skipped the stop and
		// orphaned a live bridge (#409).
		if known {
			if !yours {
				pid = 0 // a bridge that died left its PID to whatever the system started next
			}
			bridgeStop(pid, b.TmpDir, authDir)
			// The record goes only while it names this bridge. Once rm has taken
			// this bridge's files, a fresh launch may have made new ones and
			// recorded its own bridge at the same path; removing that record
			// leaves the fresh bridge running unrecorded, and the next launch
			// starts a second on the same auth dir (#250, GH-837).
			if recordNames(b.state, b.TmpDir) {
				os.Remove(b.state)
			} else if sameFile(b.users, b.state+".users") {
				// Same profile generation (not an rm-recreated generation): we hold
				// LOCK_EX on the live .users file, so zero holders remain on any
				// superseded replacement recorded in b.state either. Reap it too so
				// a v2 whose holders exited before v1's last holder does not linger.
				if raw, err := os.ReadFile(b.state); err == nil {
					if rpid, _, _, rtmp, ok := parseHandle(string(raw)); ok && rtmp != b.TmpDir && BridgeHoldersFree(rtmp) {
						rn, _ := strconv.Atoi(rpid)
						if ryours, rknown := owns(rn, rtmp); rknown {
							if !ryours {
								rn = 0
							}
							bridgeStop(rn, rtmp, authDir)
							os.Remove(b.state)
						}
					}
				}
			}
		}
	}
	b.users.Close()
	b.users = nil
}

// RetireRoute stops the bridge a route's handle names, but only once nothing
// else uses it. The route's holder kept its use while the route ran, so ending
// that hold is retirement's first act and the stop belongs to the last user
// out — a session, or the last route (#300). The handle may also name a bridge
// a replacement has already superseded: the record, not the handle, says which
// bridge the profile runs now, and a retirement must not take the
// replacement's record with the bridge it names. The bridge and the holder
// are signalled only while the process table shows each still running its
// own, so a PID the system reused is never stopped (#408).
func RetireRoute(authDir, pid, tmp, holder string) {
	if authDir == "" { // a handle without an auth directory names no bridge files
		EndRouteHold(holder, "")
		if n, ok := retirable(pid, tmp); ok {
			bridgeStop(n, tmp, "")
		}
		return
	}
	root, name := filepath.Dir(authDir), filepath.Base(authDir)
	files := BridgeFiles(root, name)
	EndRouteHold(holder, files[2])
	if mu, err := lockFile(files[1], syscall.LOCK_EX); err == nil {
		defer mu.Close()
	}
	if othersHold(files[2]) {
		return
	}
	// A record naming another bridge means the handle's died and something
	// started a replacement that the record now owns: stopping what the handle
	// names could hit a reused PID, and removing the record would leave the
	// replacement running beside the next acquire's bridge on one auth
	// directory (#300). The handle's own leftovers are still its to take.
	if raw, err := os.ReadFile(files[0]); err == nil {
		if rpid, _, _, rtmp, ok := parseHandle(string(raw)); ok && (rpid != pid || rtmp != tmp) {
			stopIfOurs(pid, tmp)
			return
		}
	}
	n, ok := retirable(pid, tmp)
	if !ok {
		return
	}
	bridgeStop(n, tmp, authDir)
	os.Remove(files[0])
}

// routeHold is `util route-hold <users-file> [--exit-on-stdin-eof]`: the holder
// behind a route's ownership of the shared bridge it runs on. It takes the same
// shared lock a session of the profile holds and keeps it until it is signaled,
// so the bridge's stop owners — the last session out, a sibling route's
// retirement — see the route's use and leave the bridge running. The hold dies
// with the process: the kernel closes the lock.
//
// With --exit-on-stdin-eof it also ends when its stdin reaches EOF. A shared
// adapter's session marker is spawned that way, with the write end of a pipe
// only its launcher keeps, so a launcher that dies without releasing closes it
// and the marker goes with its session (#1022). --subagent marks the same
// lifetime for an adapter a subagent pick borrowed: it keeps the adapter alive
// and dies with the launcher, but `ccmorph hop` does not read it as the
// session's own profile.
func routeHold(args []string, in io.Reader, out, errw io.Writer) int {
	watch := false
	switch {
	case len(args) == 2 && args[1] == routeHoldExitStdin:
		watch = true
	case len(args) == 3 && args[1] == routeHoldExitStdin && args[2] == routeHoldSubagent:
		watch = true
	case len(args) == 1:
	default:
		fmt.Fprintln(errw, "usage: ccmorph-core util route-hold <users-file> ["+routeHoldExitStdin+" ["+routeHoldSubagent+"]]")
		return 2
	}
	f, err := lockFile(args[0], syscall.LOCK_SH)
	if err != nil {
		return 1
	}
	defer f.Close()
	// Optional per-bridge holder lock (passed via env so argv stays identical
	// for #408/#1022 ownership checks).
	if hp := os.Getenv("CCMORPH_BRIDGE_HOLDERS"); hp != "" {
		if fi, serr := os.Stat(filepath.Dir(hp)); serr == nil && fi.IsDir() {
			if ih, ierr := lockFile(hp, syscall.LOCK_SH); ierr == nil {
				defer ih.Close()
			}
		}
	}
	fmt.Fprint(out, "1") // the hold has landed
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, syscall.SIGINT)
	if !watch {
		<-c
		return 0
	}
	eof := make(chan struct{})
	if in == nil {
		<-c
		return 0
	}
	go func() {
		_, _ = io.Copy(io.Discard, in)
		close(eof)
	}()
	select {
	case <-c:
	case <-eof:
	}
	return 0
}

// EndRouteHold ends a route's hold without retiring anything: a route whose
// env could not be built owns no use of the bridge it started. It ends the
// holder a route's handle names and waits, briefly, for its hold to lift:
// TERM, then poll until the holder is gone or the users lock it held reads
// free. A holder this process has reaped stays a zombie until Wait returns,
// so the lock, not the PID alone, must get the chance to say so. The PID is
// signalled only while the process table shows it as the core running
// `util route-hold` on users (holdsRoute): a number the system reused may be another
// session's process, and its hold — and the bridge that hold keeps alive —
// would end with it (#408).
func EndRouteHold(holder, users string) {
	n, err := strconv.Atoi(holder)
	if err != nil || n <= 0 || !holdsRoute(n, users) {
		return
	}
	syscall.Kill(n, syscall.SIGTERM)
	for range 200 { // ~2s
		if proc.Probe(n) != proc.Alive {
			return
		}
		if users != "" && !othersHold(users) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
