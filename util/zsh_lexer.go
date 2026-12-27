package util

import (
	"strings"
)

// zshCode removes comments and line continuations without executing the rc.
// In commands, only a # at a token boundary starts a comment. Quotes, glob
// groups and substitutions can span lines, and the end of a substitution
// continues its enclosing word. Text keeps the historical per-line comment
// rule (#555); here-documents contribute only executable substitutions.
func zshCode(rc string) string {
	l := newLexer(rc)
	l.run()
	cut := l.cut()
	var code strings.Builder
	for i := 0; i < len(rc); i++ {
		if !cut[i] {
			code.WriteByte(rc[i])
		}
	}
	return code.String()
}

// frameKind names what the lexer is inside.
type frameKind uint8

const (
	codeFrame   frameKind = iota // commands: the file, a subshell, $( ), <( ), >( ), =( )
	arrayFrame                   // name=( ... ): words, blanks, newlines and comments
	caseFrame                    // case ... esac
	wordFrame                    // text: a word's own ( ), $(( )) or (( ))
	braceFrame                   // text: ${ ... }
	dquoteFrame                  // text: " ... "
	squoteFrame                  // text: ' ... '
	ansiFrame                    // text: $' ... ', where a backslash escapes the next byte
)

// lexFrame is one open construct and, for code, array and case frames, where
// its current token stands.
type lexFrame struct {
	kind       frameKind
	sub        bool      // a code frame opened by $( <( >( =( : its ) leaves the word around it going on
	cmd        bool      // a word frame opened by (( where a token begins: its )) ends a token
	dquoted    bool      // a ${ or $(( frame inside double quotes, where ' is text
	tokenStart bool      // the next byte begins a token
	cmdPos     bool      // a word that begins there is in command position
	declaring  bool      // the command is typeset or kin, whose name=( opens an array
	word       int       // where the current word began; -1 between words
	wordCmd    bool      // the current word began in command position
	phase      casePhase // a case frame's place in its statement
	seen       bool      // a case frame has read its subject word
	lead       bool      // the case pattern began with (
	braced     bool      // a case frame opened with { rather than in: } ends it
	groups     int       // { } groups open in a braced case's commands
	here       bool      // a dquote frame holding an unquoted here-document body: " does not close it
	depth      int       // ( or { open inside a word, brace or pattern frame
}

func newCode(sub bool) *lexFrame {
	return &lexFrame{kind: codeFrame, sub: sub, tokenStart: true, cmdPos: true, word: -1}
}

type lexer struct {
	src      string // the rc with a newline added, so its last word and comment end
	drop     []bool // bytes the code leaves out
	text     []bool // bytes zsh reads as text, not commands
	stack    []*lexFrame
	heredocs []heredoc
}

// newLexer starts a lexer on src, read as an rc of its own.
func newLexer(src string) *lexer {
	l := &lexer{src: src + "\n", drop: make([]bool, len(src)+1), text: make([]bool, len(src)+1)}
	l.stack = []*lexFrame{newCode(false)}
	return l
}

// run reads src to its end, marking the comments it drops and the bytes that
// are text. A ` ` met inside text is not text itself: backquote reads its body
// as commands.
func (l *lexer) run() {
	for i := 0; i < len(l.src); i++ {
		f := l.stack[len(l.stack)-1]
		inText := l.inText() && !(l.src[i] == '`' && f.kind != squoteFrame && f.kind != ansiFrame)
		j := l.step(i)
		for k := i; inText && k <= j; k++ {
			l.text[k] = true
		}
		i = j
	}
}

// cut returns, after run, every byte zshCode leaves out: the comments run
// dropped, and in each line's text the part the scan before #582 cut, from an
// unquoted # at the line's start or after a blank.
func (l *lexer) cut() []bool {
	rc := l.src[:len(l.src)-1]
	for start := 0; start < len(rc); {
		end := strings.IndexByte(l.src[start:], '\n') + start
		if k := textComment(rc[start:end]); k >= 0 {
			for i := start + k; i < end; i++ {
				l.drop[i] = l.drop[i] || l.text[i]
			}
		}
		start = end + 1
	}
	return l.drop
}

