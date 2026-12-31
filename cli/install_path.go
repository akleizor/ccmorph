package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

// ccmorphBinary is one ccmorph executable found on PATH or in Homebrew's
// prefix. The version is read lazily, only when more than one candidate needs
// comparing, so a clean single install starts no child process.
type ccmorphBinary struct {
	path     string
	info     os.FileInfo
	version  string
	homebrew bool
}

// ccmorphInstallWarnings reports stale or duplicate ccmorph installs that can
// make `ccmorph` on PATH run a different release from the one updated. Each
// warning names the shadowing path and the command that removes that copy.
func ccmorphInstallWarnings() []string {
	pathBins, brewExtras := scanCcmorphInstalls(os.Getenv("PATH"), os.Getenv("HOMEBREW_PREFIX"))
	if len(pathBins) == 0 {
		return nil
	}
	needVersions := len(pathBins) > 1 || len(brewExtras) > 0
	if !needVersions {
		return nil
	}
	for i := range pathBins {
		pathBins[i].version = bridge.BinaryFileVersion(pathBins[i].path)
	}
	for i := range brewExtras {
		brewExtras[i].version = bridge.BinaryFileVersion(brewExtras[i].path)
	}

	active := pathBins[0]
	others := append([]ccmorphBinary{}, pathBins[1:]...)
	others = append(others, brewExtras...)
	if winner, ok := newestNewerBinary(active, others); ok {
		return []string{staleShadowWarning(active, winner)}
	}
	if len(pathBins) > 1 {
		return []string{multiplePathWarning(active, pathBins[1:])}
	}
	return nil
}

// scanCcmorphInstalls returns the distinct ccmorph executables on PATH in
// lookup order, plus Homebrew-prefix executables not already on PATH. Files
// that resolve to the same executable (symlinks or hardlinks) count once.
func scanCcmorphInstalls(pathEnv, brewPrefix string) (pathBins, brewExtras []ccmorphBinary) {
	var brewCands []ccmorphBinary
	if brewPrefix != "" {
		for _, p := range []string{
			filepath.Join(brewPrefix, "bin", "ccmorph"),
			filepath.Join(brewPrefix, "opt", "ccmorph", "libexec", "bin", "ccmorph"),
			filepath.Join(brewPrefix, "opt", "ccmorph", "bin", "ccmorph"),
		} {
			info, ok := executableCcmorphInfo(p)
			if !ok {
				continue
			}
			if findSameBinary(brewCands, info) >= 0 {
				continue
			}
			brewCands = append(brewCands, ccmorphBinary{path: p, info: info, homebrew: true})
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, "ccmorph")
		info, ok := executableCcmorphInfo(p)
		if !ok || findSameBinary(pathBins, info) >= 0 {
			continue
		}
		b := ccmorphBinary{path: p, info: info}
		if findSameBinary(brewCands, info) >= 0 {
			b.homebrew = true
		}
		pathBins = append(pathBins, b)
	}
	for _, c := range brewCands {
		if findSameBinary(pathBins, c.info) >= 0 || findSameBinary(brewExtras, c.info) >= 0 {
			continue
		}
		brewExtras = append(brewExtras, c)
	}
	return pathBins, brewExtras
}

func executableCcmorphInfo(p string) (os.FileInfo, bool) {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil, false
	}
	return info, true
}

func findSameBinary(list []ccmorphBinary, info os.FileInfo) int {
	for i := range list {
		if os.SameFile(list[i].info, info) {
			return i
		}
	}
	return -1
}

func newestNewerBinary(active ccmorphBinary, candidates []ccmorphBinary) (ccmorphBinary, bool) {
	var best ccmorphBinary
	found := false
	for _, c := range candidates {
		if !installVersionNewer(c.version, active.version) {
			continue
		}
		if !found || installVersionNewer(c.version, best.version) {
			best, found = c, true
		}
	}
	return best, found
}

func staleShadowWarning(active, winner ccmorphBinary) string {
	label := "ccmorph"
	if winner.homebrew {
		label = "Homebrew ccmorph"
	}
	return "stale ccmorph at " + withInstallVersion(active) +
		" shadows newer " + label + " at " + withInstallVersion(winner) +
		" on PATH; remove the stale copy with: rm -- " + paths.ShellQuote(active.path)
}

func multiplePathWarning(active ccmorphBinary, extras []ccmorphBinary) string {
	parts := make([]string, 0, len(extras))
	targets := make([]string, 0, len(extras))
	for _, e := range extras {
		parts = append(parts, withInstallVersion(e))
		targets = append(targets, paths.ShellQuote(e.path))
	}
	return "multiple ccmorph binaries are on PATH: " + withInstallVersion(active) +
		" comes first and shadows " + strings.Join(parts, ", ") +
		"; remove the extra copy with: rm -- " + strings.Join(targets, " ")
}

func withInstallVersion(b ccmorphBinary) string {
	if b.version == "" {
		return b.path
	}
	return b.path + " (v" + b.version + ")"
}

func installVersionNewer(candidate, baseline string) bool {
	cv, cok := parseInstallVersion(candidate)
	bv, bok := parseInstallVersion(baseline)
	if !cok || !bok {
		return false
	}
	for i := range 3 {
		if cv[i] != bv[i] {
			return cv[i] > bv[i]
		}
	}
	return false
}

func parseInstallVersion(s string) ([3]int, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// noteInstallMismatch warns once per launch about a shadowed or duplicate
// install without blocking the session (#2337).
func (l *runtimeEnv) noteInstallMismatch() {
	if l.installOnce == nil {
		l.installOnce = &sync.Once{}
	}
	l.installOnce.Do(func() {
		for _, w := range ccmorphInstallWarnings() {
			l.warn("warning: " + w)
		}
	})
}
