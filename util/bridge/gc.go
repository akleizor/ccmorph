package bridge

import (
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util"
)

// LinesNameBridge returns a predicate for util.GCStale that reports whether
// any ps command line names a live bridge owning scratch dir d, across all
// built-in and registered external drivers plus the legacy core daemon.
func LinesNameBridge(state string) func(lines []string, dir string) bool {
	drivers := AllBridgeDriversIn(state)
	return func(lines []string, d string) bool {
		return linesNameBridge(drivers, lines, d)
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
		if len(words) >= 2 && util.IsLauncherComm(filepath.Base(words[0])) && words[1] == agyServe {
			return true
		}
	}
	for _, driver := range drivers {
		if driver.lifecycle.namesDir(line, d) {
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
