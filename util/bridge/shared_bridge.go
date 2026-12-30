package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// ErrBridgeNotStarted is AcquireBridge's answer when start failed; it has
// already printed its own reason.
var ErrBridgeNotStarted = errors.New("bridge did not start")

// SharedBridge is a provider profile's shared daemon, used by every session of
// that profile. OpenAI refresh tokens are single-use and cliproxyapi joins
// concurrent refreshes only inside one process, so two bridges on one auth
// directory send the same refresh token and the second gets
// refresh_token_reused, which signs the profile out (#250).
type SharedBridge struct {
	PID, Port, Key, TmpDir string
	util.SharedDaemon
	instanceUsers *os.File // per-bridge shared lock (<TmpDir>/.holders) for safe superseded retirement
}

// BridgeHoldersPath is the per-bridge shared lock file inside tmp so a
// superseded daemon knows whether any holder still uses this specific bridge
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
	f, err := paths.OpenLockedFile(p, os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return os.IsNotExist(err)
	}
	f.Close()
	return true
}

// probeBridge is whether a bridge answers its listing; a test swaps in a probe
// that never answers to model a slow bridge.
var probeBridge = probeModelListing

// bridgeProbeTries bounds how often a launch asks a recorded bridge whether it
// serves before the record counts as dead.
const bridgeProbeTries = 3

// BridgeFiles are a profile's bridge state under root: the handle, the
// start/stop mutex and the users' shared locks. rm deletes and mv moves them
// with the profile.
func BridgeFiles(root, name string) []string {
	d := bridgeDaemon(root, name)
	return []string{d.State, d.MutexPath(), d.UsersPath()}
}

func bridgeDaemon(root, name string) util.SharedDaemon {
	return util.SharedDaemon{State: filepath.Join(root, "."+name+".bridge")}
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

// AcquireBridge returns the profile's running bridge, or starts one with start,
// honouring ctx cancellation on lock waits and tearing down any unrecorded
// bridge if ctx cancels before publication.
// Files <root>/.<name>.bridge{,.lock,.users} hold its handle, the start/stop
// mutex and the users' shared locks. Ok is false when start failed; err names
// any other refusal in words the launch prints.
func AcquireBridge(ctx context.Context, root, name, coreVersion string, start func() (pid, port, key, tmp string, ok bool)) (*SharedBridge, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, false, fmt.Errorf("could not create bridge dir %s: %w", root, err)
	}
	b := &SharedBridge{SharedDaemon: bridgeDaemon(root, name)}
	base := b.State
	mu, users, held, err := b.Acquire(ctx, true)
	if mu != nil {
		defer mu.Close()
	}
	if err != nil {
		return nil, false, err
	}
	b.Users = users
	stateDir := filepath.Dir(root)
	reused, replacePID, replaceTmp, err := b.reuseRecordedBridge(stateDir, name, coreVersion, held)
	if err != nil {
		users.Close()
		return nil, false, err
	}
	if reused {
		b.instanceUsers = util.LockInstanceUsers(ctx, BridgeHoldersPath(b.TmpDir))
		if err := ctx.Err(); err != nil {
			b.closeInstanceUsers()
			users.Close()
			return nil, false, err
		}
		return b, true, nil
	}
	if err := ctx.Err(); err != nil {
		users.Close()
		return nil, false, err
	}
	pid, port, key, tmp, ok := start()
	if !ok {
		users.Close()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		return nil, false, ErrBridgeNotStarted
	}
	return b.publishStartedBridge(ctx, root, stateDir, name, base, pid, port, key, tmp, replacePID, replaceTmp, users)
}

