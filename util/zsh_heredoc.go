package util

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// heredoc is a here-document whose body begins after the next newline.
type heredoc struct {
	term   string // the line that ends the body, its quotes removed
	strip  bool   // <<- : leading tabs do not count against term
	quoted bool   // the delimiter is quoted, so the body is data zsh never expands
}

// heredoc reads the << or <<- at i and its delimiter word, and queues the body
// for the next newline. zsh ends that word at a blank or an operator and only
// takes its quotes off, never expanding it: \X is X, '...' is its text, "..."
// is its text as zsh's lexer reads a double-quoted string (dquoteWord), $'...'
// is decoded as zsh decodes it (ansiDecode), and any other $ is a literal
// byte, so $x and $"EOF" end at lines reading $x and $EOF. A word quoted
// anywhere makes the body data (heredocBody). zsh only matches the word
// against lines and never runs it, so its bytes are cut: <<compinit starts
// nothing. A quote in the word that never closes is a parse error, so zsh runs
// nothing from that command on, and the rc is cut from the << to its end
// (unclosed). A << with no word after it is left as it is.
func (l *lexer) heredoc(f *lexFrame, i int) int {
	j := i + 2
	strip := l.src[j] == '-'
	if strip {
		j++
	}
	for l.src[j] == ' ' || l.src[j] == '\t' {
		j++
	}
	var term strings.Builder
	quoted := false
	for j < len(l.src) && strings.IndexByte(" \t\n;&|<>()`", l.src[j]) < 0 {
		switch c := l.src[j]; {
		case c == '$' && l.src[j+1] == '\'':
			end := ansiEnd(l.src, j+2)
			if end < 0 {
				return l.unclosed(i)
			}
			term.WriteString(ansiDecode(l.src[j+2 : end]))
			quoted, j = true, end+1
		case c == '\\' && l.src[j+1] == '\n':
			j += 2 // a backslash-newline joins the lines
		case c == '\\':
			term.WriteByte(l.src[j+1])
			quoted, j = true, j+2
		case c == '\'':
			end := strings.IndexByte(l.src[j+1:], '\'')
			if end < 0 {
				return l.unclosed(i)
			}
			term.WriteString(l.src[j+1 : j+1+end])
			quoted, j = true, j+end+2
		case c == '"':
			text, end := dquoteWord(l.src, j+1, '"')
			if end < 0 {
				return l.unclosed(i)
			}
			term.WriteString(text)
			quoted, j = true, end+1
		default:
			term.WriteByte(c)
			j++
		}
	}
	if term.Len() == 0 && !quoted {
		return i // no delimiter word; <<'' is an empty one and does count
	}
	l.heredocs = append(l.heredocs, heredoc{term: term.String(), strip: strip, quoted: quoted})
	for k := i + 2; k < j; k++ {
		l.drop[k] = l.drop[k] || l.src[k] != '\n' // the word is matched, never run
	}
	f.word, f.tokenStart = -1, false
	return j - 1
}

// unclosed cuts src from i to its end, all but its newlines, and returns the
// index of its last byte, so the lexer reads no further: zsh cannot parse a
// command whose here-document delimiter opens a quote that never closes, so
// it runs nothing from there on.
func (l *lexer) unclosed(i int) int {
	for k := i; k < len(l.src); k++ {
		l.drop[k] = l.drop[k] || l.src[k] != '\n'
	}
	return len(l.src) - 1
}

// ansiEnd returns the index of the ' that closes the $'...' whose text begins
// at from, where a backslash escapes the byte after it, or -1 when none does.
func ansiEnd(src string, from int) int {
	for k := from; k < len(src); k++ {
		switch src[k] {
		case '\\':
			k++
		case '\'':
			return k
		}
	}
	return -1
}