// parses reports whether, after run, src closed everything it opened that
// zsh needs closed: an unclosed quote, ${ }, substitution, subshell, array or
// case statement is a parse error. A word's own ( ) may stay open, as zsh
// ends that word where it ends any other and fails it later as a bad
// pattern; the lexer reads on past it as text instead, so a frame it opened
// after an open ( proves nothing, and src is taken to parse.
func (l *lexer) parses() bool {
	for _, f := range l.stack[1:] {
		if f.kind == wordFrame {
			return true
		}
	}
	return len(l.stack) == 1
}

func (l *lexer) push(f *lexFrame) { l.stack = append(l.stack, f) }

// pop closes the innermost frame. A subshell, an array and (( )) end a token,
// so the next byte begins one; a substitution, quote or word group was part of
// the word around it, which goes on.
func (l *lexer) pop() {
	f := l.stack[len(l.stack)-1]
	l.stack = l.stack[:len(l.stack)-1]
	p := l.stack[len(l.stack)-1]
	switch {
	case f.kind == codeFrame && !f.sub, f.kind == arrayFrame, f.kind == wordFrame && f.cmd:
		p.word, p.tokenStart, p.cmdPos = -1, true, true
	case f.kind == caseFrame:
		p.word, p.tokenStart = -1, true
	}
}

// inText reports whether the next byte is text: inside a quote, ${ }, a
// word's own ( ) or a case pattern.
func (l *lexer) inText() bool {
	f := l.stack[len(l.stack)-1]
	return f.kind >= wordFrame || f.kind == caseFrame && f.phase == casePattern
}

// step reads the byte at i and returns the index of the last byte it used,
// or i-1 when the frame it closed leaves the byte to its parent.
func (l *lexer) step(i int) int {
	f := l.stack[len(l.stack)-1]
	c := l.src[i]
	if c == '\\' && f.kind != squoteFrame && f.kind != ansiFrame && l.src[i+1] == '\n' {
		l.drop[i], l.drop[i+1] = true, true
		return i + 1
	}
	switch f.kind {
	case squoteFrame:
		if c == '\'' {
			l.pop()
		}
		return i
	case ansiFrame:
		if c == '\\' {
			return i + 1
		}
		if c == '\'' {
			l.pop()
		}
		return i
	case dquoteFrame, braceFrame, wordFrame:
		return l.inWord(f, i)
	case caseFrame:
		switch f.phase {
		case casePatterns:
			return l.patterns(f, i)
		case casePattern:
			return l.pattern(f, i)
		}
	}
	return l.code(f, i)
}