func (b *SharedBridge) publishStartedBridge(ctx context.Context, root, stateDir, name, base, pid, port, key, tmp, replacePID, replaceTmp string, users *os.File) (*SharedBridge, bool, error) {
	b.PID, b.Port, b.Key, b.TmpDir = pid, port, key, tmp
	b.instanceUsers = util.LockInstanceUsers(ctx, BridgeHoldersPath(tmp))
	if err := ctx.Err(); err != nil {
		b.closeInstanceUsers()
		n, _ := strconv.Atoi(pid)
		bridgeStop(n, tmp, filepath.Join(root, name))
		users.Close()
		return nil, false, err
	}
	if werr := b.WriteRecord(pid, port, key, tmp); werr != nil {
		// A bridge nobody recorded must not outlive the launch: the next launch
		// would find no handle and start a second on the same auth dir.
		b.closeInstanceUsers()
		n, _ := strconv.Atoi(pid)
		bridgeStop(n, tmp, filepath.Join(root, name))
		if replacePID != "" {
			stopIfOurs(stateDir, replacePID, replaceTmp)
		}
		os.Remove(base)
		users.Close()
		return nil, false, fmt.Errorf("could not record the bridge for '%s' in %s (%v); stopped it, so no second bridge shares its login", name, base, werr)
	}
	if replacePID != "" {
		stopIfOurs(stateDir, replacePID, replaceTmp)
	}
	return b, true, nil
}

func (b *SharedBridge) reuseRecordedBridge(stateDir, name, coreVersion string, held bool) (reused bool, replacePID, replaceTmp string, err error) {
	confPath := filepath.Join(stateDir, name+".conf")
	raw, err := b.ReadRecord()
	if errors.Is(err, os.ErrNotExist) {
		return false, "", "", nil
	}
	if err != nil {
		return false, "", "", err
	}
	pid, port, key, tmp, ok := parseHandle(raw)
	if !ok {
		if held {
			return false, "", "", fmt.Errorf("the bridge record %s cannot be read while another session of '%s' uses it; quit that session, or remove the file once none runs", b.State, name)
		}
		return false, "", "", nil
	}
	alive, argv, argvOK, coreID, hasCoreID := probeLiveBridge(stateDir, pid, port, key, tmp, held)
	if !alive {
		stopIfOurs(stateDir, pid, tmp) // a stuck bridge would still refresh the token
		return false, "", "", nil
	}
	// If the profile was reconfigured to a different bridge daemon
	// (for example cliproxyapi <-> agy-serve), never silently join
	// the old daemon: stop it when idle, or refuse while held.
	if argvOK {
		if wantProvider := ProviderOf(confPath); wantProvider != "" {
			liveDriver := driverForArgvIn(stateDir, argv)
			wantDriver := BridgeDriverForIn(stateDir, wantProvider)
			if (liveDriver.Binary != wantDriver.Binary || liveDriver.provider != wantDriver.provider) && liveDriver.lifecycle.ownsArgv(argv, tmp) {
				if held {
					return false, "", "", fmt.Errorf("profile '%s' now uses %s, while another session still holds its running %s bridge; quit that session first", name, wantDriver.DisplayBinary(), liveDriver.DisplayBinary())
				}
				stopIfOurs(stateDir, pid, tmp)
				return false, "", "", nil
			}
		}
	}
	driver, stale := staleDriver(argv, argvOK, port, tmp, confPath, coreID, coreVersion, hasCoreID, held)
	// Exclusive refreshers must never overlap (#250). A supersedable
	// daemon instead stays up until publication succeeds, then drains
	// in-flight holders and self-retires even if the launcher dies.
	if !stale {
		b.PID, b.Port, b.Key, b.TmpDir = pid, port, key, tmp
		return true, "", "", nil
	}
	if driver.lifecycle.replaceBeforeStart {
		stopIfOurs(stateDir, pid, tmp)
	} else if !held {
		return false, pid, tmp, nil
	}
	return false, "", "", nil
}

