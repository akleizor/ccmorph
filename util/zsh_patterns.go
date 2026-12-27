package util

import (
	"strings"
)

// casePhase is where a case frame is in its statement.
type casePhase uint8

const (
	caseSubject  casePhase = iota // case WORD in
	casePatterns                  // after in or ;; and before the next pattern
	casePattern                   // text: inside a pattern, up to its )
	caseBody                      // the commands after a pattern's )
)

// patterns reads a byte between a case's in (or ;;) and its next pattern.
func (l *lexer) patterns(f *lexFrame, i int) int {
	switch l.src[i] {
	case ' ', '\t', '\n':
		return i
	case '#':
		return l.comment(i, strings.IndexByte(l.src[i:], '\n')+i)
	}
	f.phase, f.word, f.lead, f.depth = casePattern, i, l.src[i] == '(', 0
	return i - 1 // read this byte as the pattern's first
}

// pattern reads a byte of a case pattern. Its blanks and | are pattern bytes;
// the ) that closes it starts the item's commands. A pattern that begins with (
// may end at that group's ), as `(a|b) cmd` does, or go on, as `(#i)x)` does.
// esac where a pattern would begin ends the statement.
func (l *lexer) pattern(f *lexFrame, i int) int {
	c := l.src[i]
	if w := l.src[f.word:i]; f.depth == 0 && strings.IndexByte(" \t\n;&|)<>", c) >= 0 && (w == "esac" || w == "}") {
		l.pop()
		return i - 1
	}
	switch c {
	case '\\':
		return i + 1
	case '$':
		return l.dollar(i, false)
	case '\'':
		l.push(&lexFrame{kind: squoteFrame})
	case '"':
		l.push(&lexFrame{kind: dquoteFrame})
	case '`':
		return l.backquote(i, false)
	case '(':
		f.depth++
	case ')':
		if f.depth > 0 {
			f.depth--
			if f.depth > 0 || !f.lead || strings.IndexByte(" \t\n;", l.src[i+1]) < 0 {
				f.lead = f.lead && f.depth > 0
				return i
			}
		}
		f.phase, f.word, f.tokenStart, f.cmdPos = caseBody, -1, true, true
	}
	return i
}