// code reads a byte where commands or array words are: a code frame, an
// array, or a case frame's subject and bodies.
func (l *lexer) code(f *lexFrame, i int) int {
	c := l.src[i]
	if c == '{' && f.kind == caseFrame && f.phase == caseSubject && f.seen && f.tokenStart {
		f.phase, f.braced = casePatterns, true // case WORD { ... }
		return i
	}
	switch c {
	case ' ', '\t', '\n', ';', '&', '|', ')':
		if l.endWord(f, i) {
			return i - 1
		}
	}
	switch c {
	case ' ', '\t':
		f.word, f.tokenStart = -1, true
	case '\n':
		f.word, f.tokenStart = -1, true
		if f.kind != arrayFrame {
			f.cmdPos, f.declaring = true, false
		}
		return l.newline(i)
	case ';', '&', '|':
		if f.kind == caseFrame && c == ';' && strings.IndexByte(";&|", l.src[i+1]) >= 0 {
			f.phase = casePatterns // ;; ;& ;| end a case item
			i++
		}
		f.word, f.tokenStart, f.cmdPos, f.declaring = -1, true, true, false
	case ')':
		if len(l.stack) > 1 && f.kind != caseFrame {
			l.pop()
			return i
		}
		f.word, f.tokenStart, f.cmdPos = -1, true, true
	case '#':
		if f.tokenStart {
			return l.comment(i, strings.IndexByte(l.src[i:], '\n')+i)
		}
		l.wordByte(f, i)
	case '(':
		return l.open(f, i)
	case '<', '>':
		l.wordByte(f, i)
		switch {
		case l.src[i+1] == '(':
			l.push(newCode(true)) // <( ) or >( )
			return i + 1
		case strings.HasPrefix(l.src[i:], "<<<"):
			return i + 2 // a here-string, not a here-document
		case strings.HasPrefix(l.src[i:], "<<"):
			return l.heredoc(f, i)
		}
	case '=':
		atStart := f.tokenStart || f.word == i
		l.wordByte(f, i)
		if atStart && l.src[i+1] == '(' {
			l.push(newCode(true)) // =( )
			return i + 1
		}
	case '$':
		l.wordByte(f, i)
		return l.dollar(i, false)
	case '\\':
		l.wordByte(f, i)
		return i + 1
	case '\'':
		l.wordByte(f, i)
		l.push(&lexFrame{kind: squoteFrame})
	case '"':
		l.wordByte(f, i)
		l.push(&lexFrame{kind: dquoteFrame})
	case '`':
		l.wordByte(f, i)
		return l.backquote(i, false)
	default:
		l.wordByte(f, i)
	}
	return i
}

// wordByte notes that the byte at i belongs to a word, which begins there when
// a token does.
func (l *lexer) wordByte(f *lexFrame, i int) {
	if f.tokenStart {
		f.word, f.wordCmd, f.tokenStart, f.cmdPos = i, f.cmdPos, false, false
	}
}

// comment drops src[i:end], a comment, and returns the index before end, so
// the byte that ended it is read next.
func (l *lexer) comment(i, end int) int {
	for k := i; k < end; k++ {
		l.drop[k] = true
	}
	return end - 1
}

// endWord acts on the word that ends at i, if one does, and reports whether
// that closed the frame (a case statement's esac).
func (l *lexer) endWord(f *lexFrame, i int) bool {
	if f.word < 0 {
		return false
	}
	w := l.src[f.word:i]
	switch {
	case f.kind == caseFrame && f.phase == caseSubject:
		if f.seen && w == "in" {
			f.phase = casePatterns
		}
		f.seen = true
	case f.kind == caseFrame && f.braced && w == "}":
		if f.groups == 0 {
			l.pop()
			return true
		}
		f.groups--
	case f.kind == arrayFrame || !f.wordCmd:
	case f.kind == caseFrame && w == "{":
		f.groups++
		f.cmdPos = true
	case f.kind == caseFrame && w == "esac":
		l.pop()
		return true
	case w == "case":
		l.push(&lexFrame{kind: caseFrame, phase: caseSubject, tokenStart: true, word: -1})
	case leadsCommand(w) || assignment(w) || funcDef(w):
		f.cmdPos = true
	case declares(w):
		f.declaring = true
	}
	return false
}

// funcDef reports whether word is NAME(), a function definition whose body
// zsh reads in command position.
func funcDef(word string) bool {
	name, ok := strings.CutSuffix(word, "()")
	return ok && name != "" && !strings.ContainsAny(name, "<>$=(){}[]'\"`\\|&;*?#")
}

// open reads a ( in a code-like frame: (( )) arithmetic where a token begins,
// a subshell in command position, an array after NAME=, and otherwise a group
// inside a word.
func (l *lexer) open(f *lexFrame, i int) int {
	switch {
	case f.tokenStart && f.kind != arrayFrame && l.src[i+1] == '(':
		l.push(&lexFrame{kind: wordFrame, cmd: true, depth: 1})
		return i + 1
	case f.tokenStart && f.cmdPos && f.kind != arrayFrame:
		l.push(newCode(false))
		return i
	case f.word >= 0 && f.kind != arrayFrame && (f.wordCmd || f.declaring) && namePrefix(l.src[f.word:i]):
		l.push(&lexFrame{kind: arrayFrame, tokenStart: true, word: -1})
		return i
	}
	l.wordByte(f, i)
	l.push(&lexFrame{kind: wordFrame})
	return i
}

