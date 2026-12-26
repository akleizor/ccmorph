package util

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

// A gateway profile's adapter is shared by every session on that profile: one
// adapter per (profile, conf content, core binary), however many sessions or
// models run on it (the adapter's shim prepares newly requested models on
// demand). The mechanism is the shared bridge's: a mutex file, a
// users file every session holds LOCK_SH on, and a record naming the adapter.
// The last session out stops the adapter; one that dies without releasing —
// SIGKILL, a crash — leaves an adapter that notices, by itself, that nobody holds
// the users file any more and exits (SharedAdapterIdle).

// SharedAdapter is one session's use of a shared adapter.
type SharedAdapter struct {
	PID     int
	Port    string // "" for a native profile, which runs no adapter
	Native  bool
	Refused bool   // the adapter's own refusal was the whole message
	Log     string // the adapter's stable log
	sharedDaemon
	// hold names this session's users file in the process table for `ccmorph hop`.
	hold *sessionHold
	role holdRole
}

// holdSession starts this use's marker on the adapter it holds. A session
// without its own marker is exactly the session `ccmorph hop` can no longer
// name, so a marker that cannot land refuses the acquisition rather than
// silently losing the #257 guard (#1022). A subagent's marker is the same
// lifetime, marked --subagent so the hop never reads it as the session's own.
func (a *SharedAdapter) holdSession(core, name string, errw io.Writer) bool {
	h, ok := startSessionHold(core, a.usersPath(), a.role)
	if !ok {
		fmt.Fprintf(errw, "ccmorph: could not keep a hold on the shared adapter for '%s'; session not started.\n", name)
		return false
	}
	a.hold = h
	return true
}

// endHold stops this session's marker and closes the pipe the launcher kept.
func (a *SharedAdapter) endHold() {
	if a.hold == nil {
		return
	}
	endSessionHold(a.hold.pid, a.usersPath())
	a.hold.in.Close()
	a.hold = nil
}

// AdapterBase is the path a key's adapter state hangs off: the record, and
// base+".lock", base+".users" and base+".log" beside it. It is also the marker
// the adapter carries in its argv (`--shared <base>`), which is how an owner
// is proven.
func AdapterBase(root, name, key string) string {
	return filepath.Join(root, "."+name+".adapter."+key)
}

