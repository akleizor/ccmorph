package rc

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/proc"
)

// ProcImageFunc reads a process's executable path and complete argv. A false
// ok means the process image could not be read: ownership is unknown, never
// proven absent.
type ProcImageFunc func(pid int) (exe string, argv []string, ok bool)

// ProcStartedFunc reads a process's kernel start token. A false ok means the
// token could not be read.
type ProcStartedFunc func(pid int) (started string, ok bool)

// ProcProbeFunc reads a process's liveness as Gone, Alive or Unknown.
type ProcProbeFunc func(pid int) proc.State

// OwnershipState is the result of proving a PID is the adapter for one profile
// beside one edge. Unknown is the zero value so a failed or omitted lookup is
// never mistaken for a proven mismatch.
type OwnershipState int

const (
	// OwnershipUnknown means the process image could not be read; ownership
	// is unproven, so the process must be treated as possibly ours.
	OwnershipUnknown OwnershipState = iota
	// OwnershipOwned means the process image proves it is the adapter for the
	// requested profile and edge.
	OwnershipOwned
	// OwnershipUnrelated means the process image was readable and proves it is
	// not that adapter.
	OwnershipUnrelated
)

// ProcessMatch validates adapter ownership and edge identity through injectable
// process-table lookups. The zero ProcessMatch reads the live system through
// util.ProcImage, agentproxy.ProcStarted and util/proc.Probe; tests replace the
// fields so ownership decisions are deterministic.
type ProcessMatch struct {
	Image   ProcImageFunc
	Started ProcStartedFunc
	Probe   ProcProbeFunc
}

// ImageOf reads pid's executable path and argv, refusing non-positive PIDs
// before any lookup.
func (m ProcessMatch) ImageOf(pid int) (string, []string, bool) {
	if pid <= 0 {
		return "", nil, false
	}
	if m.Image != nil {
		return m.Image(pid)
	}
	return util.ProcImage(pid)
}

// StartedAt reads pid's kernel start token, refusing non-positive PIDs before
// any lookup.
func (m ProcessMatch) StartedAt(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	if m.Started != nil {
		return m.Started(pid)
	}
	return agentproxy.ProcStarted(pid)
}

// ProbeState reads pid's liveness, treating Unknown as neither Gone nor Alive.
func (m ProcessMatch) ProbeState(pid int) proc.State {
	if m.Probe != nil {
		return m.Probe(pid)
	}
	return proc.Probe(pid)
}

// Ownership reports whether pid is provably the ccmorph-core adapter started
// for profile beside edge, per the process's own executable and argv. An
// unreadable process is OwnershipUnknown, not OwnershipUnrelated, so callers
// cannot treat an unproven lookup as permission to start a second adapter.
func (m ProcessMatch) Ownership(pid int, profile string, edge int) OwnershipState {
	if pid <= 0 {
		return OwnershipUnrelated
	}
	if profile == "" || edge <= 0 {
		return OwnershipUnknown
	}
	exe, argv, ok := m.ImageOf(pid)
	if !ok {
		return OwnershipUnknown
	}
	if AdapterMatchesImage(exe, argv, profile, edge) {
		return OwnershipOwned
	}
	return OwnershipUnrelated
}

// EdgeIdentity reports whether the process at pid still carries the kernel
// start token started. A missing, unreadable or changed token is false, so a
// reused PID is never mistaken for the edge that was there before.
func (m ProcessMatch) EdgeIdentity(pid int, started string) bool {
	if pid <= 0 || started == "" {
		return false
	}
	current, ok := m.StartedAt(pid)
	return ok && current != "" && current == started
}

// AdapterMatchesImage reports whether a process image is the ccmorph-core
// adapter for profile beside edge: its executable and argv[0] name
// ccmorph-core, its command is `adapter`, its single positional operand is
// profile, and the adapter's own argument parser resolves --parent-pid to edge.
// A profile or edge word found anywhere else in argv is no proof.
func AdapterMatchesImage(exe string, argv []string, profile string, edge int) bool {
	if profile == "" || edge <= 0 || len(argv) < 2 {
		return false
	}
	if filepath.Base(exe) != "ccmorph-core" || filepath.Base(argv[0]) != "ccmorph-core" {
		return false
	}
	if argv[1] != "adapter" {
		return false
	}
	gotProfile, parentPID, ok := parseAdapterArgs(argv[2:])
	return ok && gotProfile == profile && parentPID == edge
}

// parseAdapterArgs mirrors adapter.parseArgs for the identity fields ownership
// checks: options may appear anywhere, --opt=value and --opt value are both
// accepted for value-taking options, value-taking options swallow the next
// argument unconditionally, and every --parent-pid occurrence overwrites the
// previous one (the last one is the adapter's live parent PID). An invalid
// invocation that the adapter itself would refuse makes ownership false.
func parseAdapterArgs(args []string) (profile string, parentPID int, ok bool) {
	var positional []string
	inboundToken, tokenFile := false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			if arg == "-h" {
				return "", 0, false
			}
			positional = append(positional, arg)
			continue
		}
		name, val, hasVal := strings.Cut(arg, "=")
		value := func() (string, bool) {
			if hasVal {
				return val, true
			}
			if i+1 >= len(args) {
				return "", false
			}
			i++
			return args[i], true
		}
		switch name {
		case "--parent-pid":
			v, vok := value()
			if !vok {
				return "", 0, false
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", 0, false
			}
			parentPID = n
		case "--shared", "--model", "--ensure-config", "--ensure-identity":
			if _, vok := value(); !vok {
				return "", 0, false
			}
		case "--inbound-token-file":
			if _, vok := value(); !vok {
				return "", 0, false
			}
			tokenFile = true
		case "--ensure-port", "--port":
			v, vok := value()
			if !vok {
				return "", 0, false
			}
			if _, err := strconv.Atoi(v); err != nil {
				return "", 0, false
			}
		case "--print-config", "--auto":
			// Boolean flags take no value; parseArgs accepts any =value suffix.
		case "--inbound-token":
			inboundToken = true
		case "--help":
			return "", 0, false
		default:
			return "", 0, false
		}
	}
	if len(positional) != 1 || (inboundToken && tokenFile) {
		return "", 0, false
	}
	return positional[0], parentPID, true
}
