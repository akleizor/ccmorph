package paths

import (
	"regexp"
	"strings"
)

var shellSafeWord = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// ShellQuote returns s as one literal POSIX shell word.
func ShellQuote(s string) string {
	if shellSafeWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