// adapterProfileFromUsers is the profile a shared adapter's users file names:
// <root>/.<name>.adapter.<key>.users, the shape AdapterBase builds. A profile
// name holds no dot, so the name is the segment between the leading dot and
// ".adapter."; any other path names no profile.
func adapterProfileFromUsers(path string) string {
	rest, ok := strings.CutSuffix(filepath.Base(path), ".users")
	if !ok || !strings.HasPrefix(rest, ".") {
		return ""
	}
	name, key, ok := strings.Cut(rest[1:], ".adapter.")
	if !ok || name == "" || key == "" || strings.ContainsAny(name, `/\`) {
		return ""
	}
	return name
}

// AdapterFiles are every shared-adapter file of a profile under root, whatever
// its key: rm deletes and mv moves them with the profile. A profile name holds
// no dot, so ".<name>.adapter." names no other profile's files.
func AdapterFiles(root, name string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "."+name+".adapter.*"))
	return files
}

// AdapterKey is everything that makes two adapters identical: the profile, the
// profile's conf (a rotated key or base_url is a new adapter) and the core
// binary (an upgrade is a new adapter). One adapter serves every model on the
// profile.
func AdapterKey(name, confPath, core string) string {
	h := sha256.New()
	conf, _ := os.ReadFile(confPath)
	identity := core
	if fi, err := os.Stat(core); err == nil {
		identity += fmt.Sprintf(" %d %d", fi.ModTime().UnixNano(), fi.Size())
	}
	for _, part := range []string{name, string(conf), identity} {
		fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// adapterOwns is whether pid runs an adapter started with `--shared base`,
// read from that pid's own argv argument by argument. known is false when the
// read cannot answer for a pid that exists; doubt is read as alive.
func adapterOwns(pid int, base string) (yours, known bool) {
	return ownedDaemon(pid, func(argv []string) bool {
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "--shared" && argv[i+1] == base {
				return true
			}
		}
		return false
	})
}

func parseAdapterRecord(raw string) (pid int, port string, ok bool) {
	f := strings.Fields(raw)
	if len(f) != 2 {
		return 0, "", false
	}
	n, err := strconv.Atoi(f[0])
	if err != nil || n <= 0 || f[1] == "" {
		return 0, "", false
	}
	return n, f[1], true
}

// stopProcess is TERM, 12 s for the process to stop its own child, then KILL.
func stopProcess(pid int) {
	if pid <= 0 {
		return
	}
	alive := func() bool { return proc.Probe(pid) == proc.Alive }
	syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; alive() && i < 240; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if alive() {
		syscall.Kill(pid, syscall.SIGKILL)
		for i := 0; alive() && i < 40; i++ {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// AcquireAdapter returns the running adapter for name or starts one (preparing
// model on cold start), and holds this session's use of it until Release. The
// result's Port/Native/Refused say what `util adapter-start` would have printed;
// ok is false when the adapter did not start (its reason is already on errw).
// Its hold names the profile `ccmorph hop` reports for the session, so it is
// the session launcher's own profile that may call this.
func AcquireAdapter(core, root, name, model, confPath string, errw io.Writer) (*SharedAdapter, bool) {
	return acquireAdapter(core, root, name, model, confPath, holdSession, errw)
}

// AcquireAdapterForSubagent is AcquireAdapter for an adapter a subagent pick
// joins or starts: the same lifetime and the same refusal when its hold cannot
// land, but the hold is marked so `ccmorph hop` never answers with the
// subagent's profile instead of the profile the session itself runs on (#1022).
func AcquireAdapterForSubagent(core, root, name, model, confPath string, errw io.Writer) (*SharedAdapter, bool) {
	return acquireAdapter(core, root, name, model, confPath, holdSubagent, errw)
}

func acquireAdapter(core, root, name, model, confPath string, role holdRole, errw io.Writer) (*SharedAdapter, bool) {
	base := AdapterBase(root, name, AdapterKey(name, confPath, core))
	a := &SharedAdapter{sharedDaemon: sharedDaemon{state: base}, Log: base + ".log", role: role}
	if os.MkdirAll(root, 0o700) != nil {
		fmt.Fprintf(errw, "ccmorph: '%s': could not create %s.\n", name, root)
		return a, false
	}
	mu, users, _, err := a.acquire(false)
	if mu != nil {
		defer mu.Close()
	}
	if err != nil {
		fmt.Fprintf(errw, "ccmorph: %v\n", err)
		return a, false
	}
	if raw, err := a.readRecord(); err == nil {
		if pid, port, ok := parseAdapterRecord(raw); ok {
			if yours, known := adapterOwns(pid, base); yours || !known {
				a.PID, a.Port, a.users = pid, port, users
				if !a.holdSession(core, name, errw) {
					users.Close()
					return a, false
				}
				return a, true
			}
		}
		os.Remove(base) // a record of an adapter that is gone
	}
	os.Remove(a.Log) // one adapter's lifetime of log, never an ever-growing file
	var out bytes.Buffer
	code := spawnAdapter(core, name, model, []string{"--shared", base}, true, a.Log, &out, errw)
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch {
		case line == Refused:
			a.Refused = true
		case k == "PID":
			a.PID, _ = strconv.Atoi(v)
		case k == "PORT":
			a.Port = v
		case line == "NATIVE=1":
			a.Native = true
		}
	}
	if code != 0 {
		users.Close()
		return a, false
	}
	if a.Native {
		// The one this call just started, which nothing needs: no session joins a
		// native profile's adapter, so nothing records it.
		stopProcess(a.PID)
		users.Close()
		return a, true
	}
	if err := a.writeRecord(strconv.Itoa(a.PID), a.Port); err != nil {
		// An adapter nobody recorded would be started again by the next launch.
		stopProcess(a.PID)
		users.Close()
		fmt.Fprintf(errw, "ccmorph: could not record the adapter for '%s' in %s (%v); stopped it.\n", name, base, err)
		return a, false
	}
	a.users = users
	if !a.holdSession(core, name, errw) {
		// The mutex kept every other session out, so this one is the only user:
		// the adapter it just started and recorded is nobody's.
		stopProcess(a.PID)
		removeAdapterRecord(a.sharedDaemon, a.PID)
		users.Close()
		return a, false
	}
	return a, true
}

// Release ends this session's use; the last user out stops the adapter. It
// never signals an adapter another session holds, and never a pid that does not
// run this one. This session's marker goes first, while the mutex keeps every
// acquire out: the last-user test below would see the marker's own shared lock
// otherwise, and a marker left behind would keep the adapter alive after its
// session died.
func (a *SharedAdapter) Release() {
	if a == nil || a.users == nil {
		return
	}
	a.release(a.endHold, func() {
		if yours, known := adapterOwns(a.PID, a.state); known {
			if yours {
				stopProcess(a.PID)
			}
			removeAdapterRecord(a.sharedDaemon, a.PID)
		}
	})
}

func removeAdapterRecord(d sharedDaemon, pid int) {
	if raw, err := d.readRecord(); err == nil {
		if recorded, _, ok := parseAdapterRecord(raw); ok && recorded == pid {
			os.Remove(d.state)
		}
	}
}

// SharedAdapterIdle is the shared adapter's own check, run on its poll: true
// once no session holds the users file, after taking its record out (only a
// record that names pid). It runs under the mutex, so a session joining at
// this moment either holds the file already or waits for the record's removal
// and starts its own. A mutex it cannot take is a start or a stop in progress:
// not idle yet. A file it cannot read is held: doubt never ends an adapter. Files that are
// gone (rm, mv) end it.
func SharedAdapterIdle(base string, pid int) bool {
	d := sharedDaemon{state: base}
	mu, err := openLockedFile(d.mutexPath(), os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		// rm and mv take the files with the profile: an adapter whose files are
		// gone has no sessions to wait for. Any other failure is doubt.
		return os.IsNotExist(err)
	}
	defer mu.Close()
	if othersHold(d.usersPath()) {
		return false
	}
	removeAdapterRecord(d, pid)
	return true
}
