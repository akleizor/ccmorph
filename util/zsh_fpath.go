package util

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// FpathBound reports whether a zsh with this rc and this fpath already
// searches dir for completions: the rc names dir or ccmorph's site-functions
// directory, or fpath (the caller's live FPATH) holds dir or another directory
// with a _ccmorph file. The one owner of the rule (#638): doctor asks it
// in-process and install.sh asks it through `util fpath-bound`, so the two
// verdicts cannot drift apart. An unreadable rc is empty, as doctor reads it,
// so a live fpath still counts.
func FpathBound(rc []byte, dir, fpath string) bool {
	text := string(rc)
	if strings.Contains(text, dir) || strings.Contains(text, "ccmorph/share/zsh/site-functions") {
		return true
	}
	for _, d := range filepath.SplitList(fpath) {
		if d == dir || paths.IsFile(filepath.Join(d, "_ccmorph")) {
			return true
		}
	}
	return false
}

// fpathBoundVerb is `util fpath-bound <rc> <dir>`, a verb install.sh runs for
// its completion hint: exit 0 when the rc or the inherited FPATH leaves dir on
// fpath, 1 when neither does — the status is the verdict, so no output has to
// be parsed. The live FPATH is the installer's own, so a .zshenv that exports
// it counts exactly as it does for doctor.
func fpathBoundVerb(args []string, _ io.Reader, _, _ io.Writer) int {
	if len(args) != 2 {
		return 2
	}
	rc, _ := os.ReadFile(args[0])
	if FpathBound(rc, args[1], os.Getenv("FPATH")) {
		return 0
	}
	return 1
}
