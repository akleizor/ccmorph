package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// LocalSet is an assignment read from local.sh and whether it reaches the environment.
type LocalSet struct {
	Name, Val string
	Export    bool
}

// LocalProxyEnv reads the exported session proxy settings without applying them.
func LocalProxyEnv(stateDir string) map[string]string {
	sets, _ := ParseLocal(filepath.Join(stateDir, "local.sh"), io.Discard)
	env := make(map[string]string)
	for _, v := range sets {
		if v.Export && slices.Contains(profile.SessionProxyEnv(), v.Name) {
			env[v.Name] = v.Val
		}
	}
	return env
}

// ParseLocal reads the host's local.sh: NAME=value lines, optionally behind
// `export`. It is read, never run, and parsed whole or not at all: when any
// line is one only a shell could evaluate (a command, control flow, `$(...)`,
// `${NAME:-x}`, a backslash), every such line is named on errw and nothing is
// applied, since the assignments around it may depend on it. Values follow
// the shell's quoting: single quotes are literal, double quotes and bare words
// expand $NAME and ${NAME}, and a bare word drops a trailing # comment and
// expands a leading ~. As in a shell, `export NAME=` and a NAME already in the
// environment reach the process, and so do ccmorph's own CCMORPH_* opt-ins,
// which the library always read unexported; any other plain NAME= only feeds
// later lines.
// The state root and the install are fixed before local.sh is read, so it
// cannot move them.
func ParseLocal(path string, errw io.Writer) ([]LocalSet, bool) {
	b, err := paths.ReadRegularFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && errw != nil {
			fmt.Fprintf(errw, "ccmorph: cannot read %s: %v\n", path, err)
		}
		return nil, false
	}
	var sets []LocalSet
	local := map[string]string{}
	lookup := func(k string) (string, bool) {
		if v, ok := local[k]; ok {
			return v, true
		}
		return os.LookupEnv(k)
	}
	bad := false
	for i, line := range strings.Split(string(b), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s[0] == '#' {
			continue
		}
		set, ok := parseLocalAssignment(s, lookup)
		if !ok {
			fmt.Fprintf(errw, "ccmorph: %s:%d is not a NAME=value line ccmorph can apply\n", path, i+1)
			bad = true
			continue
		}
		local[set.Name] = set.Val
		sets = append(sets, set)
	}
	if bad {
		fmt.Fprintf(errw, "ccmorph: %s not applied (it is read, not run); fix the lines above\n", path)
		return nil, false
	}
	return sets, true
}

func parseLocalAssignment(s string, lookup func(string) (string, bool)) (LocalSet, bool) {
	export := false
	if rest, ok := strings.CutPrefix(s, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
		s, export = strings.TrimSpace(rest), true
	}
	name, raw, ok := strings.Cut(s, "=")
	val, valid := localValue(raw, lookup)
	if !ok || !wire.IsEnvName(name) || !valid || name == "CCMORPH_HOME" || name == "CCMORPH_STATE_DIR" || name == "CCMORPH_LIB_DIR" {
		return LocalSet{}, false
	}
	_, inEnv := os.LookupEnv(name)
	return LocalSet{name, val, export || inEnv || strings.HasPrefix(name, "CCMORPH_")}, true
}

// localValue is one assignment's value, or false when only a shell could
// evaluate it.
func localValue(raw string, lookup func(string) (string, bool)) (string, bool) {
	if len(raw) > 0 && raw[0] == '\'' {
		end := strings.IndexByte(raw[1:], '\'')
		if end < 0 || !commentOnly(raw[2+end:]) {
			return "", false
		}
		return raw[1 : 1+end], true
	}
	if strings.ContainsAny(raw, "`\\") {
		return "", false
	}
	if len(raw) > 0 && raw[0] == '"' {
		end := strings.IndexByte(raw[1:], '"')
		if end < 0 || !commentOnly(raw[2+end:]) {
			return "", false
		}
		return expandLocal(raw[1:1+end], lookup)
	}
	if i := strings.Index(raw, " #"); i >= 0 {
		raw = raw[:i]
	}
	raw = strings.TrimSpace(raw)
	if strings.ContainsAny(raw, " \t;|&<>'\"(){}*?[]") && !plainBraces(raw) {
		return "", false
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		raw = paths.Home() + raw[1:]
	}
	return expandLocal(raw, lookup)
}

func commentOnly(tail string) bool {
	tail = strings.TrimSpace(tail)
	return tail == "" || tail[0] == '#'
}

// plainBraces reports whether every special character in a bare word is the
// brace of a ${NAME} reference, which expandLocal checks.
func plainBraces(raw string) bool {
	return !strings.ContainsAny(strings.NewReplacer("${", "", "}", "").Replace(raw), " \t;|&<>'\"(){}*?[]")
}

// expandLocal expands $NAME and ${NAME}; any other $ form ($(...), ${NAME:-x},
// $1, $?) needs a shell, so the value is refused rather than guessed.
func expandLocal(s string, lookup func(string) (string, bool)) (string, bool) {
	var out strings.Builder
	for {
		i := strings.IndexByte(s, '$')
		if i < 0 {
			out.WriteString(s)
			return out.String(), true
		}
		out.WriteString(s[:i])
		s = s[i+1:]
		var name string
		if strings.HasPrefix(s, "{") {
			end := strings.IndexByte(s, '}')
			if end < 0 {
				return "", false
			}
			name, s = s[1:end], s[end+1:]
		} else {
			n := 0
			for n < len(s) && wire.IsEnvName(s[:n+1]) {
				n++
			}
			name, s = s[:n], s[n:]
		}
		if !wire.IsEnvName(name) {
			return "", false
		}
		v, _ := lookup(name)
		out.WriteString(v)
	}
}
