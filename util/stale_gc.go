package util

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// GCStale is `util gc-stale <state dir> <profiles dir> <tmp dir>`: best-effort reaping of
// state a killed launch left behind. Relay signals go once their owning launcher is
// dead and they are a minute old. Session env files carry credentials and live
// milliseconds (their reader removes them on sight), so a minute-old one in TMPDIR
// or the state run dir was orphaned by a killed launcher and goes (#142). A
// session-end record — the id of a session that just ended, read once by its
// launcher for the resume hint — goes the same way (#285). A
// private session's view — its real transcripts, history and shell snapshots —
// goes once the claude that ran from it is gone and it is a minute old; a view
// naming no claude is left alone, however old (#166). Gone is identity, not
// the number alone: the OS hands a dead pid's number to any later process, and
// a same-user one answers kill(pid, 0) just the same. So the holder is never
// asked what its command line says: a grep over notes, an editor on a
// claude.md and another Claude Code session that recycled the number all name
// claude (#206). It is asked when it started. A relay's name carries the
// launch's own clock, so a launcher that started more than a minute after it
// is not the one it names. A view keeps the kernel's own mark of its claude's
// start beside the record, so a holder whose mark differs is not that claude;
// no wall-clock step or filesystem clock moves that mark, while a record's
// mtime is a filesystem's clock read against the kernel's (#218). A time the
// table cannot read reads as the owner, and a view with no readable mark or a
// relay name with no readable clock keeps kill alone: the sweep never takes
// live state on a guess (#189).
// Launch-settings overlays and provider bridge dirs carry
// credentials, so they go after 12h unless a live process still names them;
// the process table is read only when something is old, at most once for the
// view and relay sweeps and once for the overlays' and bridges' scan.
// gcScanLimit bounds the process scan GCStale makes on the launch path, the
// bound runningAdapter's table read has (GH-467).
const gcScanLimit = time.Second

// gcProcessScan answers the one scan the overlay and bridge sweep makes.
// Production runs psOutput; a test about the sweep's file handling answers
// the scan itself, so a ps slower than gcScanLimit under a loaded CI host
// cannot keep a candidate the test is not about (#1414).
var gcProcessScan = psOutput

