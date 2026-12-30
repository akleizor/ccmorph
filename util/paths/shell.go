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
	return ShellSingleQuote(s)
}

// ShellSingleQuote always encloses s in single quotes, even for plain text.
func ShellSingleQuote(s string) string {
	return quoteWith(s, `'\''`)
}

var (
	shellSafePath = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=-]+$`)
	shellSafeArg  = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
)

// ShellQuotePath preserves the completion and uninstall hint spelling. It
// leaves : @ % + = bare as well as the characters ShellQuote leaves bare.
func ShellQuotePath(s string) string {
	if shellSafePath.MatchString(s) {
		return s
	}
	return ShellSingleQuote(s)
}

// ShellQuoteWord uses the same bare characters as ShlexQuote, with a
// backslash escape for embedded apostrophes instead of double quotes.
func ShellQuoteWord(s string) string {
	if shellSafeArg.MatchString(s) {
		return s
	}
	return ShellSingleQuote(s)
}

// ShellQuoteZshWord spells a command argument for bash or zsh. A comma may
// stay bare, but a leading = must be quoted to prevent zsh command expansion.
func ShellQuoteZshWord(s string) string {
	if strings.HasPrefix(s, "=") {
		return ShellSingleQuote(s)
	}
	return ShellQuoteWord(s)
}

// ShlexQuote matches Python's shlex.quote spelling, including the double
// quotes it uses around each embedded apostrophe.
func ShlexQuote(s string) string {
	if shellSafeArg.MatchString(s) {
		return s
	}
	return quoteWith(s, `'"'"'`)
}

func quoteWith(s, apostrophe string) string {
	return "'" + strings.ReplaceAll(s, "'", apostrophe) + "'"
}