// owns is whether pid still runs the bridge whose scratch dir is tmp, read from
// that pid's own argv, never a reused PID: one read of one process, not a walk
// of every process on the machine. The driver matches its scratch operand.
// known is false when the read cannot answer for pid: no argv was read while
// the pid exists, as an unreadable table or a row without arguments gives. A
// pid that is certainly gone is dead; doubt is read as alive, the way
// util.OthersHold treats a lock it cannot read.
func owns(stateDir string, pid int, tmp string) (yours, known bool) {
	if tmp == "" {
		return false, true
	}
	return ownedDaemon(pid, func(argv []string) bool {
		return driverForArgvIn(stateDir, argv).lifecycle.ownsArgv(argv, tmp)
	})
}

// retirable is the PID a retirement may signal for the bridge its handle
// names: pid while the process table shows it running that bridge, 0 once it
// is gone, so the auth files and the rendered config are still cleaned up.
// Ok is false while pid still runs something the table does not show as that
// bridge — a PID the system reused, perhaps another session's, or a bridge
// whose argv the table could not read: nothing of it is the retirement's to
// touch, and the next acquire probes the record (#408).
func retirable(stateDir, pid, tmp string) (n int, ok bool) {
	n, _ = strconv.Atoi(pid)
	if yours, _ := owns(stateDir, n, tmp); yours {
		return n, true
	}
	if n > 0 && proc.Probe(n) != proc.Gone {
		return 0, false
	}
	return 0, true
}

// probeLiveBridge checks whether the recorded bridge serves, returning the
// already-read process argv and health identity so staleness checks reuse them.
// One failed probe proves nothing while the bridge still runs its config and
// another session holds it (#294); without a holder alive, a bounded retry is
// what says dead, and an unreadable process table is never read as death.
func probeLiveBridge(stateDir, pid, port, key, tmp string, held bool) (alive bool, argv []string, argvOK bool, coreID string, hasCoreID bool) {
	n, _ := strconv.Atoi(pid)
	argv, argvOK = argvOfPID(n)
	driver := driverForArgvIn(stateDir, argv)
	doubt := false
	for i := 0; i < bridgeProbeTries; i++ {
		if ok, id, hasID := driver.answers(port, key); ok {
			return true, argv, argvOK, id, hasID
		}
		yours, known := owns(stateDir, n, tmp)
		if known && !yours {
			return false, nil, false, "", false // dead or a reused PID: nothing to wait for
		}
		if held {
			return true, argv, argvOK, "", false
		}
		doubt = !known
	}
	// Doubt is not death: a table that could not answer never makes a launch
	// start a second bridge on the same auth dir.
	return doubt, argv, argvOK, "", false
}