func GCStale(state, profiles, tmp string) {
	now := time.Now()
	old := func(p string, age time.Duration) bool {
		fi, err := os.Lstat(p)
		return err == nil && fi.Mode()&os.ModeSymlink == 0 && now.Sub(fi.ModTime()) >= age
	}

	// holds reports whether pid still runs the process a record's time names:
	// alive, and started no later than a minute after that time. A pid the
	// table cannot place, or one whose start it cannot read, holds: the sweep
	// never takes live state on a guess (#189).
	var tab map[int]psRow
	read := false
	holds := func(pid int, since time.Time) bool {
		if proc.Probe(pid) != proc.Alive {
			return false
		}
		if !read {
			tab, read = processTableWithStart(), true
		}
		r, ok := tab[pid]
		return !ok || r.start.IsZero() || !r.start.After(since.Add(time.Minute))
	}

	relays, _ := filepath.Glob(filepath.Join(paths.GlobQuote(state), ".reswitch.*"))
	for _, f := range relays {
		// The name is <launcher pid>.<launch seconds>_<microseconds>.<random>
		// (cli/run.go): the launch's own clock, so the launcher that queued it
		// started no later than that. A name with no readable clock — an older
		// build's, or a stray file — keeps the kill check alone.
		owner, rest, _ := strings.Cut(strings.TrimPrefix(filepath.Base(f), ".reswitch."), ".")
		pid, err := strconv.Atoi(owner)
		stamp, _, _ := strings.Cut(rest, ".")
		secS, usecS, hasUsec := strings.Cut(stamp, "_")
		sec, serr := strconv.ParseInt(secS, 10, 64)
		usec := 0
		if hasUsec {
			usec, _ = strconv.Atoi(usecS)
		}
		if err != nil || !paths.IsFile(f) || !old(f, time.Minute) {
			continue
		}
		if serr != nil {
			if proc.Probe(pid) == proc.Alive {
				continue
			}
		} else if holds(pid, time.Unix(sec, int64(usec)*1000)) {
			continue
		}
		_ = os.Remove(f)
	}

	// Live session registry files (<state>/sessions/<relay_id>.json) follow the
	// same relay_id ownership rule as .reswitch.* files.
	if sessDir, err := os.ReadDir(filepath.Join(state, "sessions")); err == nil {
		for _, e := range sessDir {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			f := filepath.Join(state, "sessions", e.Name())
			stem := strings.TrimSuffix(e.Name(), ".json")
			owner, rest, _ := strings.Cut(stem, ".")
			pid, err := strconv.Atoi(owner)
			stamp, _, _ := strings.Cut(rest, ".")
			secS, usecS, hasUsec := strings.Cut(stamp, "_")
			sec, serr := strconv.ParseInt(secS, 10, 64)
			usec := 0
			if hasUsec {
				usec, _ = strconv.Atoi(usecS)
			}
			if err != nil || !paths.IsFile(f) || !old(f, time.Minute) {
				continue
			}
			if serr != nil {
				if proc.Probe(pid) == proc.Alive {
					continue
				}
			} else if holds(pid, time.Unix(sec, int64(usec)*1000)) {
				continue
			}
			_ = os.Remove(f)
		}
	}

	overlays, _ := filepath.Glob(filepath.Join(paths.GlobQuote(profiles), "*", "cache", "launch-settings.*"))
	var bridges, envs, ends, views, agentRuns []string
	ents, _ := os.ReadDir(tmp)
	bridgePrefix := bridgeScratchPrefix()
	for _, e := range ents {
		switch n := e.Name(); {
		case strings.HasPrefix(n, "ccmorph-launch-settings."):
			overlays = append(overlays, filepath.Join(tmp, n))
		case strings.HasPrefix(n, bridgePrefix):
			bridges = append(bridges, filepath.Join(tmp, n))
		case strings.HasPrefix(n, "ccmorph-session-env."):
			envs = append(envs, filepath.Join(tmp, n))
		case strings.HasPrefix(n, "ccmorph-session-end."):
			ends = append(ends, filepath.Join(tmp, n))
		case strings.HasPrefix(n, "ccmorph-private."):
			views = append(views, filepath.Join(tmp, n))
		}
	}
	// The run dir is read by name, never globbed: a state dir can hold glob
	// metacharacters (#113), and the env file and the private view land there
	// when TMPDIR cannot be written (#140).
	if run, err := os.ReadDir(filepath.Join(state, "run")); err == nil {
		for _, e := range run {
			switch n := e.Name(); {
			case strings.HasPrefix(n, "ccmorph-session-env."):
				envs = append(envs, filepath.Join(state, "run", n))
			case strings.HasPrefix(n, "ccmorph-private."):
				views = append(views, filepath.Join(state, "run", n))
			case strings.HasPrefix(n, "agent-proxy."):
				agentRuns = append(agentRuns, filepath.Join(state, "run", n))
			}
		}
	}
	for _, f := range envs {
		if paths.IsFile(f) && old(f, time.Minute) {
			_ = os.Remove(f)
		}
	}
	// A session-end record is consumed the instant its launcher's claude exits;
	// a minute-old one belongs to a launcher that died before it could read it.
	for _, f := range ends {
		if paths.IsFile(f) && old(f, time.Minute) {
			_ = os.Remove(f)
		}
	}
	// A private view goes once the claude that ran from it is gone and it is a
	// minute old, and stays however old it is while that claude lives: the
	// view holds a live session's transcripts. The holder is known by the
	// kernel's own mark of when it started, never by a word in its command
	// line (#206) and never by a clock: the helper reads that mark the moment
	// claude starts and keeps it beside the record, and the sweep reads it
	// again for the pid now. It is the same kernel field, which no wall-clock
	// step and no filesystem's clock can move, so the same mark is the same
	// claude and another mark is a later process that took the number. The
	// record's mtime is a filesystem's clock against the kernel's, two clocks
	// nothing keeps in step, so it names no one (#218). A mark the sweep
	// cannot read now, and a record with no mark beside it (written by a build
	// older than the mark, or one whose mark failed to write), is cannot-tell,
	// which holds while the pid lives: the sweep never takes live state on a
	// guess, and such a view goes once the number is free (#189). A view with
	// no record is never reaped: this build writes the record before claude
	// writes anything into the view, so a record-less view either predates the
	// record or failed to write it, and either can still be a live session
	// whose transcripts age while claude idles (#166).
	for _, d := range views {
		if !paths.IsDir(d) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, privateOwner))
		if err != nil {
			continue
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
		if perr != nil || pid <= 0 || !old(d, time.Minute) {
			continue // unreadable owner, or under a minute
		}
		switch proc.Probe(pid) {
		case proc.Unknown:
			continue // a pid that cannot be signalled may be the live owner: never on a guess
		case proc.Alive:
			want, merr := os.ReadFile(filepath.Join(d, privateOwnerStart))
			cur, ok := ProcStartToken(pid)
			if merr != nil || strings.TrimSpace(string(want)) == "" || !ok || cur == strings.TrimSpace(string(want)) {
				continue // the claude that runs from it lives, or cannot-tell
			}
		}
		_ = os.RemoveAll(d)
	}
	// An agent proxy's run dir (run/agent-proxy.<launcher pid>, cli/agentproxy.go)
	// holds the trust bundle and the Bash env file; its launcher removes it on
	// the way out, so one a minute old whose launcher is gone was left by a kill.
	// The launcher's pid is the only owner mark, so a number that answers kill
	// keeps the dir: the sweep never takes live state on a guess (#189).
	for _, d := range agentRuns {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "agent-proxy."))
		if err == nil && pid > 0 && paths.IsDir(d) && old(d, time.Minute) && proc.Probe(pid) == proc.Gone {
			_ = os.RemoveAll(d)
		}
	}
	var (
		live      *string
		liveLines []string
	)
	unknown := false // the one scan cannot be told apart from no scan: it stalled, could not exec, or its table was discarded
	scanOnce := func() bool {
		if unknown {
			return false
		}
		if live == nil {
			// A scan whose ps exited non-zero (*exec.ExitError) is a failed
			// scan: it names nothing, so every old candidate is reaped (#1064).
			// A ps that could not start, timed out past gcScanLimit (#185), or
			// paid the pipe grace (#449/#1064) cannot tell, so it keeps every
			// candidate for the next launch rather than reaping live sessions.
			ctx, cancel := context.WithTimeout(context.Background(), gcScanLimit)
			raw, graced, err := gcProcessScan(ctx, nil, "-axo", "command")
			var exitErr *exec.ExitError
			unknown = ctx.Err() != nil || graced || (err != nil && !errors.As(err, &exitErr))
			cancel()
			if unknown {
				return false
			}
			s := ""
			if err == nil {
				s = string(raw)
				liveLines = strings.Split(s, "\n")
			}
			live = &s
		}
		return true
	}
	for _, f := range overlays {
		if paths.IsFile(f) && old(f, 12*time.Hour) && scanOnce() && !(*live != "" && strings.Contains(*live, f)) {
			_ = os.Remove(f)
		}
	}
	drivers := AllBridgeDriversIn(state)
	for _, d := range bridges {
		// Each driver must recognize its live scratch directory (#1550).
		if paths.IsDir(d) && old(d, 12*time.Hour) && scanOnce() && !linesNameBridge(drivers, liveLines, d) {
			_ = os.RemoveAll(d)
		}
	}
}