// dquoteWord reads src from from as zsh's lexer reads a double-quoted string
// up to its closing byte end: " for "...", ) for $(( )) and ] for $[ ]. It
// returns the text zsh keeps once the quotes come off and the index of that
// closing byte, or -1 when src ends first. A backslash goes only from \$ \\ \`
// and the end byte, from \} inside ${ }, and from \[ \] \( \) \{ \} inside
// $[ ]; a backslash-newline goes whole; any other backslash stays. ${ } holds
// its own } and nested "..."; a ` ` holds " and $ as plain bytes; $(( )) and
// $[ ] are read the same way to their own end. A $( ) is copied as written,
// backslashes and all, through the ) that closes its commands (substEnd), as
// zsh keeps a command substitution's text raw: "$(print \$x)" ends at a line
// reading $(print \$x), while "\$x" ends at one reading $x.
func dquoteWord(src string, from int, end byte) (string, int) {
	var b strings.Builder
	math := end != '"'
	braces, parens, brackets, tick := 0, 0, 0, false
	for k := from; k < len(src); k++ {
		c := src[k]
		if c == end && braces == 0 && !tick && !(math && (parens > 0 || brackets > 0)) {
			return b.String(), k
		}
		switch {
		case c == '\\' && k+1 < len(src) && src[k+1] == '\n':
			k++ // a backslash-newline joins the lines
		case c == '\\' && k+1 < len(src) && dquoteEscape(src[k+1], end, braces > 0 && !tick):
			k++
			b.WriteByte(src[k])
		case c == '$' && !tick && k+1 < len(src) && src[k+1] == '(':
			if k+2 < len(src) && src[k+2] == '(' {
				text, stop := dquoteWord(src, k+3, ')')
				if stop >= 0 && stop+1 < len(src) && src[stop+1] == ')' {
					b.WriteString("$((" + text + "))")
					k = stop + 1
					continue
				}
			}
			stop := substEnd(src, k+2)
			if stop < 0 {
				return "", -1
			}
			// zsh drops a backslash-newline right after $( and keeps any other
			b.WriteString("$(" + strings.TrimPrefix(src[k+2:stop+1], "\\\n"))
			k = stop
		case c == '$' && !tick && k+1 < len(src) && src[k+1] == '[':
			text, stop := dquoteWord(src, k+2, ']')
			if stop < 0 {
				return "", -1
			}
			b.WriteString("$[" + text + "]")
			k = stop
		case c == '$' && !tick && k+1 < len(src) && (src[k+1] == '{' || src[k+1] == '$'):
			if src[k+1] == '{' {
				braces++
			}
			b.WriteString(src[k : k+2])
			k++
		case c == '}' && !tick && braces > 0:
			braces--
			b.WriteByte(c)
		case c == '`':
			tick = !tick
			b.WriteByte(c)
		case c == '"' && !tick && braces > 0:
			text, stop := dquoteWord(src, k+1, '"')
			if stop < 0 {
				return "", -1
			}
			b.WriteString(text)
			k = stop
		case math && !tick && c == '(':
			parens++
			b.WriteByte(c)
		case math && !tick && c == ')':
			parens--
			b.WriteByte(c)
		case math && !tick && c == '[':
			brackets++
			b.WriteByte(c)
		case math && !tick && c == ']':
			brackets--
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return "", -1
}

// dquoteEscape reports whether zsh takes the backslash off \n inside a
// double-quoted string that ends at end; inBrace is a ${ } outside any ` `.
func dquoteEscape(n, end byte, inBrace bool) bool {
	switch {
	case n == '$', n == '\\', n == '`', n == end, n == '}' && inBrace:
		return true
	}
	return end == ']' && strings.IndexByte("[](){}", n) >= 0
}

// substEnd returns the index in src of the ) that closes the $( ) whose
// commands begin at from, read as the lexer reads any commands, or -1 when
// src ends first.
func substEnd(src string, from int) int {
	l := newLexer(src[from:])
	l.push(newCode(true))
	for i := 0; i < len(l.src); i++ {
		i = l.step(i)
		if len(l.stack) == 1 {
			return from + i
		}
	}
	return -1
}

// ansiDecode decodes a zsh $'...' delimiter. Unknown escapes lose their
// backslash; numeric escapes with no digits become NUL.
func ansiDecode(s string) string {
	var b []byte
	control, meta := false, 0 // meta: 1 applies after control, 2 before it
	for k := 0; k < len(s); k++ {
		c := s[k]
		if c == '\\' && k+1 < len(s) {
			k++
			switch e := s[k]; e {
			case 'e', 'E':
				c = 0x1b
			case 'C', 'M':
				if k+1 < len(s) && s[k+1] == '-' {
					k++
				}
				switch {
				case e == 'C':
					control = true
				case control:
					meta = 2
				default:
					meta = 1
				}
				continue
			case 'u', 'U':
				digits := 4
				if e == 'U' {
					digits = 8
				}
				n, used := ansiNumber(s[k+1:], 16, digits)
				b = utf8.AppendRune(b, rune(n))
				k += used
				continue
			case 'x':
				n, used := ansiNumber(s[k+1:], 16, 2)
				c, k = byte(n), k+used
			case '0', '1', '2', '3', '4', '5', '6', '7':
				n, used := ansiNumber(s[k:], 8, 3)
				c, k = byte(n), k+used-1
			default:
				c = e
				if i := strings.IndexByte("abfnrtv", c); i >= 0 {
					c = "\a\b\f\n\r\t\v"[i]
				}
			}
		}
		if meta == 2 {
			c |= 0x80
		}
		if control {
			if c == '?' {
				c = 0x7f
			} else {
				c &= 0x9f
			}
		}
		if meta == 1 {
			c |= 0x80
		}
		b = append(b, c)
		control, meta = false, 0
	}
	return string(b)
}

func ansiNumber(s string, base, width int) (uint64, int) {
	digits := "01234567"
	if base == 16 {
		digits = "0123456789abcdefABCDEF"
	}
	i := 0
	for i < min(len(s), width) && strings.IndexByte(digits, s[i]) >= 0 {
		i++
	}
	n, _ := strconv.ParseUint(s[:i], base, 32)
	return n, i
}

// newline reads the bodies of the here-documents queued on the line the
// newline at i ends, marks them text, and returns the index before the line
// after them.
func (l *lexer) newline(i int) int {
	j := i + 1
	for _, h := range l.heredocs {
		body, end := j, len(l.src) // the body ends at its delimiter line, or with the rc
		for j < len(l.src) {
			start := j
			stop := strings.IndexByte(l.src[j:], '\n') + j
			j = stop + 1
			line := l.src[start:stop]
			if h.strip {
				line = strings.TrimLeft(line, "\t")
			}
			if line == h.term {
				end = start
				for k := start; k < stop; k++ {
					l.drop[k] = true // the delimiter line
				}
				break
			}
		}
		l.heredocBody(body, end, h.quoted)
	}
	l.heredocs = nil
	return j - 1
}

// heredocBody cuts the here-document body src[from:to], which zsh never runs
// as commands: a quoted delimiter's body is data, and an unquoted one's is
// expanded as a double-quoted string is, so only the commands of a $( ) or
// ` ` inside it run. Those are lexed as they are anywhere else; the rest is
// cut, its newlines kept so the lines stay apart.
func (l *lexer) heredocBody(from, to int, quoted bool) {
	if quoted {
		for k := from; k < to; k++ {
			if l.src[k] != '\n' {
				l.drop[k] = true
			}
		}
		return
	}
	inner := newLexer(l.src[from:to])
	inner.push(&lexFrame{kind: dquoteFrame, here: true})
	inner.run()
	for k := from; k < to; k++ {
		if inner.drop[k-from] || inner.text[k-from] && l.src[k] != '\n' {
			l.drop[k] = true
		}
	}
}