// dollar reads what follows the $ at i: $( ), $(( )), ${ }, and outside
// double quotes $'...' and $"...".
func (l *lexer) dollar(i int, dquoted bool) int {
	switch l.src[i+1] {
	case '(':
		if l.src[i+2] == '(' {
			l.push(&lexFrame{kind: wordFrame, depth: 1, dquoted: dquoted})
			return i + 2
		}
		l.push(newCode(true))
		return i + 1
	case '{':
		l.push(&lexFrame{kind: braceFrame, dquoted: dquoted})
		return i + 1
	case '\'':
		if !dquoted {
			l.push(&lexFrame{kind: ansiFrame})
			return i + 1
		}
	case '"':
		if !dquoted {
			l.push(&lexFrame{kind: dquoteFrame})
			return i + 1
		}
	}
	return i
}

// inWord reads a byte inside double quotes, ${ } or a word's own ( ).
func (l *lexer) inWord(f *lexFrame, i int) int {
	c := l.src[i]
	switch {
	case c == '\\':
		return i + 1
	case c == '$':
		return l.dollar(i, f.kind == dquoteFrame || f.dquoted)
	case c == '`':
		return l.backquote(i, f.kind == dquoteFrame || f.dquoted)
	case f.kind == dquoteFrame:
		if c == '"' && !f.here {
			l.pop()
		}
	case c == '"':
		l.push(&lexFrame{kind: dquoteFrame})
	case c == '\'' && !f.dquoted:
		l.push(&lexFrame{kind: squoteFrame})
	case f.kind == braceFrame && c == '{', f.kind == wordFrame && c == '(':
		f.depth++
	case f.kind == braceFrame && c == '}', f.kind == wordFrame && c == ')':
		if f.depth == 0 {
			l.pop()
		} else {
			f.depth--
		}
	}
	return i
}

// backquote reads the ` ` that opens at i and returns the index of its closing
// `. zsh finds that ` without reading quotes, a backslash keeping the byte
// after it, and then runs the body as commands once it has taken the backslash
// off \`, \\ and \$ (and \" inside double quotes) and joined each
// backslash-newline. So the body is read here as zsh reads it: unescaped the
// same way, then lexed as an rc of its own, its quotes ($'...' among them),
// substitutions and comments read as they read anywhere, and what that cuts
// from the body is cut from the rc. A body whose own quote, substitution,
// array or case statement does not close is one zsh cannot parse, so it runs
// nothing and all of it is cut.
func (l *lexer) backquote(i int, dquoted bool) int {
	var body strings.Builder
	var at []int // at[k] is where the source of the body's byte k begins in src
	j := i + 1
	for ; j < len(l.src) && l.src[j] != '`'; j++ {
		if l.src[j] == '\\' && j+1 < len(l.src) {
			switch c := l.src[j+1]; {
			case c == '\n':
				l.drop[j], l.drop[j+1] = true, true
				j++
				continue
			case c == '`', c == '\\', c == '$', c == '"' && dquoted:
				at = append(at, j)
				body.WriteByte(c)
				j++
				continue
			}
		}
		at = append(at, j)
		body.WriteByte(l.src[j])
	}
	inner := newLexer(body.String())
	inner.run()
	cut, closed := inner.cut(), inner.parses()
	at = append(at, j)
	for k := 0; k+1 < len(at); k++ {
		for s := at[k]; (cut[k] || !closed) && s < at[k+1]; s++ {
			l.drop[s] = true
		}
	}
	if j == len(l.src) {
		j-- // no closing `: the body runs to the end of the rc
	}
	return j
}

// textComment is where the scan before #582 cut a line: at an unquoted # at
// the line's start or after a blank, reading quotes on that line alone. It is
// -1 when the line has none.
func textComment(line string) int {
	for i, c := range unquoted(line) {
		if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return i
		}
	}
	return -1
}