func linesNameBridge(drivers []BridgeDriver, lines []string, d string) bool {
	for _, line := range lines {
		if cmdlineNamesBridge(drivers, line, d) {
			return true
		}
	}
	return false
}

func cmdlineNamesBridge(drivers []BridgeDriver, line, d string) bool {
	if d == "" {
		return false
	}
	// Protect the scratch space of a legacy core daemon across upgrades.
	if hasDirArg(line, "--tmp", d) || hasDirArg(line, "-tmp", d) {
		words := strings.Fields(line)
		if len(words) >= 2 && isLauncherComm(filepath.Base(words[0])) && words[1] == agyServe {
			return true
		}
	}
	for _, driver := range drivers {
		if driver.namesDir(line, d) {
			return true
		}
	}
	return false
}

// hasDirArg reports whether line names dir as flag's value, either as the next
// argument (`flag dir`) or joined with `=`, at whole-argument boundaries.
func hasDirArg(line, flag, dir string) bool {
	for off := 0; off < len(line); {
		i := strings.Index(line[off:], flag)
		if i < 0 {
			return false
		}
		i += off
		off = i + len(flag)
		if i > 0 && !cmdSpace(line[i-1]) {
			continue
		}
		j := i + len(flag)
		if j < len(line) && !cmdSpace(line[j]) && line[j] != '=' {
			continue
		}
		if j < len(line) && line[j] == '=' {
			j++
		} else {
			for j < len(line) && cmdSpace(line[j]) {
				j++
			}
		}
		if strings.HasPrefix(line[j:], dir) {
			end := j + len(dir)
			if end == len(line) || cmdSpace(line[end]) {
				return true
			}
		}
	}
	return false
}

func cmdSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' }
