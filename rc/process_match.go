package rc

import (
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util"
)

// ProcImageFunc reads a process's executable path and complete argv. A false
// ok means the process image could not be read: ownership is unknown, never
// proven absent.
type ProcImageFunc func(pid int) (exe string, argv []string, ok bool)

// ProcStartedFunc reads a process's kernel start token. A false ok means the
// token could not be read.
type ProcStartedFunc func(pid int) (started string, ok bool)

// ProcessMatch validates process identity through injectable process-table
// lookups. The zero ProcessMatch reads the live system through util.ProcImage,
// agentproxy.ProcStarted; tests replace the fields so
// decisions are deterministic.
type ProcessMatch struct {
	Image   ProcImageFunc
	Started ProcStartedFunc
}

func defaultProcessMatch() ProcessMatch {
	return ProcessMatch{Image: util.ProcImage, Started: agentproxy.ProcStarted}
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
