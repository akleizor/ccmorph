package util

import (
	"io"
	"iter"
	"os"
	"strings"
)

// CompinitRuns statically detects compinit or the Oh My Zsh loader for doctor
// and the installer. Autoload only declares the function. A CR is a word
// byte in zsh, so a CR-tainted autoload cannot supply a later clean invocation.
func CompinitRuns(rc []byte) bool {
	autoloaded, misnamed := false, false
	for code := range strings.SplitSeq(zshCode(string(rc)), "\n") {
		for at := range occurrences(code, "compinit") {
			intact := !crTouches(code, at, at+len("compinit"))
			switch {
			case autoloadOperand(code, at):
				autoloaded = autoloaded || intact
				misnamed = misnamed || !intact
			case intact && (autoloaded || !misnamed):
				return true
			}
		}
		for at := range occurrences(code, "oh-my-zsh.sh") {
			if !crTouches(code, at, at+len("oh-my-zsh.sh")) {
				return true
			}
		}
	}
	return false
}

// occurrences includes mentions inside quotes (#555).
func occurrences(code, word string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for from := 0; ; {
			i := strings.Index(code[from:], word)
			if i < 0 || !yield(from+i) {
				return
			}
			from += i + 1
		}
	}
}

// crTouches reports whether a \r is part of the zsh word that carries
// code[start:end] (#582): it sits right before or after those bytes once the
// quote marks and backslashes between them are passed over, so `compinit\r`,
// `"compinit"\r`, `compinit""\r` and `\r"compinit"` all name a word zsh reads
// with a CR in it, while `compinit \r` or `compinit;\r` leaves compinit whole.
func crTouches(code string, start, end int) bool {
	i := start - 1
	for i >= 0 && quoteMark(code[i]) {
		i--
	}
	if i >= 0 && code[i] == '\r' {
		return true
	}
	j := end
	for j < len(code) && quoteMark(code[j]) {
		j++
	}
	return j < len(code) && code[j] == '\r'
}

// quoteMark reports whether c is a byte zsh removes from a word while keeping
// the word whole: a quote or a backslash.
func quoteMark(c byte) bool { return c == '"' || c == '\'' || c == '\\' }

// autoloadOperand reports whether the word at position at is an operand of the
// autoload builtin in its command segment: the first word there is autoload
// (its flags sit between). `autoload -Uz compinit` loads a definition for a
// later call; the word it names does not run, so it is not the rc starting the
// completion system.
func autoloadOperand(code string, at int) bool {
	fields := strings.Fields(code[commandStart(code, at):at])
	for len(fields) > 0 && (fields[0] == "builtin" || fields[0] == "noglob") {
		fields = fields[1:]
	}
	return len(fields) > 0 && fields[0] == "autoload"
}

func commandStart(code string, at int) int {
	start := 0
	for i, c := range unquoted(code[:at]) {
		if strings.ContainsRune(";&|()", rune(c)) {
			start = i + 1
		}
	}
	return start
}

// unquoted applies the historical line-based quote and escape rules used for
// detecting command separators and comments in text, not for lexing zsh code.
func unquoted(line string) iter.Seq2[int, byte] {
	return func(yield func(int, byte) bool) {
		var quote byte
		for i := 0; i < len(line); i++ {
			c := line[i]
			switch {
			case c == '\\' && quote != '\'':
				i++
			case quote != 0:
				if c == quote {
					quote = 0
				}
			case c == '\'' || c == '"':
				quote = c
			default:
				if !yield(i, c) {
					return
				}
			}
		}
	}
}

// leadsCommand reports whether word is a reserved word after which zsh reads
// the next word in command position, so `then (` opens a subshell.
func leadsCommand(word string) bool {
	switch word {
	case "!", "{", "do", "elif", "else", "if", "then", "time", "until", "while":
		return true
	}
	return false
}

// declares reports whether word is a builtin whose name=( operands zsh lexes
// as array assignments.
func declares(word string) bool {
	switch word {
	case "declare", "export", "float", "integer", "local", "readonly", "typeset":
		return true
	}
	return false
}

// assignment reports whether word is a parameter assignment (FOO=1), after
// which zsh still reads the next word in command position.
func assignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	return eq >= 0 && namePrefix(word[:eq+1])
}

// namePrefix reports whether word is exactly a parameter name and its
// assignment operator: NAME=, NAME+= or NAME[subscript]=.
func namePrefix(word string) bool {
	name, ok := strings.CutSuffix(word, "=")
	if !ok {
		return false
	}
	name = strings.TrimSuffix(name, "+")
	if open := strings.IndexByte(name, '['); open >= 0 && strings.HasSuffix(name, "]") {
		name = name[:open]
	}
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || i > 0 && '0' <= c && c <= '9' {
			continue
		}
		return false
	}
	return true
}

// compinitRunsVerb is `util compinit-runs <rc>`, a verb install.sh runs for
// its completion hint: exit 0 when the rc starts zsh's completion system, 1
// when it does not or the rc could not be read — the status is the verdict,
// so no output has to be parsed.
func compinitRunsVerb(args []string, _ io.Reader, _, _ io.Writer) int {
	if len(args) != 1 {
		return 2
	}
	rc, err := os.ReadFile(args[0])
	if err != nil {
		return 1
	}
	if CompinitRuns(rc) {
		return 0
	}
	return 1
}
