// Package util holds the small shell-facing helpers behind `ccmorph-core util <verb>`:
// the JSON, context-window and process readers the zsh library used to run through
// python3. Each verb keeps the stdout, stderr and exit status its python program had.
package util

import (
	"fmt"
	"github.com/akleizor/ccmorph/ctxwindow"
	"io"
	"os"

	"github.com/akleizor/ccmorph/ordjson"
)

// Verb is one `ccmorph-core util <verb>` handler.
type Verb = func(args []string, in io.Reader, out, errw io.Writer) int

var verbs = map[string]Verb{
	"route-hold":     routeHold,
	"claude-session": claudeSession,
}

// Main runs `util <verb> args...` over the built-in util verbs.
func Main(args []string, in io.Reader, out, errw io.Writer) int {
	return MainWithVerbs(args, in, out, errw, nil)
}

// MainWithVerbs runs `util <verb> args...` over the built-in util verbs plus
// caller-supplied extra verbs (such as bridge-start and agentproxy RC verbs).
// Higher layers pass their verbs explicitly instead of mutating package state.
func MainWithVerbs(args []string, in io.Reader, out, errw io.Writer, extra map[string]Verb) int {
	if len(args) == 0 {
		fmt.Fprintln(errw, "usage: ccmorph-core util <verb> ...")
		return 2
	}
	v := verbs[args[0]]
	if extra != nil {
		if ev, ok := extra[args[0]]; ok {
			if v != nil {
				panic("util: verb " + args[0] + " is registered twice")
			}
			v = ev
		}
	}
	if v == nil {
		fmt.Fprintln(errw, "usage: ccmorph-core util <verb> ...")
		return 2
	}
	return v(args[1:], in, out, errw)
}

// jsonOut is the compact JSON a shell caller parses.
func jsonOut(v any) string { return string(ordjson.Marshal(v, false)) }

func asObj(v any) *ordjson.Obj { o, _ := v.(*ordjson.Obj); return o }

func getKey(o *ordjson.Obj, k string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(k)
	return v
}

// loadJSON reads and decodes a file like json.load(open(path)).
func loadJSON(path string) (any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ordjson.Parse(b)
}

// readConf is a profile conf's fields, read the one way ctxwindow does.
func readConf(path string) (map[string]string, error) {
	_, fields, err := ctxwindow.ReadConf(path)
	return fields, err
}