// stopIfOurs stops a recorded bridge only while that PID still runs the
// daemon whose scratch directory is tmp, never a reused PID. A read that
// cannot answer proves neither death nor ownership, so it stops nothing and
// leaves the config for the bridge that may still run it.
func stopIfOurs(stateDir, pid, tmp string) {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 || tmp == "" {
		return
	}
	yours, known := owns(stateDir, n, tmp)
	if yours {
		bridgeStop(n, tmp, "")
	} else if known {
		if paths.Exists(tmp) && strings.Contains(filepath.Base(tmp), BridgeScratchPrefix) {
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
	raw, err := paths.ReadRegularFile(path)
	if err != nil || tmp == "" {
		return false
	}
	f := strings.SplitN(strings.TrimSuffix(string(raw), "\n"), " ", 4)
	return len(f) == 4 && f[3] == tmp
}

func (b *SharedBridge) closeInstanceUsers() {
	if b.instanceUsers != nil {
		b.instanceUsers.Close()
		b.instanceUsers = nil
	}
}

// ReleaseContext ends this session's use with a cancellable mutex wait.
func (b *SharedBridge) ReleaseContext(ctx context.Context, authDir string) {
	if b == nil || b.Users == nil {
		return
	}
	b.closeInstanceUsers()
	b.SharedDaemon.ReleaseContext(ctx, nil, func() { b.releaseLast(authDir) })
}

func (b *SharedBridge) releaseLast(authDir string) {
	stateDir := filepath.Dir(filepath.Dir(b.State))
	if !stopReleasedBridge(stateDir, b.PID, b.TmpDir, authDir) {
		return
	}
	// rm may have taken this bridge's files and a fresh launch may already
	// have made new ones. Only remove a record we own or whose users inode we
	// hold exclusively; the latter may name a superseding bridge (#250, #837).
	if recordNames(b.State, b.TmpDir) {
		os.Remove(b.State)
	} else if util.SameFile(b.Users, b.UsersPath()) {
		if raw, err := b.ReadRecord(); err == nil {
			if pid, _, _, tmp, ok := parseHandle(raw); ok && tmp != b.TmpDir && BridgeHoldersFree(tmp) &&
				stopReleasedBridge(stateDir, pid, tmp, authDir) {
				os.Remove(b.State)
			}
		}
	}
}

// A read that cannot answer proves nothing: keep the record and config for
// the next launch to join or stop (#409). An unrelated PID is never signalled.
func stopReleasedBridge(stateDir, pid, tmp, authDir string) bool {
	n, _ := strconv.Atoi(pid)
	yours, known := owns(stateDir, n, tmp)
	if known {
		if !yours {
			n = 0
		}
		bridgeStop(n, tmp, authDir)
	}
	return known
}

// RetireRoute stops the bridge a route's handle names, but only once nothing
// else uses it. The route's holder kept its use while the route ran, so ending
// that hold is retirement's first act and the stop belongs to the last user
// out — a session, or the last route (#300). The handle may also name a bridge
// a replacement has already superseded: the record, not the handle, says which
// bridge the profile runs now, and a retirement must not take the
// replacement's record with the bridge it names. The bridge and the holder
// are signalled only while the process table shows each still running its
// own, so a PID the system reused is never stopped (#408). The context bounds
// the profile mutex wait; if the lock cannot be acquired, retirement leaves
// the bridge alone unless the mutex file is absent.
func RetireRoute(ctx context.Context, authDir, pid, tmp, holder string) {
	if authDir == "" { // a handle without an auth directory names no bridge files
		util.EndRouteHold(holder, "")
		if n, ok := retirable("", pid, tmp); ok {
			bridgeStop(n, tmp, "")
		}
		return
	}
	root, name := filepath.Dir(authDir), filepath.Base(authDir)
	stateDir := filepath.Dir(root)
	d := bridgeDaemon(root, name)
	util.EndRouteHold(holder, d.UsersPath())
	mu, err := paths.OpenLockedFileContext(ctx, d.MutexPath(), os.O_RDWR, syscall.LOCK_EX)
	if err == nil {
		defer mu.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	if util.OthersHold(d.UsersPath()) {
		return
	}
	// A record naming another bridge means the handle's died and something
	// started a replacement that the record now owns: stopping what the handle
	// names could hit a reused PID, and removing the record would leave the
	// replacement running beside the next acquire's bridge on one auth
	// directory (#300). The handle's own leftovers are still its to take.
	raw, err := d.ReadRecord()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		if rpid, _, _, rtmp, ok := parseHandle(raw); ok && (rpid != pid || rtmp != tmp) {
			stopIfOurs(stateDir, pid, tmp)
			return
		}
	}
	n, ok := retirable(stateDir, pid, tmp)
	if !ok {
		return
	}
	bridgeStop(n, tmp, authDir)
	os.Remove(d.State)
}

// argvOfPID reads the argv the ownership checks use; a test swaps in a reader
// that cannot answer for a pid, as an unreadable table or a row without argv
// does.
var argvOfPID = util.ArgvOf

// ownedDaemon distinguishes a non-owner or dead PID from an unreadable PID
// that might still own the daemon.
func ownedDaemon(pid int, match func([]string) bool) (yours, known bool) {
	if pid <= 0 {
		return false, true
	}
	if argv, ok := argvOfPID(pid); ok {
		return match(argv), true
	}
	return false, proc.Probe(pid) == proc.Gone
}
