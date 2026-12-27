package util

import (
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// FpathBound reports whether a zsh with this rc and this fpath already
// searches dir for completions: the rc names dir or ccmorph's site-functions
// directory, or fpath (the caller's live FPATH) holds dir or another directory
// with a _ccmorph file. Both doctor and the Go installer call this in-process
// (#638) so their verdicts cannot drift apart.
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
