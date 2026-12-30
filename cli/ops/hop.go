package ops

import (
	"context"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util"
)

type psRow struct {
	ppid int
	comm string
	args string
}

func processTableWithin(ctx context.Context) map[int]psRow {
	rows := map[int]psRow{}
	if !util.WalkProcessTable(ctx, func(pid, ppid int, comm, args string) {
		rows[pid] = psRow{ppid: ppid, comm: comm, args: args}
	}) {
		return nil
	}
	return rows
}

func processTable() map[int]psRow { return processTableWithin(context.Background()) }

var shellComm = regexp.MustCompile(`^-?(zsh|bash|sh|dash)$`)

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
				if !shellComm.MatchString(base) && !util.IsLauncherComm(base) {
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
		if util.IsLauncherComm(filepath.Base(p.comm)) {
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

// SessionAdapter is the profile of the private/guarded adapter <launcher>
// started, read from its argv in t; "" when there is none.
func SessionAdapter(t ProcTable, launcher int) string {
	parent := regexp.MustCompile(`(?:^|\s)--parent-pid[= ]` + strconv.Itoa(launcher) + `(?:\s|$)`)
	for _, pid := range sortedPids(t) {
		r := t[pid]
		if r.ppid == launcher || parent.MatchString(r.args) {
			if m := adapterArgv.FindStringSubmatch(r.args); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

// adapterProfile is the profile an adapter's argv names: the core runs
// `ccmorph-core adapter <profile>`, the older build `ccmorph-adapter <profile>`,
// either possibly behind the interpreter a shebang script runs through.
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
func findAdapter(t map[int]psRow, profile string) int {
	for _, pid := range sortedPids(t) {
		if adapterArgv.FindString(t[pid].args) == "" {
			continue
		}
		if argv, ok := util.ArgvOf(pid); ok {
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
